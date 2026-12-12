package coreclient

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeCoreServer struct {
	sockPath string
	ln       net.Listener

	mu                   sync.Mutex
	hello                HelloResult
	status               StatusResult
	terminals            map[string]Terminal
	machines             []MachineView
	docHerdrApp          json.RawMessage
	docHerdrAppByMachine map[string]json.RawMessage
	docs                 map[string]DocGetResult // "machine\x00name" -> value+version
	docSetConflictOnce   bool
	subs                 []net.Conn
	sendCount            atomic.Int32
	runCount             atomic.Int32
	keysCount            atomic.Int32
	docGetCount          atomic.Int32
	sendDelay            time.Duration
	keysDelay            time.Duration
	runDelay             time.Duration
	getDelay             time.Duration
	readResult           ReadResult
	lastKeys             []string
	lastRun              RunParams
	onGetStart           chan struct{}
	onGetResume          chan struct{}
	onRunStart           chan struct{}
	onRunResume          chan struct{}
}

func newFakeCoreServer(t *testing.T) *fakeCoreServer {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "core.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	s := &fakeCoreServer{
		sockPath: sock,
		ln:       ln,
		hello: HelloResult{
			Core:       CoreInfo{ID: "core-1", Name: "devbox"},
			Version:    "0.1.21",
			Generation: 1,
			Methods:    append([]string{"hello", "server.status", "doc.get"}, RequiredMethods...),
			Features:   []string{"events", "status"},
		},
		status: StatusResult{
			Core:    CoreInfo{ID: "core-1", Name: "devbox"},
			Version: "0.1.21",
			PID:     1234,
			Live:    1,
		},
		terminals:  make(map[string]Terminal),
		readResult: ReadResult{Text: "hello world\n", Complete: true, How: "history"},
	}
	go s.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.subs {
			_ = c.Close()
		}
		s.mu.Unlock()
	})
	return s
}

func (s *fakeCoreServer) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serveConn(c)
	}
}

func (s *fakeCoreServer) serveConn(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil {
			return
		}
		var req struct {
			ID     uint64          `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &req) != nil {
			return
		}
		switch req.Method {
		case "hello":
			s.mu.Lock()
			h := s.hello
			s.mu.Unlock()
			writeRPCResult(c, req.ID, h)
		case "server.status":
			s.mu.Lock()
			st := s.status
			s.mu.Unlock()
			writeRPCResult(c, req.ID, st)
		case "terminal.list":
			s.mu.Lock()
			var list []Terminal
			for _, term := range s.terminals {
				list = append(list, term)
			}
			machines := append([]MachineView(nil), s.machines...)
			s.mu.Unlock()
			writeRPCResult(c, req.ID, ListResult{Terminals: list, Machines: machines})
		case "terminal.get":
			var p struct {
				Terminal string `json:"terminal"`
			}
			_ = json.Unmarshal(req.Params, &p)
			s.mu.Lock()
			term, ok := s.terminals[p.Terminal]
			delay := s.getDelay
			startCh := s.onGetStart
			resumeCh := s.onGetResume
			s.mu.Unlock()
			if startCh != nil {
				select {
				case startCh <- struct{}{}:
				default:
				}
			}
			if resumeCh != nil {
				<-resumeCh
			} else if delay > 0 {
				time.Sleep(delay)
			}
			if !ok {
				writeRPCError(c, req.ID, -32000, "not_found", "not_found")
				continue
			}
			writeRPCResult(c, req.ID, term)
		case "terminal.read":
			s.mu.Lock()
			rr := s.readResult
			s.mu.Unlock()
			writeRPCResult(c, req.ID, rr)
		case "terminal.send":
			s.sendCount.Add(1)
			s.mu.Lock()
			delay := s.sendDelay
			s.mu.Unlock()
			if delay > 0 {
				time.Sleep(delay)
			}
			writeRPCResult(c, req.ID, SendResult{Turn: 2, Status: "working"})
		case "terminal.keys":
			var p KeysParams
			_ = json.Unmarshal(req.Params, &p)
			s.keysCount.Add(1)
			s.mu.Lock()
			s.lastKeys = append([]string(nil), p.Keys...)
			delay := s.keysDelay
			s.mu.Unlock()
			if delay > 0 {
				time.Sleep(delay)
			}
			writeRPCResult(c, req.ID, KeysResult{Turn: 1})
		case "terminal.run":
			s.runCount.Add(1)
			var p RunParams
			_ = json.Unmarshal(req.Params, &p)
			s.mu.Lock()
			s.lastRun = p
			delay := s.runDelay
			startCh := s.onRunStart
			resumeCh := s.onRunResume
			s.mu.Unlock()
			if startCh != nil {
				select {
				case startCh <- struct{}{}:
				default:
				}
			}
			if resumeCh != nil {
				<-resumeCh
			} else if delay > 0 {
				time.Sleep(delay)
			}
			term := Terminal{
				Address:   "t9",
				Name:      p.Name,
				Argv:      p.Argv,
				Cwd:       p.Cwd,
				Labels:    p.Labels,
				State:     "live",
				CreatedMS: 1000,
			}
			s.mu.Lock()
			s.terminals[term.Address] = term
			s.mu.Unlock()
			writeRPCResult(c, req.ID, term)
		case "doc.get":
			s.docGetCount.Add(1)
			var p struct {
				Name string `json:"name"`
				On   string `json:"on"`
			}
			_ = json.Unmarshal(req.Params, &p)
			machine := p.On
			if machine == "" {
				machine = "local"
			}
			s.mu.Lock()
			if p.Name == "" || p.Name == HerdrAppDocName {
				var doc json.RawMessage
				if p.On != "" && s.docHerdrAppByMachine != nil {
					doc = s.docHerdrAppByMachine[p.On]
				} else {
					doc = s.docHerdrApp
				}
				s.mu.Unlock()
				if len(doc) == 0 {
					doc = json.RawMessage("null")
				}
				writeRPCResult(c, req.ID, DocGetResult{Value: doc, Version: 1})
			} else {
				ent, ok := s.docs[machine+"\x00"+p.Name]
				s.mu.Unlock()
				if !ok || len(ent.Value) == 0 {
					writeRPCResult(c, req.ID, DocGetResult{Value: json.RawMessage("null"), Version: ent.Version})
				} else {
					writeRPCResult(c, req.ID, ent)
				}
			}
		case "doc.set":
			var p struct {
				Name    string          `json:"name"`
				On      string          `json:"on"`
				Value   json.RawMessage `json:"value"`
				Version uint64          `json:"version"`
			}
			_ = json.Unmarshal(req.Params, &p)
			machine := p.On
			if machine == "" {
				machine = "local"
			}
			key := machine + "\x00" + p.Name
			s.mu.Lock()
			if s.docs == nil {
				s.docs = make(map[string]DocGetResult)
			}
			cur := s.docs[key]
			if s.docSetConflictOnce {
				s.docSetConflictOnce = false
				cur.Version++
				s.docs[key] = cur
				s.mu.Unlock()
				writeRPCError(c, req.ID, -32000, "conflict", "conflict")
				continue
			}
			if p.Version != cur.Version {
				s.mu.Unlock()
				writeRPCError(c, req.ID, -32000, "conflict", "conflict")
				continue
			}
			nextVer := cur.Version + 1
			s.docs[key] = DocGetResult{Value: append(json.RawMessage(nil), p.Value...), Version: nextVer}
			s.mu.Unlock()
			writeRPCResult(c, req.ID, DocSetResult{Version: nextVer})
		case "terminal.label":
			var p struct {
				Terminal string            `json:"terminal"`
				Labels   map[string]string `json:"labels"`
			}
			_ = json.Unmarshal(req.Params, &p)
			s.mu.Lock()
			term, ok := s.terminals[p.Terminal]
			if ok {
				if term.Labels == nil {
					term.Labels = make(map[string]string)
				}
				for k, v := range p.Labels {
					if v == "" {
						delete(term.Labels, k)
					} else {
						term.Labels[k] = v
					}
				}
				s.terminals[p.Terminal] = term
			}
			s.mu.Unlock()
			if !ok {
				writeRPCError(c, req.ID, -32000, "not_found", "not_found")
				continue
			}
			writeRPCResult(c, req.ID, term)
		case "events.subscribe":
			s.mu.Lock()
			var list []Terminal
			for _, term := range s.terminals {
				list = append(list, term)
			}
			s.subs = append(s.subs, c)
			s.mu.Unlock()
			writeRPCResult(c, req.ID, SubscribeResult{Seq: 10, Terminals: list})
			// Keep connection open for server-pushed notifications until closed.
			buf := make([]byte, 1)
			_, _ = c.Read(buf)
			return
		default:
			writeRPCError(c, req.ID, -32601, "method not found", "method_not_found")
		}
	}
}

func (s *fakeCoreServer) pushNotification(method string, params any) {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  method,
		"params":  params,
	})
	b = append(b, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.subs {
		_, _ = c.Write(b)
	}
}

func (s *fakeCoreServer) pushEvent(ev EventParams) {
	s.pushNotification("event", ev)
}

func (s *fakeCoreServer) pushMissed(seq uint64, terminals []Terminal) {
	if terminals == nil {
		terminals = []Terminal{}
	}
	s.pushNotification("missed", map[string]any{
		"seq":       seq,
		"terminals": terminals,
	})
}

func (s *fakeCoreServer) dropSubscribers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.subs {
		_ = c.Close()
	}
	s.subs = nil
}

func writeRPCResult(c net.Conn, id uint64, res any) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
	_, _ = c.Write(append(b, '\n'))
}

func writeRPCError(c net.Conn, id uint64, code int, msg, kind string) {
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": msg,
			"data":    map[string]string{"kind": kind},
		},
	})
	_, _ = c.Write(append(b, '\n'))
}

func TestClientProbe_ReadyIncompatibleOffline(t *testing.T) {
	srv := newFakeCoreServer(t)
	cli := NewClient(NewUnixTransport(srv.sockPath))

	res := cli.Probe(context.Background(), "local")
	if res.Health != SourceReady {
		t.Fatalf("Health = %s, want ready (detail=%s)", res.Health, res.Detail)
	}

	// Missing required method -> incompatible
	srv.mu.Lock()
	srv.hello.Methods = []string{"hello", "terminal.list"}
	srv.mu.Unlock()
	res = cli.Probe(context.Background(), "local")
	if res.Health != SourceIncompatible || !errors.Is(res.Err, ErrIncompatible) {
		t.Fatalf("missing method probe = (%s, %v), want incompatible", res.Health, res.Err)
	}

	// Wrong generation -> incompatible
	srv.mu.Lock()
	srv.hello.Methods = append([]string{"hello"}, RequiredMethods...)
	srv.hello.Generation = 2
	srv.mu.Unlock()
	res = cli.Probe(context.Background(), "local")
	if res.Health != SourceIncompatible {
		t.Fatalf("wrong generation probe = %s, want incompatible", res.Health)
	}

	// Non-existent socket -> offline
	offlineCli := NewClient(NewUnixTransport(filepath.Join(t.TempDir(), "missing.sock")))
	res = offlineCli.Probe(context.Background(), "local")
	if res.Health != SourceOffline || !errors.Is(res.Err, ErrOffline) {
		t.Fatalf("offline probe = (%s, %v), want offline", res.Health, res.Err)
	}
}

func TestClientWriteTimeout_NoDuplicateRetryOrFalseAttribution(t *testing.T) {
	srv := newFakeCoreServer(t)
	// Existing finished terminal shares the requested name ("dup-agent"), and
	// t1's turn is already incremented (simulating another client/App).
	srv.terminals["t0"] = Terminal{Address: "t0", Name: "dup-agent", State: "finished"}
	srv.terminals["t1"] = Terminal{Address: "t1", State: "live", Turn: 5}
	srv.sendDelay = 300 * time.Millisecond
	srv.runDelay = 300 * time.Millisecond

	cli := NewClient(NewUnixTransport(srv.sockPath))
	cli.WriteTimeout = 50 * time.Millisecond

	// Independent turn advancement must NEVER be misreported as SendText success.
	_, err := cli.SendText(context.Background(), SendParams{Terminal: "t1", Text: "hello"})
	if !errors.Is(err, ErrUncertainOutcome) {
		t.Fatalf("SendText err = %v, want ErrUncertainOutcome", err)
	}
	if got := srv.sendCount.Load(); got != 1 {
		t.Fatalf("terminal.send called %d times, want 1 (no blind retry)", got)
	}

	// Existing finished terminal with the same name must NEVER confirm RunTerminal.
	_, err = cli.RunTerminal(context.Background(), RunParams{Name: "dup-agent", Argv: []string{"sh"}, Cwd: "/tmp"})
	if !errors.Is(err, ErrUncertainOutcome) {
		t.Fatalf("RunTerminal err = %v, want ErrUncertainOutcome", err)
	}
	if got := srv.runCount.Load(); got != 1 {
		t.Fatalf("terminal.run called %d times, want 1 (no blind retry)", got)
	}

	// terminal.keys timeout is uncertain (the keypress may have landed) and
	// must never be retried blindly either.
	srv.keysDelay = 300 * time.Millisecond
	_, err = cli.SendKeys(context.Background(), KeysParams{Terminal: "t1", Keys: []string{"enter"}})
	var uncertain *UncertainOutcomeError
	if !errors.As(err, &uncertain) {
		t.Fatalf("SendKeys err = %v, want UncertainOutcomeError", err)
	}
	if got := srv.keysCount.Load(); got != 1 {
		t.Fatalf("terminal.keys called %d times, want 1 (no blind retry)", got)
	}
}

func TestClientProbe_StdioImmediateExitIsOffline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stdio transport requires a unix-like command environment")
	}
	// `true` exits immediately: the hello read hits EOF, which must classify
	// as offline rather than a generic failure.
	cli := NewClient(NewStdioTransport("true", true))
	res := cli.Probe(context.Background(), "local")
	if res.Health != SourceOffline || !errors.Is(res.Err, ErrOffline) {
		t.Fatalf("stdio probe = (%s, %v), want offline/ErrOffline", res.Health, res.Err)
	}
}

func TestDeriveAgentState(t *testing.T) {
	cases := []struct {
		name string
		term Terminal
		want string
	}{
		{"finished", Terminal{State: "finished", Status: &Status{State: "working"}}, "finished"},
		{"working", Terminal{State: "live", Reported: true, Status: &Status{State: "working"}}, "working"},
		{"blocked", Terminal{State: "live", Reported: true, Status: &Status{State: "blocked", Kind: "permission"}}, "blocked"},
		{"done", Terminal{State: "live", Reported: true, Status: &Status{State: "done"}}, "done"},
		{"no_agent", Terminal{State: "live", Reported: false, Status: nil}, "no_agent"},
		{"recovered_shell", Terminal{State: "live", Keep: true, Reported: true, Status: nil, Reason: "signaled"}, "recovered_shell"},
	}
	for _, tc := range cases {
		if got := DeriveAgentState(tc.term); got != tc.want {
			t.Errorf("%s: DeriveAgentState() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestRPCCall_NullIDErrorIsProtocolFailure(t *testing.T) {
	clientSide, serverSide := net.Pipe()
	rc := &rpcConn{
		rw:  clientSide,
		r:   bufio.NewReaderSize(clientSide, 64<<10),
		seq: new(atomic.Uint64),
	}
	go func() {
		defer serverSide.Close()
		r := bufio.NewReader(serverSide)
		if _, err := readLineLimited(r, maxRPCLineBytes); err != nil {
			return
		}
		// Uncorrelated protocol-level error: id null, no matching request.
		_, _ = serverSide.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"protocol failure"}}` + "\n"))
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := rc.call(ctx, "terminal.list", nil, nil)
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Message != "protocol failure" {
		t.Fatalf("call err = %v, want RPCError protocol failure", err)
	}
}
