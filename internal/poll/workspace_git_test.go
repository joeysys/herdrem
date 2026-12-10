package poll

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"herdrem/internal/herdr"
	"herdrem/internal/protocol"
)

func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

func TestProbeLocalWorkspaceGit_CleanDirtyNonGitSubdirLinkedAndFilterSafety(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("FD-pinned /proc/self/fd git status probe requires Linux")
	}
	ctx := context.Background()
	tmp := t.TempDir()

	// 1. Plain non-git directory outside any repo (use a temp root inside /tmp).
	plainDir := filepath.Join(tmp, "notes")
	if err := os.MkdirAll(plainDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Ensure tmp itself is not inside a git repo (true under /tmp).
	if res := probeLocalWorkspaceGit(ctx, plainDir, false, []string{plainDir}); res.state != wsGitStateNonGit {
		t.Fatalf("plain dir: got %+v, want non_git", res)
	}

	// 2. Real git repo with initial commit.
	repo := filepath.Join(tmp, "repo")
	webDir := filepath.Join(repo, "web")
	apiDir := filepath.Join(repo, "api")
	if err := os.MkdirAll(webDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(apiDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, repo, "add", ".")
	runTestGit(t, repo, "commit", "-q", "-m", "init")

	// Clean repo -> clean.
	if res := probeLocalWorkspaceGit(ctx, repo, false, []string{repo}); res.state != wsGitStateClean {
		t.Fatalf("clean repo: got %+v, want clean", res)
	}

	// Ignored file only -> still clean.
	if err := os.WriteFile(filepath.Join(repo, "tmp.ignored"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := probeLocalWorkspaceGit(ctx, repo, false, []string{repo}); res.state != wsGitStateClean {
		t.Fatalf("ignored file only: got %+v, want clean", res)
	}

	// Untracked non-ignored file in /repo/api -> dirty when /repo is authorized,
	// but unknown when ONLY /repo/web is authorized!
	if err := os.WriteFile(filepath.Join(apiDir, "new.txt"), []byte("untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := probeLocalWorkspaceGit(ctx, webDir, false, []string{webDir}); res.state != wsGitStateUnknown {
		t.Fatalf("subdir-only root must return unknown, got %+v", res)
	}
	if res := probeLocalWorkspaceGit(ctx, webDir, false, []string{webDir, repo}); res.state != wsGitStateDirty {
		t.Fatalf("full repo root authorized must detect dirty, got %+v", res)
	}

	// Bound checkout_path pointing to subdir (not real top-level) -> unknown.
	if res := probeLocalWorkspaceGit(ctx, webDir, true, []string{repo}); res.state != wsGitStateUnknown {
		t.Fatalf("bound subdir checkout_path must return unknown, got %+v", res)
	}

	// Stage and commit -> dirty (staged) -> clean (committed).
	runTestGit(t, repo, "add", "api/new.txt")
	if res := probeLocalWorkspaceGit(ctx, repo, true, []string{repo}); res.state != wsGitStateDirty {
		t.Fatalf("staged change must be dirty, got %+v", res)
	}
	runTestGit(t, repo, "commit", "-q", "-m", "add api/new.txt")
	if res := probeLocalWorkspaceGit(ctx, repo, true, []string{repo}); res.state != wsGitStateClean {
		t.Fatalf("after commit must be clean, got %+v", res)
	}

	// 3. Inside .git directory and bare repository -> non_git.
	if res := probeLocalWorkspaceGit(ctx, filepath.Join(repo, ".git"), false, []string{repo}); res.state != wsGitStateNonGit {
		t.Fatalf(".git dir must be non_git, got %+v", res)
	}
	bare := filepath.Join(tmp, "bare.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bare, "init", "--bare", "-q")
	if res := probeLocalWorkspaceGit(ctx, bare, false, []string{bare}); res.state != wsGitStateNonGit {
		t.Fatalf("bare repo must be non_git, got %+v", res)
	}

	// 4. Linked worktree isolation and gitdir/commondir authorization.
	wt := filepath.Join(tmp, "repo-wt")
	runTestGit(t, repo, "worktree", "add", "-q", "-b", "wt-branch", wt)
	// Dirty main repo, keep linked worktree clean.
	if err := os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("main dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Linked worktree without main repo root authorized -> commondir outside roots -> unknown.
	if res := probeLocalWorkspaceGit(ctx, wt, true, []string{wt}); res.state != wsGitStateUnknown {
		t.Fatalf("linked worktree with unauthorized commondir must return unknown, got %+v", res)
	}
	// With both authorized, linked worktree stays clean while main repo is dirty.
	if res := probeLocalWorkspaceGit(ctx, wt, true, []string{repo, wt}); res.state != wsGitStateClean {
		t.Fatalf("clean linked worktree with authorized commondir: got %+v, want clean", res)
	}
	if res := probeLocalWorkspaceGit(ctx, repo, true, []string{repo, wt}); res.state != wsGitStateDirty {
		t.Fatalf("dirty main repo: got %+v, want dirty", res)
	}

	// 5. Malicious repo filter config must NEVER execute during status probe.
	pwnFile := filepath.Join(tmp, "pwned-marker")
	runTestGit(t, wt, "config", "filter.evil.clean", "touch "+pwnFile)
	if err := os.WriteFile(filepath.Join(wt, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "trigger.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res := probeLocalWorkspaceGit(ctx, wt, true, []string{repo, wt})
	if res.state != wsGitStateDirty {
		t.Fatalf("expected dirty on wt with new files, got %+v", res)
	}
	if _, err := os.Stat(pwnFile); err == nil {
		t.Fatalf("security failure: repo filter.evil.clean executed!")
	}

	// 6. Remote POSIX sh script must obey the exact same rules when run via sh.
	runRemoteScript := func(start string, bound bool, roots []string) string {
		t.Helper()
		script := buildRemoteWorkspaceGitScript(start, bound, roots)
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		if err != nil {
			t.Fatalf("remote script failed: %v\n%s", err, out)
		}
		return string(out)
	}
	if got := runRemoteScript(plainDir, false, []string{plainDir}); got != "NON_GIT\n" {
		t.Fatalf("remote script plain dir: got %q, want NON_GIT", got)
	}
	if got := runRemoteScript(webDir, false, []string{webDir}); got != "UNKNOWN\n" {
		t.Fatalf("remote script subdir-only root: got %q, want UNKNOWN", got)
	}
	if got := runRemoteScript(repo, true, []string{repo}); got != "DIRTY "+repo+"\n" {
		t.Fatalf("remote script dirty repo: got %q, want DIRTY %s", got, repo)
	}
	if got := runRemoteScript(wt, true, []string{wt}); got != "UNKNOWN\n" {
		t.Fatalf("remote script linked wt without main root: got %q, want UNKNOWN", got)
	}
	if got := runRemoteScript(wt, true, []string{repo, wt}); got != "DIRTY "+wt+"\n" {
		t.Fatalf("remote script dirty linked wt: got %q, want DIRTY %s", got, wt)
	}
	if _, err := os.Stat(pwnFile); err == nil {
		t.Fatalf("security failure: remote script executed repo filter.evil.clean!")
	}
}

func TestWSGitManager_AggregationSharedCheckoutInvalidationAndPause(t *testing.T) {
	var mu sync.Mutex
	var published []protocol.AgentsSnapshot
	m := newWSGitManager([]string{"local", "build"}, func(snap protocol.AgentsSnapshot) {
		mu.Lock()
		published = append(published, snap)
		mu.Unlock()
	})
	defer m.stop()

	clock := time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	m.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return clock
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		clock = clock.Add(d)
		clockMu.Unlock()
	}
	m.setTiming(10*time.Second, 45*time.Second, 15*time.Second)

	var probeCount atomic.Int32
	var stateMu sync.Mutex
	repoState := map[string]string{
		"/repo":  wsGitStateDirty,
		"/repo2": wsGitStateDirty,
	}
	m.setProbeFunc(func(_ context.Context, host, startPath string, bound bool, _ []string) wsGitProbeOutcome {
		probeCount.Add(1)
		stateMu.Lock()
		defer stateMu.Unlock()
		if st, ok := repoState[startPath]; ok {
			return wsGitProbeOutcome{state: st, topReal: startPath}
		}
		return wsGitProbeOutcome{state: wsGitStateUnknown}
	})

	// Two workspaces sharing /repo, one on /repo2, one bound workspace missing checkout_path.
	panes := []herdr.Pane{
		{PaneID: "p1", Host: "local", WorkspaceID: "ws1", Cwd: "/repo", Status: "idle", Kind: "agent"},
		{PaneID: "p2", Host: "local", WorkspaceID: "ws1", Cwd: "/repo", Status: "working", Kind: "shell"},
		{PaneID: "p3", Host: "local", WorkspaceID: "ws2", Cwd: "/repo", Status: "idle", Kind: "agent"},
		{PaneID: "p4", Host: "local", WorkspaceID: "ws3", Cwd: "/repo2", Status: "idle", Kind: "agent"},
		{PaneID: "p5", Host: "local", WorkspaceID: "ws4", Cwd: "/repo", Status: "idle", Kind: "agent"},
	}
	bindings := map[string]map[string]wsGitBinding{
		"local": {
			"ws4": {hasWorktree: true, checkoutPath: ""}, // declared binding with missing checkout_path -> unknown
		},
	}

	// Initial poll with enrichOn=true, build still not ready.
	m.updateFromPoll(panes, map[string]bool{"local": true}, bindings, true, true)

	// Wait for background probes to finish (/repo probed once for ws1+ws2, /repo2 once for ws3).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := m.currentSnapshot()
		if snap.WorkspaceGit != nil {
			wsMap := map[string]string{}
			for _, w := range snap.WorkspaceGit.Workspaces {
				wsMap[w.Host+":"+w.WorkspaceID] = w.State
			}
			if wsMap["local:ws1"] == wsGitStateDirty &&
				wsMap["local:ws2"] == wsGitStateDirty &&
				wsMap["local:ws3"] == wsGitStateDirty &&
				wsMap["local:ws4"] == wsGitStateUnknown {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}

	snap := m.currentSnapshot()
	if snap.WorkspaceGit == nil || snap.WorkspaceGit.Rev < 2 {
		t.Fatalf("expected rev >= 2 after probe publish, got %+v", snap.WorkspaceGit)
	}
	if len(snap.WorkspaceGit.Hosts) != 2 || snap.WorkspaceGit.Hosts[0].Coverage != "ready" || snap.WorkspaceGit.Hosts[1].Coverage != wsGitStateUnknown {
		t.Fatalf("unexpected host coverage: %+v", snap.WorkspaceGit.Hosts)
	}
	if got := probeCount.Load(); got != 2 {
		t.Fatalf("expected /repo shared by ws1+ws2 to probe once (+ /repo2 once = 2 total), got %d", got)
	}

	// Component-safe write invalidation: /repo/web invalidates /repo (ws1+ws2), NOT /repo2 (ws3)!
	stateMu.Lock()
	repoState["/repo"] = wsGitStateClean
	stateMu.Unlock()
	m.invalidatePath("local", "/repo/web")

	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		wsMap := map[string]string{}
		for _, w := range m.currentSnapshot().WorkspaceGit.Workspaces {
			wsMap[w.Host+":"+w.WorkspaceID] = w.State
		}
		if wsMap["local:ws1"] == wsGitStateClean && wsMap["local:ws2"] == wsGitStateClean && wsMap["local:ws3"] == wsGitStateDirty {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	wsMap := map[string]string{}
	for _, w := range m.currentSnapshot().WorkspaceGit.Workspaces {
		wsMap[w.Host+":"+w.WorkspaceID] = w.State
	}
	if wsMap["local:ws1"] != wsGitStateClean || wsMap["local:ws2"] != wsGitStateClean || wsMap["local:ws3"] != wsGitStateDirty {
		t.Fatalf("expected /repo/web invalidation to refresh /repo only, got %+v", wsMap)
	}
	// /repo2 was NOT re-probed (total probes = 2 initial + 1 re-probe of /repo = 3).
	if got := probeCount.Load(); got != 3 {
		t.Fatalf("expected /repo2 not invalidated by /repo/web (3 total probes), got %d", got)
	}

	// Enrichment pause + hard TTL expiry: while paused no new probes start,
	// and past hardTTL old cached results are evicted to unknown on reconnect.
	m.updateFromPoll(panes, map[string]bool{"local": true}, bindings, false, false)
	advance(50 * time.Second) // > hardTTL (45s)
	m.updateFromPoll(panes, map[string]bool{"local": true}, bindings, false, false)
	if got := probeCount.Load(); got != 3 {
		t.Fatalf("paused manager must not run new probes, got %d", got)
	}
	wsMap = map[string]string{}
	for _, w := range m.currentSnapshot().WorkspaceGit.Workspaces {
		wsMap[w.Host+":"+w.WorkspaceID] = w.State
	}
	if wsMap["local:ws1"] != wsGitStateUnknown || wsMap["local:ws3"] != wsGitStateUnknown {
		t.Fatalf("past hardTTL must immediately expire cached states to unknown, got %+v", wsMap)
	}

	// Reconnect unpauses and re-probes immediately.
	m.onClientConnect()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		wsMap = map[string]string{}
		for _, w := range m.currentSnapshot().WorkspaceGit.Workspaces {
			wsMap[w.Host+":"+w.WorkspaceID] = w.State
		}
		if wsMap["local:ws1"] == wsGitStateClean && wsMap["local:ws3"] == wsGitStateDirty {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if wsMap["local:ws1"] != wsGitStateClean || wsMap["local:ws3"] != wsGitStateDirty {
		t.Fatalf("expected onClientConnect to re-probe and recover states, got %+v", wsMap)
	}

	// Host offline/failure clears host's cached results and sets coverage=unknown.
	m.updateFromPoll(panes, map[string]bool{"local": false}, nil, true, false)
	snap = m.currentSnapshot()
	if snap.WorkspaceGit.Hosts[0].Coverage != wsGitStateUnknown {
		t.Fatalf("offline host must report coverage=unknown, got %+v", snap.WorkspaceGit.Hosts[0])
	}
	for _, w := range snap.WorkspaceGit.Workspaces {
		if w.State != wsGitStateUnknown {
			t.Fatalf("offline host workspace must be unknown, got %+v", w)
		}
	}
}

func TestWSGitEmptySnapshotMarshalsNonNilSlices(t *testing.T) {
	cloned := cloneWSGitSummary(&protocol.WorkspaceGitSummary{
		Rev:        1,
		Hosts:      []protocol.WorkspaceGitHostCoverage{},
		Workspaces: []protocol.WorkspaceGitEntry{},
	})
	raw, err := json.Marshal(cloned)
	if err != nil {
		t.Fatalf("marshal cloned summary: %v", err)
	}
	s := string(raw)
	if !strings.Contains(s, `"hosts":[]`) || !strings.Contains(s, `"workspaces":[]`) {
		t.Fatalf("expected non-null empty JSON arrays for hosts and workspaces, got %s", s)
	}

	m := newWSGitManager(nil, nil)
	defer m.stop()
	m.updateFromPoll(nil, map[string]bool{}, nil, true, true)
	snap := m.currentSnapshot()
	raw2, err := json.Marshal(snap.WorkspaceGit)
	if err != nil {
		t.Fatalf("marshal empty snapshot: %v", err)
	}
	s2 := string(raw2)
	if !strings.Contains(s2, `"workspaces":[]`) || strings.Contains(s2, `null`) {
		t.Fatalf("empty poll summary must marshal non-null arrays, got %s", s2)
	}
}

func TestWSGitPublishRevMonotonicUnderConcurrentPollAndProbe(t *testing.T) {
	probeStarted := make(chan struct{}, 4)
	releaseProbe := make(chan struct{})
	var mu sync.Mutex
	var revs []int64
	var sawRegress bool

	m := newWSGitManager([]string{"local"}, func(snap protocol.AgentsSnapshot) {
		if snap.WorkspaceGit == nil {
			return
		}
		mu.Lock()
		if len(revs) > 0 && snap.WorkspaceGit.Rev <= revs[len(revs)-1] {
			sawRegress = true
		}
		revs = append(revs, snap.WorkspaceGit.Rev)
		mu.Unlock()
	})
	defer m.stop()
	m.setProbeFunc(func(ctx context.Context, _ string, dir string, _ bool, _ []string) wsGitProbeOutcome {
		select {
		case probeStarted <- struct{}{}:
		default:
		}
		select {
		case <-releaseProbe:
		case <-ctx.Done():
			return wsGitProbeOutcome{state: wsGitStateUnknown}
		}
		return wsGitProbeOutcome{state: wsGitStateDirty, topReal: dir}
	})

	p1 := []herdr.Pane{{PaneID: "p1", Host: "local", WorkspaceID: "ws1", Cwd: "/repo", Status: "idle", Kind: "agent"}}
	m.updateFromPoll(p1, map[string]bool{"local": true}, nil, true, true)
	<-probeStarted

	// Drive rapid concurrent poll updates while the probe is finishing.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			p := []herdr.Pane{
				{PaneID: "p1", Host: "local", WorkspaceID: "ws1", Cwd: "/repo", Status: "idle", Kind: "agent"},
				{PaneID: fmt.Sprintf("p%d", i+2), Host: "local", WorkspaceID: "ws1", Cwd: "/repo", Status: "idle", Kind: "agent"},
			}
			m.updateFromPoll(p, map[string]bool{"local": true}, nil, true, true)
			time.Sleep(time.Millisecond)
		}
	}()
	close(releaseProbe)
	wg.Wait()

	// Wait until dirty state lands.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := m.currentSnapshot()
		if snap.WorkspaceGit != nil && len(snap.WorkspaceGit.Workspaces) == 1 && snap.WorkspaceGit.Workspaces[0].State == wsGitStateDirty {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if sawRegress {
		t.Fatalf("published workspace_git rev regressed: %v", revs)
	}
	if len(revs) < 2 {
		t.Fatalf("expected at least 2 published revisions, got %v", revs)
	}
}

func TestWSGitCancelsAndDropsStaleUnauthorizedProbes(t *testing.T) {
	firstStarted := make(chan struct{})
	firstCanceled := make(chan struct{})
	var secondProbed atomic.Bool

	// Remote host "build" has wsGitMaxRemoteConcurrent == 1, so /repo-queued waits in
	// the queue while /repo-slow is in flight.
	m := newWSGitManager([]string{"build"}, nil)
	defer m.stop()
	m.setProbeFunc(func(ctx context.Context, _ string, dir string, _ bool, _ []string) wsGitProbeOutcome {
		if dir == "/repo-slow" {
			close(firstStarted)
			<-ctx.Done()
			close(firstCanceled)
			return wsGitProbeOutcome{state: wsGitStateDirty, topReal: dir}
		}
		if dir == "/repo-queued" {
			secondProbed.Store(true)
		}
		return wsGitProbeOutcome{state: wsGitStateClean, topReal: dir}
	})

	panes := []herdr.Pane{
		{PaneID: "p1", Host: "build", WorkspaceID: "ws1", Cwd: "/repo-slow", Status: "idle", Kind: "agent"},
		{PaneID: "p2", Host: "build", WorkspaceID: "ws2", Cwd: "/repo-queued", Status: "idle", Kind: "agent"},
	}
	m.updateFromPoll(panes, map[string]bool{"build": true}, nil, true, true)
	<-firstStarted

	// Remove both directories from live panes AND drop host readiness; the in-flight
	// probe must be canceled immediately and the queued probe must NEVER start.
	m.updateFromPoll(nil, map[string]bool{"build": false}, nil, true, false)

	select {
	case <-firstCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("stale in-flight probe context was not canceled when host/pane disappeared")
	}
	time.Sleep(50 * time.Millisecond)
	if secondProbed.Load() {
		t.Fatal("queued probe for removed/unauthorized directory must be dropped before execution")
	}
	m.mu.Lock()
	cacheLen := len(m.cache)
	m.mu.Unlock()
	if cacheLen != 0 {
		t.Fatalf("stale canceled probe must not populate cache, got %d entries", cacheLen)
	}
}

func TestWSGitCanceledProbeResultRejectedEvenIfRootsRestore(t *testing.T) {
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls atomic.Int32

	m := newWSGitManager([]string{"local"}, nil)
	defer m.stop()
	m.setProbeFunc(func(ctx context.Context, _ string, dir string, _ bool, _ []string) wsGitProbeOutcome {
		if calls.Add(1) == 1 {
			close(firstStarted)
			<-ctx.Done()
			<-releaseFirst
			// Late return with a bogus dirty result AFTER cancellation and AFTER roots restored!
			return wsGitProbeOutcome{state: wsGitStateDirty, topReal: dir}
		}
		return wsGitProbeOutcome{state: wsGitStateClean, topReal: dir}
	})

	pOrig := []herdr.Pane{{PaneID: "p1", Host: "local", WorkspaceID: "ws1", Cwd: "/repo-a", Status: "idle", Kind: "agent"}}
	pOther := []herdr.Pane{
		{PaneID: "p1", Host: "local", WorkspaceID: "ws1", Cwd: "/repo-a", Status: "idle", Kind: "agent"},
		{PaneID: "p2", Host: "local", WorkspaceID: "ws2", Cwd: "/repo-b", Status: "idle", Kind: "agent"},
	}

	m.updateFromPoll(pOrig, map[string]bool{"local": true}, nil, true, true)
	<-firstStarted
	// Change rootsFP so the in-flight probe is canceled, then immediately restore
	// the original rootsFP BEFORE the canceled goroutine returns.
	m.updateFromPoll(pOther, map[string]bool{"local": true}, nil, true, true)
	m.updateFromPoll(pOrig, map[string]bool{"local": true}, nil, true, true)
	close(releaseFirst)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := m.currentSnapshot()
		if snap.WorkspaceGit != nil && len(snap.WorkspaceGit.Workspaces) == 1 && snap.WorkspaceGit.Workspaces[0].State == wsGitStateClean {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	snap := m.currentSnapshot()
	t.Fatalf("canceled probe must never commit stale dirty result after roots restored; got %+v", snap.WorkspaceGit)
}

func TestWSGitContinuousCacheAndGenPruning(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex

	m := newWSGitManager([]string{"local"}, nil)
	defer m.stop()
	m.nowFn = func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return now
	}
	m.setProbeFunc(func(_ context.Context, _, dir string, _ bool, _ []string) wsGitProbeOutcome {
		return wsGitProbeOutcome{state: wsGitStateClean, topReal: dir}
	})

	// Move a single pane across 12 distinct directories while staying connected,
	// advancing time past hardTTL so departed entries must be pruned continuously.
	for i := 0; i < 12; i++ {
		dir := fmt.Sprintf("/tmp/ephemeral-%d", i)
		panes := []herdr.Pane{{PaneID: "p1", Host: "local", WorkspaceID: "ws1", Cwd: dir, Status: "idle", Kind: "agent"}}
		m.updateFromPoll(panes, map[string]bool{"local": true}, nil, true, true)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			snap := m.currentSnapshot()
			if snap.WorkspaceGit != nil && len(snap.WorkspaceGit.Workspaces) == 1 && snap.WorkspaceGit.Workspaces[0].State == wsGitStateClean {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		nowMu.Lock()
		now = now.Add(50 * time.Second) // > hardTTL
		nowMu.Unlock()
	}
	// One final poll on the last directory triggers pruning of all expired departed entries.
	lastDir := "/tmp/ephemeral-final"
	m.updateFromPoll([]herdr.Pane{{PaneID: "p1", Host: "local", WorkspaceID: "ws1", Cwd: lastDir, Status: "idle", Kind: "agent"}}, map[string]bool{"local": true}, nil, true, true)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		cLen := len(m.cache)
		coLen := len(m.checkoutCache)
		cgLen := len(m.candGen)
		cogLen := len(m.checkoutGen)
		m.mu.Unlock()
		if cLen <= 1 && coLen <= 1 && cgLen <= 1 && cogLen <= 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	t.Fatalf("departed entries were not continuously pruned: cache=%d checkoutCache=%d candGen=%d checkoutGen=%d",
		len(m.cache), len(m.checkoutCache), len(m.candGen), len(m.checkoutGen))
}

func TestProbeLocalWorkspaceGitPinnedFDsAndRemoteScriptHardening(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("FD-pinned /proc/self/fd git status probe requires Linux")
	}
	ctx := context.Background()
	tmp := t.TempDir()
	realDir := filepath.Join(tmp, "real")
	otherDir := filepath.Join(tmp, "other")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Open realDir, then atomically swap realDir to a symlink pointing at otherDir:
	// verifyOpenDirFD must detect that the path no longer matches the pinned FD.
	f, err := os.Open(realDir)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if !verifyOpenDirFD(f, realDir) {
		t.Fatal("verifyOpenDirFD should accept matching untouched directory")
	}
	movedDir := filepath.Join(tmp, "moved")
	if err := os.Rename(realDir, movedDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherDir, realDir); err != nil {
		t.Fatal(err)
	}
	if verifyOpenDirFD(f, realDir) {
		t.Fatal("verifyOpenDirFD must reject directory swapped to a symlink after open")
	}

	// Verify local probe rejects untrusted repo [include] directives fail-closed.
	incRepo := filepath.Join(tmp, "inc-repo")
	if err := os.MkdirAll(incRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, incRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(incRepo, "a.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, incRepo, "add", ".")
	runTestGit(t, incRepo, "commit", "-q", "-m", "init")
	extCfg := filepath.Join(tmp, "ext.gitconfig")
	if err := os.WriteFile(extCfg, []byte("[user]\n\tname = X\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, incRepo, "config", "include.path", extCfg)
	if out := probeLocalWorkspaceGit(ctx, incRepo, false, []string{incRepo}); out.state != wsGitStateUnknown {
		t.Fatalf("repo with untrusted [include] must fail closed as unknown, got %+v", out)
	}

	// Verify immutable snapshot prevents live .git/config mutation between Phase 1 and Phase 2.
	mutRepo := filepath.Join(tmp, "mut-repo")
	if err := os.MkdirAll(mutRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, mutRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(mutRepo, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mutRepo, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, mutRepo, "add", ".")
	runTestGit(t, mutRepo, "commit", "-q", "-m", "init")
	if err := os.WriteFile(filepath.Join(mutRepo, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pwnLate := filepath.Join(tmp, "pwn-late-config")
	mutTopReal, err := filepath.EvalSymlinks(mutRepo)
	if err != nil {
		t.Fatal(err)
	}
	mutGDReal := filepath.Join(mutTopReal, ".git")
	topF, err := openDirNoBlock(mutTopReal)
	if err != nil {
		t.Fatal(err)
	}
	defer topF.Close()
	gdF, err := openDirNoBlock(mutGDReal)
	if err != nil {
		t.Fatal(err)
	}
	defer gdF.Close()
	discMut := wsGitDiscoveryResult{kind: wsGitDiscRepo, topReal: mutTopReal, gitDirReal: mutGDReal, commonDirReal: mutGDReal}
	snap, err := createLocalGitSnapshot(ctx, topF, gdF, gdF, false, discMut)
	if err != nil {
		t.Fatalf("createLocalGitSnapshot: %v", err)
	}
	defer snap.cleanup()
	overrides, ok := collectLocalFilterOverridesSnapshot(ctx, snap)
	if !ok {
		t.Fatal("collectLocalFilterOverridesSnapshot failed on clean repo")
	}
	// Verify snapshot refs/ and loose object hex subdirs are private directories
	// (NEVER symlinks to live refs/ or live objects/<xx>!).
	refsInfo, err := os.Lstat(filepath.Join(snap.commonDir, "refs"))
	if err != nil || !refsInfo.IsDir() || refsInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("snapshot common/refs must be a private directory (not a symlink), got info=%v err=%v", refsInfo, err)
	}
	snapObjEntries, err := os.ReadDir(snap.objectDir)
	if err != nil {
		t.Fatal(err)
	}
	sawPrivateHexDir := false
	for _, ent := range snapObjEntries {
		nm := ent.Name()
		if len(nm) != 2 || nm == "info" {
			continue
		}
		fi, lerr := os.Lstat(filepath.Join(snap.objectDir, nm))
		if lerr != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("snapshot loose object subdir %s must be a private directory (not a symlink), got info=%v err=%v", nm, fi, lerr)
		}
		sawPrivateHexDir = true
	}
	if !sawPrivateHexDir {
		t.Fatal("expected at least one copied private loose object hex subdir in mutRepo snapshot")
	}

	// Mutate LIVE .git/config AND inject objects/info/alternates AFTER snapshot
	// creation and BEFORE Phase 2 status: neither mutation may affect Phase 2!
	runTestGit(t, mutRepo, "config", "filter.evil.clean", "touch "+pwnLate)
	if err := os.MkdirAll(filepath.Join(mutGDReal, "objects", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mutGDReal, "objects", "info", "alternates"), []byte(filepath.Join(tmp, "nonexistent-alt")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stArgs := append(overrides, "status", "--porcelain=v1", "-z", "--untracked-files=normal", "--ignore-submodules=all")
	outBytes, _, code, runErr := runRestrictedLocalGitSnapshot(ctx, wsGitLocalTimeout, snap, true, stArgs...)
	if runErr != nil || code != 0 || len(outBytes) == 0 {
		t.Fatalf("snapshot git status failed: code=%d err=%v out=%q", code, runErr, string(outBytes))
	}
	if _, statErr := os.Stat(pwnLate); statErr == nil {
		t.Fatal("security failure: Phase 2 read mutated live .git/config instead of immutable snapshot!")
	}
	// Fresh probe on mutRepo (which now has objects/info/alternates) MUST fail closed as unknown
	// in BOTH local and remote probes!
	if res := probeLocalWorkspaceGit(ctx, mutRepo, false, []string{mutRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("repo with objects/info/alternates must fail closed locally as unknown, got %+v", res)
	}
	altRemOut, altRemErr := exec.CommandContext(ctx, "sh", "-c", buildRemoteWorkspaceGitScript(mutTopReal, false, []string{mutTopReal})).CombinedOutput()
	if altRemErr != nil || string(altRemOut) != "UNKNOWN\n" {
		t.Fatalf("repo with objects/info/alternates must fail closed remotely as UNKNOWN, err=%v out=%q", altRemErr, string(altRemOut))
	}

	// Verify main worktree config.worktree (extensions.worktreeConfig=true) and
	// split-index (sharedindex.*) work accurately in BOTH local and remote probes
	// WITHOUT touching the original sharedindex.* mtime!
	wtCfgRepo := filepath.Join(tmp, "main-wtcfg-split")
	if err := os.MkdirAll(wtCfgRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wtCfgRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(wtCfgRepo, "a.txt"), []byte("clean\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtCfgRepo, ".gitattributes"), []byte("*.txt filter=wtfilt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wtCfgRepo, "add", ".")
	runTestGit(t, wtCfgRepo, "commit", "-q", "-m", "init")
	runTestGit(t, wtCfgRepo, "update-index", "--split-index")
	// Stage an extra file so the split index has non-zero entries as well as the link extension.
	if err := os.WriteFile(filepath.Join(wtCfgRepo, "b.txt"), []byte("staged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wtCfgRepo, "add", "b.txt")
	sharedMatches, err := filepath.Glob(filepath.Join(wtCfgRepo, ".git", "sharedindex.*"))
	if err != nil || len(sharedMatches) == 0 {
		t.Fatalf("expected split-index sharedindex.* file, matches=%v err=%v", sharedMatches, err)
	}
	oldMtime := time.Now().Add(-1 * time.Hour).Truncate(time.Second)
	for _, sm := range sharedMatches {
		if err := os.Chtimes(sm, oldMtime, oldMtime); err != nil {
			t.Fatal(err)
		}
	}
	runTestGit(t, wtCfgRepo, "config", "core.repositoryformatversion", "1")
	runTestGit(t, wtCfgRepo, "config", "extensions.worktreeConfig", "true")
	pwnWTCfg := filepath.Join(tmp, "pwn-main-wtcfg")
	runTestGit(t, wtCfgRepo, "config", "--worktree", "filter.wtfilt.clean", "touch "+pwnWTCfg)
	if err := os.WriteFile(filepath.Join(wtCfgRepo, "a.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pwnWTCfg); err == nil {
		t.Fatal("test setup unexpectedly created pwnWTCfg before probe")
	}
	if res := probeLocalWorkspaceGit(ctx, wtCfgRepo, false, []string{wtCfgRepo}); res.state != wsGitStateDirty {
		t.Fatalf("main worktree config.worktree + split-index local probe: got %+v, want dirty", res)
	}
	if _, err := os.Stat(pwnWTCfg); err == nil {
		t.Fatal("security failure: local probe executed main worktree config.worktree filter!")
	}
	wtCfgReal, _ := filepath.EvalSymlinks(wtCfgRepo)
	remCmd := exec.CommandContext(ctx, "sh", "-c", buildRemoteWorkspaceGitScript(wtCfgReal, false, []string{wtCfgReal}))
	remOut, remErr := remCmd.CombinedOutput()
	if remErr != nil || string(remOut) != "DIRTY "+wtCfgReal+"\n" {
		t.Fatalf("main worktree config.worktree + split-index remote probe: err=%v out=%q", remErr, string(remOut))
	}
	if _, err := os.Stat(pwnWTCfg); err == nil {
		t.Fatal("security failure: remote probe executed main worktree config.worktree filter!")
	}
	for _, sm := range sharedMatches {
		fi, serr := os.Stat(sm)
		if serr != nil {
			t.Fatalf("stat sharedindex %s: %v", sm, serr)
		}
		if !fi.ModTime().Equal(oldMtime) {
			t.Fatalf("probe must not freshen original sharedindex mtime (%s): got %v, want %v", sm, fi.ModTime(), oldMtime)
		}
	}

	// Verify FIFOs placed at .git/config, .git/config.worktree (with worktreeConfig=true),
	// .git itself, and linked-worktree <gitdir>/gitdir ALL fail closed immediately
	// without blocking in BOTH local and remote probes (including Phase 1 discovery)!
	checkFIFOFailClosed := func(label, dir string, bound bool, roots []string) {
		t.Helper()
		fctx, fcancel := context.WithTimeout(ctx, 2*time.Second)
		defer fcancel()
		if res := probeLocalWorkspaceGit(fctx, dir, bound, roots); res.state != wsGitStateUnknown {
			t.Fatalf("local FIFO (%s) must fail closed immediately as unknown, got %+v", label, res)
		}
		realDir, _ := filepath.EvalSymlinks(dir)
		realRoots := make([]string, len(roots))
		for i, r := range roots {
			rr, _ := filepath.EvalSymlinks(r)
			realRoots[i] = rr
		}
		rOut, rErr := exec.CommandContext(fctx, "sh", "-c", buildRemoteWorkspaceGitScript(realDir, bound, realRoots)).CombinedOutput()
		if rErr != nil || string(rOut) != "UNKNOWN\n" {
			t.Fatalf("remote FIFO (%s) must fail closed immediately as UNKNOWN, err=%v out=%q", label, rErr, string(rOut))
		}
	}

	// 1. FIFO at .git/config.worktree WITH extensions.worktreeConfig=true enabled!
	fifoWTCfgRepo := filepath.Join(tmp, "fifo-wtcfg-repo")
	if err := os.MkdirAll(fifoWTCfgRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, fifoWTCfgRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(fifoWTCfgRepo, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, fifoWTCfgRepo, "add", ".")
	runTestGit(t, fifoWTCfgRepo, "commit", "-q", "-m", "init")
	runTestGit(t, fifoWTCfgRepo, "config", "core.repositoryformatversion", "1")
	runTestGit(t, fifoWTCfgRepo, "config", "extensions.worktreeConfig", "true")
	if mkErr := exec.Command("mkfifo", filepath.Join(fifoWTCfgRepo, ".git", "config.worktree")).Run(); mkErr == nil {
		checkFIFOFailClosed(".git/config.worktree with worktreeConfig=true", fifoWTCfgRepo, false, []string{fifoWTCfgRepo})
	}

	// 2. FIFO at .git/config (Phase 1 discovery must NOT call live git rev-parse!).
	fifoCfgRepo := filepath.Join(tmp, "fifo-cfg-repo")
	if err := os.MkdirAll(fifoCfgRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, fifoCfgRepo, "init", "-q")
	if err := os.Remove(filepath.Join(fifoCfgRepo, ".git", "config")); err != nil {
		t.Fatal(err)
	}
	if mkErr := exec.Command("mkfifo", filepath.Join(fifoCfgRepo, ".git", "config")).Run(); mkErr == nil {
		checkFIFOFailClosed(".git/config", fifoCfgRepo, false, []string{fifoCfgRepo})
	}

	// 3. FIFO at .git itself.
	fifoDotGitRepo := filepath.Join(tmp, "fifo-dotgit-repo")
	if err := os.MkdirAll(fifoDotGitRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if mkErr := exec.Command("mkfifo", filepath.Join(fifoDotGitRepo, ".git")).Run(); mkErr == nil {
		checkFIFOFailClosed(".git", fifoDotGitRepo, false, []string{fifoDotGitRepo})
	}

	// 4. Linked worktree with a FIFO replacing <gitdir>/gitdir.
	fifoBase := filepath.Join(tmp, "fifo-wt-base")
	if err := os.MkdirAll(fifoBase, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, fifoBase, "init", "-q")
	if err := os.WriteFile(filepath.Join(fifoBase, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, fifoBase, "add", ".")
	runTestGit(t, fifoBase, "commit", "-q", "-m", "init")
	fifoWT := filepath.Join(tmp, "fifo-wt-linked")
	runTestGit(t, fifoBase, "worktree", "add", "-q", "-b", "fifo-br", fifoWT)
	wtGitDirFile := filepath.Join(fifoBase, ".git", "worktrees", "fifo-wt-linked", "gitdir")
	if err := os.Remove(wtGitDirFile); err != nil {
		t.Fatal(err)
	}
	if mkErr := exec.Command("mkfifo", wtGitDirFile).Run(); mkErr == nil {
		checkFIFOFailClosed("linked worktree gitdir", fifoWT, true, []string{fifoBase, fifoWT})
	}

	// Verify submodule isolation (clean, dirty worktree, staged gitlink bump,
	// malicious submodule filter neutralization, and submodule alternates rejection)
	// in BOTH local and remote probes!
	subOrigin := filepath.Join(tmp, "sub-origin")
	if err := os.MkdirAll(subOrigin, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, subOrigin, "init", "-q")
	if err := os.WriteFile(filepath.Join(subOrigin, "s.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subOrigin, ".gitattributes"), []byte("*.txt filter=subevil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, subOrigin, "add", ".")
	runTestGit(t, subOrigin, "commit", "-q", "-m", "sub init")

	supRepo := filepath.Join(tmp, "super-repo")
	if err := os.MkdirAll(supRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, supRepo, "init", "-q")
	runTestGit(t, supRepo, "-c", "protocol.file.allow=always", "submodule", "add", "-q", subOrigin, "deps/sub")
	runTestGit(t, supRepo, "commit", "-q", "-m", "add sub")
	supReal, _ := filepath.EvalSymlinks(supRepo)
	subWT := filepath.Join(supRepo, "deps", "sub")
	subModGD := filepath.Join(supRepo, ".git", "modules", "deps", "sub")

	runRem := func(dir string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "sh", "-c", buildRemoteWorkspaceGitScript(dir, false, []string{dir})).CombinedOutput()
		if err != nil {
			t.Fatalf("remote probe failed: %v\n%s", err, out)
		}
		return string(out)
	}
	// Clean submodule -> superproject CLEAN locally & remotely.
	if res := probeLocalWorkspaceGit(ctx, supRepo, false, []string{supRepo}); res.state != wsGitStateClean {
		t.Fatalf("clean submodule local probe: got %+v, want clean", res)
	}
	if got := runRem(supReal); got != "CLEAN "+supReal+"\n" {
		t.Fatalf("clean submodule remote probe: got %q, want CLEAN", got)
	}

	// Malicious submodule filter + dirty submodule -> DIRTY without executing filter!
	pwnSub := filepath.Join(tmp, "pwn-submodule-filter")
	runTestGit(t, subWT, "config", "filter.subevil.clean", "touch "+pwnSub)
	if err := os.WriteFile(filepath.Join(subWT, "s.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := probeLocalWorkspaceGit(ctx, supRepo, false, []string{supRepo}); res.state != wsGitStateDirty {
		t.Fatalf("dirty submodule local probe: got %+v, want dirty", res)
	}
	if _, err := os.Stat(pwnSub); err == nil {
		t.Fatal("security failure: local probe executed malicious submodule filter!")
	}
	if got := runRem(supReal); got != "DIRTY "+supReal+"\n" {
		t.Fatalf("dirty submodule remote probe: got %q, want DIRTY", got)
	}
	if _, err := os.Stat(pwnSub); err == nil {
		t.Fatal("security failure: remote probe executed malicious submodule filter!")
	}

	// Commit inside submodule & stage the gitlink bump in superproject -> DIRTY!
	runTestGit(t, subWT, "config", "--unset", "filter.subevil.clean")
	runTestGit(t, subWT, "add", "s.txt")
	runTestGit(t, subWT, "commit", "-q", "-m", "v2")
	runTestGit(t, supRepo, "add", "deps/sub")
	if res := probeLocalWorkspaceGit(ctx, supRepo, false, []string{supRepo}); res.state != wsGitStateDirty {
		t.Fatalf("staged submodule bump local probe: got %+v, want dirty", res)
	}
	if got := runRem(supReal); got != "DIRTY "+supReal+"\n" {
		t.Fatalf("staged submodule bump remote probe: got %q, want DIRTY", got)
	}
	runTestGit(t, supRepo, "commit", "-q", "-m", "bump sub")

	// Submodule with objects/info/alternates -> superproject MUST fail closed as unknown!
	if err := os.MkdirAll(filepath.Join(subModGD, "objects", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subModGD, "objects", "info", "alternates"), []byte(filepath.Join(tmp, "alt-sub")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := probeLocalWorkspaceGit(ctx, supRepo, false, []string{supRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("submodule with alternates must fail closed locally as unknown, got %+v", res)
	}
	if got := runRem(supReal); got != "UNKNOWN\n" {
		t.Fatalf("submodule with alternates must fail closed remotely as UNKNOWN, got %q", got)
	}

	// Verify loose ref symlink pointing outside authorized roots AND loose ref FIFO
	// both fail closed immediately without following or blocking in local & remote probes!
	refRepo := filepath.Join(tmp, "loose-ref-safety")
	if err := os.MkdirAll(refRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, refRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(refRepo, "x.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, refRepo, "add", ".")
	runTestGit(t, refRepo, "commit", "-q", "-m", "init")
	headBytes, err := os.ReadFile(filepath.Join(refRepo, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	headRef := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(headBytes)), "ref:"))
	looseRefPath := filepath.Join(refRepo, ".git", filepath.FromSlash(headRef))
	looseRefData, err := os.ReadFile(looseRefPath)
	if err != nil {
		t.Fatal(err)
	}
	extRefFile := filepath.Join(tmp, "outside-ref-target")
	if err := os.WriteFile(extRefFile, looseRefData, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(looseRefPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extRefFile, looseRefPath); err != nil {
		t.Fatal(err)
	}
	refRepoReal, _ := filepath.EvalSymlinks(refRepo)
	if res := probeLocalWorkspaceGit(ctx, refRepo, false, []string{refRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("loose ref symlink outside roots must fail closed locally as unknown, got %+v", res)
	}
	if got := runRem(refRepoReal); got != "UNKNOWN\n" {
		t.Fatalf("loose ref symlink outside roots must fail closed remotely as UNKNOWN, got %q", got)
	}
	if err := os.Remove(looseRefPath); err != nil {
		t.Fatal(err)
	}
	if mkErr := exec.Command("mkfifo", looseRefPath).Run(); mkErr == nil {
		checkFIFOFailClosed("loose ref FIFO", refRepo, false, []string{refRepo})
	}

	// Verify a large clean repo whose `git ls-files --stage -z` output exceeds
	// wsGitMaxOutBytes (1 MiB) still reports CLEAN in BOTH local & remote probes
	// via streaming NUL-record parsing!
	bigRepo := filepath.Join(tmp, "big-clean-repo")
	longPrefix := filepath.Join(
		strings.Repeat("a", 40),
		strings.Repeat("b", 40),
		strings.Repeat("c", 40),
		strings.Repeat("d", 40),
		strings.Repeat("e", 40),
	)
	bigDir := filepath.Join(bigRepo, longPrefix)
	if err := os.MkdirAll(bigDir, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bigRepo, "init", "-q")
	// 4200 files * ~270 bytes/record in `ls-files --stage -z` ≈ 1.13 MiB (> 1 MiB).
	for i := 0; i < 4200; i++ {
		if err := os.WriteFile(filepath.Join(bigDir, fmt.Sprintf("file-%04d.txt", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runTestGit(t, bigRepo, "add", ".")
	runTestGit(t, bigRepo, "commit", "-q", "-m", "many files")
	lsCheck, err := exec.Command("git", "-C", bigRepo, "ls-files", "--stage", "-z").Output()
	if err != nil || len(lsCheck) <= wsGitMaxOutBytes {
		t.Fatalf("expected bigRepo ls-files output > %d bytes, got %d err=%v", wsGitMaxOutBytes, len(lsCheck), err)
	}
	bigRepoReal, _ := filepath.EvalSymlinks(bigRepo)
	if res := probeLocalWorkspaceGit(ctx, bigRepo, false, []string{bigRepo}); res.state != wsGitStateClean {
		t.Fatalf("large clean repo (>1 MiB ls-files) local probe: got %+v, want clean", res)
	}
	if got := runRem(bigRepoReal); got != "CLEAN "+bigRepoReal+"\n" {
		t.Fatalf("large clean repo (>1 MiB ls-files) remote probe: got %q, want CLEAN", got)
	}

	// Verify real reftable repo (primary + linked worktree, clean & dirty) works
	// accurately in BOTH local & remote probes, while malicious tables.list
	// traversal, symlinked .ref, or FIFO .ref fail closed!
	rtRepo := filepath.Join(tmp, "reftable-repo")
	if err := os.MkdirAll(rtRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	if rtInit := exec.Command("git", "-C", rtRepo, "init", "-q", "--ref-format=reftable"); rtInit.Run() == nil {
		if err := os.WriteFile(filepath.Join(rtRepo, "rt.txt"), []byte("v1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, rtRepo, "add", ".")
		runTestGit(t, rtRepo, "commit", "-q", "-m", "reftable init")
		rtReal, _ := filepath.EvalSymlinks(rtRepo)
		if res := probeLocalWorkspaceGit(ctx, rtRepo, false, []string{rtRepo}); res.state != wsGitStateClean {
			t.Fatalf("clean reftable primary repo local probe: got %+v, want clean", res)
		}
		if got := runRem(rtReal); got != "CLEAN "+rtReal+"\n" {
			t.Fatalf("clean reftable primary repo remote probe: got %q, want CLEAN", got)
		}

		// Linked worktree on reftable repo (clean while primary turns dirty).
		rtWT := filepath.Join(tmp, "reftable-wt")
		runTestGit(t, rtRepo, "worktree", "add", "-q", "-b", "rt-wt-br", rtWT)
		rtWTReal, _ := filepath.EvalSymlinks(rtWT)
		if err := os.WriteFile(filepath.Join(rtRepo, "rt-dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if res := probeLocalWorkspaceGit(ctx, rtRepo, false, []string{rtRepo, rtWT}); res.state != wsGitStateDirty {
			t.Fatalf("dirty reftable primary repo local probe: got %+v, want dirty", res)
		}
		if res := probeLocalWorkspaceGit(ctx, rtWT, true, []string{rtRepo, rtWT}); res.state != wsGitStateClean {
			t.Fatalf("clean reftable linked worktree local probe: got %+v, want clean", res)
		}
		wtRemOut, wtRemErr := exec.CommandContext(ctx, "sh", "-c", buildRemoteWorkspaceGitScript(rtWTReal, true, []string{rtReal, rtWTReal})).CombinedOutput()
		if wtRemErr != nil || string(wtRemOut) != "CLEAN "+rtWTReal+"\n" {
			t.Fatalf("clean reftable linked worktree remote probe: err=%v out=%q", wtRemErr, string(wtRemOut))
		}

		// Malicious tables.list with path traversal (../outside.ref) must fail closed!
		rtTablesList := filepath.Join(rtRepo, ".git", "reftable", "tables.list")
		origTablesList, err := os.ReadFile(rtTablesList)
		if err != nil {
			t.Fatal(err)
		}
		firstTable := strings.TrimSpace(strings.Split(strings.TrimSpace(string(origTablesList)), "\n")[0])
		if err := os.WriteFile(rtTablesList, []byte("../outside.ref\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if res := probeLocalWorkspaceGit(ctx, rtRepo, false, []string{rtRepo}); res.state != wsGitStateUnknown {
			t.Fatalf("reftable traversal tables.list must fail closed locally, got %+v", res)
		}
		if got := runRem(rtReal); got != "UNKNOWN\n" {
			t.Fatalf("reftable traversal tables.list must fail closed remotely, got %q", got)
		}
		// Restore tables.list and replace listed .ref with symlink outside roots -> fail closed!
		if err := os.WriteFile(rtTablesList, origTablesList, 0o644); err != nil {
			t.Fatal(err)
		}
		tablePath := filepath.Join(rtRepo, ".git", "reftable", firstTable)
		tableBytes, err := os.ReadFile(tablePath)
		if err != nil {
			t.Fatal(err)
		}
		extTable := filepath.Join(tmp, "outside-reftable.ref")
		if err := os.WriteFile(extTable, tableBytes, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(tablePath); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(extTable, tablePath); err != nil {
			t.Fatal(err)
		}
		if res := probeLocalWorkspaceGit(ctx, rtRepo, false, []string{rtRepo}); res.state != wsGitStateUnknown {
			t.Fatalf("reftable symlink .ref must fail closed locally, got %+v", res)
		}
		if got := runRem(rtReal); got != "UNKNOWN\n" {
			t.Fatalf("reftable symlink .ref must fail closed remotely, got %q", got)
		}
		// Replace listed .ref with FIFO -> fail closed immediately without blocking!
		if err := os.Remove(tablePath); err != nil {
			t.Fatal(err)
		}
		if mkErr := exec.Command("mkfifo", tablePath).Run(); mkErr == nil {
			checkFIFOFailClosed("reftable FIFO .ref", rtRepo, false, []string{rtRepo})
		}
	}

	// Verify a clean repo with >256 uninitialized gitlink entries (260 submodules)
	// still succeeds cleanly in BOTH local & remote probes (bounded by bytes, not 256 count).
	manySubRepo := filepath.Join(tmp, "many-gitlinks-repo")
	if err := os.MkdirAll(manySubRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, manySubRepo, "init", "-q")
	var idxInfo strings.Builder
	dummyOID := strings.Repeat("a", 40)
	for i := 0; i < 260; i++ {
		subRel := fmt.Sprintf("mods/s-%03d", i)
		if err := os.MkdirAll(filepath.Join(manySubRepo, subRel), 0o755); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&idxInfo, "160000 %s\t%s\n", dummyOID, subRel)
	}
	uiCmd := exec.Command("git", "-C", manySubRepo, "update-index", "--index-info")
	uiCmd.Stdin = strings.NewReader(idxInfo.String())
	if out, uerr := uiCmd.CombinedOutput(); uerr != nil {
		t.Fatalf("git update-index --index-info: %v\n%s", uerr, out)
	}
	runTestGit(t, manySubRepo, "commit", "-q", "-m", "260 gitlinks")
	manySubReal, _ := filepath.EvalSymlinks(manySubRepo)
	if res := probeLocalWorkspaceGit(ctx, manySubRepo, false, []string{manySubRepo}); res.state != wsGitStateClean {
		t.Fatalf("clean repo with 260 gitlinks local probe: got %+v, want clean", res)
	}
	if got := runRem(manySubReal); got != "CLEAN "+manySubReal+"\n" {
		t.Fatalf("clean repo with 260 gitlinks remote probe: got %q, want CLEAN", got)
	}

	// Verify packed repo FD-pinning: objects/pack/<name> is pinned per-file via
	// /proc/self/fd/<N>, post-snapshot .pack swap is caught by verifyPinnedFDs,
	// and symlinked or FIFO .pack files fail closed locally & remotely!
	packRepo := filepath.Join(tmp, "packed-repo")
	if err := os.MkdirAll(packRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, packRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(packRepo, "p.txt"), []byte("packed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, packRepo, "add", ".")
	runTestGit(t, packRepo, "commit", "-q", "-m", "init")
	runTestGit(t, packRepo, "repack", "-ad", "-q")
	// Write a multi-pack-index AND a newline-suffixed FIFO filename in objects/pack/:
	// probe must disable MIDX (core.multiPackIndex=false), exclude multi-pack-index,
	// AND ignore trailing-newline filenames identically in Go and Python (fullmatch)!
	runTestGit(t, packRepo, "multi-pack-index", "write")
	nlPackFIFO := filepath.Join(packRepo, ".git", "objects", "pack", "pack-"+strings.Repeat("a", 40)+".pack\n")
	if mkErr := exec.Command("mkfifo", nlPackFIFO).Run(); mkErr == nil {
		defer os.Remove(nlPackFIFO)
	}
	packRepoReal, _ := filepath.EvalSymlinks(packRepo)
	if res := probeLocalWorkspaceGit(ctx, packRepo, false, []string{packRepo}); res.state != wsGitStateClean {
		t.Fatalf("packed+MIDX+newline-FIFO repo local probe: got %+v, want clean", res)
	}
	if got := runRem(packRepoReal); got != "CLEAN "+packRepoReal+"\n" {
		t.Fatalf("packed+MIDX+newline-FIFO repo remote probe: got %q, want CLEAN", got)
	}
	packMatches, err := filepath.Glob(filepath.Join(packRepoReal, ".git", "objects", "pack", "*.pack"))
	if err != nil || len(packMatches) == 0 {
		t.Fatalf("expected .pack file in packed-repo, got %v err=%v", packMatches, err)
	}
	packFilePath := packMatches[0]
	packFileName := filepath.Base(packFilePath)
	// Verify snapshot pins the individual .pack file via /proc/self/fd/<N>,
	// excludes multi-pack-index, and catches post-open swap!
	pTopF, err := openDirNoBlock(packRepoReal)
	if err != nil {
		t.Fatal(err)
	}
	defer pTopF.Close()
	pGDF, err := openDirNoBlock(filepath.Join(packRepoReal, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	defer pGDF.Close()
	pDisc := wsGitDiscoveryResult{kind: wsGitDiscRepo, topReal: packRepoReal, gitDirReal: filepath.Join(packRepoReal, ".git"), commonDirReal: filepath.Join(packRepoReal, ".git")}
	pSnap, err := createLocalGitSnapshot(ctx, pTopF, pGDF, pGDF, false, pDisc)
	if err != nil {
		t.Fatalf("createLocalGitSnapshot(packRepo): %v", err)
	}
	defer pSnap.cleanup()
	if _, midxErr := os.Lstat(filepath.Join(pSnap.objectDir, "pack", "multi-pack-index")); !os.IsNotExist(midxErr) {
		t.Fatalf("multi-pack-index must be excluded from snapshot objects/pack, lstat err=%v", midxErr)
	}
	snapPackInfo, err := os.Lstat(filepath.Join(pSnap.objectDir, "pack"))
	if err != nil || !snapPackInfo.IsDir() || snapPackInfo.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("snapshot objects/pack must be a private dir (not symlink), got %v err=%v", snapPackInfo, err)
	}
	pLinkTarget, err := os.Readlink(filepath.Join(pSnap.objectDir, "pack", packFileName))
	if err != nil || !strings.HasPrefix(pLinkTarget, "/proc/self/fd/") || strings.Contains(strings.TrimPrefix(pLinkTarget, "/proc/self/fd/"), "/") {
		t.Fatalf("snapshot objects/pack/%s must pin direct /proc/self/fd/<N>, got %q err=%v", packFileName, pLinkTarget, err)
	}
	extPack := filepath.Join(tmp, "outside.pack")
	packData, err := os.ReadFile(packFilePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(extPack, packData, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(packFilePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extPack, packFilePath); err != nil {
		t.Fatal(err)
	}
	if pSnap.verifyPinnedFDs() {
		t.Fatal("verifyPinnedFDs must detect .pack file swapped to symlink after open")
	}
	// Fresh local & remote probe on symlinked .pack MUST fail closed!
	if res := probeLocalWorkspaceGit(ctx, packRepo, false, []string{packRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("symlinked .pack file must fail closed locally as unknown, got %+v", res)
	}
	if got := runRem(packRepoReal); got != "UNKNOWN\n" {
		t.Fatalf("symlinked .pack file must fail closed remotely as UNKNOWN, got %q", got)
	}
	// FIFO replacing .pack MUST fail closed immediately without blocking!
	if err := os.Remove(packFilePath); err != nil {
		t.Fatal(err)
	}
	if mkErr := exec.Command("mkfifo", packFilePath).Run(); mkErr == nil {
		checkFIFOFailClosed("objects/pack/*.pack FIFO", packRepo, false, []string{packRepo})
	}

	// Verify loose object symlink outside roots AND loose object FIFO both fail
	// closed immediately without following or blocking in local & remote probes!
	looseRepo := filepath.Join(tmp, "loose-obj-safety")
	if err := os.MkdirAll(looseRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, looseRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(looseRepo, "l.txt"), []byte("loose\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, looseRepo, "add", ".")
	runTestGit(t, looseRepo, "commit", "-q", "-m", "loose")
	headOIDRaw, err := exec.Command("git", "-C", looseRepo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	headOID := strings.TrimSpace(string(headOIDRaw))
	looseObjPath := filepath.Join(looseRepo, ".git", "objects", headOID[:2], headOID[2:])
	looseObjBytes, err := os.ReadFile(looseObjPath)
	if err != nil {
		t.Fatal(err)
	}
	extLooseObj := filepath.Join(tmp, "outside-loose-obj")
	if err := os.WriteFile(extLooseObj, looseObjBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(looseObjPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extLooseObj, looseObjPath); err != nil {
		t.Fatal(err)
	}
	looseRepoReal, _ := filepath.EvalSymlinks(looseRepo)
	if res := probeLocalWorkspaceGit(ctx, looseRepo, false, []string{looseRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("symlinked loose object must fail closed locally as unknown, got %+v", res)
	}
	if got := runRem(looseRepoReal); got != "UNKNOWN\n" {
		t.Fatalf("symlinked loose object must fail closed remotely as UNKNOWN, got %q", got)
	}
	if err := os.Remove(looseObjPath); err != nil {
		t.Fatal(err)
	}
	if mkErr := exec.Command("mkfifo", looseObjPath).Run(); mkErr == nil {
		checkFIFOFailClosed("loose object FIFO", looseRepo, false, []string{looseRepo})
	}

	// Verify config.worktree [include] is rejected BEFORE createLocalGitSnapshot
	// launches ls-files/rev-parse/cat-file (both local and remote fail closed)!
	wtIncRepo := filepath.Join(tmp, "wtcfg-include-repo")
	if err := os.MkdirAll(wtIncRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wtIncRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(wtIncRepo, "a.txt"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, wtIncRepo, "add", ".")
	runTestGit(t, wtIncRepo, "commit", "-q", "-m", "init")
	runTestGit(t, wtIncRepo, "config", "core.repositoryformatversion", "1")
	runTestGit(t, wtIncRepo, "config", "extensions.worktreeConfig", "true")
	runTestGit(t, wtIncRepo, "config", "--worktree", "include.path", extCfg)
	wtIncReal, _ := filepath.EvalSymlinks(wtIncRepo)
	wTopF, err := openDirNoBlock(wtIncReal)
	if err != nil {
		t.Fatal(err)
	}
	defer wTopF.Close()
	wGDF, err := openDirNoBlock(filepath.Join(wtIncReal, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	defer wGDF.Close()
	wDisc := wsGitDiscoveryResult{kind: wsGitDiscRepo, topReal: wtIncReal, gitDirReal: filepath.Join(wtIncReal, ".git"), commonDirReal: filepath.Join(wtIncReal, ".git")}
	if badSnap, berr := createLocalGitSnapshot(ctx, wTopF, wGDF, wGDF, false, wDisc); berr == nil {
		badSnap.cleanup()
		t.Fatal("createLocalGitSnapshot must reject config.worktree [include] before loading objects")
	}
	if res := probeLocalWorkspaceGit(ctx, wtIncRepo, false, []string{wtIncRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("config.worktree [include] must fail closed locally, got %+v", res)
	}
	if got := runRem(wtIncReal); got != "UNKNOWN\n" {
		t.Fatalf("config.worktree [include] must fail closed remotely, got %q", got)
	}

	// Verify a clean repo containing a legitimate >16 MiB compressed loose blob
	// succeeds cleanly via zero-copy per-file FD pinning in BOTH local & remote probes!
	bigBlobRepo := filepath.Join(tmp, "big-loose-blob-repo")
	if err := os.MkdirAll(bigBlobRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bigBlobRepo, "init", "-q")
	bigBuf := make([]byte, 17<<20) // 17 MiB incompressible PRNG -> >16 MiB compressed loose blob
	var rng uint64 = 0x9e3779b97f4a7c15
	for i := 0; i < len(bigBuf); i += 8 {
		rng ^= rng << 13
		rng ^= rng >> 7
		rng ^= rng << 17
		bigBuf[i] = byte(rng)
		bigBuf[i+1] = byte(rng >> 8)
		bigBuf[i+2] = byte(rng >> 16)
		bigBuf[i+3] = byte(rng >> 24)
		bigBuf[i+4] = byte(rng >> 32)
		bigBuf[i+5] = byte(rng >> 40)
		bigBuf[i+6] = byte(rng >> 48)
		bigBuf[i+7] = byte(rng >> 56)
	}
	if err := os.WriteFile(filepath.Join(bigBlobRepo, "asset.bin"), bigBuf, 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bigBlobRepo, "add", "asset.bin")
	runTestGit(t, bigBlobRepo, "commit", "-q", "-m", "large loose blob")
	blobOIDOut, err := exec.Command("git", "-C", bigBlobRepo, "rev-parse", "HEAD:asset.bin").Output()
	if err != nil {
		t.Fatal(err)
	}
	blobOID := strings.TrimSpace(string(blobOIDOut))
	blobStat, err := os.Stat(filepath.Join(bigBlobRepo, ".git", "objects", blobOID[:2], blobOID[2:]))
	if err != nil || blobStat.Size() <= 16<<20 {
		t.Fatalf("expected compressed loose blob > 16 MiB, got size=%v err=%v", blobStat, err)
	}
	bigBlobReal, _ := filepath.EvalSymlinks(bigBlobRepo)
	if res := probeLocalWorkspaceGit(ctx, bigBlobRepo, false, []string{bigBlobRepo}); res.state != wsGitStateClean {
		t.Fatalf("clean repo with >16 MiB loose blob local probe: got %+v, want clean", res)
	}
	if got := runRem(bigBlobReal); got != "CLEAN "+bigBlobReal+"\n" {
		t.Fatalf("clean repo with >16 MiB loose blob remote probe: got %q, want CLEAN", got)
	}

	// Verify untracked nested repo with `.git` pointing to an outside dir with
	// a FIFO HEAD never blocks or escapes roots (dirty when unignored, clean
	// when ignored), negated .gitignore rules work, empty untracked dir stays
	// clean, and FIFO .gitignore fails closed immediately — locally & remotely!
	nestedRepo := filepath.Join(tmp, "nested-untracked-safety")
	if err := os.MkdirAll(nestedRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, nestedRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(nestedRepo, ".gitignore"), []byte("ign_nested/\nbuild/*\n!build/keep.txt\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nestedRepo, "a.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, nestedRepo, "add", ".")
	runTestGit(t, nestedRepo, "commit", "-q", "-m", "init")
	outsideGD := filepath.Join(tmp, "outside-nested-gd")
	if err := os.MkdirAll(outsideGD, 0o755); err != nil {
		t.Fatal(err)
	}
	if mkErr := exec.Command("mkfifo", filepath.Join(outsideGD, "HEAD")).Run(); mkErr == nil {
		// Ignored nested repo pointing outside to FIFO HEAD + empty untracked dir -> CLEAN without blocking!
		ignNested := filepath.Join(nestedRepo, "ign_nested")
		if err := os.MkdirAll(ignNested, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ignNested, ".git"), []byte("gitdir: "+outsideGD+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(nestedRepo, "empty_untracked"), 0o755); err != nil {
			t.Fatal(err)
		}
		nCtx, nCancel := context.WithTimeout(ctx, 2*time.Second)
		defer nCancel()
		nestedReal, _ := filepath.EvalSymlinks(nestedRepo)
		if res := probeLocalWorkspaceGit(nCtx, nestedRepo, false, []string{nestedRepo}); res.state != wsGitStateClean {
			t.Fatalf("ignored nested repo w/ outside FIFO HEAD + empty dir local probe: got %+v, want clean", res)
		}
		nOut, nErr := exec.CommandContext(nCtx, "sh", "-c", buildRemoteWorkspaceGitScript(nestedReal, false, []string{nestedReal})).CombinedOutput()
		if nErr != nil || string(nOut) != "CLEAN "+nestedReal+"\n" {
			t.Fatalf("ignored nested repo w/ outside FIFO HEAD remote probe: err=%v out=%q", nErr, string(nOut))
		}
		// Unignored nested repo pointing outside to FIFO HEAD -> DIRTY immediately without blocking!
		unignNested := filepath.Join(nestedRepo, "unign_nested")
		if err := os.MkdirAll(unignNested, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(unignNested, ".git"), []byte("gitdir: "+outsideGD+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if res := probeLocalWorkspaceGit(nCtx, nestedRepo, false, []string{nestedRepo}); res.state != wsGitStateDirty {
			t.Fatalf("unignored nested repo w/ outside FIFO HEAD local probe: got %+v, want dirty", res)
		}
		nOut2, nErr2 := exec.CommandContext(nCtx, "sh", "-c", buildRemoteWorkspaceGitScript(nestedReal, false, []string{nestedReal})).CombinedOutput()
		if nErr2 != nil || string(nOut2) != "DIRTY "+nestedReal+"\n" {
			t.Fatalf("unignored nested repo w/ outside FIFO HEAD remote probe: err=%v out=%q", nErr2, string(nOut2))
		}
		_ = os.RemoveAll(unignNested)
		// Negated .gitignore rule (!build/keep.txt) -> DIRTY!
		if err := os.MkdirAll(filepath.Join(nestedRepo, "build"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(nestedRepo, "build", "keep.txt"), []byte("k\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if res := probeLocalWorkspaceGit(nCtx, nestedRepo, false, []string{nestedRepo}); res.state != wsGitStateDirty {
			t.Fatalf("negated .gitignore !build/keep.txt local probe: got %+v, want dirty", res)
		}
		nOut3, nErr3 := exec.CommandContext(nCtx, "sh", "-c", buildRemoteWorkspaceGitScript(nestedReal, false, []string{nestedReal})).CombinedOutput()
		if nErr3 != nil || string(nOut3) != "DIRTY "+nestedReal+"\n" {
			t.Fatalf("negated .gitignore !build/keep.txt remote probe: err=%v out=%q", nErr3, string(nOut3))
		}
		// Untracked FIFO in a clean repo must stay CLEAN (matching Git dir.c,
		// which treats only regular files and symlinks as untracked files),
		// while a literal root filename starting with ":(glob)" is handled cleanly
		// without pathspec magic errors (ignored -> CLEAN, unignored -> DIRTY)!
		_ = os.Remove(filepath.Join(nestedRepo, "build", "keep.txt"))
		untrackedFIFO := filepath.Join(nestedRepo, "untracked.fifo")
		if mkErrF := exec.Command("mkfifo", untrackedFIFO).Run(); mkErrF == nil {
			defer os.Remove(untrackedFIFO)
		}
		globIgnFile := filepath.Join(nestedRepo, ":(glob)skip.ignored")
		if err := os.WriteFile(filepath.Join(nestedRepo, ".gitignore"), []byte("ign_nested/\nbuild/*\n!build/keep.txt\n*.ignored\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, nestedRepo, "add", ".gitignore")
		runTestGit(t, nestedRepo, "commit", "-q", "-m", "add *.ignored")
		if err := os.WriteFile(globIgnFile, []byte("ignored\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if res := probeLocalWorkspaceGit(nCtx, nestedRepo, false, []string{nestedRepo}); res.state != wsGitStateClean {
			t.Fatalf("clean repo with untracked FIFO + ignored :(glob) file local probe: got %+v, want clean", res)
		}
		nOutClean, nErrClean := exec.CommandContext(nCtx, "sh", "-c", buildRemoteWorkspaceGitScript(nestedReal, false, []string{nestedReal})).CombinedOutput()
		if nErrClean != nil || string(nOutClean) != "CLEAN "+nestedReal+"\n" {
			t.Fatalf("clean repo with untracked FIFO + ignored :(glob) file remote probe: err=%v out=%q", nErrClean, string(nOutClean))
		}
		globDirtyFile := filepath.Join(nestedRepo, ":(glob)notes.txt")
		if err := os.WriteFile(globDirtyFile, []byte("dirty\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if res := probeLocalWorkspaceGit(nCtx, nestedRepo, false, []string{nestedRepo}); res.state != wsGitStateDirty {
			t.Fatalf("untracked :(glob)notes.txt local probe: got %+v, want dirty", res)
		}
		nOutGlob, nErrGlob := exec.CommandContext(nCtx, "sh", "-c", buildRemoteWorkspaceGitScript(nestedReal, false, []string{nestedReal})).CombinedOutput()
		if nErrGlob != nil || string(nOutGlob) != "DIRTY "+nestedReal+"\n" {
			t.Fatalf("untracked :(glob)notes.txt remote probe: err=%v out=%q", nErrGlob, string(nOutGlob))
		}
		_ = os.Remove(globDirtyFile)

		// Repo-level core.excludesFile must fail closed locally & remotely!
		extExcl := filepath.Join(tmp, "ext-excludes")
		if err := os.WriteFile(extExcl, []byte("*.tmp\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, nestedRepo, "config", "core.excludesFile", extExcl)
		if res := probeLocalWorkspaceGit(nCtx, nestedRepo, false, []string{nestedRepo}); res.state != wsGitStateUnknown {
			t.Fatalf("repo-level core.excludesFile must fail closed locally, got %+v", res)
		}
		nOutExcl, nErrExcl := exec.CommandContext(nCtx, "sh", "-c", buildRemoteWorkspaceGitScript(nestedReal, false, []string{nestedReal})).CombinedOutput()
		if nErrExcl != nil || string(nOutExcl) != "UNKNOWN\n" {
			t.Fatalf("repo-level core.excludesFile must fail closed remotely, err=%v out=%q", nErrExcl, string(nOutExcl))
		}
		runTestGit(t, nestedRepo, "config", "--unset", "core.excludesFile")

		// FIFO at sub/.gitignore -> fails closed immediately!
		if mkErr2 := exec.Command("mkfifo", filepath.Join(nestedRepo, "build", ".gitignore")).Run(); mkErr2 == nil {
			checkFIFOFailClosed("build/.gitignore FIFO", nestedRepo, false, []string{nestedRepo})
		}
	}

	// Verify loose blob FD-exhaustion fallback: 146 distinct ~400 KiB incompressible
	// loose blobs (~57 MiB total: ~81 copied to 32 MiB, next 64 FD-pinned, last one
	// falls back to bounded copy up to 64 MiB) returns CLEAN in BOTH local & remote!
	fbRepo := filepath.Join(tmp, "loose-fd-fallback-repo")
	if err := os.MkdirAll(fbRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, fbRepo, "init", "-q")
	chunk := make([]byte, 400<<10)
	var rng2 uint64 = 0x123456789abcdef1
	for idx := 0; idx < 146; idx++ {
		for i := 0; i < len(chunk); i += 8 {
			rng2 ^= rng2 << 13
			rng2 ^= rng2 >> 7
			rng2 ^= rng2 << 17
			chunk[i] = byte(rng2)
			chunk[i+1] = byte(rng2 >> 8)
			chunk[i+2] = byte(rng2 >> 16)
			chunk[i+3] = byte(rng2 >> 24)
			chunk[i+4] = byte(rng2 >> 32)
			chunk[i+5] = byte(rng2 >> 40)
			chunk[i+6] = byte(rng2 >> 48)
			chunk[i+7] = byte(rng2 >> 56)
		}
		if err := os.WriteFile(filepath.Join(fbRepo, fmt.Sprintf("b-%03d.bin", idx)), chunk, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runTestGit(t, fbRepo, "add", ".")
	runTestGit(t, fbRepo, "commit", "-q", "-m", "146 medium loose blobs")
	fbReal, _ := filepath.EvalSymlinks(fbRepo)
	if res := probeLocalWorkspaceGit(ctx, fbRepo, false, []string{fbRepo}); res.state != wsGitStateClean {
		t.Fatalf("146x400KiB loose blobs FD-fallback local probe: got %+v, want clean", res)
	}
	if got := runRem(fbReal); got != "CLEAN "+fbReal+"\n" {
		t.Fatalf("146x400KiB loose blobs FD-fallback remote probe: got %q, want CLEAN", got)
	}
}

func TestProbeWorkspaceGitAttrSourceIgnoreBudgetAndGitFlush(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc/self/fd workspace git probe test")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not available")
	}

	tmp := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	runRemEnv := func(t *testing.T, dir string, extraEnv ...string) string {
		t.Helper()
		rctx, rcancel := context.WithTimeout(ctx, 4*time.Second)
		defer rcancel()
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(rctx, "sh", "-c", buildRemoteWorkspaceGitScript(realDir, false, []string{realDir}))
		if len(extraEnv) > 0 {
			cmd.Env = append(os.Environ(), extraEnv...)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("remote script failed for %s: err=%v out=%q", dir, err, string(out))
		}
		return string(out)
	}

	// 1. Controlled --attr-source tree during tracked content re-hash:
	//    nested .gitattributes + .git/info/attributes keep CRLF tracked files CLEAN
	//    after mtime bumps, while FIFO/symlink .gitattributes fail closed promptly.
	attrRepo := filepath.Join(tmp, "attr-repo")
	subDeep := filepath.Join(attrRepo, "sub dir", "deep")
	if err := os.MkdirAll(subDeep, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, attrRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(subDeep, ".gitattributes"), []byte("f.txt text eol=crlf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fPath := filepath.Join(subDeep, "f.txt")
	if err := os.WriteFile(fPath, []byte("hello\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	infoFPath := filepath.Join(attrRepo, "info_f.txt")
	if err := os.WriteFile(infoFPath, []byte("world\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(attrRepo, ".git", "info", "attributes"), []byte("info_f.txt text eol=crlf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, attrRepo, "add", ".")
	runTestGit(t, attrRepo, "commit", "-q", "-m", "init with nested gitattributes")

	bumpMtime := func(p string) {
		future := time.Now().Add(10 * time.Second)
		if err := os.Chtimes(p, future, future); err != nil {
			t.Fatal(err)
		}
	}
	bumpMtime(fPath)
	bumpMtime(infoFPath)

	attrReal, _ := filepath.EvalSymlinks(attrRepo)
	if res := probeLocalWorkspaceGit(ctx, attrRepo, false, []string{attrRepo}); res.state != wsGitStateClean {
		t.Fatalf("nested .gitattributes + mtime bump local probe: got %+v, want clean", res)
	}
	if got := runRemEnv(t, attrRepo); got != "CLEAN "+attrReal+"\n" {
		t.Fatalf("nested .gitattributes + mtime bump remote probe: got %q, want CLEAN", got)
	}

	// Root .gitattributes FIFO with tracked mtime bump must fail closed promptly (never block).
	rootAttrFIFO := filepath.Join(attrRepo, ".gitattributes")
	if err := exec.Command("mkfifo", rootAttrFIFO).Run(); err == nil {
		bumpMtime(fPath)
		fctx, fcancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		res := probeLocalWorkspaceGit(fctx, attrRepo, false, []string{attrRepo})
		fcancel()
		if res.state != wsGitStateUnknown {
			t.Fatalf("root .gitattributes FIFO local probe: got %+v, want unknown", res)
		}
		if got := runRemEnv(t, attrRepo); got != "UNKNOWN\n" {
			t.Fatalf("root .gitattributes FIFO remote probe: got %q, want UNKNOWN", got)
		}
		_ = os.Remove(rootAttrFIFO)
	}

	// Intermediate subdir .gitattributes FIFO must also fail closed promptly.
	subAttrPath := filepath.Join(attrRepo, "sub dir", ".gitattributes")
	if err := exec.Command("mkfifo", subAttrPath).Run(); err == nil {
		bumpMtime(fPath)
		fctx, fcancel := context.WithTimeout(ctx, 2500*time.Millisecond)
		res := probeLocalWorkspaceGit(fctx, attrRepo, false, []string{attrRepo})
		fcancel()
		if res.state != wsGitStateUnknown {
			t.Fatalf("sub/.gitattributes FIFO local probe: got %+v, want unknown", res)
		}
		if got := runRemEnv(t, attrRepo); got != "UNKNOWN\n" {
			t.Fatalf("sub/.gitattributes FIFO remote probe: got %q, want UNKNOWN", got)
		}
		_ = os.Remove(subAttrPath)
	}

	// Symlink at intermediate subdir .gitattributes must fail closed promptly.
	extAttr := filepath.Join(tmp, "external-attrs")
	if err := os.WriteFile(extAttr, []byte("* text=auto\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(extAttr, subAttrPath); err != nil {
		t.Fatal(err)
	}
	if res := probeLocalWorkspaceGit(ctx, attrRepo, false, []string{attrRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("sub/.gitattributes symlink local probe: got %+v, want unknown", res)
	}
	if got := runRemEnv(t, attrRepo); got != "UNKNOWN\n" {
		t.Fatalf("sub/.gitattributes symlink remote probe: got %q, want UNKNOWN", got)
	}
	_ = os.Remove(subAttrPath)

	// 2. Exact 16 MiB .gitignore budget boundary:
	//    16 x 1 MiB committed .gitignore files + a subsequent subdir WITHOUT
	//    .gitignore must remain CLEAN; adding a non-empty .gitignore beyond 16 MiB
	//    must fail closed as UNKNOWN.
	budgetRepo := filepath.Join(tmp, "ign-budget-repo")
	if err := os.MkdirAll(budgetRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, budgetRepo, "init", "-q")
	oneMiB := []byte(strings.Repeat("#"+strings.Repeat("a", 62)+"\n", (1<<20)/64))
	if len(oneMiB) != 1<<20 {
		t.Fatalf("unexpected oneMiB size %d", len(oneMiB))
	}
	for i := 0; i < 16; i++ {
		d := filepath.Join(budgetRepo, fmt.Sprintf("d%02d", i))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, ".gitignore"), oneMiB, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	extraDir := filepath.Join(budgetRepo, "z_extra")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extraDir, "clean.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, budgetRepo, "add", ".")
	runTestGit(t, budgetRepo, "commit", "-q", "-m", "exact 16MiB gitignore files")
	budgetReal, _ := filepath.EvalSymlinks(budgetRepo)
	if res := probeLocalWorkspaceGit(ctx, budgetRepo, false, []string{budgetRepo}); res.state != wsGitStateClean {
		t.Fatalf("exact 16MiB .gitignore + clean sibling dir local probe: got %+v, want clean", res)
	}
	if got := runRemEnv(t, budgetRepo); got != "CLEAN "+budgetReal+"\n" {
		t.Fatalf("exact 16MiB .gitignore + clean sibling dir remote probe: got %q, want CLEAN", got)
	}
	if err := os.WriteFile(filepath.Join(extraDir, ".gitignore"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := probeLocalWorkspaceGit(ctx, budgetRepo, false, []string{budgetRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("exceeding 16MiB .gitignore budget local probe: got %+v, want unknown", res)
	}
	if got := runRemEnv(t, budgetRepo); got != "UNKNOWN\n" {
		t.Fatalf("exceeding 16MiB .gitignore budget remote probe: got %q, want UNKNOWN", got)
	}

	// 3. Inherited GIT_FLUSH=0 must NOT stall interactive check-ignore locally or remotely.
	flushRepo := filepath.Join(tmp, "flush-repo")
	if err := os.MkdirAll(flushRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, flushRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(flushRepo, ".gitignore"), []byte("*.ignored\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flushRepo, "a.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, flushRepo, "add", ".")
	runTestGit(t, flushRepo, "commit", "-q", "-m", "init flush repo")
	if err := os.WriteFile(filepath.Join(flushRepo, "skip1.ignored"), []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(flushRepo, "skip2.ignored"), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	flushReal, _ := filepath.EvalSymlinks(flushRepo)
	t.Setenv("GIT_FLUSH", "0")
	fctx, fcancel := context.WithTimeout(ctx, 3*time.Second)
	resClean := probeLocalWorkspaceGit(fctx, flushRepo, false, []string{flushRepo})
	fcancel()
	if resClean.state != wsGitStateClean {
		t.Fatalf("GIT_FLUSH=0 clean repo local probe: got %+v, want clean", resClean)
	}
	if got := runRemEnv(t, flushRepo, "GIT_FLUSH=0"); got != "CLEAN "+flushReal+"\n" {
		t.Fatalf("GIT_FLUSH=0 clean repo remote probe: got %q, want CLEAN", got)
	}
	if err := os.WriteFile(filepath.Join(flushRepo, "untracked.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fctx2, fcancel2 := context.WithTimeout(ctx, 3*time.Second)
	resDirty := probeLocalWorkspaceGit(fctx2, flushRepo, false, []string{flushRepo})
	fcancel2()
	if resDirty.state != wsGitStateDirty {
		t.Fatalf("GIT_FLUSH=0 dirty repo local probe: got %+v, want dirty", resDirty)
	}
	if got := runRemEnv(t, flushRepo, "GIT_FLUSH=0"); got != "DIRTY "+flushReal+"\n" {
		t.Fatalf("GIT_FLUSH=0 dirty repo remote probe: got %q, want DIRTY", got)
	}

	// 4. Packed repository pack/idx mtime invariance + skip-worktree .gitattributes index fallback:
	//    (a) When worktree .gitattributes already exists inside .git/objects/pack, writing
	//        the private attr tree in isolated attrobj must NEVER freshen pack/idx mtimes.
	//    (b) When root and subdir .gitattributes are absent in the worktree (skip-worktree),
	//        falling back to stage-0 index blobs keeps CRLF files CLEAN on forced re-hash.
	packRepo := filepath.Join(tmp, "pack-attr-repo")
	packSub := filepath.Join(packRepo, "sub")
	if err := os.MkdirAll(packSub, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, packRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(packRepo, ".gitattributes"), []byte("a.txt text eol=crlf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(packSub, ".gitattributes"), []byte("b.txt text eol=crlf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	packA := filepath.Join(packRepo, "a.txt")
	packB := filepath.Join(packSub, "b.txt")
	if err := os.WriteFile(packA, []byte("hello\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(packB, []byte("world\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, packRepo, "add", ".")
	runTestGit(t, packRepo, "commit", "-q", "-m", "packed attr repo")
	runTestGit(t, packRepo, "repack", "-adq")

	packDir := filepath.Join(packRepo, ".git", "objects", "pack")
	packEntries, err := os.ReadDir(packDir)
	if err != nil || len(packEntries) == 0 {
		t.Fatalf("expected packfiles in %s, err=%v len=%d", packDir, err, len(packEntries))
	}
	// Remove any .rev file so packed & skip-worktree tests explicitly cover .rev-less packs.
	for _, ent := range packEntries {
		if strings.HasSuffix(ent.Name(), ".rev") {
			_ = os.Remove(filepath.Join(packDir, ent.Name()))
		}
	}
	packEntries, err = os.ReadDir(packDir)
	if err != nil || len(packEntries) == 0 {
		t.Fatalf("expected packfiles after removing .rev in %s, err=%v", packDir, err)
	}
	oldTime := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
	packMtimesBefore := make(map[string]int64, len(packEntries))
	for _, ent := range packEntries {
		p := filepath.Join(packDir, ent.Name())
		if err := os.Chtimes(p, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		packMtimesBefore[ent.Name()] = fi.ModTime().UnixNano()
	}
	assertPackMtimesUnchanged := func(label string) {
		t.Helper()
		for name, want := range packMtimesBefore {
			fi, err := os.Stat(filepath.Join(packDir, name))
			if err != nil {
				t.Fatalf("%s: stat %s: %v", label, name, err)
			}
			if got := fi.ModTime().UnixNano(); got != want {
				t.Fatalf("%s: pack file %s mtime changed: before=%d after=%d", label, name, want, got)
			}
		}
	}

	packReal, _ := filepath.EvalSymlinks(packRepo)
	bumpMtime(packA)
	bumpMtime(packB)
	if res := probeLocalWorkspaceGit(ctx, packRepo, false, []string{packRepo}); res.state != wsGitStateClean {
		t.Fatalf("packed repo with worktree .gitattributes local probe: got %+v, want clean", res)
	}
	assertPackMtimesUnchanged("local packed probe with worktree .gitattributes")
	if got := runRemEnv(t, packRepo); got != "CLEAN "+packReal+"\n" {
		t.Fatalf("packed repo with worktree .gitattributes remote probe: got %q, want CLEAN", got)
	}
	assertPackMtimesUnchanged("remote packed probe with worktree .gitattributes")

	// Mark both .gitattributes files skip-worktree and remove them from the worktree.
	runTestGit(t, packRepo, "update-index", "--skip-worktree", ".gitattributes", "sub/.gitattributes")
	if err := os.Remove(filepath.Join(packRepo, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(packSub, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	bumpMtime(packA)
	bumpMtime(packB)
	if res := probeLocalWorkspaceGit(ctx, packRepo, false, []string{packRepo}); res.state != wsGitStateClean {
		t.Fatalf("skip-worktree .gitattributes index fallback local probe: got %+v, want clean", res)
	}
	assertPackMtimesUnchanged("local skip-worktree fallback probe")
	if got := runRemEnv(t, packRepo); got != "CLEAN "+packReal+"\n" {
		t.Fatalf("skip-worktree .gitattributes index fallback remote probe: got %q, want CLEAN", got)
	}
	assertPackMtimesUnchanged("remote skip-worktree fallback probe")

	// 5. Index fallback .gitattributes must enforce the exact same 1 MiB single-file
	//    and 16 MiB shared total budget as worktree .gitattributes!
	//    (a) Single oversized (>1 MiB) skip-worktree .gitattributes in index -> UNKNOWN.
	bigIdxAttrRepo := filepath.Join(tmp, "big-idx-attr-repo")
	if err := os.MkdirAll(bigIdxAttrRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bigIdxAttrRepo, "init", "-q")
	overOneMiB := append(append([]byte{}, oneMiB...), []byte("#over\n")...)
	if err := os.WriteFile(filepath.Join(bigIdxAttrRepo, ".gitattributes"), overOneMiB, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bigIdxAttrRepo, "a.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bigIdxAttrRepo, "add", ".")
	runTestGit(t, bigIdxAttrRepo, "commit", "-q", "-m", "oversized index gitattributes")
	runTestGit(t, bigIdxAttrRepo, "update-index", "--skip-worktree", ".gitattributes")
	if err := os.Remove(filepath.Join(bigIdxAttrRepo, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	if res := probeLocalWorkspaceGit(ctx, bigIdxAttrRepo, false, []string{bigIdxAttrRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("oversized skip-worktree .gitattributes index fallback local probe: got %+v, want unknown", res)
	}
	if got := runRemEnv(t, bigIdxAttrRepo); got != "UNKNOWN\n" {
		t.Fatalf("oversized skip-worktree .gitattributes index fallback remote probe: got %q, want UNKNOWN", got)
	}

	//    (b) Shared 16 MiB total budget across worktree + index fallback .gitattributes:
	//        16 x 1 MiB worktree .gitattributes + 1 non-empty skip-worktree .gitattributes -> UNKNOWN.
	sharedAttrRepo := filepath.Join(tmp, "shared-attr-budget-repo")
	if err := os.MkdirAll(sharedAttrRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, sharedAttrRepo, "init", "-q")
	for i := 0; i < 16; i++ {
		d := filepath.Join(sharedAttrRepo, fmt.Sprintf("a%02d", i))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, ".gitattributes"), oneMiB, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "f.txt"), []byte("ok\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	fbDir := filepath.Join(sharedAttrRepo, "z_fb")
	if err := os.MkdirAll(fbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fbDir, ".gitattributes"), []byte("* text=auto\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fbDir, "f.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, sharedAttrRepo, "add", ".")
	runTestGit(t, sharedAttrRepo, "commit", "-q", "-m", "shared 16MiB attr budget")
	runTestGit(t, sharedAttrRepo, "update-index", "--skip-worktree", "z_fb/.gitattributes")
	if err := os.Remove(filepath.Join(fbDir, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	if res := probeLocalWorkspaceGit(ctx, sharedAttrRepo, false, []string{sharedAttrRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("shared 16MiB worktree+index attr budget local probe: got %+v, want unknown", res)
	}
	if got := runRemEnv(t, sharedAttrRepo); got != "UNKNOWN\n" {
		t.Fatalf("shared 16MiB worktree+index attr budget remote probe: got %q, want UNKNOWN", got)
	}

	// 6. Verify verifyGitBlobOID digest checks and confirm buildSnapshotAttrTree
	//    stores index-fallback .gitattributes as a private nonce-salted blob inside
	//    snap.attrObjectDir (different OID from the repo's pack/loose object so
	//    git status can never read a live FD even on pack-first Git versions).
	if !verifyGitBlobOID([]byte("hello\n"), "ce013625030ba8dba906f756967f9e9ca394464a") {
		t.Fatal("verifyGitBlobOID failed valid SHA-1 blob")
	}
	if verifyGitBlobOID([]byte("hello!\n"), "ce013625030ba8dba906f756967f9e9ca394464a") {
		t.Fatal("verifyGitBlobOID accepted mutated content for SHA-1 blob")
	}
	origAttrOut, err := exec.Command("git", "-C", packRepo, "rev-parse", "HEAD:.gitattributes").Output()
	if err != nil {
		t.Fatalf("rev-parse HEAD:.gitattributes failed: %v", err)
	}
	origAttrOID := strings.TrimSpace(string(origAttrOut))
	disc, topFD, gdFD, cdFD := discoverLocalGitRepoFD(packReal, false, []string{packReal})
	if disc.kind != wsGitDiscRepo {
		t.Fatalf("expected repo discovery for packRepo, got %+v", disc)
	}
	defer cdFD.Close()
	defer gdFD.Close()
	defer topFD.Close()
	snap, err := createLocalGitSnapshot(ctx, topFD, gdFD, cdFD, false, disc)
	if err != nil {
		t.Fatalf("createLocalGitSnapshot failed: %v", err)
	}
	defer snap.cleanup()
	attrTreeOID, err := buildSnapshotAttrTree(ctx, topFD, snap)
	if err != nil {
		t.Fatalf("buildSnapshotAttrTree failed: %v", err)
	}
	treeCmd := exec.CommandContext(ctx, "git", "--git-dir="+snap.gitDir, "ls-tree", attrTreeOID, ".gitattributes")
	treeCmd.Env = withEnvOverride(withoutEnvKey(buildSnapshotGitEnv(snap), "GIT_ALTERNATE_OBJECT_DIRECTORIES"), "GIT_OBJECT_DIRECTORY", snap.attrObjectDir)
	treeOut, err := treeCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ls-tree on private attrobj failed: err=%v out=%q", err, string(treeOut))
	}
	fields := strings.Fields(string(treeOut))
	if len(fields) < 3 || !isValidHexOID(fields[2]) {
		t.Fatalf("unexpected ls-tree output %q", string(treeOut))
	}
	privateAttrOID := fields[2]
	if privateAttrOID == origAttrOID {
		t.Fatalf("expected private salted attr OID != repo OID %s", origAttrOID)
	}
	privateLoosePath := filepath.Join(snap.attrObjectDir, privateAttrOID[:2], privateAttrOID[2:])
	if _, serr := os.Stat(privateLoosePath); serr != nil {
		t.Fatalf("expected private salted attr blob at %s: %v", privateLoosePath, serr)
	}

	// 7. Delta-compressed skip-worktree .gitattributes regression tests (local & remote):
	//    (a) Normal small delta (~31 KiB against ~52 KiB base) -> CLEAN on forced re-hash.
	//    (b) Oversized delta base (~780 KiB <= 1 MiB blob delta against ~5.72 MiB > 4 MiB base)
	//        -> fails closed as UNKNOWN locally & remotely, AND runtime GIT_ALLOC_LIMIT=4m on
	//        cat-file blob independently aborts the oversized base allocation.
	makeDeltaAttrRepo := func(name string, bigLines, smallLines int) (string, string, string) {
		r := filepath.Join(tmp, name)
		if err := os.MkdirAll(r, 0o755); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, r, "init", "-q")
		var bigBuf, smallBuf strings.Builder
		for i := 0; i < bigLines; i++ {
			line := fmt.Sprintf("# line-%07d-abcdefghijklmnopqrstuvwxyz0123456789\n", i)
			bigBuf.WriteString(line)
			if i < smallLines {
				smallBuf.WriteString(line)
			}
		}
		smallBuf.WriteString("a.txt text eol=crlf\n")
		if err := os.WriteFile(filepath.Join(r, ".gitattributes"), []byte(smallBuf.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		aPath := filepath.Join(r, "a.txt")
		if err := os.WriteFile(aPath, []byte("hello\r\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, r, "add", ".")
		runTestGit(t, r, "commit", "-q", "-m", "v1 small attr")
		if err := os.WriteFile(filepath.Join(r, ".gitattributes"), []byte(bigBuf.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		runTestGit(t, r, "add", ".gitattributes")
		runTestGit(t, r, "commit", "-q", "-m", "v2 big base")
		runTestGit(t, r, "tag", "keep-big")
		runTestGit(t, r, "reset", "--hard", "-q", "HEAD~1")
		runTestGit(t, r, "repack", "-adfq")

		oidOut, err := exec.Command("git", "-C", r, "rev-parse", "HEAD:.gitattributes").Output()
		if err != nil {
			t.Fatalf("%s rev-parse failed: %v", name, err)
		}
		oid := strings.TrimSpace(string(oidOut))
		chkCmd := exec.Command("git", "-C", r, "cat-file", "--batch-check=%(objecttype) %(objectsize) %(deltabase)")
		chkCmd.Stdin = strings.NewReader(oid + "\n")
		chkOut, err := chkCmd.Output()
		if err != nil {
			t.Fatalf("%s batch-check failed: %v", name, err)
		}
		parts := strings.Fields(string(chkOut))
		if len(parts) != 3 || parts[2] == strings.Repeat("0", len(parts[2])) {
			t.Fatalf("%s expected delta-compressed .gitattributes blob, got %q", name, string(chkOut))
		}

		runTestGit(t, r, "update-index", "--skip-worktree", ".gitattributes")
		if err := os.Remove(filepath.Join(r, ".gitattributes")); err != nil {
			t.Fatal(err)
		}
		bumpMtime(aPath)
		rReal, _ := filepath.EvalSymlinks(r)
		return r, rReal, oid
	}

	smallDeltaRepo, smallDeltaReal, _ := makeDeltaAttrRepo("delta-small-attr", 1000, 600)
	if res := probeLocalWorkspaceGit(ctx, smallDeltaRepo, false, []string{smallDeltaRepo}); res.state != wsGitStateClean {
		t.Fatalf("small delta-compressed skip-worktree .gitattributes local probe: got %+v, want clean", res)
	}
	if got := runRemEnv(t, smallDeltaRepo); got != "CLEAN "+smallDeltaReal+"\n" {
		t.Fatalf("small delta-compressed skip-worktree .gitattributes remote probe: got %q, want CLEAN", got)
	}

	bigDeltaRepo, _, bigDeltaOID := makeDeltaAttrRepo("delta-big-base-attr", 110000, 15000)
	if res := probeLocalWorkspaceGit(ctx, bigDeltaRepo, false, []string{bigDeltaRepo}); res.state != wsGitStateUnknown {
		t.Fatalf("oversized delta-base skip-worktree .gitattributes local probe: got %+v, want unknown", res)
	}
	if got := runRemEnv(t, bigDeltaRepo); got != "UNKNOWN\n" {
		t.Fatalf("oversized delta-base skip-worktree .gitattributes remote probe: got %q, want UNKNOWN", got)
	}
	// Independently verify the runtime GIT_ALLOC_LIMIT=4m cap on cat-file blob aborts
	// unpacking the >4 MiB delta base even if batch-check were bypassed.
	capCmd := exec.CommandContext(ctx, "git", "-C", bigDeltaRepo,
		"-c", "core.bigFileThreshold=1m",
		"-c", "core.deltaBaseCacheLimit=2m",
		"-c", "core.packedGitWindowSize=1m",
		"-c", "core.packedGitLimit=4m",
		"cat-file", "blob", bigDeltaOID)
	capCmd.Env = withEnvOverride(os.Environ(), "GIT_ALLOC_LIMIT", "4m")
	capOut, capErr := capCmd.CombinedOutput()
	if capErr == nil || !strings.Contains(string(capOut), "over limit") {
		t.Fatalf("expected GIT_ALLOC_LIMIT=4m to abort oversized delta base, err=%v out=%q", capErr, string(capOut))
	}

	// 8. Corrupt self-cyclic REF_DELTA packfile on a skip-worktree .gitattributes:
	//    cat-file --batch-check MUST abort cleanly within memory & time caps (never
	//    looping or OOMing while resolving objecttype), failing closed as UNKNOWN
	//    both locally and remotely!
	cycRepo := filepath.Join(tmp, "cyclic-ref-delta-attr")
	if err := os.MkdirAll(cycRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, cycRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(cycRepo, ".gitattributes"), []byte("a.txt text eol=crlf\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cycRepo, "a.txt"), []byte("hello\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, cycRepo, "add", ".")
	runTestGit(t, cycRepo, "commit", "-q", "-m", "init cyclic attr repo")
	cycOIDOut, err := exec.Command("git", "-C", cycRepo, "rev-parse", "HEAD:.gitattributes").Output()
	if err != nil {
		t.Fatalf("cyclic repo rev-parse failed: %v", err)
	}
	cycOIDHex := strings.TrimSpace(string(cycOIDOut))
	cycOIDBytes, err := hex.DecodeString(cycOIDHex)
	if err != nil || len(cycOIDBytes) != 20 {
		t.Fatalf("invalid cyclic oid %q: %v", cycOIDHex, err)
	}
	// Remove loose attr blob and write a 1-object pack v2 + idx v2 whose
	// OBJ_REF_DELTA base OID points to ITSELF.
	if err := os.Remove(filepath.Join(cycRepo, ".git", "objects", cycOIDHex[:2], cycOIDHex[2:])); err != nil {
		t.Fatal(err)
	}
	cycPackDir := filepath.Join(cycRepo, ".git", "objects", "pack")
	if err := os.MkdirAll(cycPackDir, 0o755); err != nil {
		t.Fatal(err)
	}
	rawDelta := append([]byte{10, 10, 10}, []byte("0123456789")...)
	var zbuf bytes.Buffer
	zw := zlib.NewWriter(&zbuf)
	_, _ = zw.Write(rawDelta)
	_ = zw.Close()
	zdelta := zbuf.Bytes()
	objHdr := byte((7 << 4) | len(rawDelta)) // OBJ_REF_DELTA=7, size=13
	var packBody bytes.Buffer
	packBody.WriteString("PACK")
	_ = binary.Write(&packBody, binary.BigEndian, uint32(2))
	_ = binary.Write(&packBody, binary.BigEndian, uint32(1))
	packBody.WriteByte(objHdr)
	packBody.Write(cycOIDBytes)
	packBody.Write(zdelta)
	packSHA := sha1.Sum(packBody.Bytes())
	packBytes := append(packBody.Bytes(), packSHA[:]...)

	var idxBody bytes.Buffer
	idxBody.Write([]byte{0xff, 't', 'O', 'c'})
	_ = binary.Write(&idxBody, binary.BigEndian, uint32(2))
	for b := 0; b < 256; b++ {
		var cnt uint32
		if b >= int(cycOIDBytes[0]) {
			cnt = 1
		}
		_ = binary.Write(&idxBody, binary.BigEndian, cnt)
	}
	idxBody.Write(cycOIDBytes)
	var crcInput bytes.Buffer
	crcInput.WriteByte(objHdr)
	crcInput.Write(cycOIDBytes)
	crcInput.Write(zdelta)
	_ = binary.Write(&idxBody, binary.BigEndian, crc32.ChecksumIEEE(crcInput.Bytes()))
	_ = binary.Write(&idxBody, binary.BigEndian, uint32(12))
	idxBody.Write(packSHA[:])
	idxSHA := sha1.Sum(idxBody.Bytes())
	idxBytes := append(idxBody.Bytes(), idxSHA[:]...)

	packBase := "pack-" + hex.EncodeToString(packSHA[:])
	if err := os.WriteFile(filepath.Join(cycPackDir, packBase+".pack"), packBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cycPackDir, packBase+".idx"), idxBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, cycRepo, "update-index", "--skip-worktree", ".gitattributes")
	if err := os.Remove(filepath.Join(cycRepo, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	bumpMtime(filepath.Join(cycRepo, "a.txt"))

	cctx, ccancel := context.WithTimeout(ctx, 2500*time.Millisecond)
	resCyc := probeLocalWorkspaceGit(cctx, cycRepo, false, []string{cycRepo})
	ccancel()
	if resCyc.state != wsGitStateUnknown {
		t.Fatalf("corrupt cyclic REF_DELTA .gitattributes local probe: got %+v, want unknown", resCyc)
	}
	if got := runRemEnv(t, cycRepo); got != "UNKNOWN\n" {
		t.Fatalf("corrupt cyclic REF_DELTA .gitattributes remote probe: got %q, want UNKNOWN", got)
	}

	// 9. Large .rev-less pack (9,000 objects) with an OFS_DELTA skip-worktree .gitattributes:
	//    Verify BOTH local and remote probes return CLEAN without allocating an in-memory
	//    reverse index, AND independently prove under GIT_ALLOC_LIMIT=128k (< 9000*16 = 144 KB)
	//    that %(objecttype) %(objectsize) + cat-file blob succeed while %(deltabase) fails.
	bigRevlessRepo := filepath.Join(tmp, "large-revless-ofs-delta")
	if err := os.MkdirAll(bigRevlessRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, bigRevlessRepo, "init", "-q")
	var fi bytes.Buffer
	attrSmall := strings.Repeat("# pad\n", 30) + "a.txt text eol=crlf\n"
	attrLarge := strings.Repeat("# pad\n", 60) + "a.txt text eol=crlf\n# extra extra extra!\n"
	fmt.Fprintf(&fi, "blob\nmark :1\ndata %d\n%s", len(attrSmall), attrSmall)
	fmt.Fprintf(&fi, "blob\nmark :2\ndata %d\n%s", len(attrLarge), attrLarge)
	fi.WriteString("blob\nmark :3\ndata 6\nhello\n")
	for i := 4; i < 9004; i++ {
		p := fmt.Sprintf("obj-%d\n", i)
		fmt.Fprintf(&fi, "blob\nmark :%d\ndata %d\n%s", i, len(p), p)
	}
	fi.WriteString("commit refs/heads/main\ncommitter Test <test@example.com> 1700000000 +0000\ndata 2\nv1\n")
	fi.WriteString("M 100644 :1 .gitattributes\nM 100644 :3 a.txt\n")
	for i := 4; i < 9004; i++ {
		fmt.Fprintf(&fi, "M 100644 :%d f/%05d\n", i, i)
	}
	fi.WriteString("commit refs/tags/keep-big\ncommitter Test <test@example.com> 1700000001 +0000\ndata 2\nv2\nfrom refs/heads/main\n")
	fi.WriteString("M 100644 :2 .gitattributes\n")
	fiCmd := exec.CommandContext(ctx, "git", "-C", bigRevlessRepo, "fast-import", "--quiet")
	fiCmd.Stdin = &fi
	if out, err := fiCmd.CombinedOutput(); err != nil {
		t.Fatalf("fast-import failed: %v\n%s", err, string(out))
	}
	runTestGit(t, bigRevlessRepo, "checkout", "-q", "-f", "main")
	runTestGit(t, bigRevlessRepo, "-c", "pack.writeReverseIndex=false", "repack", "-adfq")
	revlessPackDir := filepath.Join(bigRevlessRepo, ".git", "objects", "pack")
	revlessEnts, err := os.ReadDir(revlessPackDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range revlessEnts {
		if strings.HasSuffix(ent.Name(), ".rev") {
			_ = os.Remove(filepath.Join(revlessPackDir, ent.Name()))
		}
	}
	ofsOIDOut, err := exec.Command("git", "-C", bigRevlessRepo, "rev-parse", "HEAD:.gitattributes").Output()
	if err != nil {
		t.Fatalf("revless rev-parse failed: %v", err)
	}
	ofsOID := strings.TrimSpace(string(ofsOIDOut))
	// Confirm the attr blob is actually an OFS_DELTA in the .rev-less pack.
	dbChk := exec.Command("git", "-C", bigRevlessRepo, "cat-file", "--batch-check=%(objecttype) %(objectsize) %(deltabase)")
	dbChk.Stdin = strings.NewReader(ofsOID + "\n")
	dbOut, err := dbChk.Output()
	if err != nil {
		t.Fatalf("revless unconstrained deltabase check failed: %v", err)
	}
	dbFields := strings.Fields(string(dbOut))
	if len(dbFields) != 3 || dbFields[2] == strings.Repeat("0", len(dbFields[2])) {
		t.Fatalf("expected OFS_DELTA .gitattributes in .rev-less pack, got %q", string(dbOut))
	}
	// Under 128k alloc limit (< 9000*16 revindex), %(deltabase) fails while
	// %(objecttype) %(objectsize) + cat-file blob succeed with zero revindex allocation.
	env128k := withEnvOverride(os.Environ(), "GIT_ALLOC_LIMIT", "128k")
	db128 := exec.Command("git", "-C", bigRevlessRepo, "cat-file", "--batch-check=%(objecttype) %(objectsize) %(deltabase)")
	db128.Env = env128k
	db128.Stdin = strings.NewReader(ofsOID + "\n")
	if db128Out, db128Err := db128.CombinedOutput(); db128Err == nil {
		t.Fatalf("expected %%(deltabase) under 128k on 9k .rev-less pack to hit revindex limit, got %q", string(db128Out))
	}
	noDb128 := exec.Command("git", "-C", bigRevlessRepo,
		"-c", "core.bigFileThreshold=1m", "-c", "core.deltaBaseCacheLimit=2m",
		"-c", "core.packedGitWindowSize=1m", "-c", "core.packedGitLimit=4m",
		"cat-file", "--batch-check=%(objecttype) %(objectsize)")
	noDb128.Env = env128k
	noDb128.Stdin = strings.NewReader(ofsOID + "\n")
	if noDbOut, noDbErr := noDb128.CombinedOutput(); noDbErr != nil {
		t.Fatalf("expected %%(objecttype) %%(objectsize) under 128k to succeed without revindex, err=%v out=%q", noDbErr, string(noDbOut))
	}

	runTestGit(t, bigRevlessRepo, "update-index", "--skip-worktree", ".gitattributes")
	if err := os.Remove(filepath.Join(bigRevlessRepo, ".gitattributes")); err != nil {
		t.Fatal(err)
	}
	bumpMtime(filepath.Join(bigRevlessRepo, "a.txt"))
	bigRevlessReal, _ := filepath.EvalSymlinks(bigRevlessRepo)
	if res := probeLocalWorkspaceGit(ctx, bigRevlessRepo, false, []string{bigRevlessRepo}); res.state != wsGitStateClean {
		t.Fatalf("large .rev-less OFS_DELTA skip-worktree local probe: got %+v, want clean", res)
	}
	if got := runRemEnv(t, bigRevlessRepo); got != "CLEAN "+bigRevlessReal+"\n" {
		t.Fatalf("large .rev-less OFS_DELTA skip-worktree remote probe: got %q, want CLEAN", got)
	}

	// 10. Remote startup-phase timeout & child-process reaping regression test:
	//     Wrap git so that ls-files stays alive while check-ignore stalls right on
	//     startup; verify the remote Python script terminates on its own 7.5s
	//     deadline printing UNKNOWN, leaves ZERO surviving git child processes,
	//     and removes all herdrem-wsg-* temp snapshot directories.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	stallRepo := filepath.Join(tmp, "remote-stall-repo")
	if err := os.MkdirAll(stallRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, stallRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(stallRepo, "a.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runTestGit(t, stallRepo, "add", ".")
	runTestGit(t, stallRepo, "commit", "-q", "-m", "init stall repo")
	stallReal, _ := filepath.EvalSymlinks(stallRepo)

	shimDir := filepath.Join(tmp, "git-shim-bin")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidLog := filepath.Join(tmp, "shim-pids.log")
	isoTmp := filepath.Join(tmp, "iso-tmp")
	if err := os.MkdirAll(isoTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	shimScript := fmt.Sprintf(`#!/bin/sh
for arg in "$@"; do
  if [ "$arg" = "check-ignore" ]; then
    printf '%%s\n%%s\n' "$$" "$PPID" >> %s
    exec sleep 30
  fi
  if [ "$arg" = "ls-files" ]; then
    for a2 in "$@"; do
      if [ "$a2" = "--stage" ]; then
        exec %s "$@"
      fi
    done
    printf '%%s\n%%s\n' "$$" "$PPID" >> %s
    exec sleep 30
  fi
done
exec %s "$@"
`, wsShellQuote(pidLog), wsShellQuote(realGit), wsShellQuote(pidLog), wsShellQuote(realGit))
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shimScript), 0o755); err != nil {
		t.Fatal(err)
	}

	sctx, scancel := context.WithTimeout(ctx, 12*time.Second)
	defer scancel()
	stallCmd := exec.CommandContext(sctx, "sh", "-c", buildRemoteWorkspaceGitScript(stallReal, false, []string{stallReal}))
	stallEnv := withEnvOverride(os.Environ(), "PATH", shimDir+":"+os.Getenv("PATH"))
	stallEnv = withEnvOverride(stallEnv, "TMPDIR", isoTmp)
	stallCmd.Env = stallEnv
	stallOut, stallErr := stallCmd.CombinedOutput()
	if stallErr != nil {
		t.Fatalf("remote startup-stall probe failed to exit cleanly on internal deadline: err=%v out=%q", stallErr, string(stallOut))
	}
	if string(stallOut) != "UNKNOWN\n" {
		t.Fatalf("remote startup-stall probe output: got %q, want UNKNOWN\\n", string(stallOut))
	}
	pidRaw, err := os.ReadFile(pidLog)
	if err != nil {
		t.Fatalf("expected shim pid log at %s: %v", pidLog, err)
	}
	pidLines := strings.Fields(string(pidRaw))
	seenPIDs := make(map[int]bool, len(pidLines))
	for _, ps := range pidLines {
		pid, perr := strconv.Atoi(ps)
		if perr != nil || pid <= 1 {
			t.Fatalf("invalid shim pid %q", ps)
		}
		seenPIDs[pid] = true
	}
	if len(seenPIDs) < 3 {
		t.Fatalf("expected worker + ls-files + check-ignore pids (>=3 unique), got %v", pidLines)
	}
	for pid := range seenPIDs {
		if kerr := syscall.Kill(pid, 0); kerr != syscall.ESRCH {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("remote worker/child pid %d survived supervisor timeout (kill(0) err=%v)", pid, kerr)
		}
	}
	leftoverTmp, err := os.ReadDir(isoTmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range leftoverTmp {
		if strings.HasPrefix(ent.Name(), "herdrem-wsg-") {
			t.Fatalf("leftover temp snapshot dir after remote timeout: %s", ent.Name())
		}
	}

	// Also verify SIGTERM wakes the supervisor immediately via set_wakeup_fd,
	// reaps both the worker and all Git grandchildren via PR_SET_CHILD_SUBREAPER,
	// and cleans up all herdrem-wsg-* directories within < 2s.
	_ = os.Remove(pidLog)
	tctx, tcancel := context.WithTimeout(ctx, 8*time.Second)
	defer tcancel()
	termCmd := exec.CommandContext(tctx, "sh", "-c", buildRemoteWorkspaceGitScript(stallReal, false, []string{stallReal}))
	termCmd.Env = stallEnv
	var termOut bytes.Buffer
	termCmd.Stdout = &termOut
	termCmd.Stderr = &termOut
	if err := termCmd.Start(); err != nil {
		t.Fatalf("start remote SIGTERM probe: %v", err)
	}
	waitStart := time.Now()
	var termPIDs map[int]bool
	for time.Since(waitStart) < 3*time.Second {
		if raw, rerr := os.ReadFile(pidLog); rerr == nil {
			m := make(map[int]bool)
			for _, ps := range strings.Fields(string(raw)) {
				if pid, perr := strconv.Atoi(ps); perr == nil && pid > 1 {
					m[pid] = true
				}
			}
			if len(m) >= 3 {
				termPIDs = m
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if len(termPIDs) < 3 {
		_ = termCmd.Process.Kill()
		_ = termCmd.Wait()
		t.Fatalf("timed out waiting for shim pids before SIGTERM, got %v", termPIDs)
	}
	sigSent := time.Now()
	if err := termCmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("send SIGTERM to supervisor: %v", err)
	}
	if err := termCmd.Wait(); err != nil {
		t.Fatalf("remote supervisor did not exit cleanly on SIGTERM: err=%v out=%q", err, termOut.String())
	}
	if elapsed := time.Since(sigSent); elapsed > 2*time.Second {
		t.Fatalf("remote supervisor took too long (%v) to handle SIGTERM", elapsed)
	}
	if termOut.String() != "UNKNOWN\n" {
		t.Fatalf("remote supervisor SIGTERM output: got %q, want UNKNOWN\\n", termOut.String())
	}
	for pid := range termPIDs {
		if kerr := syscall.Kill(pid, 0); kerr != syscall.ESRCH {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("remote worker/child pid %d survived SIGTERM cleanup (kill(0) err=%v)", pid, kerr)
		}
	}
	leftoverTermTmp, err := os.ReadDir(isoTmp)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range leftoverTermTmp {
		if strings.HasPrefix(ent.Name(), "herdrem-wsg-") {
			t.Fatalf("leftover temp snapshot dir after SIGTERM: %s", ent.Name())
		}
	}

	// Verify TMPDIR containing a newline fails closed cleanly as UNKNOWN without
	// touching or deleting the prefix directory before the newline!
	victimDir := filepath.Join(tmp, "victim-keep-me")
	if err := os.MkdirAll(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	victimMarker := filepath.Join(victimDir, "precious.txt")
	if err := os.WriteFile(victimMarker, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	nlTmp := victimDir + "\nignored-suffix"
	if got := runRemEnv(t, stallRepo, "TMPDIR="+nlTmp); got != "UNKNOWN\n" {
		t.Fatalf("newline TMPDIR remote probe: got %q, want UNKNOWN\\n", got)
	}
	if _, err := os.Stat(victimMarker); err != nil {
		t.Fatalf("victim marker must remain untouched when TMPDIR contains newline: %v", err)
	}
}

func TestBuildRemoteWorkspaceGitScriptHardening(t *testing.T) {
	// Remote probe script must fail closed without /proc/$$/fd or python3,
	// discover repos strictly via non-blocking FDs (zero live git rev-parse),
	// disable MIDX & commit-graph and pin only fullmatch-allowlisted pack-set files
	// individually via /proc/self/fd/<N>, validate all snapshot configs BEFORE
	// loading objects, copy/FD-pin (with bounded-copy fallback) only verified
	// reachable loose objects, scan untracked worktree entries via non-blocking
	// O_NOFOLLOW|O_NONBLOCK DFS + check-ignore (never --untracked-files=normal),
	// copy verified HEAD ref chain or validated reftable tables.list entries by
	// backend, isolate objects/info against alternates, stream status & ls-files
	// in O(1) memory with raw UTF-8 byte gitlink budget, isolate submodules with
	// --ignore-submodules=all + recursive probing, parse split-index without
	// touching mtimes, and reject [include].
	script := buildRemoteWorkspaceGitScript("/repo", false, []string{"/repo"})
	for _, want := range []string{
		`[ -d "/proc/$$/fd" ] && command -v python3 >/dev/null 2>&1 || { echo UNKNOWN; exit 0; }`,
		`O_DIR = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_NONBLOCK`,
		`O_REG = os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK`,
		`GIT_NO_LAZY_FETCH=1`,
		`core.multiPackIndex=false`,
		`core.commitGraph=false`,
		`SAFE_PACK_RE.fullmatch(nm)`,
		`SAFE_REFTABLE_RE.fullmatch(ln)`,
		`def discover_repo_fd(`,
		`def copy_head_ref_chain(`,
		`def copy_reftable_files(`,
		`def detect_snapshot_refstorage(`,
		`def pin_pack_files(`,
		`def populate_reachable_loose_objects(`,
		`def has_untracked_worktree_entries(`,
		`def build_snapshot_attr_tree(`,
		`os.path.join(snapdir, "attrobj")`,
		`GIT_OBJECT_DIRECTORY=attr_obj_dir`,
		`GIT_ALTERNATE_OBJECT_DIRECTORIES=git_quote_alt_obj_dir(snap_obj)`,
		`pass_fds=()`,
		`index_attr_oid`,
		`def read_bounded_index_attr_blob(`,
		`GIT_ALLOC_LIMIT="4m"`,
		`GIT_ALLOC_LIMIT="16m"`,
		`SCRIPT_DEADLINE = SCRIPT_START + 7.0`,
		`SUPERVISOR_HARD_DEADLINE = SCRIPT_START + 7.5`,
		`return libc.prctl(36, 1, 0, 0, 0) == 0`,
		`if not enable_child_subreaper():`,
		`def safe_rmtree_at(`,
		`def resolve_safe_tmp_base():`,
		`tmp_name = "herdrem-wsg-" + os.urandom(16).hex()`,
		`def run_bounded_rmtree(`,
		`signal.set_wakeup_fd(sig_w_fd, warn_on_full_buffer=False)`,
		`os.waitpid(-1, os.WNOHANG)`,
		`worker_pid = os.fork()`,
		`os.setpgid(0, 0)`,
		`os.setpgid(worker_pid, worker_pid)`,
		`os.killpg(worker_pid, signal.SIGKILL)`,
		`tempfile.tempdir = probe_tmp_root`,
		`class TimedPipeReader:`,
		`def spawn_proc(`,
		`def run_proc(`,
		`def reap_proc(`,
		`def reap_all_procs(`,
		`timeout_cap=2.0`,
		`select.select([out_fd]`,
		`core.bigFileThreshold=1m`,
		`core.deltaBaseCacheLimit=2m`,
		`core.packedGitWindowSize=1m`,
		`core.packedGitLimit=4m`,
		`# herdrem-attr-snap:`,
		`--batch-check=%(objecttype) %(objectsize)`,
		`"--attr-source=" + attr_tree_oid`,
		`GIT_ATTR_SOURCE`,
		`dict(base_env, GIT_FLUSH="1")`,
		`"hash-object", "-w", "--no-filters", "--stdin"`,
		`"mktree", "-z"`,
		`def copy_dot_gitignore(`,
		`"--work-tree=" + ignwt`,
		`b"./" + rel_bytes`,
		`is_trackable`,
		`core\.(excludesfile|attributesfile)`,
		`prefer_pin_after`,
		`os.symlink(f"/proc/self/fd/{lfd}", os.path.join(dst_hex, rest))`,
		`cat-file`,
		`check-ignore`,
		`--untracked-files=no`,
		`tables.list`,
		`extensions.refstorage`,
		`MAX_RECORD_BYTES = 64 << 10`,
		`def run_streaming_git_gitlinks(`,
		`retained_bytes += len(oid) + len(p_raw) + 1`,
		`for alt_name in ("alternates", "http-alternates"):`,
		`os.mkdir(os.path.join(snap_obj, "info"), 0o700)`,
		`os.symlink(f"/proc/self/fd/{pfd}", os.path.join(snap_pack, nm))`,
		`GIT_OBJECT_DIRECTORY=snap_obj`,
		`run_streaming_git_status`,
		`run_bounded_git`,
		`--ignore-submodules=all`,
		`diff-index`,
		`ls-files`,
		`parse_shared_index`,
		`^(include|includeif)\.`,
		`--work-tree=/proc/self/fd/{top_fd}`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("remote git probe script missing hardening guard %q", want)
		}
	}
	for _, forbidden := range []string{
		`pin_wt="."`,
		`exec 6<`,
		`head -n 1 "$gd_real/gitdir"`,
		`git_ro`,
		`rev-parse --is-inside-work-tree`,
		`--untracked-files=normal`,
		`%(objectsize:disk)`,
		`%(deltabase)`,
		`pthread_sigmask`,
		`os.waitpid(worker_pid, 0)`,
		`SupervisorAbort`,
		`b"TMP:"`,
		`SAFE_PACK_RE.match(`,
		`SAFE_REFTABLE_RE.match(`,
		`f"/proc/self/fd/{obj_fd}/{nm}"`,
		`os.symlink(f"/proc/self/fd/{pack_fd}", os.path.join(snap_obj, "pack"))`,
		`os.symlink(f"/proc/self/fd/{sfd}", os.path.join(snap_obj, nm))`,
		`os.symlink(f"/proc/self/fd/{dfd}", os.path.join(snap_cd, nm))`,
		`os.symlink(f"/proc/self/fd/{dfd}", os.path.join(snap_gd, nm))`,
		`MAX_GITLINKS = 256`,
		`--ignore-submodules=none",\n`,
		`ln -s "/proc/self/fd/5/`,
		`ln -s "/proc/self/fd/4/`,
	} {
		if strings.Contains(script, forbidden) {
			t.Fatalf("remote git probe script must not contain forbidden pattern %q", forbidden)
		}
	}
}
