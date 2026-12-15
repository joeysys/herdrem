package service

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"herdrem/internal/coreclient"
	"herdrem/internal/herdr"
	"herdrem/internal/hub"
)

type testCoreDaemon struct {
	sock         string
	mu           sync.Mutex
	terminals    map[string]coreclient.Terminal
	machines     []coreclient.MachineView
	docByMachine map[string]json.RawMessage
	docs         map[string]coreclient.DocGetResult
	enableSpaces bool
	lastSend     string
	lastKeys     []string
	lastRun      coreclient.RunParams
	sendCount    atomic.Int32
	sendDelay    time.Duration
}

func startTestCoreDaemon(t *testing.T, initial []coreclient.Terminal) *testCoreDaemon {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "core.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	d := &testCoreDaemon{
		sock:      sock,
		terminals: make(map[string]coreclient.Terminal),
	}
	for _, term := range initial {
		d.terminals[term.Address] = term
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go d.handleConn(c)
		}
	}()
	return d
}

func (d *testCoreDaemon) handleConn(c net.Conn) {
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
		writeRes := func(v any) {
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": v})
			_, _ = c.Write(append(b, '\n'))
		}
		switch req.Method {
		case "hello":
			d.mu.Lock()
			methods := append([]string{"hello", "server.status", "doc.get", "terminal.rm"}, coreclient.RequiredMethods...)
			if d.enableSpaces {
				methods = append(methods, "doc.set", "terminal.label")
			}
			d.mu.Unlock()
			writeRes(coreclient.HelloResult{
				Core:       coreclient.CoreInfo{ID: "c1", Name: "testbox"},
				Version:    "0.1.21",
				Generation: 1,
				Methods:    methods,
			})
		case "events.subscribe":
			d.mu.Lock()
			var list []coreclient.Terminal
			for _, t := range d.terminals {
				list = append(list, t)
			}
			d.mu.Unlock()
			writeRes(coreclient.SubscribeResult{Seq: 1, Terminals: list})
			buf := make([]byte, 1)
			_, _ = c.Read(buf)
			return
		case "doc.get":
			var p struct {
				Name string `json:"name"`
				On   string `json:"on"`
			}
			_ = json.Unmarshal(req.Params, &p)
			key := p.On
			if key == "" {
				key = "local"
			}
			d.mu.Lock()
			if p.Name == "" || p.Name == coreclient.HerdrAppDocName {
				doc := d.docByMachine[key]
				d.mu.Unlock()
				if len(doc) == 0 {
					doc = json.RawMessage("null")
				}
				writeRes(coreclient.DocGetResult{Value: doc, Version: 1})
			} else {
				ent := d.docs[key+"\x00"+p.Name]
				d.mu.Unlock()
				if len(ent.Value) == 0 {
					ent.Value = json.RawMessage("null")
				}
				writeRes(ent)
			}
		case "doc.set":
			var p struct {
				Name    string          `json:"name"`
				On      string          `json:"on"`
				Value   json.RawMessage `json:"value"`
				Version uint64          `json:"version"`
			}
			_ = json.Unmarshal(req.Params, &p)
			key := p.On
			if key == "" {
				key = "local"
			}
			dk := key + "\x00" + p.Name
			d.mu.Lock()
			if d.docs == nil {
				d.docs = make(map[string]coreclient.DocGetResult)
			}
			cur := d.docs[dk]
			if p.Version != cur.Version {
				d.mu.Unlock()
				b, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32000, "message": "conflict", "data": map[string]any{"kind": "conflict"}},
				})
				_, _ = c.Write(append(b, '\n'))
				continue
			}
			nextVer := cur.Version + 1
			d.docs[dk] = coreclient.DocGetResult{Value: append(json.RawMessage(nil), p.Value...), Version: nextVer}
			d.mu.Unlock()
			writeRes(coreclient.DocSetResult{Version: nextVer})
		case "terminal.label":
			var p struct {
				Terminal string            `json:"terminal"`
				Labels   map[string]string `json:"labels"`
			}
			_ = json.Unmarshal(req.Params, &p)
			d.mu.Lock()
			term := d.terminals[p.Terminal]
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
			d.terminals[p.Terminal] = term
			d.mu.Unlock()
			writeRes(term)
		case "terminal.list":
			d.mu.Lock()
			var list []coreclient.Terminal
			for _, t := range d.terminals {
				list = append(list, t)
			}
			machines := append([]coreclient.MachineView(nil), d.machines...)
			d.mu.Unlock()
			writeRes(coreclient.ListResult{Terminals: list, Machines: machines})
		case "terminal.run":
			var p coreclient.RunParams
			_ = json.Unmarshal(req.Params, &p)
			addr := "t9"
			if p.On != "" && p.On != "local" {
				addr = p.On + "/t9"
			}
			term := coreclient.Terminal{
				Address:   addr,
				Name:      p.Name,
				Argv:      p.Argv,
				Cwd:       p.Cwd,
				Labels:    p.Labels,
				State:     "live",
				CreatedMS: 500,
			}
			d.mu.Lock()
			d.lastRun = p
			d.terminals[addr] = term
			d.mu.Unlock()
			writeRes(term)
		case "terminal.read":
			writeRes(coreclient.ReadResult{Text: "line1\nline2\n", Complete: true, How: "history"})
		case "terminal.send":
			var p coreclient.SendParams
			_ = json.Unmarshal(req.Params, &p)
			d.sendCount.Add(1)
			d.mu.Lock()
			d.lastSend = p.Text
			delay := d.sendDelay
			d.mu.Unlock()
			if delay > 0 {
				time.Sleep(delay)
			}
			writeRes(coreclient.SendResult{Turn: 2, Status: "working"})
		case "terminal.keys":
			var p coreclient.KeysParams
			_ = json.Unmarshal(req.Params, &p)
			d.mu.Lock()
			d.lastKeys = append([]string(nil), p.Keys...)
			d.mu.Unlock()
			writeRes(coreclient.KeysResult{Turn: 1})
		case "terminal.get":
			var p struct {
				Terminal string `json:"terminal"`
			}
			_ = json.Unmarshal(req.Params, &p)
			d.mu.Lock()
			term := d.terminals[p.Terminal]
			d.mu.Unlock()
			writeRes(term)
		case "terminal.rm":
			var p struct {
				Terminal string `json:"terminal"`
			}
			_ = json.Unmarshal(req.Params, &p)
			d.mu.Lock()
			term, ok := d.terminals[p.Terminal]
			if !ok {
				d.mu.Unlock()
				b, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32000, "message": "not_found", "data": map[string]any{"kind": "not_found"}},
				})
				_, _ = c.Write(append(b, '\n'))
				continue
			}
			if term.State != "finished" {
				d.mu.Unlock()
				b, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32000, "message": "live", "data": map[string]any{"kind": "live"}},
				})
				_, _ = c.Write(append(b, '\n'))
				continue
			}
			delete(d.terminals, p.Terminal)
			d.mu.Unlock()
			writeRes(coreclient.RemoveResult{Removed: p.Terminal})
		}
	}
}

func startWSHarness(t *testing.T, svc *Service) (*websocket.Conn, func(any) map[string]any) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			svc.HandleMessage(ctx, conn, data)
		}
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })

	roundTrip := func(req any) map[string]any {
		t.Helper()
		b, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		wctx, wcancel := context.WithTimeout(ctx, 2*time.Second)
		defer wcancel()
		if err := conn.Write(wctx, websocket.MessageText, b); err != nil {
			t.Fatal(err)
		}
		rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
		defer rcancel()
		_, data, err := conn.Read(rctx)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	return conn, roundTrip
}

func TestCoreSessions_StrictRoutingAndSubmitPolicy(t *testing.T) {
	allowedRoot := t.TempDir()
	daemon := startTestCoreDaemon(t, []coreclient.Terminal{
		{Address: "t1", Cwd: allowedRoot, State: "live", Turn: 1, CreatedMS: 100},
	})

	cli := coreclient.NewClient(coreclient.NewUnixTransport(daemon.sock))
	inst := coreclient.NewInstance(coreclient.InstanceOptions{
		ID:           "local",
		Client:       cli,
		AllowedRoots: []string{allowedRoot},
	})
	mgr := coreclient.NewManager([]*coreclient.Instance{inst})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	// Wait for initial snapshot so route table has core:local:local:t1.
	sid := coreclient.EncodeSessionID("local", "local", "t1")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := mgr.Resolve(sid); ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, ok := mgr.Resolve(sid); !ok {
		t.Fatalf("session %q not registered", sid)
	}

	// Same native ID "t1" exists in TUI FakeClient too — must never cross-route!
	tuiClient := &herdr.FakeClient{
		Panes: []herdr.Pane{{PaneID: "t1", Cwd: "/tui-dir", Status: "idle"}},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	go h.Run(ctx)
	svc := New(tuiClient, nil, nil, nil, nil, h, logger)
	svc.SetCoreManager(mgr)

	_, send := startWSHarness(t, svc)

	// 1. Legacy send_text with a core: ID must be rejected and never reach Core or TUI.
	resp := send(map[string]any{"type": "send_text", "pane_id": sid, "text": "hi", "request_id": "r1"})
	if resp["type"] != "error" || resp["key"] != "invalid" {
		t.Fatalf("legacy send_text with core id = %v, want invalid error", resp)
	}
	if daemon.sendCount.Load() != 0 {
		t.Fatalf("core sendCount = %d, want 0", daemon.sendCount.Load())
	}

	// 2. core_session_send with submit=false must be rejected with key=unsupported.
	resp = send(map[string]any{"type": "core_session_send", "session_id": sid, "text": "draft", "submit": false, "request_id": "r2"})
	if resp["type"] != "error" || resp["key"] != "unsupported" {
		t.Fatalf("submit=false resp = %v, want unsupported error", resp)
	}
	if daemon.sendCount.Load() != 0 {
		t.Fatalf("core sendCount after submit=false = %d, want 0", daemon.sendCount.Load())
	}

	// 3. core_session_send with submit=true sends once to Core.
	resp = send(map[string]any{"type": "core_session_send", "session_id": sid, "text": "echo hi", "submit": true, "request_id": "r3"})
	if resp["type"] != "core_session_ack" || resp["request_id"] != "r3" {
		t.Fatalf("submit=true resp = %v, want core_session_ack", resp)
	}
	if daemon.sendCount.Load() != 1 {
		t.Fatalf("core sendCount = %d, want 1", daemon.sendCount.Load())
	}

	// 4. core_session_keys normalizes key names (Enter -> enter, Ctrl+c -> ctrl+c).
	resp = send(map[string]any{"type": "core_session_keys", "session_id": sid, "keys": []string{"Enter", "Ctrl+c"}, "request_id": "r4"})
	if resp["type"] != "core_session_ack" {
		t.Fatalf("keys resp = %v, want core_session_ack", resp)
	}
	daemon.mu.Lock()
	gotKeys := append([]string(nil), daemon.lastKeys...)
	daemon.mu.Unlock()
	if len(gotKeys) != 2 || gotKeys[0] != "enter" || gotKeys[1] != "ctrl+c" {
		t.Fatalf("normalized keys = %v, want [enter ctrl+c]", gotKeys)
	}

	// 5. core_session_read preserves how & complete.
	resp = send(map[string]any{"type": "core_session_read", "session_id": sid, "lines": 50, "req_id": "r5"})
	if resp["type"] != "core_session_content" || resp["how"] != "history" || resp["complete"] != true {
		t.Fatalf("read resp = %v, want core_session_content", resp)
	}

	// 6. Legacy send_text with bare "t1" routes ONLY to TUI, never to Core.
	resp = send(map[string]any{"type": "send_text", "pane_id": "t1", "text": "tui-only", "request_id": "r6"})
	if resp["type"] != "sent" {
		t.Fatalf("tui send_text resp = %v, want sent", resp)
	}
	if daemon.sendCount.Load() != 1 {
		t.Fatalf("tui send leaked into core! sendCount = %d", daemon.sendCount.Load())
	}
}

func TestCoreOnlyService_RejectsLegacyTUIMessagesCleanly(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx)

	// Nil TUI client simulates HERDREM_BACKENDS=core.
	svc := New(nil, nil, nil, nil, nil, h, logger)
	_, send := startWSHarness(t, svc)

	resp := send(map[string]any{"type": "read_pane", "pane_id": "%1"})
	if resp["type"] != "error" || resp["key"] != "unavailable" {
		t.Fatalf("read_pane in core-only = %v, want unavailable error", resp)
	}
}

func TestDualBackend_CoreHostMapDoesNotExpandTUICommandHosts(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx)

	// Dual backend: TUI is local-only, while FileService also authorizes a Core-mapped host.
	fileSvc := NewFileService(func(string) []string { return nil }, logger)
	fileSvc.SetAllowedHosts([]string{"local", "user@core-only-host"})

	tuiClient := &herdr.FakeClient{}
	svc := New(tuiClient, nil, nil, nil, fileSvc, h, logger)
	// Matches cmd/herdrem/main.go: Service gets ONLY TUI hosts.
	svc.SetAllowedHosts([]string{"local"})

	_, send := startWSHarness(t, svc)

	// TUI pane_create targeting the Core-only mapped host MUST be rejected.
	resp := send(map[string]any{
		"type": "pane_create",
		"mode": "workspace",
		"host": "user@core-only-host",
	})
	if resp["type"] != "error" {
		t.Fatalf("pane_create on core-only host = %v, want error", resp)
	}

	// TUI session_rename targeting the Core-only mapped host MUST be rejected.
	resp = send(map[string]any{
		"type":   "session_rename",
		"target": "workspace",
		"id":     "ws1",
		"label":  "renamed",
		"host":   "user@core-only-host",
	})
	if resp["type"] != "error" || resp["key"] != "invalid" {
		t.Fatalf("session_rename on core-only host = %v, want invalid error", resp)
	}
}

func TestCoreSessionRun_RemoteMachineSpaceAttribution(t *testing.T) {
	daemon := startTestCoreDaemon(t, nil)
	daemon.mu.Lock()
	daemon.machines = []coreclient.MachineView{{Name: "rohan", State: "connected"}}
	daemon.docByMachine = map[string]json.RawMessage{
		"local": json.RawMessage(`{"spaces":[{"id":"sp-shared","name":"Local Space","tabs":[{"id":"tb-l1","name":"Local Tab"}]}]}`),
		"rohan": json.RawMessage(`{"spaces":[{"id":"sp-shared","name":"Rohan Space","tabs":[{"id":"tb-r1","name":"Rohan Tab"}]}]}`),
	}
	daemon.mu.Unlock()

	cli := coreclient.NewClient(coreclient.NewUnixTransport(daemon.sock))
	inst := coreclient.NewInstance(coreclient.InstanceOptions{ID: "local", Client: cli})
	mgr := coreclient.NewManager([]*coreclient.Instance{inst})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, _, spaces := mgr.Snapshot()
		if len(spaces) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	go h.Run(ctx)
	svc := New(nil, nil, nil, nil, nil, h, logger)
	svc.SetCoreManager(mgr)
	_, send := startWSHarness(t, svc)

	resp := send(map[string]any{
		"type":        "core_session_run",
		"instance_id": "local",
		"on":          "rohan",
		"space_id":    "sp-shared",
		"tab_id":      "tb-r1",
		"req_id":      "run-remote-1",
	})
	if resp["type"] != "core_session_started" {
		t.Fatalf("resp = %v, want core_session_started", resp)
	}
	if note, _ := resp["note"].(string); note != "" {
		t.Fatalf("unexpected fallback note %q; rohan space/tab should have matched rohan layout", note)
	}
	daemon.mu.Lock()
	gotRun := daemon.lastRun
	daemon.mu.Unlock()
	if gotRun.On != "rohan" || gotRun.Labels["herdr.space"] != "sp-shared" || gotRun.Labels["herdr.tab"] != "tb-r1" {
		t.Fatalf("terminal.run params = %+v, want On=rohan, space=sp-shared, tab=tb-r1", gotRun)
	}
}

func TestCoreSpaces_WSCRUDAndReadOnlyAppGuard(t *testing.T) {
	daemon := startTestCoreDaemon(t, []coreclient.Terminal{
		{Address: "t1", Cwd: "/srv/alpha", State: "live", CreatedMS: 100},
	})
	daemon.mu.Lock()
	daemon.enableSpaces = true
	daemon.docByMachine = map[string]json.RawMessage{
		"local": json.RawMessage(`{"spaces":[{"id":"sp-app","name":"App Space","tabs":[]}]}`),
	}
	daemon.mu.Unlock()

	cli := coreclient.NewClient(coreclient.NewUnixTransport(daemon.sock))
	inst := coreclient.NewInstance(coreclient.InstanceOptions{ID: "local", Client: cli})
	mgr := coreclient.NewManager([]*coreclient.Instance{inst})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, sources, spaces := mgr.Snapshot()
		if len(sources) == 1 && sources[0].CanManageSpaces && len(spaces) == 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	go h.Run(ctx)
	svc := New(nil, nil, nil, nil, nil, h, logger)
	svc.SetCoreManager(mgr)
	_, send := startWSHarness(t, svc)

	// 1. Renaming a herdr-app Space via WS must be rejected with key=unsupported.
	errResp := send(map[string]any{
		"type":        "core_space_rename",
		"instance_id": "local",
		"machine_id":  "local",
		"space_id":    "sp-app",
		"label":       "Nope",
		"req_id":      "sp-err-1",
	})
	if errResp["type"] != "error" || errResp["key"] != "unsupported" || errResp["req_id"] != "sp-err-1" {
		t.Fatalf("rename app space resp = %v, want unsupported error", errResp)
	}

	// 2. Create a herdrem Space -> returns core_sessions snapshot with matching req_id.
	created := send(map[string]any{
		"type":        "core_space_create",
		"instance_id": "local",
		"machine_id":  "local",
		"label":       "My Space",
		"cwd":         "/srv/my",
		"req_id":      "sp-create-1",
	})
	if created["type"] != "core_sessions" || created["req_id"] != "sp-create-1" {
		t.Fatalf("create space resp = %v, want core_sessions", created)
	}
	spacesList, _ := created["spaces"].([]any)
	var newSpaceID string
	for _, raw := range spacesList {
		m, _ := raw.(map[string]any)
		if m["source"] == "herdrem" && m["label"] == "My Space" {
			newSpaceID, _ = m["id"].(string)
		}
	}
	if newSpaceID == "" {
		t.Fatalf("created herdrem space missing in snapshot: %v", spacesList)
	}
	if created["created_space_id"] != newSpaceID {
		t.Fatalf("created_space_id = %v, want %q", created["created_space_id"], newSpaceID)
	}

	// 3. Move t1 into the new Space, verify non-empty delete is rejected, move back out, then delete.
	sid := coreclient.EncodeSessionID("local", "local", "t1")
	moved := send(map[string]any{
		"type":       "core_session_move_space",
		"session_id": sid,
		"space_id":   newSpaceID,
		"req_id":     "sp-move-1",
	})
	if moved["type"] != "core_sessions" || moved["req_id"] != "sp-move-1" {
		t.Fatalf("move resp = %v", moved)
	}

	delBusy := send(map[string]any{
		"type":        "core_space_delete",
		"instance_id": "local",
		"machine_id":  "local",
		"space_id":    newSpaceID,
		"req_id":      "sp-del-busy",
	})
	if delBusy["type"] != "error" || delBusy["key"] != "conflict" {
		t.Fatalf("delete non-empty space resp = %v, want conflict error", delBusy)
	}

	_ = send(map[string]any{
		"type":       "core_session_move_space",
		"session_id": sid,
		"space_id":   "",
		"req_id":     "sp-move-clear",
	})
	delOK := send(map[string]any{
		"type":        "core_space_delete",
		"instance_id": "local",
		"machine_id":  "local",
		"space_id":    newSpaceID,
		"req_id":      "sp-del-ok",
	})
	if delOK["type"] != "core_sessions" || delOK["req_id"] != "sp-del-ok" {
		t.Fatalf("delete empty space resp = %v, want core_sessions", delOK)
	}
}

func TestCoreSessionMarkRead_WS(t *testing.T) {
	ms := uint64(1700000000000)
	daemon := startTestCoreDaemon(t, []coreclient.Terminal{
		{
			Address:  "t-done",
			Cwd:      "/srv/a",
			State:    "live",
			Turn:     5,
			StatusMS: &ms,
			Status:   &coreclient.Status{State: "done", App: "antigravity"},
		},
		{
			Address:  "t-work",
			Cwd:      "/srv/b",
			State:    "live",
			Turn:     2,
			StatusMS: &ms,
			Status:   &coreclient.Status{State: "working", App: "devin"},
		},
	})
	cli := coreclient.NewClient(coreclient.NewUnixTransport(daemon.sock))
	inst := coreclient.NewInstance(coreclient.InstanceOptions{ID: "local", Client: cli})
	mgr := coreclient.NewManager([]*coreclient.Instance{inst})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sessions, _, _ := mgr.Snapshot()
		if len(sessions) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	go h.Run(ctx)
	svc := New(nil, nil, nil, nil, nil, h, logger)
	svc.SetCoreManager(mgr)
	_, send := startWSHarness(t, svc)

	workSID := coreclient.EncodeSessionID("local", "local", "t-work")
	doneSID := coreclient.EncodeSessionID("local", "local", "t-done")

	// Marking a working session read is rejected.
	errResp := send(map[string]any{
		"type":       "core_session_mark_read",
		"session_id": workSID,
		"req_id":     "mr-work",
	})
	if errResp["type"] != "error" || errResp["key"] != "invalid" || errResp["req_id"] != "mr-work" {
		t.Fatalf("mark-read working resp = %v, want invalid error", errResp)
	}

	// Marking a done session read flips agent_state to "idle".
	okResp := send(map[string]any{
		"type":       "core_session_mark_read",
		"session_id": doneSID,
		"req_id":     "mr-done",
	})
	if okResp["type"] != "core_sessions" || okResp["req_id"] != "mr-done" {
		t.Fatalf("mark-read done resp = %v, want core_sessions", okResp)
	}
	sessions, _ := okResp["sessions"].([]any)
	foundIdle := false
	for _, raw := range sessions {
		m, _ := raw.(map[string]any)
		if m["session_id"] == doneSID && m["agent_state"] == "idle" {
			foundIdle = true
		}
	}
	if !foundIdle {
		t.Fatalf("expected %s to transition to idle, got sessions=%v", doneSID, sessions)
	}

	// Re-marking the same already-idle session returns invalid.
	dupResp := send(map[string]any{
		"type":       "core_session_mark_read",
		"session_id": doneSID,
		"req_id":     "mr-dup",
	})
	if dupResp["type"] != "error" || dupResp["key"] != "invalid" {
		t.Fatalf("duplicate mark-read resp = %v, want invalid error", dupResp)
	}
}

func TestCoreSessionRemove(t *testing.T) {
	exit0 := 0
	daemon := startTestCoreDaemon(t, []coreclient.Terminal{
		{
			Address:   "t-live",
			Title:     "live shell",
			State:     "live",
			CreatedMS: 100,
		},
		{
			Address:   "t-exited",
			Title:     "exited shell",
			State:     "finished",
			ExitCode:  &exit0,
			CreatedMS: 200,
		},
	})

	cli := coreclient.NewClient(coreclient.NewUnixTransport(daemon.sock))
	inst := coreclient.NewInstance(coreclient.InstanceOptions{ID: "local", Client: cli})
	mgr := coreclient.NewManager([]*coreclient.Instance{inst})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		sessions, _, _ := mgr.Snapshot()
		if len(sessions) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	liveSID := coreclient.EncodeSessionID("local", "local", "t-live")
	exitedSID := coreclient.EncodeSessionID("local", "local", "t-exited")

	// Capabilities.Remove is true ONLY for exited sessions when Core supports terminal.rm.
	if r, ok := mgr.Resolve(liveSID); !ok || r.View.Capabilities.Remove {
		t.Fatalf("live session Capabilities.Remove = %v, want false", r.View.Capabilities.Remove)
	}
	if r, ok := mgr.Resolve(exitedSID); !ok || !r.View.Capabilities.Remove {
		t.Fatalf("exited session Capabilities.Remove = %v, want true", r.View.Capabilities.Remove)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	go h.Run(ctx)
	svc := New(nil, nil, nil, nil, nil, h, logger)
	svc.SetCoreManager(mgr)
	_, send := startWSHarness(t, svc)

	// Attempting to delete a live session fails with conflict.
	liveErr := send(map[string]any{
		"type":       "core_session_remove",
		"session_id": liveSID,
		"req_id":     "rm-live",
	})
	if liveErr["type"] != "error" || liveErr["key"] != "conflict" || liveErr["req_id"] != "rm-live" {
		t.Fatalf("remove live resp = %v, want conflict error", liveErr)
	}

	// Deleting an exited session removes it and echoes core_sessions with req_id.
	rmResp := send(map[string]any{
		"type":       "core_session_remove",
		"session_id": exitedSID,
		"req_id":     "rm-exited",
	})
	if rmResp["type"] != "core_sessions" || rmResp["req_id"] != "rm-exited" {
		t.Fatalf("remove exited resp = %v, want core_sessions", rmResp)
	}
	sessions, _ := rmResp["sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("sessions len after remove = %d, want 1 (%v)", len(sessions), sessions)
	}
	if _, stillThere := mgr.Resolve(exitedSID); stillThere {
		t.Fatalf("expected %s to be removed from manager", exitedSID)
	}
}
