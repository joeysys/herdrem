package httpserver

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"herdrem/internal/config"
	"herdrem/internal/coreclient"
	"herdrem/internal/herdr"
	"herdrem/internal/hub"
	"herdrem/internal/service"
)

func TestHelloFeaturesAcrossBackendModes(t *testing.T) {
	// 1. TUI-only: legacy TUI features present, core-sessions absent.
	msgs := readMsgs(t, historyServer(t, nil), 1)
	if len(msgs) == 0 || msgs[0]["type"] != "hello" {
		t.Fatalf("first message = %v", msgs)
	}
	for _, forbidden := range []string{"core-sessions", "core-attach", "core-approval", "core-spaces", "core-mark-read"} {
		if hasFeature(msgs[0], forbidden) {
			t.Fatalf("%q must not be advertised when core backend is disabled", forbidden)
		}
	}
	for _, f := range []string{"agents", "pane-create", "session-manage", "worktree"} {
		if !hasFeature(msgs[0], f) {
			t.Fatalf("TUI-only hello missing %q: %v", f, msgs[0]["features"])
		}
	}

	startServer := func(tuiClient herdr.Client, withCore bool) string {
		logger := slog.New(slog.NewTextHandler(io.Discard, nil))
		h := hub.New(logger)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		go h.Run(ctx)

		svc := service.New(tuiClient, nil, nil, nil, nil, h, logger)
		if withCore {
			cli := coreclient.NewClient(coreclient.NewUnixTransport("/nonexistent.sock"))
			inst := coreclient.NewInstance(coreclient.InstanceOptions{ID: "local", Client: cli})
			mgr := coreclient.NewManager([]*coreclient.Instance{inst})
			svc.SetCoreManager(mgr)
		}
		staticFS := fstest.MapFS{"index.html": &fstest.MapFile{Data: []byte("ok")}}
		s := New(config.Config{}, h, tuiClient, nil, svc, nil, nil, staticFS, logger)
		srv := httptest.NewServer(s.Routes())
		t.Cleanup(srv.Close)
		return "ws" + strings.TrimPrefix(srv.URL, "http")
	}

	// 2. Core-only: core-sessions advertised + snapshot pushed; TUI-only features omitted; no agents snapshot.
	msgs = readMsgs(t, startServer(nil, true), 4)
	if len(msgs) == 0 || msgs[0]["type"] != "hello" {
		t.Fatalf("core-only first message = %v", msgs)
	}
	for _, want := range []string{"core-sessions", "core-attach", "core-approval", "core-spaces", "core-mark-read", "workspace-git-summary"} {
		if !hasFeature(msgs[0], want) {
			t.Fatalf("core-only hello lacks %q: %v", want, msgs[0]["features"])
		}
	}
	for _, forbidden := range []string{"agents", "terminal", "pane-create", "session-manage", "worktree", "kind-override", "mark-read"} {
		if hasFeature(msgs[0], forbidden) {
			t.Errorf("core-only hello must not advertise unavailable TUI feature %q: %v", forbidden, msgs[0]["features"])
		}
	}
	foundSnap := false
	for _, m := range msgs {
		if m["type"] == "core_sessions" {
			foundSnap = true
		}
		if m["type"] == "agents" {
			t.Fatalf("core-only server must not emit TUI agents snapshot: %v", m)
		}
	}
	if !foundSnap {
		t.Fatalf("expected initial core_sessions snapshot, got: %v", msgs)
	}

	// 3. Dual backend (TUI + Core): advertises both TUI features and core-sessions.
	msgs = readMsgs(t, startServer(&herdr.FakeClient{}, true), 2)
	if len(msgs) == 0 || msgs[0]["type"] != "hello" {
		t.Fatalf("dual first message = %v", msgs)
	}
	for _, want := range []string{"agents", "pane-create", "session-manage", "worktree", "core-sessions", "core-attach", "core-approval", "core-spaces", "core-mark-read", "workspace-git-summary"} {
		if !hasFeature(msgs[0], want) {
			t.Errorf("dual-backend hello missing %q: %v", want, msgs[0]["features"])
		}
	}
}
