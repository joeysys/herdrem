package service

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"herdrem/internal/coreclient"
	"herdrem/internal/hub"
)

type m3FakeCore struct {
	sockPath string
	ln       net.Listener

	mu             sync.Mutex
	terminal       coreclient.Terminal
	screenText     string
	keysSent       [][]string
	attachInputs   [][]byte
	attachResizes  [][2]uint16
	attachClosed   int
	onAttachOpened func(conn net.Conn, ch uint32, p coreclient.AttachParams)
}

func startM3FakeCore(t *testing.T, term coreclient.Terminal, screen string) *m3FakeCore {
	t.Helper()
	sock := filepath.Join(t.TempDir(), "m3core.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	fc := &m3FakeCore{
		sockPath:   sock,
		ln:         ln,
		terminal:   term,
		screenText: screen,
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go fc.serve(c)
		}
	}()
	return fc
}

func writeTestFrame(w io.Writer, ch uint32, kind uint8, payload []byte) error {
	var hdr [9]byte
	binary.LittleEndian.PutUint32(hdr[0:4], ch)
	hdr[4] = kind
	binary.LittleEndian.PutUint32(hdr[5:9], uint32(len(payload)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	if len(payload) > 0 {
		_, err := w.Write(payload)
		return err
	}
	return nil
}

func readTestFrame(r io.Reader) (uint32, uint8, []byte, error) {
	var hdr [9]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	ch := binary.LittleEndian.Uint32(hdr[0:4])
	kind := hdr[4]
	n := binary.LittleEndian.Uint32(hdr[5:9])
	var buf []byte
	if n > 0 {
		buf = make([]byte, n)
		if _, err := io.ReadFull(r, buf); err != nil {
			return 0, 0, nil, err
		}
	}
	return ch, kind, buf, nil
}

func (fc *m3FakeCore) serve(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	framed := false
	for {
		if !framed {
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
				var hp struct {
					Framed bool `json:"framed"`
				}
				_ = json.Unmarshal(req.Params, &hp)
				methods := append(append([]string(nil), coreclient.RequiredMethods...), "terminal.attach")
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": coreclient.HelloResult{
						Core:       coreclient.CoreInfo{ID: "c-m3", Name: "m3"},
						Version:    "0.1.21",
						Generation: 1,
						Framed:     hp.Framed,
						Methods:    methods,
						Features:   []string{"framed", "attach", "resize_notifications", "automatic_input"},
					},
				})
				_, _ = c.Write(append(resp, '\n'))
				if hp.Framed {
					framed = true
				}
			case "events.subscribe":
				fc.mu.Lock()
				term := fc.terminal
				fc.mu.Unlock()
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  coreclient.SubscribeResult{Seq: 1, Terminals: []coreclient.Terminal{term}},
				})
				_, _ = c.Write(append(resp, '\n'))
				// Keep subscribe connection open until closed.
				_, _ = io.Copy(io.Discard, r)
				return
			case "terminal.list":
				fc.mu.Lock()
				term := fc.terminal
				fc.mu.Unlock()
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  coreclient.ListResult{Terminals: []coreclient.Terminal{term}},
				})
				_, _ = c.Write(append(resp, '\n'))
			case "terminal.get":
				fc.mu.Lock()
				term := fc.terminal
				fc.mu.Unlock()
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  term,
				})
				_, _ = c.Write(append(resp, '\n'))
			case "terminal.read":
				fc.mu.Lock()
				text := fc.screenText
				fc.mu.Unlock()
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  coreclient.ReadResult{Text: text, How: "screen", Complete: false, Why: "blocked"},
				})
				_, _ = c.Write(append(resp, '\n'))
			case "terminal.keys":
				var kp coreclient.KeysParams
				_ = json.Unmarshal(req.Params, &kp)
				fc.mu.Lock()
				fc.keysSent = append(fc.keysSent, kp.Keys)
				turn := fc.terminal.Turn + 1
				fc.terminal.Turn = turn
				fc.mu.Unlock()
				resp, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  coreclient.KeysResult{Status: "working", Turn: turn},
				})
				_, _ = c.Write(append(resp, '\n'))
			}
			continue
		}

		// Framed mode
		ch, kind, payload, err := readTestFrame(r)
		if err != nil {
			return
		}
		if ch == 0 && kind == coreclient.FrameData {
			var req struct {
				ID     uint64                  `json:"id"`
				Method string                  `json:"method"`
				Params coreclient.AttachParams `json:"params"`
			}
			if json.Unmarshal(payload, &req) != nil || req.Method != "terminal.attach" {
				continue
			}
			fc.mu.Lock()
			term := fc.terminal
			hook := fc.onAttachOpened
			fc.mu.Unlock()
			if !req.Params.Observe {
				term.Cols = int(req.Params.Cols)
				term.Rows = int(req.Params.Rows)
			}
			reply, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": coreclient.AttachResult{
					Channel:             5,
					Terminal:            term,
					ResizeNotifications: req.Params.Observe && req.Params.ResizeNotifications,
					AutomaticInput:      true,
				},
			})
			_ = writeTestFrame(c, 0, coreclient.FrameData, reply)
			if hook != nil {
				go hook(c, 5, req.Params)
			}
			continue
		}
		switch kind {
		case coreclient.FrameData, coreclient.FrameAutomaticInput:
			fc.mu.Lock()
			fc.attachInputs = append(fc.attachInputs, payload)
			fc.mu.Unlock()
		case coreclient.FrameResize:
			if len(payload) >= 4 {
				fc.mu.Lock()
				fc.attachResizes = append(fc.attachResizes, [2]uint16{
					binary.LittleEndian.Uint16(payload[0:2]),
					binary.LittleEndian.Uint16(payload[2:4]),
				})
				fc.mu.Unlock()
			}
		case coreclient.FrameClose:
			fc.mu.Lock()
			fc.attachClosed++
			fc.mu.Unlock()
			_ = writeTestFrame(c, ch, coreclient.FrameClose, nil)
			return
		}
	}
}

func startM3TestWS(t *testing.T, svc *Service) (string, func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "")
		defer svc.CloseConn(conn)
		ctx := r.Context()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			svc.HandleMessage(ctx, conn, data)
		}
	}))
	return "ws" + strings.TrimPrefix(srv.URL, "http"), srv.Close
}

func dialTestWS(t *testing.T, wsURL string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	return conn
}

func wsSendJSON(t *testing.T, conn *websocket.Conn, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := conn.Write(ctx, websocket.MessageText, b); err != nil {
		t.Fatalf("ws write: %v", err)
	}
}

func wsReadJSON(t *testing.T, conn *websocket.Conn) map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("ws read: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("unmarshal ws reply: %v (%s)", err, string(data))
	}
	return m
}

func TestCoreApproval_VerifiedReadToSendAndStaleRejection(t *testing.T) {
	screen := "Allow bash tool?\n❯ 1. Yes\n  2. No\n"
	term := coreclient.Terminal{
		Address:  "t1",
		State:    "live",
		Cols:     80,
		Rows:     24,
		Turn:     2,
		Reported: true,
		Status:   &coreclient.Status{State: "blocked", App: "claude"},
	}
	fc := startM3FakeCore(t, term, screen)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx)

	inst := coreclient.NewInstance(coreclient.InstanceOptions{
		ID:     "local",
		Client: coreclient.NewClient(coreclient.NewUnixTransport(fc.sockPath)),
		Logger: logger,
	})
	mgr := coreclient.NewManager([]*coreclient.Instance{inst})
	go mgr.Run(ctx)

	// Wait until session is discovered.
	sid := coreclient.EncodeSessionID("local", "local", "t1")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := mgr.Resolve(sid); ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	svc := New(nil, nil, nil, nil, nil, h, logger)
	svc.SetCoreManager(mgr)
	wsURL, closeSrv := startM3TestWS(t, svc)
	defer closeSrv()
	conn := dialTestWS(t, wsURL)

	// 1. Read returns server-verified approval prompt with prompt_id.
	wsSendJSON(t, conn, map[string]any{"type": "core_session_read", "session_id": sid, "req_id": "r1"})
	reply := wsReadJSON(t, conn)
	if reply["type"] != "core_session_content" {
		t.Fatalf("unexpected read reply: %v", reply)
	}
	appr, ok := reply["approval"].(map[string]any)
	if !ok || appr["prompt_id"] == "" {
		t.Fatalf("expected approval prompt on blocked read, got %v", reply)
	}
	promptID := appr["prompt_id"].(string)

	// 2. Missing prompt_id fails closed.
	wsSendJSON(t, conn, map[string]any{"type": "core_session_approve", "session_id": sid, "option_index": 0, "request_id": "bad1"})
	errReply := wsReadJSON(t, conn)
	if errReply["type"] != "error" || errReply["key"] != "invalid" {
		t.Fatalf("expected invalid error for missing prompt_id, got %v", errReply)
	}

	// 3. Stale prompt (screen changed after read) fails closed with ZERO keys sent.
	fc.mu.Lock()
	fc.screenText = "Allow DIFFERENT dangerous command?\n❯ 1. Yes\n  2. No\n"
	fc.mu.Unlock()
	wsSendJSON(t, conn, map[string]any{
		"type":         "core_session_approve",
		"session_id":   sid,
		"prompt_id":    promptID,
		"option_index": 0,
		"request_id":   "stale1",
	})
	staleReply := wsReadJSON(t, conn)
	if staleReply["type"] != "error" || staleReply["key"] != "stale" {
		t.Fatalf("expected stale error when screen changed, got %v", staleReply)
	}
	fc.mu.Lock()
	if len(fc.keysSent) != 0 {
		t.Fatalf("stale approval must not send keys, got %v", fc.keysSent)
	}
	// Restore original screen and execute verified approval with operation_id deduplication.
	fc.screenText = screen
	fc.mu.Unlock()

	wsSendJSON(t, conn, map[string]any{
		"type":         "core_session_approve",
		"session_id":   sid,
		"prompt_id":    promptID,
		"option_index": 0,
		"operation_id": "op-approve-1",
		"boot_id":      svc.BootID(),
		"request_id":   "ok1",
	})
	ack := wsReadJSON(t, conn)
	if ack["type"] != "core_session_ack" || ack["op"] != "core_session_approve" {
		t.Fatalf("expected core_session_ack, got %v", ack)
	}

	// Repeat with same operation_id must replay cached ack without sending keys a second time.
	wsSendJSON(t, conn, map[string]any{
		"type":         "core_session_approve",
		"session_id":   sid,
		"prompt_id":    promptID,
		"option_index": 0,
		"operation_id": "op-approve-1",
		"boot_id":      svc.BootID(),
		"request_id":   "ok1",
	})
	ack2 := wsReadJSON(t, conn)
	if ack2["type"] != "core_session_ack" {
		t.Fatalf("expected replayed ack, got %v", ack2)
	}
	fc.mu.Lock()
	if len(fc.keysSent) != 1 || len(fc.keysSent[0]) != 1 || fc.keysSent[0][0] != "1" {
		t.Fatalf("keysSent = %v, want single [[\"1\"]]", fc.keysSent)
	}
	fc.mu.Unlock()
}

func TestCoreAttach_ObserveInteractivePrefillSecretAndOwnership(t *testing.T) {
	term := coreclient.Terminal{
		Address: "t7",
		State:   "live",
		Cols:    100,
		Rows:    30,
	}
	fc := startM3FakeCore(t, term, "[sudo] password for user:")
	var (
		interactiveConnMu sync.Mutex
		interactiveConn   net.Conn
		interactiveCh     uint32
	)
	fc.onAttachOpened = func(conn net.Conn, ch uint32, p coreclient.AttachParams) {
		if p.Observe {
			var rb [4]byte
			binary.LittleEndian.PutUint16(rb[0:2], 100)
			binary.LittleEndian.PutUint16(rb[2:4], 30)
			_ = writeTestFrame(conn, ch, coreclient.FrameResize, rb[:])
		} else {
			interactiveConnMu.Lock()
			interactiveConn = conn
			interactiveCh = ch
			interactiveConnMu.Unlock()
		}
		_ = writeTestFrame(conn, ch, coreclient.FrameData, []byte("INIT_VT"))
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.Run(ctx)

	inst := coreclient.NewInstance(coreclient.InstanceOptions{
		ID:     "local",
		Client: coreclient.NewClient(coreclient.NewUnixTransport(fc.sockPath)),
		Logger: logger,
	})
	mgr := coreclient.NewManager([]*coreclient.Instance{inst})
	go mgr.Run(ctx)

	sid := coreclient.EncodeSessionID("local", "local", "t7")
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := mgr.Resolve(sid); ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	svc := New(nil, nil, nil, nil, nil, h, logger)
	svc.SetCoreManager(mgr)
	wsURL, closeSrv := startM3TestWS(t, svc)
	defer closeSrv()

	connA := dialTestWS(t, wsURL)
	connB := dialTestWS(t, wsURL)

	// 1. Observe mode: receives opened -> resize -> data, and rejects input/resize.
	wsSendJSON(t, connA, map[string]any{"type": "core_attach_open", "session_id": sid, "mode": "observe", "cols": 50, "rows": 15, "req_id": "o1"})
	opened := wsReadJSON(t, connA)
	if opened["type"] != "core_attach_opened" || opened["mode"] != "observe" || opened["resize_notifications"] != true {
		t.Fatalf("opened = %v", opened)
	}
	obsID := opened["attach_id"].(string)
	rz := wsReadJSON(t, connA)
	if rz["type"] != "core_attach_resize" || rz["cols"].(float64) != 100 || rz["rows"].(float64) != 30 {
		t.Fatalf("expected core_attach_resize 100x30 first, got %v", rz)
	}
	dt := wsReadJSON(t, connA)
	if dt["type"] != "core_attach_data" {
		t.Fatalf("expected core_attach_data, got %v", dt)
	}
	raw, _ := base64.StdEncoding.DecodeString(dt["data_b64"].(string))
	if string(raw) != "INIT_VT" {
		t.Fatalf("data = %q", string(raw))
	}

	// Observe rejects input & resize.
	wsSendJSON(t, connA, map[string]any{"type": "core_attach_input", "attach_id": obsID, "text": "hi", "request_id": "i1"})
	if e := wsReadJSON(t, connA); e["type"] != "error" || e["key"] != "unsupported" {
		t.Fatalf("expected unsupported error for observe input, got %v", e)
	}
	wsSendJSON(t, connA, map[string]any{"type": "core_attach_resize", "attach_id": obsID, "cols": 60, "rows": 20})
	if e := wsReadJSON(t, connA); e["type"] != "error" || e["key"] != "unsupported" {
		t.Fatalf("expected unsupported error for observe resize, got %v", e)
	}
	wsSendJSON(t, connA, map[string]any{"type": "core_attach_close", "attach_id": obsID, "req_id": "c1"})
	if cl := wsReadJSON(t, connA); cl["type"] != "core_attach_closed" || cl["reason"] != "detached" {
		t.Fatalf("expected detached close, got %v", cl)
	}

	// 2. Interactive mode: controlled bracketed pre-fill + secret prompt guard + ownership check.
	wsSendJSON(t, connA, map[string]any{"type": "core_attach_open", "session_id": sid, "mode": "interactive", "cols": 88, "rows": 28, "req_id": "iopen"})
	iOpened := wsReadJSON(t, connA)
	if iOpened["type"] != "core_attach_opened" || iOpened["mode"] != "interactive" {
		t.Fatalf("iOpened = %v", iOpened)
	}
	attID := iOpened["attach_id"].(string)
	_ = wsReadJSON(t, connA) // consume INIT_VT

	// Conn B cannot write to Conn A's attach_id.
	wsSendJSON(t, connB, map[string]any{"type": "core_attach_input", "attach_id": attID, "text": "hijack", "request_id": "h1"})
	if e := wsReadJSON(t, connB); e["type"] != "error" || e["key"] != "not_found" {
		t.Fatalf("expected not_found for foreign conn, got %v", e)
	}

	// Multi-line pre-fill (submit=false) must fail closed with key="unsupported" and ZERO bytes
	// both with paste=true and paste=false, before any bracketed-paste mode output.
	wsSendJSON(t, connA, map[string]any{
		"type":       "core_attach_input",
		"attach_id":  attID,
		"text":       "line1\nline2",
		"paste":      true,
		"submit":     false,
		"request_id": "prefill-ml-paste-before",
	})
	if e := wsReadJSON(t, connA); e["type"] != "error" || e["key"] != "unsupported" {
		t.Fatalf("expected unsupported error for multi-line pre-fill (paste=true), got %v", e)
	}
	wsSendJSON(t, connA, map[string]any{
		"type":       "core_attach_input",
		"attach_id":  attID,
		"text":       "line1\r\nline2",
		"paste":      false,
		"submit":     false,
		"request_id": "prefill-ml-plain-before",
	})
	if e := wsReadJSON(t, connA); e["type"] != "error" || e["key"] != "unsupported" {
		t.Fatalf("expected unsupported error for multi-line pre-fill (paste=false), got %v", e)
	}

	// Single-line pre-fill (paste=false, submit=false) succeeds without trailing Enter.
	wsSendJSON(t, connA, map[string]any{
		"type":       "core_attach_input",
		"attach_id":  attID,
		"text":       "single-line",
		"paste":      false,
		"submit":     false,
		"request_id": "prefill-single",
	})
	if ack := wsReadJSON(t, connA); ack["type"] != "core_session_ack" || ack["request_id"] != "prefill-single" {
		t.Fatalf("single-line prefill ack = %v", ack)
	}

	// Even after observed bracketed-paste mode-on output (?2004h), relay must STILL reject
	// multi-line pre-fill (submit=false) regardless of paste, because Core 0.1.21 cannot
	// atomically guard the foreground mode at write time.
	interactiveConnMu.Lock()
	ic, ich := interactiveConn, interactiveCh
	interactiveConnMu.Unlock()
	if err := writeTestFrame(ic, ich, coreclient.FrameData, []byte("\x1b[?2004h")); err != nil {
		t.Fatalf("write ?2004h: %v", err)
	}
	_ = wsReadJSON(t, connA) // consume ?2004h core_attach_data

	wsSendJSON(t, connA, map[string]any{
		"type":       "core_attach_input",
		"attach_id":  attID,
		"text":       "line1\nline2",
		"paste":      true,
		"submit":     false,
		"request_id": "prefill-ml-paste-after-on",
	})
	if e := wsReadJSON(t, connA); e["type"] != "error" || e["key"] != "unsupported" {
		t.Fatalf("expected unsupported error for multi-line pre-fill after ?2004h (paste=true), got %v", e)
	}
	wsSendJSON(t, connA, map[string]any{
		"type":       "core_attach_input",
		"attach_id":  attID,
		"text":       "line1\nline2",
		"paste":      false,
		"submit":     false,
		"request_id": "prefill-ml-plain-after-on",
	})
	if e := wsReadJSON(t, connA); e["type"] != "error" || e["key"] != "unsupported" {
		t.Fatalf("expected unsupported error for multi-line pre-fill after ?2004h (paste=false), got %v", e)
	}

	// Single-line paste=true still wraps in bracketed paste and strips embedded end markers.
	wsSendJSON(t, connA, map[string]any{
		"type":       "core_attach_input",
		"attach_id":  attID,
		"text":       "single\x1b[201~paste",
		"paste":      true,
		"submit":     false,
		"request_id": "prefill-single-paste",
	})
	if ack := wsReadJSON(t, connA); ack["type"] != "core_session_ack" || ack["request_id"] != "prefill-single-paste" {
		t.Fatalf("single-line paste ack = %v", ack)
	}

	// Secret input with wrong expect_tail fails closed with "stale" and writes ZERO bytes.
	wsSendJSON(t, connA, map[string]any{
		"type":        "core_attach_input",
		"attach_id":   attID,
		"text":        "s3cr3t!",
		"secret":      true,
		"submit":      true,
		"expect_tail": "some other prompt:",
		"request_id":  "sec-stale",
	})
	if e := wsReadJSON(t, connA); e["type"] != "error" || e["key"] != "stale" {
		t.Fatalf("expected stale error on mismatched secret tail, got %v", e)
	}

	// Secret input with matching expect_tail succeeds with raw secret + \r (NO bracketed paste).
	wsSendJSON(t, connA, map[string]any{
		"type":        "core_attach_input",
		"attach_id":   attID,
		"text":        "s3cr3t!",
		"secret":      true,
		"submit":      true,
		"expect_tail": "[sudo] password for user:",
		"request_id":  "sec-ok",
	})
	if ack := wsReadJSON(t, connA); ack["type"] != "core_session_ack" || ack["request_id"] != "sec-ok" {
		t.Fatalf("secret ack = %v", ack)
	}

	// Disconnect connA and verify server automatically detaches and closes stream on Core.
	_ = connA.Close(websocket.StatusNormalClosure, "bye")
	waitDead := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDead) {
		fc.mu.Lock()
		closed := fc.attachClosed
		fc.mu.Unlock()
		if closed >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	fc.mu.Lock()
	defer fc.mu.Unlock()
	if fc.attachClosed < 2 {
		t.Fatalf("expected disconnect cleanup to close attach stream on Core (closed=%d)", fc.attachClosed)
	}
	if len(fc.attachInputs) != 3 {
		t.Fatalf("attachInputs = %d, want 3 (%q)", len(fc.attachInputs), fc.attachInputs)
	}
	if string(fc.attachInputs[0]) != "single-line" {
		t.Fatalf("single-line bytes = %q, want %q", string(fc.attachInputs[0]), "single-line")
	}
	wantSinglePaste := "\x1b[200~singlepaste\x1b[201~"
	if string(fc.attachInputs[1]) != wantSinglePaste {
		t.Fatalf("single-line paste bytes = %q, want %q", string(fc.attachInputs[1]), wantSinglePaste)
	}
	if string(fc.attachInputs[2]) != "s3cr3t!\r" {
		t.Fatalf("secret bytes = %q, want %q", string(fc.attachInputs[2]), "s3cr3t!\r")
	}
}
