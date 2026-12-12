package coreclient

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

func TestCoreSpaces_AutoCreatesByCwdWhenNoAppAndSupportsCRUD(t *testing.T) {
	srv := newFakeCoreServer(t)
	srv.hello.Methods = append(srv.hello.Methods, "doc.set", "terminal.label")
	srv.terminals["t1"] = Terminal{
		Address:   "t1",
		Cwd:       "/srv/alpha",
		State:     "live",
		CreatedMS: 100,
	}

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

	// 1. Without herdr-app, live terminal t1 in /srv/alpha auto-creates a herdrem Space "alpha".
	waitUntil(t, 2*time.Second, func() bool {
		sessions, sources, spaces := mgr.Snapshot()
		return len(sources) == 1 &&
			sources[0].CanManageSpaces &&
			sources[0].CanLabel &&
			len(spaces) == 1 &&
			spaces[0].Label == "alpha" &&
			spaces[0].Source == SpaceSourceHerdrem &&
			len(sessions) == 1 &&
			sessions[0].SpaceID == spaces[0].ID &&
			sessions[0].SpaceSource == SpaceSourceHerdrem
	})
	_, _, spaces := mgr.Snapshot()
	alphaID := spaces[0].ID

	// 2. Create a second Space (with CAS conflict retry exercised once).
	srv.mu.Lock()
	srv.docSetConflictOnce = true
	srv.mu.Unlock()
	beta, _, err := mgr.CreateSpace(ctx, "local", "local", "Beta Project", "/srv/beta")
	if err != nil {
		t.Fatalf("CreateSpace(Beta) err = %v", err)
	}
	if beta.Source != SpaceSourceHerdrem || beta.Label != "Beta Project" || beta.Cwd != "/srv/beta" {
		t.Fatalf("created space = %+v", beta)
	}

	// 3. Rename alpha -> Alpha Core; t1 stays attributed and inherits new label.
	if _, err := mgr.RenameSpace(ctx, "local", "local", alphaID, "Alpha Core"); err != nil {
		t.Fatalf("RenameSpace err = %v", err)
	}
	sessions, _, spaces := mgr.Snapshot()
	if sessions[0].SpaceLabel != "Alpha Core" {
		t.Fatalf("session space_label = %q, want Alpha Core", sessions[0].SpaceLabel)
	}

	// 4. Deleting non-empty alpha fails with ErrSpaceNotEmpty.
	if _, err := mgr.DeleteSpace(ctx, "local", "local", alphaID); !errors.Is(err, ErrSpaceNotEmpty) {
		t.Fatalf("DeleteSpace(non-empty) err = %v, want ErrSpaceNotEmpty", err)
	}

	// 5. Move t1 into beta via terminal.label -> alpha becomes empty and can be deleted.
	if _, err := mgr.MoveSessionToSpace(ctx, EncodeSessionID("local", "local", "t1"), beta.ID); err != nil {
		t.Fatalf("MoveSessionToSpace err = %v", err)
	}
	sessions, _, _ = mgr.Snapshot()
	if sessions[0].SpaceID != beta.ID || sessions[0].SpaceLabel != "Beta Project" {
		t.Fatalf("moved session = (%q, %q), want (%q, Beta Project)", sessions[0].SpaceID, sessions[0].SpaceLabel, beta.ID)
	}

	// 6. Reorder beta ahead of alpha, then delete empty alpha.
	if _, err := mgr.ReorderSpace(ctx, "local", "local", beta.ID, 0); err != nil {
		t.Fatalf("ReorderSpace err = %v", err)
	}
	_, _, spaces = mgr.Snapshot()
	if len(spaces) != 2 || spaces[0].ID != beta.ID {
		t.Fatalf("reordered spaces = %+v, want beta first", spaces)
	}
	if _, err := mgr.DeleteSpace(ctx, "local", "local", alphaID); err != nil {
		t.Fatalf("DeleteSpace(empty) err = %v", err)
	}
	_, _, spaces = mgr.Snapshot()
	if len(spaces) != 1 || spaces[0].ID != beta.ID {
		t.Fatalf("after delete spaces = %+v, want only beta", spaces)
	}

	// 7. RunTerminal targeting a herdrem Space sets herdrem.space (NOT herdr.space) and inherits Space Cwd.
	view, note, _, err := mgr.RunTerminalWithRev(ctx, "local", RunParams{
		Argv:   []string{"sh"},
		Labels: map[string]string{"herdr.space": beta.ID},
	})
	if err != nil {
		t.Fatalf("RunTerminalWithRev(herdrem space) err = %v", err)
	}
	if note != "" {
		t.Fatalf("unexpected note = %q", note)
	}
	srv.mu.Lock()
	gotRun := srv.lastRun
	srv.mu.Unlock()
	if gotRun.Labels[HerdremSpaceLabel] != beta.ID || gotRun.Labels["herdr.space"] != "" {
		t.Fatalf("lastRun labels = %v, want herdrem.space=%q without herdr.space", gotRun.Labels, beta.ID)
	}
	if gotRun.Cwd != "/srv/beta" {
		t.Fatalf("lastRun cwd = %q, want inherited /srv/beta", gotRun.Cwd)
	}
	if view.SpaceID != beta.ID || view.SpaceSource != SpaceSourceHerdrem {
		t.Fatalf("launched view space = (%q, %q), want (%q, herdrem)", view.SpaceID, view.SpaceSource, beta.ID)
	}
}

func TestCoreSpaces_CoexistsWithHerdrAppAndProtectsAppSpacesReadOnly(t *testing.T) {
	srv := newFakeCoreServer(t)
	srv.hello.Methods = append(srv.hello.Methods, "doc.set", "terminal.label")
	srv.terminals["t1"] = Terminal{Address: "t1", Cwd: "/srv/app", State: "live", CreatedMS: 100}
	srv.terminals["t2"] = Terminal{Address: "t2", Cwd: "/srv/standalone", State: "live", CreatedMS: 101}
	srv.docHerdrApp = json.RawMessage(`{
		"spaces": [{
			"id": "sp-app",
			"name": "Desktop App Space",
			"tabs": [{
				"id": "tb1",
				"name": "Main",
				"root": {"id": "b1", "type": "block", "content": {"terminal": "t1"}}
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

	waitUntil(t, 2*time.Second, func() bool {
		_, _, spaces := mgr.Snapshot()
		return len(spaces) == 1 && spaces[0].ID == "sp-app" && spaces[0].Source == SpaceSourceApp
	})

	// Because herdr-app exists on local, t2 must NOT trigger auto-creation of herdrem-spaces,
	// and doc("herdr-app") must NEVER be overwritten.
	srv.mu.Lock()
	_, wroteApp := srv.docs["local\x00"+HerdrAppDocName]
	_, wroteManaged := srv.docs["local\x00"+HerdremSpacesDocName]
	srv.mu.Unlock()
	if wroteApp {
		t.Fatal("herdrem must NEVER write to doc(herdr-app)")
	}
	if wroteManaged {
		t.Fatal("should not auto-create herdrem-spaces when herdr-app spaces exist")
	}

	// Mutating herdr-app Space or moving an App-layout terminal must fail with ErrSpaceReadOnly.
	if _, err := mgr.RenameSpace(ctx, "local", "local", "sp-app", "Hacked"); !errors.Is(err, ErrSpaceReadOnly) {
		t.Fatalf("RenameSpace(app) err = %v, want ErrSpaceReadOnly", err)
	}
	if _, err := mgr.ReorderSpace(ctx, "local", "local", "sp-app", 0); !errors.Is(err, ErrSpaceReadOnly) {
		t.Fatalf("ReorderSpace(app) err = %v, want ErrSpaceReadOnly", err)
	}
	if _, err := mgr.DeleteSpace(ctx, "local", "local", "sp-app"); !errors.Is(err, ErrSpaceReadOnly) {
		t.Fatalf("DeleteSpace(app) err = %v, want ErrSpaceReadOnly", err)
	}

	// User can still explicitly create a herdrem Space alongside herdr-app without disturbing App.
	custom, _, err := mgr.CreateSpace(ctx, "local", "local", "Custom Herdrem", "/srv/standalone")
	if err != nil {
		t.Fatalf("CreateSpace alongside app err = %v", err)
	}
	if _, err := mgr.MoveSessionToSpace(ctx, EncodeSessionID("local", "local", "t1"), custom.ID); !errors.Is(err, ErrSpaceReadOnly) {
		t.Fatalf("MoveSessionToSpace(app-owned t1) err = %v, want ErrSpaceReadOnly", err)
	}
	// Standalone t2 CAN be moved into the custom herdrem Space.
	if _, err := mgr.MoveSessionToSpace(ctx, EncodeSessionID("local", "local", "t2"), custom.ID); err != nil {
		t.Fatalf("MoveSessionToSpace(t2) err = %v", err)
	}
	sessions, _, spaces := mgr.Snapshot()
	if len(spaces) != 2 {
		t.Fatalf("spaces len = %d, want 2 (1 app + 1 herdrem): %+v", len(spaces), spaces)
	}
	byAddr := map[string]SessionView{}
	for _, s := range sessions {
		byAddr[s.NativeAddress] = s
	}
	if byAddr["t1"].SpaceID != "sp-app" || byAddr["t1"].SpaceSource != SpaceSourceApp {
		t.Fatalf("t1 space = (%q, %q), want (sp-app, app)", byAddr["t1"].SpaceID, byAddr["t1"].SpaceSource)
	}
	if byAddr["t2"].SpaceID != custom.ID || byAddr["t2"].SpaceSource != SpaceSourceHerdrem {
		t.Fatalf("t2 space = (%q, %q), want (%q, herdrem)", byAddr["t2"].SpaceID, byAddr["t2"].SpaceSource, custom.ID)
	}
}
