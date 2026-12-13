package coreclient

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func waitUntil(t *testing.T, timeout time.Duration, pred func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func TestInstanceEvents_OrderMissedNullClearReconnectAndHerdrAppTree(t *testing.T) {
	srv := newFakeCoreServer(t)
	// Terminals WITHOUT herdr.space/herdr.tab labels — attribution must come
	// from traversing herdr-app 0.1.16's SharedTab.root tree + floating blocks.
	srv.terminals["t1"] = Terminal{
		Address:   "t1",
		Cwd:       "/base/dir",
		State:     "live",
		CreatedMS: 100,
		Labels:    map[string]string{},
	}
	srv.terminals["t2"] = Terminal{
		Address:   "t2",
		Cwd:       "/base/dir",
		State:     "live",
		CreatedMS: 101,
		Labels:    map[string]string{},
	}
	srv.docHerdrApp = json.RawMessage(`{
		"spaces": [{
			"id": "sp1",
			"name": "Work",
			"folder": "/base/dir",
			"tabs": [{
				"id": "tb1",
				"name": "Main",
				"root": {
					"id": "r1",
					"type": "row",
					"children": [
						{
							"id": "c1",
							"type": "column",
							"children": [
								{"id": "b1", "type": "block", "content": {"terminal": "t1"}}
							],
							"floating": [
								{"id": "fl1", "content": {"terminal": "t2"}}
							]
						}
					]
				}
			}]
		}]
	}`)

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{
		ID:             "local",
		Client:         cli,
		InitialBackoff: 30 * time.Millisecond,
		MaxBackoff:     100 * time.Millisecond,
	})
	mgr := NewManager([]*Instance{inst})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	// 1. Wait for initial snapshot + recursive herdr-app layout attribution (both tree & floating).
	waitUntil(t, 2*time.Second, func() bool {
		sessions, sources, spaces := mgr.Snapshot()
		return len(sources) == 1 && sources[0].Health == SourceReady && len(sessions) == 2 && len(spaces) == 1
	})
	sessions, _, _ := mgr.Snapshot()
	byAddr := map[string]SessionView{}
	for _, s := range sessions {
		byAddr[s.NativeAddress] = s
	}
	if byAddr["t1"].SpaceLabel != "Work" || byAddr["t1"].TabLabel != "Main" {
		t.Fatalf("tree terminal attribution = (%q, %q), want (Work, Main)", byAddr["t1"].SpaceLabel, byAddr["t1"].TabLabel)
	}
	if byAddr["t2"].SpaceLabel != "Work" || byAddr["t2"].TabLabel != "Main" {
		t.Fatalf("floating terminal attribution = (%q, %q), want (Work, Main)", byAddr["t2"].SpaceLabel, byAddr["t2"].TabLabel)
	}

	// 2. Stale seq (<= 10) ignored; Core 0.1.21 status event sets blocked; explicit null clears it.
	srv.pushEvent(EventParams{
		Seq:      9,
		Type:     "status",
		Terminal: "t1",
		Data:     json.RawMessage(`{"status":{"state":"error"},"records":{},"reported":true}`),
	})
	srv.pushEvent(EventParams{
		Seq:      11,
		Type:     "status",
		Terminal: "t1",
		Data:     json.RawMessage(`{"status":{"state":"blocked","kind":"permission","msg":"allow bash?"},"records":{},"reported":true}`),
	})
	waitUntil(t, 2*time.Second, func() bool {
		s, _, _ := mgr.Snapshot()
		for _, v := range s {
			if v.NativeAddress == "t1" {
				return v.AgentState == "blocked"
			}
		}
		return false
	})
	// Explicit {"status":null,"records":{},"reported":true} MUST clear blocked status.
	srv.pushEvent(EventParams{
		Seq:      12,
		Type:     "status",
		Terminal: "t1",
		Data:     json.RawMessage(`{"status":null,"records":{},"reported":true}`),
	})
	waitUntil(t, 2*time.Second, func() bool {
		s, _, _ := mgr.Snapshot()
		for _, v := range s {
			if v.NativeAddress == "t1" {
				return v.RawStatus == nil && v.AgentState == "no_agent"
			}
		}
		return false
	})

	// 3. Foreground event sets foreground CWD, then explicit `null` clears it and restores base CWD.
	srv.pushEvent(EventParams{
		Seq:      13,
		Type:     "foreground",
		Terminal: "t1",
		Data:     json.RawMessage(`{"pid":99,"name":"vim","argv":["vim"],"cwd":"/sub/fg"}`),
	})
	waitUntil(t, 2*time.Second, func() bool {
		s, _, _ := mgr.Snapshot()
		for _, v := range s {
			if v.NativeAddress == "t1" {
				return v.ForegroundName == "vim" && v.Cwd == "/sub/fg"
			}
		}
		return false
	})
	srv.pushEvent(EventParams{
		Seq:      14,
		Type:     "foreground",
		Terminal: "t1",
		Data:     json.RawMessage(`null`),
	})
	waitUntil(t, 2*time.Second, func() bool {
		s, _, _ := mgr.Snapshot()
		for _, v := range s {
			if v.NativeAddress == "t1" {
				return v.ForegroundName == "" && v.Cwd == "/base/dir"
			}
		}
		return false
	})

	// 4. Core 0.1.21 top-level `method: "missed"` notification rebuilds snapshot AND refetches layout.
	docsBeforeMissed := srv.docGetCount.Load()
	srv.pushMissed(20, []Terminal{
		{Address: "t5", Cwd: "/tmp", State: "live", CreatedMS: 200, Labels: map[string]string{}},
	})
	waitUntil(t, 2*time.Second, func() bool {
		s, _, _ := mgr.Snapshot()
		return len(s) == 1 && s[0].NativeAddress == "t5" && srv.docGetCount.Load() > docsBeforeMissed
	})
	// Event with seq <= 20 must be ignored after missed rebuild.
	srv.pushEvent(EventParams{Seq: 19, Type: "removed", Terminal: "t5"})
	time.Sleep(50 * time.Millisecond)
	sessions, _, _ = mgr.Snapshot()
	if len(sessions) != 1 || sessions[0].NativeAddress != "t5" {
		t.Fatalf("stale event after missed modified snapshot: %+v", sessions)
	}

	// Empty `missed` snapshot (`terminals: []`) MUST clear all terminals.
	srv.pushMissed(25, []Terminal{})
	waitUntil(t, 2*time.Second, func() bool {
		s, _, _ := mgr.Snapshot()
		return len(s) == 0
	})

	// 5. Disconnect -> offline -> reconnect with new seq baseline (seq=10 again on new connection).
	srv.mu.Lock()
	srv.terminals = map[string]Terminal{
		"t3": {Address: "t3", Cwd: "/tmp", State: "live", CreatedMS: 300},
	}
	srv.mu.Unlock()
	srv.dropSubscribers()

	waitUntil(t, 2*time.Second, func() bool {
		s, sources, _ := mgr.Snapshot()
		return len(sources) == 1 && sources[0].Health == SourceReady && len(s) == 1 && s[0].NativeAddress == "t3"
	})
	srv.pushEvent(EventParams{
		Seq:      11,
		Type:     "title",
		Terminal: "t3",
		Data:     json.RawMessage(`{"title":"after-reconnect"}`),
	})
	waitUntil(t, 2*time.Second, func() bool {
		s, _, _ := mgr.Snapshot()
		return len(s) == 1 && s[0].Title == "after-reconnect"
	})
}

func TestStdioSubscription_StaysAliveHandlesEventsAndCloses(t *testing.T) {
	// Write a tiny shell script speaking Core 0.1.21 JSON-RPC over stdin/stdout.
	scriptPath := filepath.Join(t.TempDir(), "fake-hc-connect.sh")
	script := `#!/bin/sh
while IFS= read -r line; do
  case "$line" in
    *'"method":"hello"'*)
      printf '{"jsonrpc":"2.0","id":1,"result":{"core":{"id":"stdio-1","name":"remotebox"},"version":"0.1.21","generation":1,"framed":false,"methods":["hello","terminal.list","terminal.get","terminal.run","terminal.read","terminal.send","terminal.keys","events.subscribe"],"features":["events"]}}\n'
      ;;
    *'"method":"events.subscribe"'*)
      printf '{"jsonrpc":"2.0","id":2,"result":{"seq":1,"terminals":[]}}\n'
      sleep 0.05
      printf '{"jsonrpc":"2.0","method":"event","params":{"seq":2,"type":"created","terminal":"t1","data":{"address":"t1","argv":["sh"],"cwd":"/srv","state":"live","created_ms":100,"screen":"exact","cols":80,"rows":24,"labels":{}}}}\n'
      sleep 30
      ;;
  esac
done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	cli := NewClient(NewStdioTransport(scriptPath, false))
	inst := NewInstance(InstanceOptions{
		ID:             "stdio-remote",
		Client:         cli,
		InitialBackoff: 50 * time.Millisecond,
		MaxBackoff:     100 * time.Millisecond,
	})
	mgr := NewManager([]*Instance{inst})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		mgr.Run(ctx)
	}()

	waitUntil(t, 3*time.Second, func() bool {
		sessions, sources, _ := mgr.Snapshot()
		return len(sources) == 1 && sources[0].Health == SourceReady && len(sessions) == 1 && sessions[0].NativeAddress == "t1"
	})

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("stdio subscription did not stop cleanly on cancel")
	}
}

func TestManagerGetAndRun_DoNotClobberNewerSubscriptionState(t *testing.T) {
	srv := newFakeCoreServer(t)
	srv.terminals["t1"] = Terminal{Address: "t1", Cwd: "/tmp", State: "live", CreatedMS: 100}
	srv.onGetStart = make(chan struct{}, 1)
	srv.onGetResume = make(chan struct{})

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{ID: "local", Client: cli})
	mgr := NewManager([]*Instance{inst})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	sid := EncodeSessionID("local", "local", "t1")
	waitUntil(t, 2*time.Second, func() bool {
		_, ok := mgr.Resolve(sid)
		return ok
	})

	// Start a slow terminal.get; while it is in flight, push a subscription `removed` event.
	type getRes struct {
		view SessionView
		rev  uint64
		err  error
	}
	getDone := make(chan getRes, 1)
	go func() {
		v, rev, err := mgr.GetWithRev(ctx, sid)
		getDone <- getRes{view: v, rev: rev, err: err}
	}()
	<-srv.onGetStart

	srv.pushEvent(EventParams{Seq: 11, Type: "removed", Terminal: "t1"})
	waitUntil(t, 2*time.Second, func() bool {
		_, ok := mgr.Resolve(sid)
		return !ok
	})

	// Let the stale terminal.get finish: it must NOT resurrect t1 AND must NOT
	// return the stale SessionView (must return not_found error).
	close(srv.onGetResume)
	gr := <-getDone
	if gr.err == nil {
		t.Fatalf("stale terminal.get after removal returned view %+v (rev=%d), want error", gr.view, gr.rev)
	}
	if _, ok := mgr.Resolve(sid); ok {
		t.Fatal("stale terminal.get resurrected a removed session")
	}

	// Now test delayed terminal.run racing with subscription created + status.
	srv.onRunStart = make(chan struct{}, 1)
	srv.onRunResume = make(chan struct{})
	type runRes struct {
		view SessionView
		rev  uint64
		err  error
	}
	runDone := make(chan runRes, 1)
	go func() {
		v, _, rev, err := mgr.RunTerminalWithRev(ctx, "local", RunParams{Argv: []string{"sh"}, Cwd: "/tmp"})
		runDone <- runRes{view: v, rev: rev, err: err}
	}()
	<-srv.onRunStart

	// Subscription delivers t9 created + working BEFORE terminal.run returns.
	srv.pushEvent(EventParams{
		Seq:      12,
		Type:     "created",
		Terminal: "t9",
		Data:     json.RawMessage(`{"address":"t9","argv":["sh"],"cwd":"/tmp","state":"live","created_ms":1000,"labels":{}}`),
	})
	srv.pushEvent(EventParams{
		Seq:      13,
		Type:     "status",
		Terminal: "t9",
		Data:     json.RawMessage(`{"status":{"state":"working"},"records":{},"reported":true}`),
	})
	waitUntil(t, 2*time.Second, func() bool {
		r, ok := mgr.Resolve(EncodeSessionID("local", "local", "t9"))
		return ok && r.View.AgentState == "working"
	})

	close(srv.onRunResume)
	rr := <-runDone
	if rr.err != nil {
		t.Fatalf("RunTerminalWithRev err = %v", rr.err)
	}
	if rr.view.AgentState != "working" || rr.rev == 0 {
		t.Fatalf("RunTerminalWithRev returned stale view/rev = (%q, %d), want (working, >0)", rr.view.AgentState, rr.rev)
	}
	r, ok := mgr.Resolve(EncodeSessionID("local", "local", "t9"))
	if !ok || r.View.AgentState != "working" {
		t.Fatalf("stale terminal.run overwrote subscription state: %+v", r.View)
	}
}

func TestRunTerminalReplyAfterAuthoritativeEmptyMissed(t *testing.T) {
	srv := newFakeCoreServer(t)
	srv.onRunStart = make(chan struct{}, 1)
	srv.onRunResume = make(chan struct{})

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{ID: "local", Client: cli})
	mgr := NewManager([]*Instance{inst})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	waitUntil(t, 2*time.Second, func() bool {
		_, sources, _ := mgr.Snapshot()
		return len(sources) == 1 && sources[0].Health == SourceReady
	})

	type runRes struct {
		view SessionView
		rev  uint64
		err  error
	}
	runDone := make(chan runRes, 1)
	go func() {
		v, _, rev, err := mgr.RunTerminalWithRev(ctx, "local", RunParams{Argv: []string{"sh"}, Cwd: "/tmp"})
		runDone <- runRes{view: v, rev: rev, err: err}
	}()
	<-srv.onRunStart

	sid9 := EncodeSessionID("local", "local", "t9")

	// 1. Subscription observes t9 created while terminal.run reply is still in flight.
	srv.pushEvent(EventParams{
		Seq:      12,
		Type:     "created",
		Terminal: "t9",
		Data:     json.RawMessage(`{"address":"t9","argv":["sh"],"cwd":"/tmp","state":"live","created_ms":1000,"labels":{}}`),
	})
	waitUntil(t, 2*time.Second, func() bool {
		_, ok := mgr.Resolve(sid9)
		return ok
	})

	// 2. Authoritative empty `missed` snapshot removes t9 without an explicit `removed` event.
	srv.pushMissed(13, []Terminal{})
	waitUntil(t, 2*time.Second, func() bool {
		_, ok := mgr.Resolve(sid9)
		return !ok
	})

	// 3. Delayed terminal.run reply arrives: it MUST NOT restore t9 or publish a live view.
	close(srv.onRunResume)
	rr := <-runDone
	if rr.err == nil {
		t.Fatalf("delayed run reply after authoritative empty missed succeeded with view=%+v rev=%d, want error", rr.view, rr.rev)
	}
	if _, ok := mgr.Resolve(sid9); ok {
		t.Fatalf("delayed run reply restored t9 after authoritative empty missed snapshot")
	}
	if sessions, _, _, _ := mgr.SnapshotWithRev(); len(sessions) != 0 {
		t.Fatalf("SnapshotWithRev after delayed run reply = %+v, want empty", sessions)
	}

	// 4. Subsequent normal terminal.run still works cleanly.
	srv.mu.Lock()
	srv.onRunStart = nil
	srv.onRunResume = nil
	srv.mu.Unlock()
	view, _, rev, err := mgr.RunTerminalWithRev(ctx, "local", RunParams{Name: "fresh", Argv: []string{"sh"}, Cwd: "/tmp"})
	if err != nil {
		t.Fatalf("subsequent normal RunTerminalWithRev err = %v", err)
	}
	if view.Name != "fresh" || rev == 0 {
		t.Fatalf("subsequent RunTerminalWithRev = (%+v, rev=%d), want fresh/>0", view, rev)
	}
}

func TestManagerAuthorizationBoundary_LocalAndRemoteTargetDisagreement(t *testing.T) {
	srv := newFakeCoreServer(t)
	allowedDir := t.TempDir()
	outsideDir := t.TempDir()
	// Local path inside allowedDir exists locally, but remote symlink resolves outside!
	remoteEscapedPath := filepath.Join(allowedDir, "escape-link")
	// Remote-only path does NOT exist on relay's local FS, but remote target confirms it is inside roots.
	remoteValidPath := "/remote-only/project"

	srv.terminals["t1"] = Terminal{Address: "t1", Cwd: allowedDir, State: "live", CreatedMS: 1}
	srv.terminals["t2"] = Terminal{Address: "t2", Cwd: outsideDir, State: "live", CreatedMS: 2}
	srv.terminals["rohan/t3"] = Terminal{Address: "rohan/t3", Cwd: remoteValidPath, State: "live", CreatedMS: 3}
	srv.terminals["rohan/t4"] = Terminal{Address: "rohan/t4", Cwd: remoteEscapedPath, State: "live", CreatedMS: 4}
	srv.terminals["unmapped/t5"] = Terminal{Address: "unmapped/t5", Cwd: allowedDir, State: "live", CreatedMS: 5}

	var allowRemoteValid atomic.Bool
	allowRemoteValid.Store(true)

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{
		ID:             "local",
		Client:         cli,
		AllowedRoots:   []string{allowedDir},
		MachineHostMap: map[string]string{"rohan": "user@rohan"},
		RemoteRootChecker: func(_ context.Context, host, path string, _ []string) bool {
			return host == "user@rohan" && path == remoteValidPath && allowRemoteValid.Load()
		},
	})
	inst.applySnapshot(srv.hello, 1, []Terminal{
		srv.terminals["t1"],
		srv.terminals["t2"],
		srv.terminals["rohan/t3"],
		srv.terminals["rohan/t4"],
		srv.terminals["unmapped/t5"],
	})
	mgr := NewManager([]*Instance{inst})

	// Wait for background remote probe to confirm rohan/t3.
	waitUntil(t, 2*time.Second, func() bool {
		sessions, _, _ := mgr.Snapshot()
		for _, s := range sessions {
			if s.NativeAddress == "rohan/t3" {
				return s.Capabilities.Files && s.FileHost == "user@rohan"
			}
		}
		return false
	})

	byAddr := make(map[string]SessionView)
	sessions, _, _ := mgr.Snapshot()
	for _, s := range sessions {
		byAddr[s.NativeAddress] = s
	}

	if !byAddr["t1"].Capabilities.Files || byAddr["t1"].FileHost != "local" {
		t.Errorf("local in-root session should allow files/git: %+v", byAddr["t1"])
	}
	if byAddr["t2"].Capabilities.Files || byAddr["t2"].Capabilities.Git {
		t.Errorf("outside-root local session must disable files/git: %+v", byAddr["t2"])
	}
	if !byAddr["rohan/t3"].Capabilities.Files || byAddr["rohan/t3"].FileHost != "user@rohan" {
		t.Errorf("remote-verified session should allow files/git even when path absent locally: %+v", byAddr["rohan/t3"])
	}
	if byAddr["rohan/t4"].Capabilities.Files || byAddr["rohan/t4"].Capabilities.Git {
		t.Errorf("remote path rejected by target host must NOT be allowed just because local prefix matches: %+v", byAddr["rohan/t4"])
	}
	if byAddr["unmapped/t5"].Capabilities.Files || byAddr["unmapped/t5"].Capabilities.Git {
		t.Errorf("unmapped remote machine must disable files/git: %+v", byAddr["unmapped/t5"])
	}
	if _, _, err := mgr.RunTerminal(context.Background(), "local", RunParams{Argv: []string{"sh"}, Cwd: outsideDir}); err == nil {
		t.Error("RunTerminal with local cwd outside approved roots must fail")
	}
	if _, _, err := mgr.RunTerminal(context.Background(), "local", RunParams{Argv: []string{"sh"}, On: "rohan", Cwd: remoteEscapedPath}); err == nil {
		t.Error("RunTerminal on remote machine must fail when remote target rejects cwd")
	}
	if _, _, err := mgr.RunTerminal(context.Background(), "local", RunParams{Argv: []string{"sh"}, On: "unmapped", Cwd: allowedDir}); err == nil {
		t.Error("RunTerminal on unmapped remote machine must fail when roots are configured")
	}

	// Dynamic target change: once remote symlink retargets outside roots, an
	// immediate RunTerminal MUST fail without reusing any cached positive verdict.
	if _, _, err := mgr.RunTerminal(context.Background(), "local", RunParams{Argv: []string{"sh"}, On: "rohan", Cwd: remoteValidPath}); err != nil {
		t.Fatalf("initial RunTerminal on valid remote path err = %v", err)
	}
	allowRemoteValid.Store(false)
	if _, _, err := mgr.RunTerminal(context.Background(), "local", RunParams{Argv: []string{"sh"}, On: "rohan", Cwd: remoteValidPath}); err == nil {
		t.Fatal("RunTerminal reused stale positive verdict after remote root resolution changed")
	}

	// ScopedCwdRoots must pair authorized session CWDs with configured approved roots.
	scoped := mgr.ScopedCwdRoots("user@rohan")
	if len(scoped) != 1 || scoped[0].Path != remoteValidPath || len(scoped[0].ApprovedRoots) != 1 || scoped[0].ApprovedRoots[0] != allowedDir {
		t.Fatalf("ScopedCwdRoots(user@rohan) = %+v, want path=%q approved=[%q]", scoped, remoteValidPath, allowedDir)
	}
}

func TestManagerNonBlockingRemoteCheck_HealthyInstancePublishes(t *testing.T) {
	slowSrv := newFakeCoreServer(t)
	slowSrv.terminals["rohan/t1"] = Terminal{Address: "rohan/t1", Cwd: "/remote/slow", State: "live", CreatedMS: 10}
	healthySrv := newFakeCoreServer(t)
	healthySrv.terminals["t2"] = Terminal{Address: "t2", Cwd: "/tmp", State: "live", CreatedMS: 20}

	releaseSlow := make(chan struct{})
	defer close(releaseSlow)
	probeStarted := make(chan struct{}, 1)

	slowInst := NewInstance(InstanceOptions{
		ID:             "slow",
		Client:         NewClient(NewUnixTransport(slowSrv.sockPath)),
		AllowedRoots:   []string{"/remote"},
		MachineHostMap: map[string]string{"rohan": "user@rohan"},
		RemoteRootChecker: func(ctx context.Context, _, _ string, _ []string) bool {
			select {
			case probeStarted <- struct{}{}:
			default:
			}
			select {
			case <-releaseSlow:
				return true
			case <-ctx.Done():
				return false
			}
		},
	})
	healthyInst := NewInstance(InstanceOptions{
		ID:     "healthy",
		Client: NewClient(NewUnixTransport(healthySrv.sockPath)),
	})
	mgr := NewManager([]*Instance{slowInst, healthyInst})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	// Healthy instance MUST become ready and publish its session immediately,
	// while the slow instance's remote root check is still blocked.
	start := time.Now()
	waitUntil(t, 1*time.Second, func() bool {
		sessions, sources, _ := mgr.Snapshot()
		var gotHealthy, gotSlowUnverified bool
		for _, s := range sessions {
			if s.InstanceID == "healthy" && s.NativeAddress == "t2" {
				gotHealthy = true
			}
			if s.InstanceID == "slow" && s.NativeAddress == "rohan/t1" {
				gotSlowUnverified = !s.Capabilities.Files && !s.Capabilities.Git
			}
		}
		readyCount := 0
		for _, src := range sources {
			if src.Health == SourceReady {
				readyCount++
			}
		}
		return readyCount == 2 && gotHealthy && gotSlowUnverified
	})
	if elapsed := time.Since(start); elapsed > 1*time.Second {
		t.Fatalf("healthy snapshot was delayed by slow remote checker: %v", elapsed)
	}
	<-probeStarted

	// Live events on healthy instance must ALSO publish while slow checker is blocked.
	healthySrv.pushEvent(EventParams{
		Seq:      11,
		Type:     "title",
		Terminal: "t2",
		Data:     json.RawMessage(`{"title":"fast-update"}`),
	})
	waitUntil(t, 1*time.Second, func() bool {
		r, ok := mgr.Resolve(EncodeSessionID("healthy", "local", "t2"))
		return ok && r.View.Title == "fast-update"
	})
}

func TestInstanceEvents_RemoteMachineHerdrAppLayoutAndDocEvent(t *testing.T) {
	srv := newFakeCoreServer(t)
	srv.terminals["t1"] = Terminal{Address: "t1", Cwd: "/local", State: "live", CreatedMS: 100}
	srv.terminals["rohan/t7"] = Terminal{Address: "rohan/t7", Cwd: "/remote/proj", State: "live", CreatedMS: 101}
	srv.machines = []MachineView{{Name: "rohan", State: "connected"}}
	srv.docHerdrApp = json.RawMessage(`{
		"spaces": [{
			"id": "sp-local",
			"name": "Local Space",
			"tabs": [{
				"id": "tb-local",
				"name": "Local Tab",
				"root": {"id": "b1", "type": "block", "content": {"terminal": "t1"}}
			}]
		}]
	}`)
	srv.docHerdrAppByMachine = map[string]json.RawMessage{
		"rohan": json.RawMessage(`{
			"spaces": [{
				"id": "sp-rohan",
				"name": "Rohan Space",
				"tabs": [{
					"id": "tb-rohan",
					"name": "Rohan Tab",
					"root": {
						"id": "r1",
						"type": "row",
						"children": [{"id": "b7", "type": "block", "content": {"terminal": "t7"}}]
					}
				}]
			}]
		}`),
	}

	inst := NewInstance(InstanceOptions{
		ID:     "local",
		Client: NewClient(NewUnixTransport(srv.sockPath)),
	})
	mgr := NewManager([]*Instance{inst})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	waitUntil(t, 2*time.Second, func() bool {
		rLocal, okL := mgr.Resolve(EncodeSessionID("local", "local", "t1"))
		rRemote, okR := mgr.Resolve(EncodeSessionID("local", "rohan", "t7"))
		return okL && okR &&
			rLocal.View.SpaceLabel == "Local Space" &&
			rRemote.View.SpaceLabel == "Rohan Space" &&
			rRemote.View.TabLabel == "Rohan Tab"
	})

	// Update ONLY rohan's layout via Core 0.1.21 `doc` event carrying `machine: "rohan"`.
	srv.mu.Lock()
	srv.docHerdrAppByMachine["rohan"] = json.RawMessage(`{
		"spaces": [{
			"id": "sp-rohan",
			"name": "Rohan Renamed",
			"tabs": [{
				"id": "tb-rohan",
				"name": "Rohan Tab 2",
				"root": {"id": "b7", "type": "block", "content": {"terminal": "t7"}}
			}]
		}]
	}`)
	srv.mu.Unlock()
	srv.pushEvent(EventParams{
		Seq:     11,
		Type:    "doc",
		Machine: "rohan",
		Data:    json.RawMessage(`{"name":"herdr-app","version":2}`),
	})

	waitUntil(t, 2*time.Second, func() bool {
		rLocal, okL := mgr.Resolve(EncodeSessionID("local", "local", "t1"))
		rRemote, okR := mgr.Resolve(EncodeSessionID("local", "rohan", "t7"))
		return okL && okR &&
			rLocal.View.SpaceLabel == "Local Space" &&
			rRemote.View.SpaceLabel == "Rohan Renamed" &&
			rRemote.View.TabLabel == "Rohan Tab 2"
	})
}

func TestPathWithinAllowedRootsEvalStrict(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(t.TempDir(), "linkdir")
	if err := os.Symlink(root, linkDir); err != nil {
		t.Fatal(err)
	}
	roots := []string{root}

	// Ordinary existing directory inside the root.
	if !pathWithinAllowedRoots(sub, roots) {
		t.Fatal("existing dir inside root rejected")
	}
	// A link to an existing directory resolves inside when the link is the root.
	if !pathWithinAllowedRoots(filepath.Join(linkDir, "sub"), []string{linkDir}) {
		t.Fatal("link to existing directory should resolve inside its root")
	}
	// Prefix sibling ("/tmp/roots" vs "/tmp/roots-sibling") must not match.
	if pathWithinAllowedRoots(filepath.Join(root+"-sibling", "x"), roots) {
		t.Fatal("prefix sibling must stay outside the root")
	}
	// Missing descendant under an ordinary existing dir resolves via its ancestor.
	if !pathWithinAllowedRoots(filepath.Join(sub, "missing", "leaf.txt"), roots) {
		t.Fatal("missing descendant under an existing dir should resolve inside")
	}
	// A dangling symlink inside the root fails closed.
	if err := os.Symlink(filepath.Join(root, "no-such-target"), filepath.Join(root, "dangling")); err != nil {
		t.Fatal(err)
	}
	if pathWithinAllowedRoots(filepath.Join(root, "dangling"), roots) {
		t.Fatal("dangling symlink must fail closed")
	}
	// A child beneath a dangling symlink fails closed as well.
	if pathWithinAllowedRoots(filepath.Join(root, "dangling", "child"), roots) {
		t.Fatal("descendant of a dangling symlink must fail closed")
	}
}

func TestLostEventClearsStatusAndRecoversShell(t *testing.T) {
	inst := NewInstance(InstanceOptions{ID: "local"})
	statusMS := uint64(1234)
	inst.mu.Lock()
	inst.terminals["t1"] = Terminal{
		Address:  "t1",
		Cwd:      "/base/dir",
		State:    "live",
		Keep:     true,
		Status:   &Status{State: "blocked", Kind: "permission"},
		StatusMS: &statusMS,
	}
	inst.mu.Unlock()

	if !inst.handleEvent(context.Background(), EventParams{
		Seq:      1,
		Type:     "lost",
		Terminal: "t1",
		Data:     json.RawMessage(`{"reason":"program exited","exit_code":0}`),
	}) {
		t.Fatal("lost event not applied")
	}
	inst.mu.RLock()
	term := inst.terminals["t1"]
	inst.mu.RUnlock()
	if term.Status != nil || term.StatusMS != nil {
		t.Fatalf("status not cleared by lost event: status=%+v status_ms=%v", term.Status, term.StatusMS)
	}
	if got := DeriveAgentState(term); got != "recovered_shell" {
		t.Fatalf("DeriveAgentState = %q, want recovered_shell", got)
	}
}

func TestRemoteRootProbeEvictsExpiredEntryAndNotifiesOnSuccess(t *testing.T) {
	release := make(chan struct{})
	inst := NewInstance(InstanceOptions{
		ID:           "local",
		AllowedRoots: []string{"/srv"},
		RemoteRootChecker: func(ctx context.Context, _, _ string, _ []string) bool {
			select {
			case <-release:
				return true
			case <-ctx.Done():
				return false
			}
		},
	})
	notified := make(chan struct{}, 4)
	inst.SetOnChange(func() { notified <- struct{}{} })

	key := "user@rohan\x00/srv/app"
	inst.remoteMu.Lock()
	inst.remoteAuth[key] = remoteAuthEntry{ok: true, expiresAt: time.Now().Add(-time.Second)}
	inst.remoteMu.Unlock()

	// An expired positive verdict fails closed and launches a fresh probe.
	if inst.checkRemoteRootNonBlocking("user@rohan", "/srv/app") {
		t.Fatal("expired entry must fail closed")
	}
	close(release)
	select {
	case <-notified:
	case <-time.After(5 * time.Second):
		t.Fatal("probe completion did not notify")
	}
	if !inst.checkRemoteRootNonBlocking("user@rohan", "/srv/app") {
		t.Fatal("fresh true verdict not cached")
	}
}

func TestManagerGetWithRev_RebuildsRoutesOnConcurrentEvent(t *testing.T) {
	srv := newFakeCoreServer(t)
	srv.terminals["t1"] = Terminal{Address: "t1", Cwd: "/tmp", State: "live", Title: "old", CreatedMS: 100}
	srv.onGetStart = make(chan struct{}, 1)
	srv.onGetResume = make(chan struct{})

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{ID: "local", Client: cli})
	mgr := NewManager([]*Instance{inst})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	sid := EncodeSessionID("local", "local", "t1")
	waitUntil(t, 2*time.Second, func() bool {
		r, ok := mgr.Resolve(sid)
		return ok && r.View.Title == "old"
	})

	type getRes struct {
		view SessionView
		rev  uint64
		err  error
	}
	getDone := make(chan getRes, 1)
	go func() {
		v, rev, err := mgr.GetWithRev(ctx, sid)
		getDone <- getRes{view: v, rev: rev, err: err}
	}()
	<-srv.onGetStart

	// A subscription event applied while terminal.get is in flight wins over
	// the stale RPC response; GetWithRev must still rebuild routes so the
	// returned view reflects the event, not the pre-RPC snapshot.
	if !inst.handleEvent(ctx, EventParams{Seq: 42, Type: "title", Terminal: "t1", Data: json.RawMessage(`"renamed"`)}) {
		t.Fatal("handleEvent did not apply title event")
	}
	if r, _ := mgr.Resolve(sid); r.View.Title != "old" {
		t.Fatalf("route view changed before terminal.get landed: %+v", r.View)
	}

	close(srv.onGetResume)
	gr := <-getDone
	if gr.err != nil {
		t.Fatalf("GetWithRev: %v", gr.err)
	}
	if gr.view.Title != "renamed" {
		t.Fatalf("view.Title = %q, want renamed (event state, not stale RPC)", gr.view.Title)
	}
	if r, ok := mgr.Resolve(sid); !ok || r.View.Title != "renamed" {
		t.Fatalf("route not rebuilt after concurrent event: %+v", r.View)
	}
}

func TestInstanceNoDocGet_MachinesPopulatedWithoutDocRequests(t *testing.T) {
	srv := newFakeCoreServer(t)
	srv.mu.Lock()
	srv.hello.Methods = append([]string{"hello"}, RequiredMethods...)
	srv.machines = []MachineView{{Name: "box1", State: "connected"}, {Name: "box2", State: "disconnected"}}
	srv.mu.Unlock()

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{ID: "local", Client: cli})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go inst.Run(ctx)

	waitUntil(t, 3*time.Second, func() bool {
		st := inst.Status()
		if st.Health != SourceReady {
			return false
		}
		for _, mv := range st.Machines {
			if mv.Name == "box1" {
				return true
			}
		}
		return false
	})
	if got := srv.docGetCount.Load(); got != 0 {
		t.Fatalf("doc.get called %d times on a Core without doc.get, want 0", got)
	}
}

func TestInstanceMissedErrorGoesOfflineAndResubscribes(t *testing.T) {
	srv := newFakeCoreServer(t)
	srv.terminals["t1"] = Terminal{Address: "t1", Cwd: "/tmp", State: "live", CreatedMS: 100}

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{
		ID:             "local",
		Client:         cli,
		InitialBackoff: 20 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
	})
	var sawOffline atomic.Bool
	inst.SetOnChange(func() {
		if inst.Status().Health == SourceOffline {
			sawOffline.Store(true)
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go inst.Run(ctx)

	waitUntil(t, 2*time.Second, func() bool {
		return inst.Status().Health == SourceReady
	})
	docsBefore := srv.docGetCount.Load()

	// A malformed missed notification must tear down the subscription
	// (offline) rather than continuing deltas on a torn baseline.
	srv.pushNotification("missed", "not-an-object")
	waitUntil(t, 3*time.Second, func() bool {
		return sawOffline.Load() && inst.Status().Health == SourceReady &&
			srv.docGetCount.Load() > docsBefore
	})
}

func TestLabelsEvent_ExplicitNullClearsLabels(t *testing.T) {
	inst := NewInstance(InstanceOptions{ID: "local"})
	inst.mu.Lock()
	inst.terminals["t1"] = Terminal{Address: "t1", Labels: map[string]string{"k": "v"}}
	inst.mu.Unlock()

	if !inst.handleEvent(context.Background(), EventParams{
		Seq:      5,
		Type:     "labels",
		Terminal: "t1",
		Data:     json.RawMessage(`{"labels":null}`),
	}) {
		t.Fatal("labels null event not applied")
	}
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	if inst.terminals["t1"].Labels != nil {
		t.Fatalf("labels = %v, want nil after explicit null", inst.terminals["t1"].Labels)
	}
}

func TestCoreSessionBranch_EnrichesAuthorizedLocalGitRepoAndSkipsUnauthorized(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	srv := newFakeCoreServer(t)
	allowedRepo := filepath.Join(t.TempDir(), "allowed-repo")
	outsideRepo := filepath.Join(t.TempDir(), "outside-repo")
	for _, tc := range []struct {
		dir    string
		branch string
	}{
		{allowedRepo, "feat/core-branch"},
		{outsideRepo, "secret-branch"},
	} {
		if err := os.MkdirAll(tc.dir, 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("git", "init", "-q", "-b", tc.branch, tc.dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v (%s)", tc.dir, err, out)
		}
	}

	srv.terminals["t1"] = Terminal{Address: "t1", Cwd: allowedRepo, State: "live", CreatedMS: 10}
	srv.terminals["t2"] = Terminal{Address: "t2", Cwd: outsideRepo, State: "live", CreatedMS: 20}

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{
		ID:           "local",
		Client:       cli,
		AllowedRoots: []string{allowedRepo},
	})
	mgr := NewManager([]*Instance{inst})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	waitUntil(t, 3*time.Second, func() bool {
		sessions, _, _ := mgr.Snapshot()
		for _, s := range sessions {
			if s.NativeAddress == "t1" && s.Branch == "feat/core-branch" {
				return true
			}
		}
		return false
	})

	sessions, _, _ := mgr.Snapshot()
	byAddr := make(map[string]SessionView, len(sessions))
	for _, s := range sessions {
		byAddr[s.NativeAddress] = s
	}
	if byAddr["t1"].Branch != "feat/core-branch" {
		t.Fatalf("t1 branch = %q, want feat/core-branch", byAddr["t1"].Branch)
	}
	if byAddr["t2"].Branch != "" {
		t.Fatalf("unauthorized t2 branch = %q, want empty", byAddr["t2"].Branch)
	}
}

func TestCoreSessionBranch_RefreshesExpiredEntryWithoutFlicker(t *testing.T) {
	release := make(chan struct{})
	var current atomic.Value
	current.Store("feat/next")

	inst := NewInstance(InstanceOptions{
		ID: "local",
		BranchResolver: func(ctx context.Context, host, cwd string) string {
			if host != "local" || cwd != "/srv/repo" {
				return ""
			}
			select {
			case <-release:
				return current.Load().(string)
			case <-ctx.Done():
				return ""
			}
		},
	})
	notified := make(chan struct{}, 4)
	inst.SetOnChange(func() { notified <- struct{}{} })

	key := "local\x00/srv/repo"
	inst.branchMu.Lock()
	inst.branchCache[key] = branchCacheEntry{branch: "main", expiresAt: time.Now().Add(-time.Second)}
	inst.branchMu.Unlock()

	// While refresh is in flight, the last known branch stays visible (no flicker).
	if got := inst.lookupBranchNonBlocking("local", "/srv/repo"); got != "main" {
		t.Fatalf("stale branch during refresh = %q, want main", got)
	}
	close(release)

	select {
	case <-notified:
	case <-time.After(3 * time.Second):
		t.Fatal("branch change did not trigger notification")
	}
	if got := inst.lookupBranchNonBlocking("local", "/srv/repo"); got != "feat/next" {
		t.Fatalf("refreshed branch = %q, want feat/next", got)
	}
}

func TestScanAndClassifyGitStatusPorcelainV2(t *testing.T) {
	tests := []struct {
		name   string
		stdout string
		stderr string
		err    error
		want   GitInfo
	}{
		{
			name:   "clean branch",
			stdout: "# branch.oid 123456\n# branch.head main\n# branch.upstream origin/main\n",
			want:   GitInfo{Branch: "main", State: GitStateClean},
		},
		{
			name:   "dirty tracked",
			stdout: "# branch.oid 123456\n# branch.head feat/git\n1 .M N... 100644 100644 100644 abc def main.go\n",
			want:   GitInfo{Branch: "feat/git", State: GitStateDirty},
		},
		{
			name:   "dirty untracked on initial branch",
			stdout: "# branch.oid (initial)\n# branch.head main\n? notes.txt\n",
			want:   GitInfo{Branch: "main", State: GitStateDirty},
		},
		{
			name:   "detached head clean",
			stdout: "# branch.oid 123456\n# branch.head (detached)\n",
			want:   GitInfo{Branch: "", State: GitStateClean},
		},
		{
			name:   "detached head dirty",
			stdout: "# branch.oid 123456\n# branch.head (detached)\n? dirty.txt\n",
			want:   GitInfo{Branch: "", State: GitStateDirty},
		},
		{
			name:   "not a git repository",
			stderr: "fatal: not a git repository (or any of the parent directories): .git\n",
			err:    errors.New("exit status 128"),
			want:   GitInfo{State: GitStateNonGit},
		},
		{
			name:   "bare repo",
			stderr: "fatal: this operation must be run in a work tree\n",
			err:    errors.New("exit status 128"),
			want:   GitInfo{State: GitStateNonGit},
		},
		{
			name:   "generic error",
			stderr: "fatal: detected dubious ownership in repository\n",
			err:    errors.New("exit status 128"),
			want:   GitInfo{State: GitStateUnknown},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			branch, dirty := scanGitStatusPorcelainV2(strings.NewReader(tc.stdout))
			got := classifyGitStatusResult(branch, dirty, tc.stderr, tc.err)
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestCoreSessionGitState_TracksDirtyCleanNonGitAndInvalidation(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git binary not available")
	}
	srv := newFakeCoreServer(t)
	root := t.TempDir()
	cleanRepo := filepath.Join(root, "clean-repo")
	dirtyRepo := filepath.Join(root, "dirty-repo")
	plainDir := filepath.Join(root, "plain-dir")
	outsideRepo := filepath.Join(t.TempDir(), "outside-repo")

	for _, dir := range []string{cleanRepo, dirtyRepo, plainDir, outsideRepo} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, repo := range []string{cleanRepo, dirtyRepo, outsideRepo} {
		if out, err := exec.Command("git", "init", "-q", "-b", "main", repo).CombinedOutput(); err != nil {
			t.Fatalf("git init %s: %v (%s)", repo, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dirtyRepo, "untracked.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outsideRepo, "secret.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srv.terminals["t-clean"] = Terminal{Address: "t-clean", Cwd: cleanRepo, State: "live", CreatedMS: 10}
	srv.terminals["t-dirty"] = Terminal{Address: "t-dirty", Cwd: dirtyRepo, State: "live", CreatedMS: 20}
	srv.terminals["t-plain"] = Terminal{Address: "t-plain", Cwd: plainDir, State: "live", CreatedMS: 30}
	srv.terminals["t-unauth"] = Terminal{Address: "t-unauth", Cwd: outsideRepo, State: "live", CreatedMS: 40}

	cli := NewClient(NewUnixTransport(srv.sockPath))
	inst := NewInstance(InstanceOptions{
		ID:           "local",
		Client:       cli,
		AllowedRoots: []string{root},
	})
	mgr := NewManager([]*Instance{inst})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go mgr.Run(ctx)

	snapshotByAddr := func() map[string]SessionView {
		sessions, _, _ := mgr.Snapshot()
		m := make(map[string]SessionView, len(sessions))
		for _, s := range sessions {
			m[s.NativeAddress] = s
		}
		return m
	}

	waitUntil(t, 5*time.Second, func() bool {
		m := snapshotByAddr()
		return m["t-clean"].GitState == GitStateClean &&
			m["t-dirty"].GitState == GitStateDirty &&
			m["t-plain"].GitState == GitStateNonGit
	})

	m := snapshotByAddr()
	if m["t-clean"].Branch != "main" || m["t-clean"].GitState != GitStateClean {
		t.Fatalf("t-clean = (%q, %q), want (main, clean)", m["t-clean"].Branch, m["t-clean"].GitState)
	}
	if m["t-dirty"].Branch != "main" || m["t-dirty"].GitState != GitStateDirty {
		t.Fatalf("t-dirty = (%q, %q), want (main, dirty)", m["t-dirty"].Branch, m["t-dirty"].GitState)
	}
	if m["t-plain"].Branch != "" || m["t-plain"].GitState != GitStateNonGit {
		t.Fatalf("t-plain = (%q, %q), want ('', non_git)", m["t-plain"].Branch, m["t-plain"].GitState)
	}
	if m["t-unauth"].GitState != "" || m["t-unauth"].Branch != "" {
		t.Fatalf("unauthorized t-unauth = (%q, %q), want empty", m["t-unauth"].Branch, m["t-unauth"].GitState)
	}

	// Dirty the clean repo and trigger git-write invalidation: it must refresh immediately without waiting for TTL.
	if err := os.WriteFile(filepath.Join(cleanRepo, "new.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mgr.InvalidateGitPath("local", filepath.Join(cleanRepo, "subdir"))

	waitUntil(t, 5*time.Second, func() bool {
		return snapshotByAddr()["t-clean"].GitState == GitStateDirty
	})
}

func TestCoreSessionGitInvalidation_ReprobesWhenInFlight(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32

	inst := NewInstance(InstanceOptions{
		ID:     "local",
		Client: NewClient(NewUnixTransport("/nonexistent.sock")),
		GitResolver: func(ctx context.Context, host, cwd string) GitInfo {
			n := calls.Add(1)
			if n == 1 {
				close(firstStarted)
				select {
				case <-releaseFirst:
				case <-ctx.Done():
				}
				return GitInfo{Branch: "main", State: GitStateDirty}
			}
			return GitInfo{Branch: "main", State: GitStateClean}
		},
	})
	notified := make(chan struct{}, 4)
	inst.SetOnChange(func() { notified <- struct{}{} })

	// Seed a terminal so scheduleBranchRefreshes knows about it if needed.
	inst.mu.Lock()
	inst.terminals["t1"] = Terminal{Address: "t1", Cwd: "/srv/repo", State: "live"}
	inst.mu.Unlock()

	// Kick off first probe (blocks on releaseFirst).
	_ = inst.lookupGitNonBlocking("local", "/srv/repo")
	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first probe did not start")
	}

	// Invalidate while first probe is still in flight; then allow first probe to return stale "dirty".
	inst.InvalidateGitPath("local", "/srv/repo")
	close(releaseFirst)

	select {
	case <-notified:
	case <-time.After(3 * time.Second):
		t.Fatal("re-probe did not trigger notification")
	}

	got := inst.lookupGitNonBlocking("local", "/srv/repo")
	if got.State != GitStateClean {
		t.Fatalf("git state after in-flight invalidation = %q, want %q (calls=%d)", got.State, GitStateClean, calls.Load())
	}
	if calls.Load() != 2 {
		t.Fatalf("git resolver calls = %d, want 2", calls.Load())
	}
}

func TestCoreSessionMarkRead_PersistsAndClearsOnNextActivity(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "core_read_state.json")
	ms1 := uint64(1000)
	ms2 := uint64(2000)
	sid := EncodeSessionID("local", "local", "t1")

	makeMgr := func(term Terminal) (*Instance, *Manager) {
		inst := NewInstance(InstanceOptions{
			ID:     "local",
			Client: NewClient(NewUnixTransport("/nonexistent.sock")),
		})
		inst.mu.Lock()
		inst.applyTerminalsLocked(1, []Terminal{term})
		inst.mu.Unlock()
		mgr := NewManager([]*Instance{inst})
		mgr.SetStatePath(statePath)
		return inst, mgr
	}

	// 1. Working session cannot be marked read.
	_, mgr1 := makeMgr(Terminal{
		Address:  "t1",
		State:    "live",
		Turn:     3,
		StatusMS: &ms1,
		Status:   &Status{State: "working", App: "antigravity"},
	})
	if mgr1.MarkRead(sid) {
		t.Fatal("MarkRead accepted working session")
	}

	// 2. Done session marks read -> projects "idle" while preserving raw_status.app.
	inst2, mgr2 := makeMgr(Terminal{
		Address:  "t1",
		State:    "live",
		Turn:     3,
		StatusMS: &ms1,
		Status:   &Status{State: "done", App: "antigravity"},
	})
	if !mgr2.MarkRead(sid) {
		t.Fatal("MarkRead rejected done session")
	}
	sessions, _, _ := mgr2.Snapshot()
	if len(sessions) != 1 || sessions[0].AgentState != "idle" {
		t.Fatalf("after MarkRead: agent_state = %q, want idle", sessions[0].AgentState)
	}
	if sessions[0].RawStatus == nil || sessions[0].RawStatus.App != "antigravity" {
		t.Fatalf("raw_status.app lost after MarkRead: %+v", sessions[0].RawStatus)
	}
	// Duplicate MarkRead while already idle returns false.
	if mgr2.MarkRead(sid) {
		t.Fatal("duplicate MarkRead while already idle should return false")
	}

	// 3. Reloading persisted state into a fresh Manager keeps the same done turn idle.
	inst3 := NewInstance(InstanceOptions{
		ID:     "local",
		Client: NewClient(NewUnixTransport("/nonexistent.sock")),
	})
	mgr3 := NewManager([]*Instance{inst3})
	mgr3.SetStatePath(statePath)
	inst3.mu.Lock()
	inst3.applyTerminalsLocked(2, []Terminal{{
		Address:  "t1",
		State:    "live",
		Turn:     3,
		StatusMS: &ms1,
		Status:   &Status{State: "done", App: "antigravity"},
	}})
	inst3.mu.Unlock()
	sessions, _, _ = mgr3.Snapshot()
	if len(sessions) != 1 || sessions[0].AgentState != "idle" {
		t.Fatalf("reloaded manager agent_state = %q, want idle", sessions[0].AgentState)
	}

	// 4. Newer turn (or working -> done cycle) clears readDone and lights up "done" again.
	inst2.handleEvent(context.Background(), EventParams{
		Seq:      2,
		Type:     "status",
		Terminal: "t1",
		Data:     json.RawMessage(`{"status":{"state":"working","app":"antigravity"},"turn":4}`),
	})
	inst2.handleEvent(context.Background(), EventParams{
		Seq:      3,
		Type:     "status",
		Terminal: "t1",
		Data:     json.RawMessage(`{"status":{"state":"done","app":"antigravity"},"turn":4,"status_ms":2000}`),
	})
	sessions, _, _ = mgr2.Snapshot()
	if sessions[0].AgentState != "done" {
		t.Fatalf("after next turn done: agent_state = %q, want done", sessions[0].AgentState)
	}

	// 5. Even without an intermediate working event, a newer turn or status_ms on reconnect clears stale readDone.
	_ = ms2
	inst4 := NewInstance(InstanceOptions{
		ID:     "local",
		Client: NewClient(NewUnixTransport("/nonexistent.sock")),
	})
	mgr4 := NewManager([]*Instance{inst4})
	mgr4.SetStatePath(statePath)
	inst4.mu.Lock()
	inst4.applyTerminalsLocked(4, []Terminal{{
		Address:  "t1",
		State:    "live",
		Turn:     3,
		StatusMS: &ms2,
		Status:   &Status{State: "done", App: "antigravity"},
	}})
	inst4.mu.Unlock()
	sessions, _, _ = mgr4.Snapshot()
	if sessions[0].AgentState != "done" {
		t.Fatalf("newer status_ms on reload agent_state = %q, want done", sessions[0].AgentState)
	}
}
