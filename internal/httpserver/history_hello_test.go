package httpserver

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/coder/websocket"
	"herdrem/internal/config"
	"herdrem/internal/herdr"
	"herdrem/internal/hub"
	"herdrem/internal/service"
	"herdrem/internal/store"
)

// historyServer starts the real /ws handler with a service that does (or does
// not) keep the shared input history.
func historyServer(t *testing.T, hs *store.HistoryStore) string {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := hub.New(logger)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go h.Run(ctx)
	svc := service.New(&herdr.FakeClient{}, nil, nil, nil, nil, h, logger)
	if hs != nil {
		svc.SetHistory(hs)
	}
	staticFS := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}}
	s := New(config.Config{}, h, nil, nil, svc, nil, nil, staticFS, logger)
	srv := httptest.NewServer(s.Routes())
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func readMsgs(t *testing.T, wsURL string, n int) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// With no token configured only a same-origin loopback client is let in.
	origin := "http://" + strings.TrimPrefix(wsURL, "ws://")
	conn, _, err := websocket.Dial(ctx, wsURL+"/ws", &websocket.DialOptions{
		HTTPHeader: map[string][]string{"Origin": {origin}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")
	var out []map[string]any
	for i := 0; i < n; i++ {
		rctx, rcancel := context.WithTimeout(ctx, 400*time.Millisecond)
		_, data, err := conn.Read(rctx)
		rcancel()
		if err != nil {
			break
		}
		var m map[string]any
		if json.Unmarshal(data, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func hasFeature(hello map[string]any, f string) bool {
	feats, _ := hello["features"].([]any)
	for _, x := range feats {
		if x == f {
			return true
		}
	}
	return false
}

func TestHelloAdvertisesSendGuardFeatures(t *testing.T) {
	msgs := readMsgs(t, historyServer(t, nil), 1)
	if len(msgs) == 0 || msgs[0]["type"] != "hello" {
		t.Fatalf("first message = %v", msgs)
	}
	for _, f := range []string{"send-ack", "prompt-guard", "secret-input", "terminal-observe", "req-echo", "session-manage", "worktree"} {
		if !hasFeature(msgs[0], f) {
			t.Errorf("hello features lack %s: %v", f, msgs[0]["features"])
		}
	}
	boot, _ := msgs[0]["boot_id"].(string)
	if boot == "" {
		t.Fatalf("hello boot_id = %v", msgs[0]["boot_id"])
	}
}

func TestHelloAdvertisesInputHistoryAndSendsASnapshot(t *testing.T) {
	hs, err := store.NewHistoryStore(t.TempDir() + "/history.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hs.Record(store.HistoryEntry{Text: "git status", Host: "local", Workspace: "w1"}, 1); err != nil {
		t.Fatal(err)
	}
	msgs := readMsgs(t, historyServer(t, hs), 6)
	if len(msgs) == 0 || msgs[0]["type"] != "hello" {
		t.Fatalf("first message = %v", msgs)
	}
	if !hasFeature(msgs[0], "input-history") {
		t.Fatalf("hello features lack input-history: %v", msgs[0]["features"])
	}
	var snap map[string]any
	for _, m := range msgs {
		if m["type"] == "history" {
			snap = m
		}
	}
	if snap == nil {
		t.Fatalf("no history snapshot after hello: %v", msgs)
	}
	es := snap["entries"].([]any)
	if len(es) != 1 || es[0].(map[string]any)["c"] != "git status" || es[0].(map[string]any)["s"] != "w1" {
		t.Fatalf("snapshot entries = %v", es)
	}
}

func TestHelloOmitsInputHistoryWithoutAStore(t *testing.T) {
	msgs := readMsgs(t, historyServer(t, nil), 4)
	if len(msgs) == 0 || msgs[0]["type"] != "hello" {
		t.Fatalf("first message = %v", msgs)
	}
	if hasFeature(msgs[0], "input-history") {
		t.Fatal("input-history advertised without a store: clients would lose their local history")
	}
	for _, m := range msgs {
		if m["type"] == "history" {
			t.Fatal("snapshot sent without a store")
		}
	}
}

// The WS read limit must accept a full 256 KiB core_attach_input payload
// (~350 KiB of base64+JSON in one frame) without dropping the connection;
// the default coder/websocket read limit would close it outright.
func TestWSReadLimitAllowsFullAttachInput(t *testing.T) {
	wsURL := historyServer(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	origin := "http://" + strings.TrimPrefix(wsURL, "ws://")
	conn, _, err := websocket.Dial(ctx, wsURL+"/ws", &websocket.DialOptions{
		HTTPHeader: map[string][]string{"Origin": {origin}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(websocket.StatusNormalClosure, "")

	readType := func(want string) map[string]any {
		t.Helper()
		for i := 0; i < 32; i++ {
			rctx, rcancel := context.WithTimeout(ctx, 2*time.Second)
			_, raw, err := conn.Read(rctx)
			rcancel()
			if err != nil {
				t.Fatalf("read waiting for %s: %v", want, err)
			}
			var msg map[string]any
			if json.Unmarshal(raw, &msg) == nil && msg["type"] == want {
				return msg
			}
		}
		t.Fatalf("did not receive %s message", want)
		return nil
	}
	readType("hello")

	// 256 KiB of benign input bytes -> ~349 KiB of base64 in one JSON frame.
	payload := make([]byte, 256<<10)
	for i := range payload {
		payload[i] = byte(i)
	}
	big, _ := json.Marshal(map[string]any{
		"type":     "core_attach_input",
		"data_b64": base64.StdEncoding.EncodeToString(payload),
		"req_id":   "big1",
	})
	if err := conn.Write(ctx, websocket.MessageText, big); err != nil {
		t.Fatalf("write large frame: %v", err)
	}
	if msg := readType("error"); msg["op"] != "core_attach_input" {
		t.Fatalf("expected core_attach_input error response, got %v", msg)
	}

	// The connection must still be alive: a follow-up request is answered.
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"tunnels_list"}`)); err != nil {
		t.Fatalf("write tunnels_list: %v", err)
	}
	readType("tunnels")
}
