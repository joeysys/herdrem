package coreclient

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSplitCommandArgs(t *testing.T) {
	tests := []struct {
		in      string
		want    []string
		wantErr bool
	}{
		{
			in:   `hc connect`,
			want: []string{"hc", "connect"},
		},
		{
			in:   `ssh -o "ServerAliveInterval 30" -i '/path/with spaces/id_ed25519' box hc connect`,
			want: []string{"ssh", "-o", "ServerAliveInterval 30", "-i", "/path/with spaces/id_ed25519", "box", "hc", "connect"},
		},
		{
			in:   `fly ssh console -a my-app --pty=false -C "hc connect --session main"`,
			want: []string{"fly", "ssh", "console", "-a", "my-app", "--pty=false", "-C", "hc connect --session main"},
		},
		{
			in:   `ssh my\ host hc connect`,
			want: []string{"ssh", "my host", "hc", "connect"},
		},
		{
			in:      `ssh "unterminated`,
			wantErr: true,
		},
	}
	for _, tc := range tests {
		got, err := splitCommandArgs(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("splitCommandArgs(%q) expected error, got %v", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("splitCommandArgs(%q) unexpected error: %v", tc.in, err)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("splitCommandArgs(%q) = %#v, want %#v", tc.in, got, tc.want)
		}
	}
}

func TestFrameCodecRoundTripAndLimit(t *testing.T) {
	var buf bytes.Buffer
	want := []byte("hello \x1b[32mgreen\x1b[0m\r\n")
	if err := writeFrame(&buf, 7, FrameData, want); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	got, err := readFrame(&buf)
	if err != nil {
		t.Fatalf("readFrame: %v", err)
	}
	if got.channel != 7 || got.kind != FrameData || !bytes.Equal(got.payload, want) {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}

	// Oversized header must be rejected before allocating.
	var bad [frameHeaderSize]byte
	binary.LittleEndian.PutUint32(bad[0:4], 1)
	bad[4] = FrameData
	binary.LittleEndian.PutUint32(bad[5:9], MaxFramePayload+1)
	if _, err := readFrame(bytes.NewReader(bad[:])); err == nil {
		t.Fatal("expected error for oversized frame payload")
	}
}

type fakeFramedCore struct {
	sockPath string
	ln       net.Listener

	mu                 sync.Mutex
	serveWG            sync.WaitGroup
	helloFeatures      []string
	attachAutoInput    bool
	attachResizeNotifs bool
	receivedInputs     []rawFrame
	receivedResizes    [][2]uint16
	receivedFocus      []bool
	receivedCredits    []uint32
	clientClosed       bool
	onAttached         func(conn net.Conn, channel uint32, params AttachParams)
}

func startFakeFramedCore(t *testing.T, opts func(*fakeFramedCore)) *fakeFramedCore {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "core.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	fc := &fakeFramedCore{
		sockPath:           sock,
		ln:                 ln,
		helloFeatures:      []string{"framed", "attach", "resize_notifications", "automatic_input"},
		attachAutoInput:    true,
		attachResizeNotifs: true,
	}
	if opts != nil {
		opts(fc)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			fc.serveWG.Add(1)
			go func(c net.Conn) {
				defer fc.serveWG.Done()
				fc.serveConn(c)
			}(conn)
		}
	}()
	return fc
}

func (fc *fakeFramedCore) waitServeDone(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		fc.serveWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for fakeFramedCore connection handler to finish")
	}
}

func (fc *fakeFramedCore) serveConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	line, err := readLineLimited(r, maxRPCLineBytes)
	if err != nil {
		return
	}
	var helloReq struct {
		ID     uint64 `json:"id"`
		Method string `json:"method"`
		Params struct {
			Framed bool `json:"framed"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &helloReq) != nil || helloReq.Method != "hello" {
		return
	}

	fc.mu.Lock()
	feats := append([]string(nil), fc.helloFeatures...)
	fc.mu.Unlock()

	methods := append(append([]string(nil), RequiredMethods...), "terminal.attach")
	helloResp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      helloReq.ID,
		"result": HelloResult{
			Core:       CoreInfo{ID: "c1", Name: "test-core"},
			Version:    "0.1.21",
			Generation: SupportedGeneration,
			Framed:     helloReq.Params.Framed,
			Methods:    methods,
			Features:   feats,
		},
	})
	_, _ = conn.Write(append(helloResp, '\n'))
	if !helloReq.Params.Framed {
		return
	}

	// Framed mode loop.
	var activeCh uint32
	for {
		f, err := readFrame(r)
		if err != nil {
			return
		}
		if f.channel == 0 && f.kind == FrameData {
			var req struct {
				ID     uint64       `json:"id"`
				Method string       `json:"method"`
				Params AttachParams `json:"params"`
			}
			if json.Unmarshal(f.payload, &req) != nil || req.Method != "terminal.attach" {
				continue
			}
			activeCh = 3
			fc.mu.Lock()
			autoIn := fc.attachAutoInput
			resNotif := req.Params.Observe && req.Params.ResizeNotifications && fc.attachResizeNotifs
			hook := fc.onAttached
			fc.mu.Unlock()

			cols, rows := int(req.Params.Cols), int(req.Params.Rows)
			if req.Params.Observe {
				cols, rows = 120, 40 // observer keeps terminal's existing size
			}
			reply, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": AttachResult{
					Channel: activeCh,
					Terminal: Terminal{
						Address: req.Params.Terminal,
						State:   "live",
						Cols:    cols,
						Rows:    rows,
					},
					ResizeNotifications: resNotif,
					AutomaticInput:      autoIn,
				},
			})
			_ = writeFrame(conn, 0, FrameData, reply)
			if hook != nil {
				go hook(conn, activeCh, req.Params)
			}
			continue
		}
		if f.channel != activeCh {
			continue
		}
		switch f.kind {
		case FrameData, FrameAutomaticInput:
			fc.mu.Lock()
			fc.receivedInputs = append(fc.receivedInputs, f)
			fc.mu.Unlock()
		case FrameResize:
			if len(f.payload) >= 4 {
				cols := binary.LittleEndian.Uint16(f.payload[0:2])
				rows := binary.LittleEndian.Uint16(f.payload[2:4])
				fc.mu.Lock()
				fc.receivedResizes = append(fc.receivedResizes, [2]uint16{cols, rows})
				fc.mu.Unlock()
			}
		case FrameFocus:
			if len(f.payload) >= 1 {
				fc.mu.Lock()
				fc.receivedFocus = append(fc.receivedFocus, f.payload[0] != 0)
				fc.mu.Unlock()
			}
		case FrameCredit:
			if len(f.payload) >= 4 {
				n := binary.LittleEndian.Uint32(f.payload[0:4])
				fc.mu.Lock()
				fc.receivedCredits = append(fc.receivedCredits, n)
				fc.mu.Unlock()
			}
		case FrameClose:
			fc.mu.Lock()
			fc.clientClosed = true
			fc.mu.Unlock()
			_ = writeFrame(conn, activeCh, FrameClose, nil)
			return
		}
	}
}

func TestAttachInteractive_ControlFramesAndAutoInputNegotiation(t *testing.T) {
	fc := startFakeFramedCore(t, func(f *fakeFramedCore) {
		f.onAttached = func(conn net.Conn, ch uint32, _ AttachParams) {
			_ = writeFrame(conn, ch, FrameData, []byte("\x1b[2Jhello interactive"))
		}
	})

	cli := NewClient(NewUnixTransport(fc.sockPath))
	stream, err := cli.Attach(context.Background(), AttachParams{
		Terminal: "t1",
		Cols:     90,
		Rows:     30,
		History:  100,
		Observe:  false,
	})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer stream.Close()

	if stream.Observe() || !stream.AutomaticInput() || stream.ResizeNotifications() {
		t.Fatalf("unexpected stream flags: observe=%v auto=%v resizeNotif=%v",
			stream.Observe(), stream.AutomaticInput(), stream.ResizeNotifications())
	}

	ev := <-stream.Events()
	if ev.Kind != AttachEventData || string(ev.Data) != "\x1b[2Jhello interactive" {
		t.Fatalf("first event = %+v", ev)
	}
	if err := stream.AckCredit(uint32(len(ev.Data))); err != nil {
		t.Fatalf("AckCredit: %v", err)
	}
	if err := stream.Resize(100, 35); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	if err := stream.Focus(true); err != nil {
		t.Fatalf("Focus: %v", err)
	}
	if err := stream.SendInput([]byte("ls\r")); err != nil {
		t.Fatalf("SendInput: %v", err)
	}
	if err := stream.SendAutomaticInput([]byte("\x1b[?1;2c")); err != nil {
		t.Fatalf("SendAutomaticInput: %v", err)
	}
	if err := stream.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	fc.waitServeDone(t)

	fc.mu.Lock()
	defer fc.mu.Unlock()
	if !fc.clientClosed {
		t.Fatal("expected CLOSE frame to reach Core")
	}
	if len(fc.receivedCredits) != 1 || fc.receivedCredits[0] != uint32(len(ev.Data)) {
		t.Fatalf("credits = %v", fc.receivedCredits)
	}
	if len(fc.receivedResizes) != 1 || fc.receivedResizes[0] != [2]uint16{100, 35} {
		t.Fatalf("resizes = %v", fc.receivedResizes)
	}
	if len(fc.receivedFocus) != 1 || !fc.receivedFocus[0] {
		t.Fatalf("focus = %v", fc.receivedFocus)
	}
	if len(fc.receivedInputs) != 2 {
		t.Fatalf("inputs = %d, want 2", len(fc.receivedInputs))
	}
	if fc.receivedInputs[0].kind != FrameData || string(fc.receivedInputs[0].payload) != "ls\r" {
		t.Fatalf("input[0] = %+v", fc.receivedInputs[0])
	}
	if fc.receivedInputs[1].kind != FrameAutomaticInput || string(fc.receivedInputs[1].payload) != "\x1b[?1;2c" {
		t.Fatalf("input[1] = %+v, want FrameAutomaticInput", fc.receivedInputs[1])
	}
}

func TestAttachAutomaticInputFallsBackToDataWhenUnconfirmed(t *testing.T) {
	fc := startFakeFramedCore(t, func(f *fakeFramedCore) {
		// hello advertises automatic_input, but terminal.attach path returns false.
		f.attachAutoInput = false
	})

	cli := NewClient(NewUnixTransport(fc.sockPath))
	stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t1", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if stream.AutomaticInput() {
		t.Fatal("AutomaticInput must require BOTH hello and attach confirmation")
	}
	if err := stream.SendAutomaticInput([]byte("\x1b[1;1R")); err != nil {
		t.Fatalf("SendAutomaticInput: %v", err)
	}
	_ = stream.Close()
	fc.waitServeDone(t)

	fc.mu.Lock()
	defer fc.mu.Unlock()
	if len(fc.receivedInputs) != 1 || fc.receivedInputs[0].kind != FrameData {
		t.Fatalf("expected fallback to FrameData, got %+v", fc.receivedInputs)
	}
}

func TestAttachObserve_ResizeBeforePaintAndWriteGuards(t *testing.T) {
	fc := startFakeFramedCore(t, func(f *fakeFramedCore) {
		f.onAttached = func(conn net.Conn, ch uint32, _ AttachParams) {
			var rb [4]byte
			binary.LittleEndian.PutUint16(rb[0:2], 120)
			binary.LittleEndian.PutUint16(rb[2:4], 40)
			_ = writeFrame(conn, ch, FrameResize, rb[:])
			_ = writeFrame(conn, ch, FrameData, []byte("\x18\x1b[2Jobserver paint"))
			_ = writeFrame(conn, ch, FrameClose, []byte(`{"reason":"exited","exit_code":0,"signal":null}`))
		}
	})

	cli := NewClient(NewUnixTransport(fc.sockPath))
	stream, err := cli.Attach(context.Background(), AttachParams{
		Terminal:            "t2",
		Cols:                40,
		Rows:                12,
		Observe:             true,
		ResizeNotifications: true,
	})
	if err != nil {
		t.Fatalf("Attach observe: %v", err)
	}
	defer stream.Close()

	if !stream.Observe() || !stream.ResizeNotifications() {
		t.Fatalf("unexpected observe flags: observe=%v resizeNotif=%v", stream.Observe(), stream.ResizeNotifications())
	}

	// Observe stream must fail closed on all mutations.
	if !errors.Is(stream.SendInput([]byte("x")), ErrObserveOnly) {
		t.Fatal("SendInput must reject observe stream")
	}
	if !errors.Is(stream.SendAutomaticInput([]byte("x")), ErrObserveOnly) {
		t.Fatal("SendAutomaticInput must reject observe stream")
	}
	if !errors.Is(stream.Resize(50, 20), ErrObserveOnly) {
		t.Fatal("Resize must reject observe stream")
	}
	if !errors.Is(stream.Focus(true), ErrObserveOnly) {
		t.Fatal("Focus must reject observe stream")
	}

	ev1 := <-stream.Events()
	ev2 := <-stream.Events()
	ev3 := <-stream.Events()
	if ev1.Kind != AttachEventResize || ev1.Cols != 120 || ev1.Rows != 40 {
		t.Fatalf("ev1 = %+v, want Resize 120x40", ev1)
	}
	if ev2.Kind != AttachEventData || string(ev2.Data) != "\x18\x1b[2Jobserver paint" {
		t.Fatalf("ev2 = %+v, want Data", ev2)
	}
	if ev3.Kind != AttachEventClose || ev3.CloseReason == nil || ev3.CloseReason.Reason != "exited" || ev3.CloseReason.ExitCode == nil || *ev3.CloseReason.ExitCode != 0 {
		t.Fatalf("ev3 = %+v, want Close exited(0)", ev3)
	}
}

func TestAttachCloseDoesNotDeadlockWhenEventsBufferFull(t *testing.T) {
	fc := startFakeFramedCore(t, func(f *fakeFramedCore) {
		f.onAttached = func(conn net.Conn, ch uint32, _ AttachParams) {
			for i := 0; i < attachEventBufferSize+20; i++ {
				if err := writeFrame(conn, ch, FrameData, []byte("chunk")); err != nil {
					return
				}
			}
		}
	})

	cli := NewClient(NewUnixTransport(fc.sockPath))
	stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t3", Cols: 80, Rows: 24, Observe: true})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	// Give readLoop time to fill the channel completely without draining it.
	time.Sleep(50 * time.Millisecond)

	done := make(chan struct{})
	go func() {
		_ = stream.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("AttachStream.Close deadlocked with full events channel")
	}
}

type funcTransport struct {
	dial func(ctx context.Context) (io.ReadWriteCloser, error)
}

func (f funcTransport) Dial(ctx context.Context) (io.ReadWriteCloser, error) { return f.dial(ctx) }
func (f funcTransport) Address() string                                      { return "test-pipe" }
func (f funcTransport) IsLocal() bool                                        { return true }

// serveAttachHandshakeOnly completes hello + terminal.attach on serverConn, then
// invokes afterAttach (e.g. to pause reading until release is closed).
func serveAttachHandshakeOnly(serverConn io.ReadWriteCloser, afterAttach func()) {
	defer serverConn.Close()
	r := bufio.NewReader(serverConn)
	line, err := readLineLimited(r, maxRPCLineBytes)
	if err != nil {
		return
	}
	var helloReq struct {
		ID uint64 `json:"id"`
	}
	if json.Unmarshal(line, &helloReq) != nil {
		return
	}
	methods := append(append([]string(nil), RequiredMethods...), "terminal.attach")
	helloResp, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      helloReq.ID,
		"result": HelloResult{
			Core:       CoreInfo{ID: "c1", Name: "pipe-core"},
			Version:    "0.1.21",
			Generation: SupportedGeneration,
			Framed:     true,
			Methods:    methods,
			Features:   []string{"framed", "attach", "resize_notifications", "automatic_input"},
		},
	})
	if _, err := serverConn.Write(append(helloResp, '\n')); err != nil {
		return
	}

	f, err := readFrame(r)
	if err != nil {
		return
	}
	var attachReq struct {
		ID     uint64       `json:"id"`
		Params AttachParams `json:"params"`
	}
	if json.Unmarshal(f.payload, &attachReq) != nil {
		return
	}
	reply, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      attachReq.ID,
		"result": AttachResult{
			Channel:        3,
			Terminal:       Terminal{Address: attachReq.Params.Terminal, State: "live", Cols: 80, Rows: 24},
			AutomaticInput: true,
		},
	})
	if err := writeFrame(serverConn, 0, FrameData, reply); err != nil {
		return
	}
	if afterAttach != nil {
		afterAttach()
	}
}

func TestAttachChannelZeroCloseBeforeReply(t *testing.T) {
	cli := NewClient(funcTransport{
		dial: func(context.Context) (io.ReadWriteCloser, error) {
			clientSide, serverSide := net.Pipe()
			go func() {
				defer serverSide.Close()
				r := bufio.NewReader(serverSide)
				line, err := readLineLimited(r, maxRPCLineBytes)
				if err != nil {
					return
				}
				var helloReq struct {
					ID uint64 `json:"id"`
				}
				if json.Unmarshal(line, &helloReq) != nil {
					return
				}
				methods := append(append([]string(nil), RequiredMethods...), "terminal.attach")
				helloResp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      helloReq.ID,
					"result": HelloResult{
						Core:       CoreInfo{ID: "c1", Name: "pipe-core"},
						Version:    "0.1.21",
						Generation: SupportedGeneration,
						Framed:     true,
						Methods:    methods,
						Features:   []string{"framed", "attach"},
					},
				})
				if _, err := serverSide.Write(append(helloResp, '\n')); err != nil {
					return
				}
				if _, err := readFrame(r); err != nil {
					return
				}
				_ = writeFrame(serverSide, 0, FrameClose, nil)
			}()
			return clientSide, nil
		},
	})

	_, err := cli.Attach(context.Background(), AttachParams{Terminal: "t-pipe", Cols: 80, Rows: 24})
	if err == nil {
		t.Fatal("expected Attach to fail when core closes channel 0 before replying")
	}
	if !strings.Contains(err.Error(), "closed terminal.attach") {
		t.Fatalf("expected early-close error, got %v", err)
	}
}

type writeHookConn struct {
	net.Conn
	onWrite func()
}

func (w *writeHookConn) Write(p []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite()
	}
	return w.Conn.Write(p)
}

func TestAttachCloseInterruptsBlockedWrite(t *testing.T) {
	releasePeer := make(chan struct{})
	defer close(releasePeer)

	writeEntered := make(chan struct{})
	var notifyOnce sync.Once
	var armNotify atomic.Bool

	cli := NewClient(funcTransport{
		dial: func(context.Context) (io.ReadWriteCloser, error) {
			clientSide, serverSide := net.Pipe()
			go serveAttachHandshakeOnly(serverSide, func() {
				// Pause reading so subsequent client writes block on the unbuffered pipe.
				<-releasePeer
			})
			return &writeHookConn{
				Conn: clientSide,
				onWrite: func() {
					if armNotify.Load() {
						notifyOnce.Do(func() { close(writeEntered) })
					}
				},
			}, nil
		},
	})

	stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t-pipe", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	armNotify.Store(true)
	sendErrCh := make(chan error, 1)
	go func() {
		sendErrCh <- stream.SendInput([]byte("blocked-input"))
	}()

	select {
	case <-writeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("SendInput never entered underlying Write")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- stream.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close returned error: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("Close blocked while SendInput was stalled in Write")
	}

	select {
	case err := <-sendErrCh:
		if err == nil {
			t.Fatal("expected blocked SendInput to fail when interrupted by Close")
		}
		if !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("expected io.ErrClosedPipe for user-interrupted write, got %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("SendInput did not unblock after Close")
	}
}

func TestAttachWriteTimeoutClosesStreamWithUncertainOutcome(t *testing.T) {
	ops := []struct {
		name string
		call func(*AttachStream) error
	}{
		{"SendInput", func(s *AttachStream) error { return s.SendInput([]byte("hello")) }},
		{"AckCredit", func(s *AttachStream) error { return s.AckCredit(128) }},
		{"Resize", func(s *AttachStream) error { return s.Resize(100, 30) }},
	}

	for _, tc := range ops {
		t.Run(tc.name, func(t *testing.T) {
			releasePeer := make(chan struct{})
			defer close(releasePeer)

			cli := NewClient(funcTransport{
				dial: func(context.Context) (io.ReadWriteCloser, error) {
					clientSide, serverSide := net.Pipe()
					go serveAttachHandshakeOnly(serverSide, func() {
						<-releasePeer
					})
					return clientSide, nil
				},
			})
			cli.WriteTimeout = 100 * time.Millisecond

			stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t-timeout", Cols: 80, Rows: 24})
			if err != nil {
				t.Fatalf("Attach: %v", err)
			}
			defer stream.Close()

			start := time.Now()
			err = tc.call(stream)
			elapsed := time.Since(start)
			if !errors.Is(err, ErrUncertainOutcome) {
				t.Fatalf("%s err = %v, want ErrUncertainOutcome", tc.name, err)
			}
			if elapsed > 2*time.Second {
				t.Fatalf("%s took %v, want bounded timeout", tc.name, elapsed)
			}

			// Stream must be torn down after timeout so readLoop exits and later writes fail immediately.
			select {
			case <-stream.Done():
			case <-time.After(1 * time.Second):
				t.Fatal("stream readLoop did not exit after write timeout abort")
			}
			if err2 := stream.SendInput([]byte("after")); !errors.Is(err2, io.ErrClosedPipe) {
				t.Fatalf("post-timeout write err = %v, want io.ErrClosedPipe", err2)
			}
		})
	}
}

type failOnSecondWriteConn struct {
	net.Conn
	armed  atomic.Bool
	writes atomic.Int32
}

func (c *failOnSecondWriteConn) Write(p []byte) (int, error) {
	if c.armed.Load() && c.writes.Add(1) == 2 {
		// Header succeeded (write #1); simulate half-frame failure during payload write.
		return 0, errors.New("injected payload failure")
	}
	return c.Conn.Write(p)
}

func TestAttachHalfFrameWriteClosesStreamWithUncertainOutcome(t *testing.T) {
	releasePeer := make(chan struct{})
	defer close(releasePeer)

	var wrapped *failOnSecondWriteConn
	cli := NewClient(funcTransport{
		dial: func(context.Context) (io.ReadWriteCloser, error) {
			clientSide, serverSide := net.Pipe()
			go serveAttachHandshakeOnly(serverSide, func() {
				// Drain the 9-byte header so the first Write succeeds, then hold open.
				var hdr [frameHeaderSize]byte
				_, _ = io.ReadFull(serverSide, hdr[:])
				<-releasePeer
			})
			wrapped = &failOnSecondWriteConn{Conn: clientSide}
			return wrapped, nil
		},
	})

	stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t-half", Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}
	defer stream.Close()

	wrapped.armed.Store(true)
	err = stream.SendInput([]byte("payload-bytes"))
	if !errors.Is(err, ErrUncertainOutcome) {
		t.Fatalf("half-frame write err = %v, want ErrUncertainOutcome", err)
	}
	select {
	case <-stream.Done():
	case <-time.After(1 * time.Second):
		t.Fatal("stream did not close after half-frame write failure")
	}
	if err2 := stream.SendInput([]byte("next")); !errors.Is(err2, io.ErrClosedPipe) {
		t.Fatalf("subsequent write err = %v, want io.ErrClosedPipe", err2)
	}
}

func TestAttachStdioBlockedWriteTimeoutAndClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix pipe stdio test")
	}
	// Construct a real stdioConn (os.Pipe + child process) with a helper goroutine
	// acting as the Core peer on the opposite pipe ends, then stop draining stdin
	// so pipe writes fill the kernel buffer and block.
	dialPausedStdio := func(t *testing.T) (*stdioConn, chan struct{}) {
		t.Helper()
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatalf("in pipe: %v", err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			_ = inR.Close()
			_ = inW.Close()
			t.Fatalf("out pipe: %v", err)
		}
		// Start an idle child process in its own process group so Close exercises
		// the full stdioConn teardown path (deadlines + pipe close + SIGKILL + Wait).
		cmd := exec.Command("sleep", "30")
		setProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			_ = inR.Close()
			_ = inW.Close()
			_ = outR.Close()
			_ = outW.Close()
			t.Fatalf("start sleep: %v", err)
		}

		release := make(chan struct{})
		peer := struct {
			io.Reader
			io.Writer
			io.Closer
		}{
			Reader: inR,
			Writer: outW,
			Closer: closerFunc(func() error {
				_ = inR.Close()
				_ = outW.Close()
				return nil
			}),
		}
		go serveAttachHandshakeOnly(peer, func() {
			<-release
		})

		sc := &stdioConn{cmd: cmd, r: outR, w: inW}
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
			_ = sc.Close()
		})
		return sc, release
	}

	t.Run("bounded_timeout", func(t *testing.T) {
		sc, _ := dialPausedStdio(t)
		cli := NewClient(funcTransport{
			dial: func(context.Context) (io.ReadWriteCloser, error) { return sc, nil },
		})
		cli.WriteTimeout = 150 * time.Millisecond

		stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t-stdio-to", Cols: 80, Rows: 24})
		if err != nil {
			t.Fatalf("Attach stdio: %v", err)
		}
		defer stream.Close()

		// Write enough data to overflow the OS pipe buffer (~64KB on Linux) so Write blocks.
		big := bytes.Repeat([]byte("A"), 512<<10)
		start := time.Now()
		err = stream.SendInput(big)
		if !errors.Is(err, ErrUncertainOutcome) {
			t.Fatalf("stdio SendInput err = %v, want ErrUncertainOutcome", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("stdio SendInput did not respect bounded timeout (%v)", time.Since(start))
		}
		select {
		case <-stream.Done():
		case <-time.After(1 * time.Second):
			t.Fatal("stdio stream readLoop did not exit after timeout")
		}
	})

	t.Run("close_interrupts_blocked_write", func(t *testing.T) {
		sc, _ := dialPausedStdio(t)
		cli := NewClient(funcTransport{
			dial: func(context.Context) (io.ReadWriteCloser, error) { return sc, nil },
		})
		cli.WriteTimeout = 5 * time.Second

		stream, err := cli.Attach(context.Background(), AttachParams{Terminal: "t-stdio-cl", Cols: 80, Rows: 24})
		if err != nil {
			t.Fatalf("Attach stdio: %v", err)
		}

		big := bytes.Repeat([]byte("B"), 512<<10)
		sendErrCh := make(chan error, 1)
		go func() {
			sendErrCh <- stream.SendInput(big)
		}()
		time.Sleep(50 * time.Millisecond)

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- stream.Close()
		}()
		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("stdio Close err = %v", err)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("stdio Close blocked while pipe write was stalled")
		}
		select {
		case err := <-sendErrCh:
			if err == nil {
				t.Fatal("expected blocked stdio SendInput to fail on Close")
			}
		case <-time.After(1 * time.Second):
			t.Fatal("stdio SendInput did not unblock after Close")
		}
	})
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func TestAttachNullIDErrorReplyIsProtocolFailure(t *testing.T) {
	cli := NewClient(funcTransport{
		dial: func(context.Context) (io.ReadWriteCloser, error) {
			clientSide, serverSide := net.Pipe()
			go func() {
				defer serverSide.Close()
				r := bufio.NewReader(serverSide)
				line, err := readLineLimited(r, maxRPCLineBytes)
				if err != nil {
					return
				}
				var helloReq struct {
					ID uint64 `json:"id"`
				}
				if json.Unmarshal(line, &helloReq) != nil {
					return
				}
				methods := append(append([]string(nil), RequiredMethods...), "terminal.attach")
				helloResp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      helloReq.ID,
					"result": HelloResult{
						Core:       CoreInfo{ID: "c1", Name: "pipe-core"},
						Version:    "0.1.21",
						Generation: SupportedGeneration,
						Framed:     true,
						Methods:    methods,
						Features:   []string{"framed", "attach"},
					},
				})
				if _, err := serverSide.Write(append(helloResp, '\n')); err != nil {
					return
				}
				if _, err := readFrame(r); err != nil {
					return
				}
				// Protocol-level error with null ID must fail Attach, not be skipped.
				_ = writeFrame(serverSide, 0, FrameData,
					[]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"protocol failure"}}`))
			}()
			return clientSide, nil
		},
	})

	_, err := cli.Attach(context.Background(), AttachParams{Terminal: "t-pipe", Cols: 80, Rows: 24})
	if err == nil || !strings.Contains(err.Error(), "protocol failure") {
		t.Fatalf("Attach err = %v, want protocol failure", err)
	}
}
