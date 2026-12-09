package service

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func rootsFor(dir string) func(string) []string {
	return func(host string) []string {
		if host == "" || host == "local" {
			return []string{dir}
		}
		return nil
	}
}

func TestIsSafePath(t *testing.T) {
	dir := t.TempDir()
	roots := []string{dir}
	if err := isSafePath(filepath.Join(dir, "a.go"), roots); err != nil {
		t.Errorf("inside root should be safe: %v", err)
	}
	if err := isSafePath("/etc/passwd", roots); err == nil {
		t.Error("outside root should be rejected")
	}
	if err := isSafePath(filepath.Join(dir, "..", "escape.go"), roots); err == nil {
		t.Error(".. escape should be rejected")
	}
	if err := isSafePath("", roots); err == nil {
		t.Error("empty path should be rejected")
	}
}

func TestIsSafePath_Symlink(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	target := filepath.Join(outside, "secret.txt")
	os.WriteFile(target, []byte("x"), 0o644)
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlink not permitted")
	}
	if err := isSafePath(link, []string{dir}); err == nil {
		t.Error("symlink escaping root should be rejected")
	}
}

func TestGuessMime(t *testing.T) {
	if _, _, img := guessMime("a.png", []byte{0x89, 0x50}); !img {
		t.Error("png should be image")
	}
	mime, isText, _ := guessMime("a.go", []byte("package main\n"))
	if !isText {
		t.Errorf("go source should be text, got %s", mime)
	}
	if _, isText, _ := guessMime("a.bin", []byte{0, 1, 2, 3}); isText {
		t.Error("binary with NUL should not be text")
	}
}

func TestLooksText(t *testing.T) {
	if !looksText([]byte("hello world\n")) {
		t.Error("plain text")
	}
	if looksText([]byte{0xff, 0xfe, 0, 1}) {
		t.Error("binary")
	}
	if !looksText(nil) {
		t.Error("empty is text")
	}
}

func TestFileService_ReadText(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.go"), []byte("package main\n"), 0o644)
	fs := NewFileService(rootsFor(dir), nil)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := fs.Read(ctx, "", filepath.Join(dir, "a.go"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Encoding != "utf-8" || res.Content != "package main\n" {
		t.Errorf("res = %+v", res)
	}
	if res.IsImage {
		t.Error("go source should not be image")
	}
}

func TestFileService_ReadMarksTruncatedContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "large.txt")
	if err := os.WriteFile(path, bytes.Repeat([]byte{'x'}, maxFileRead+1), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := NewFileService(rootsFor(dir), nil).Read(context.Background(), "local", path)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Truncated || res.Size != maxFileRead || len(res.Content) != maxFileRead {
		t.Fatalf("large read = truncated:%v size:%d content:%d, want true/%d/%d", res.Truncated, res.Size, len(res.Content), maxFileRead, maxFileRead)
	}
}

func TestOpenWithinRoots_SymlinkEscape(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(secret, link); err != nil {
		t.Skip("symlink not permitted")
	}
	fs := NewFileService(rootsFor(dir), nil)
	if _, err := fs.Read(context.Background(), "", link); err == nil {
		t.Fatal("symlink escaping root should be rejected on the opened FD")
	}
	if fs.Exists(context.Background(), "", link) {
		t.Fatal("Exists should reject symlink escape")
	}
}

func TestReadUsesOpenedFDAfterPathSwap(t *testing.T) {
	dir := t.TempDir()
	inside := filepath.Join(dir, "ok.txt")
	if err := os.WriteFile(inside, []byte("inside-data"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := openWithinRoots(inside, []string{dir})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(inside); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, inside); err != nil {
		t.Skip("symlink not permitted")
	}

	buf := make([]byte, 32)
	n, err := f.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(buf[:n]); got != "inside-data" {
		t.Fatalf("read after swap = %q, want original FD content", got)
	}

	resolved, err := fdPath(f)
	if err != nil {
		t.Fatal(err)
	}
	if err := pathInRoots(resolved, []string{dir}); err != nil {
		t.Fatalf("opened FD should still resolve inside root, got %q: %v", resolved, err)
	}
}

func TestFileService_ReadDirIsTyped(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	fs := NewFileService(rootsFor(dir), nil)
	if _, err := fs.Read(context.Background(), "", sub); !errors.Is(err, errIsDir) {
		t.Fatalf("reading a directory should return errIsDir, got %v", err)
	}
}

func TestFileService_ReadRejectsOutside(t *testing.T) {
	dir := t.TempDir()
	fs := NewFileService(rootsFor(dir), nil)
	ctx := context.Background()
	if _, err := fs.Read(ctx, "", "/etc/hostname"); err == nil {
		t.Error("outside root should be rejected")
	}
}

func TestFileService_List(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "a.go"), []byte("x"), 0o644)
	os.Mkdir(filepath.Join(dir, "sub"), 0o755)
	fs := NewFileService(rootsFor(dir), nil)

	entries, err := fs.List(context.Background(), "", dir)
	if err != nil {
		t.Fatal(err)
	}
	var file, sub *FileEntry
	for i := range entries {
		if entries[i].Name == "a.go" {
			file = &entries[i]
		}
		if entries[i].Name == "sub" {
			sub = &entries[i]
		}
	}
	if file == nil || file.Type != "file" {
		t.Errorf("missing file entry: %+v", entries)
	}
	if sub == nil || sub.Type != "dir" {
		t.Errorf("missing dir entry: %+v", entries)
	}
}

func TestToProtocol(t *testing.T) {
	r := &FileReadResult{Path: "/x/a.go", Content: "c", Encoding: "utf-8", MimeType: "text/plain", IsText: true, Truncated: true, Size: 1}
	pc := r.toProtocol("req-1")
	if pc.Type != "file_content" || pc.Encoding != "utf-8" || !pc.IsText || !pc.Truncated || pc.Size != 1 || pc.ReqID != "req-1" {
		t.Errorf("pc = %+v", pc)
	}
}

// remoteResolveScript runs the exact shell snippet the remote file commands
// prepend — resolving $p through symlinks and requiring the result to land
// inside a root. Running it through local sh exercises the same logic the
// remote shell will execute.
func TestRemoteResolveScript(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	outside := filepath.Join(dir, "outside")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// leaf symlink inside the root pointing outside
	if err := os.Symlink(secret, filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	// symlinked dir inside the root pointing outside
	if err := os.Symlink(outside, filepath.Join(root, "linkdir")); err != nil {
		t.Fatal(err)
	}
	ok := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(ok, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	run := func(path string) (string, error) {
		script := remoteResolveScript(path, []string{root}) + ` cat "$r"`
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		return string(out), err
	}

	if out, err := run(ok); err != nil || strings.TrimSpace(out) != "ok" {
		t.Fatalf("real file should resolve and read: out=%q err=%v", out, err)
	}
	if out, err := run(filepath.Join(root, "link.txt")); err == nil {
		t.Fatalf("leaf symlink escape was not blocked: %q", out)
	}
	if out, err := run(filepath.Join(root, "linkdir", "secret.txt")); err == nil {
		t.Fatalf("symlinked dir escape was not blocked: %q", out)
	}
	if out, err := run(secret); err == nil {
		t.Fatalf("path outside roots was not blocked: %q", out)
	}
}

// The scope dir is resolved on the remote side, so a symlink inside it that
// reaches a sibling allowed root cannot widen the capability's scope —
// this is the authoritative check behind the preview capability dir.
func TestRemoteResolveScriptScopedBlocksOutsideScope(t *testing.T) {
	root := t.TempDir()
	scope := filepath.Join(root, "site")
	sibling := filepath.Join(root, "other")
	if err := os.Mkdir(scope, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sibling, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(scope, "index.html"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sibling, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink inside the scope pointing at a sibling that is still within
	// roots — lexical checks would allow it; remote resolution must not.
	if err := os.Symlink(sibling, filepath.Join(scope, "linkdir")); err != nil {
		t.Fatal(err)
	}

	run := func(path string) (string, error) {
		script := remoteResolveScriptScoped(path, []string{root}, scope) + ` cat "$r"`
		out, err := exec.Command("sh", "-c", script).CombinedOutput()
		return string(out), err
	}

	if out, err := run(filepath.Join(scope, "index.html")); err != nil || strings.TrimSpace(out) != "ok" {
		t.Fatalf("in-scope file should resolve and read: out=%q err=%v", out, err)
	}
	if out, err := run(filepath.Join(scope, "linkdir", "secret.txt")); err == nil {
		t.Fatalf("scope symlink escape was not blocked: %q", out)
	}
	if out, err := run(filepath.Join(sibling, "secret.txt")); err == nil {
		t.Fatalf("in-roots path outside scope was not blocked: %q", out)
	}
}

// A missing resource under a symlinked dir must resolve through its parent:
// resolving the leaf fails, so the parent resolves and the base rejoins —
// otherwise such files get a wrong verdict (and a 401 instead of 404).
func TestPathWithinDirMissingFileUnderSymlinkDir(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if !PathWithinDir(link, filepath.Join(link, "missing.css")) {
		t.Fatal("missing file under symlinked dir should be judged inside")
	}
	if PathWithinDir(link, filepath.Join(real, "..", "escape")) {
		t.Fatal("escape above dir should stay outside")
	}
}

func TestFileService_ScopedRootsEnforceApprovedRootsAfterSymlinkRetarget(t *testing.T) {
	base := t.TempDir()
	approved := filepath.Join(base, "approved")
	realProj := filepath.Join(approved, "real-proj")
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(realProj, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(realProj, "ok.txt"), []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Session CWD is a symlink inside approved/ initially pointing to approved/real-proj.
	projLink := filepath.Join(approved, "proj-link")
	if err := os.Symlink(realProj, projLink); err != nil {
		t.Fatal(err)
	}

	scoped := []ScopedRoot{{Path: projLink, ApprovedRoots: []string{approved}}}
	fs := NewFileService(nil, nil)
	fs.SetScopedRoots(func(host string) []ScopedRoot {
		if host == "" || host == "local" || host == "user@rohan" {
			return scoped
		}
		return nil
	})
	fs.SetAllowedHosts([]string{"local", "user@rohan"})

	// 1. Before retarget: local read and remote policy script both succeed.
	if res, err := fs.Read(context.Background(), "local", filepath.Join(projLink, "ok.txt")); err != nil || res.Content != "ok" {
		t.Fatalf("local read before retarget = (%+v, %v), want ok", res, err)
	}
	scriptBefore := remoteResolveScriptWithPolicy(filepath.Join(projLink, "ok.txt"), scoped, "") + ` cat "$r"`
	if out, err := exec.Command("sh", "-c", scriptBefore).CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("remote policy script before retarget = (%q, %v), want ok", out, err)
	}

	// 2. Retarget proj-link to point OUTSIDE approved roots, while the session
	// route still stores the unpinned CWD string `projLink`.
	if err := os.Remove(projLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, projLink); err != nil {
		t.Fatal(err)
	}

	// Local operation boundary MUST reject reading/listing/stating through the retargeted CWD.
	if _, err := fs.Read(context.Background(), "local", filepath.Join(projLink, "secret.txt")); err == nil {
		t.Fatal("local Read allowed access after session CWD symlink retargeted outside approved roots")
	}
	if _, err := fs.List(context.Background(), "local", projLink); err == nil {
		t.Fatal("local List allowed access after session CWD symlink retargeted outside approved roots")
	}
	if fs.Exists(context.Background(), "local", filepath.Join(projLink, "secret.txt")) {
		t.Fatal("local Exists allowed access after session CWD symlink retargeted outside approved roots")
	}

	// Remote operation-time SSH policy script MUST ALSO reject after retarget.
	scriptAfter := remoteResolveScriptWithPolicy(filepath.Join(projLink, "secret.txt"), scoped, "") + ` cat "$r"`
	if out, err := exec.Command("sh", "-c", scriptAfter).CombinedOutput(); err == nil {
		t.Fatalf("remote policy script allowed access after symlink retarget outside approved roots: %q", out)
	}

	// Custom commit command (both local RunCommitCommand and remote commit shell
	// script) MUST reject after retarget and NEVER start the configured command.
	localMarker := filepath.Join(base, "local-commit-ran")
	if _, err := fs.RunCommitCommand(context.Background(), "local", projLink, "touch "+shellQuote(localMarker)); err == nil {
		t.Fatal("local RunCommitCommand succeeded after symlink retarget outside approved roots")
	}
	if _, err := os.Stat(localMarker); err == nil {
		t.Fatal("local custom commit command executed despite symlink retarget outside approved roots")
	}

	remoteMarker := filepath.Join(base, "remote-commit-ran")
	commitScript := remoteCommitShellScript(projLink, scoped, "touch "+shellQuote(remoteMarker))
	if out, err := exec.Command("sh", "-c", commitScript).CombinedOutput(); err == nil {
		t.Fatalf("remote commit shell script succeeded after symlink retarget outside approved roots: %q", out)
	}
	if _, err := os.Stat(remoteMarker); err == nil {
		t.Fatal("remote custom commit command executed despite symlink retarget outside approved roots")
	}
}

func TestFileService_DynamicRootRevocationBlocksRemoteCommitAndGitWithoutStarting(t *testing.T) {
	base := t.TempDir()
	approved := filepath.Join(base, "approved")
	repoDir := filepath.Join(approved, "proj")
	otherDir := filepath.Join(base, "other-tui")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(otherDir, 0o755); err != nil {
		t.Fatal(err)
	}

	var activeRoots []ScopedRoot
	fs := NewFileService(nil, nil)
	fs.SetAllowedHosts([]string{"user@rohan"})
	fs.SetScopedRoots(func(host string) []ScopedRoot {
		if host == "user@rohan" {
			return append([]ScopedRoot(nil), activeRoots...)
		}
		return nil
	})

	// Legacy unchecked hooks must NEVER be called for remote hosts.
	origShell := remoteShellCommand
	origGit := remoteGitCommand
	origPolicySSH := remotePolicySSHCommand
	t.Cleanup(func() {
		remoteShellCommand = origShell
		remoteGitCommand = origGit
		remotePolicySSHCommand = origPolicySSH
	})
	remoteShellCommand = func(ctx context.Context, host, cwd, command string) *exec.Cmd {
		t.Fatalf("legacy unchecked remoteShellCommand called for remote host=%q cwd=%q", host, cwd)
		return nil
	}
	remoteGitCommand = func(ctx context.Context, host, cwd string, args ...string) *exec.Cmd {
		if !isLocal(host) {
			t.Fatalf("legacy unchecked remoteGitCommand called for remote host=%q cwd=%q", host, cwd)
		}
		return origGit(ctx, host, cwd, args...)
	}

	var sshCalls int
	var onFirstSSH func()
	remotePolicySSHCommand = func(ctx context.Context, host, script string) *exec.Cmd {
		sshCalls++
		if sshCalls == 1 && onFirstSSH != nil {
			onFirstSSH()
		}
		return exec.CommandContext(ctx, "sh", "-c", script)
	}

	// Case 1: Last Core session disappears right during headSummary -> activeRoots becomes empty.
	// prepareShellCommand MUST reject and NEVER spawn the custom commit command.
	activeRoots = []ScopedRoot{{Path: repoDir, ApprovedRoots: []string{approved}}}
	sshCalls = 0
	onFirstSSH = func() {
		activeRoots = nil
	}
	marker1 := filepath.Join(base, "revoked-empty-ran")
	if _, err := fs.RunCommitCommand(context.Background(), "user@rohan", repoDir, "touch "+shellQuote(marker1)); err == nil {
		t.Fatal("RunCommitCommand succeeded after root list became empty before execution")
	}
	if sshCalls != 1 {
		t.Fatalf("remotePolicySSHCommand calls = %d, want 1 (headSummary only; commit shell must not start)", sshCalls)
	}
	if _, err := os.Stat(marker1); err == nil {
		t.Fatal("custom commit command executed after root list became empty")
	}

	// Case 2: Core root is revoked during headSummary while an unrelated TUI root
	// (without ApprovedRoots) remains on the same host -> must STILL reject without starting.
	activeRoots = []ScopedRoot{{Path: repoDir, ApprovedRoots: []string{approved}}, {Path: otherDir}}
	sshCalls = 0
	onFirstSSH = func() {
		activeRoots = []ScopedRoot{{Path: otherDir}}
	}
	marker2 := filepath.Join(base, "revoked-unmatched-ran")
	if _, err := fs.RunCommitCommand(context.Background(), "user@rohan", repoDir, "touch "+shellQuote(marker2)); err == nil {
		t.Fatal("RunCommitCommand succeeded when remaining host roots no longer match cwd")
	}
	if sshCalls != 1 {
		t.Fatalf("remotePolicySSHCommand calls = %d, want 1 (commit shell must not start)", sshCalls)
	}
	if _, err := os.Stat(marker2); err == nil {
		t.Fatal("custom commit command executed when remaining host roots did not match cwd")
	}

	// Case 3: Remote Git operations with empty or revoked roots fail closed before spawning SSH.
	activeRoots = nil
	sshCalls = 0
	onFirstSSH = nil
	if _, err := fs.GitDiff(context.Background(), "user@rohan", repoDir, GitDiffUnstaged, "", "", false); err == nil {
		t.Fatal("GitDiff succeeded with empty roots")
	}
	if _, err := fs.GitCommit(context.Background(), "user@rohan", repoDir, "msg"); err == nil {
		t.Fatal("GitCommit succeeded with empty roots")
	}
	if sshCalls != 0 {
		t.Fatalf("remotePolicySSHCommand calls with empty roots = %d, want 0", sshCalls)
	}
}

// The remote listing path must dispatch through the remotePolicySSHCommand
// seam so the policy script and the read execute in one SSH invocation; the
// fake seam runs the generated script locally — no SSH is involved.
func TestListRemoteScopedUsesPolicySeam(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "dir with space's")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(dir, "sub dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("note.txt", filepath.Join(dir, "link.txt")); err != nil {
		t.Fatal(err)
	}

	fs := NewFileService(nil, nil)
	fs.SetAllowedHosts([]string{"user@rohan"})
	var activeRoots []ScopedRoot
	fs.SetScopedRoots(func(host string) []ScopedRoot {
		if host == "user@rohan" {
			return append([]ScopedRoot(nil), activeRoots...)
		}
		return nil
	})
	activeRoots = []ScopedRoot{{Path: dir}}

	orig := remotePolicySSHCommand
	t.Cleanup(func() { remotePolicySSHCommand = orig })
	var scripts []string
	remotePolicySSHCommand = func(ctx context.Context, host, script string) *exec.Cmd {
		scripts = append(scripts, script)
		return exec.CommandContext(ctx, "sh", "-c", script)
	}

	wantEntries := func(ents []FileEntry) {
		t.Helper()
		byName := map[string]FileEntry{}
		for _, e := range ents {
			byName[e.Name] = e
		}
		if byName["note.txt"].Type != "file" || byName["sub dir"].Type != "dir" || byName["link.txt"].Type != "link" {
			t.Fatalf("entries = %+v", ents)
		}
	}

	ents, err := fs.List(context.Background(), "user@rohan", dir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(scripts) != 1 {
		t.Fatalf("remotePolicySSHCommand calls = %d, want 1", len(scripts))
	}
	wantEntries(ents)

	// A "/" session root must pass the lexical precheck (previously rejected
	// before the policy script ran) while the approved root still confines
	// the listing to dir.
	activeRoots = []ScopedRoot{{Path: string(filepath.Separator), ApprovedRoots: []string{dir}}}
	ents, err = fs.List(context.Background(), "user@rohan", dir)
	if err != nil {
		t.Fatalf("List with / root: %v", err)
	}
	if len(scripts) != 2 {
		t.Fatalf("remotePolicySSHCommand calls = %d, want 2", len(scripts))
	}
	wantEntries(ents)
}

func TestFileServiceHostOKLocalMustBeListed(t *testing.T) {
	// Default (nil allowlist): local-only.
	fs := NewFileService(nil, nil)
	if !fs.hostOK("local") || !fs.hostOK("") {
		t.Fatal("default allowlist must allow local")
	}
	if fs.hostOK("user@rohan") {
		t.Fatal("default allowlist must deny remote hosts")
	}

	// A configured allowlist is honored exactly: local must be listed so an
	// incompatible TUI local backend can be excluded.
	fs.SetAllowedHosts([]string{"user@rohan"})
	if fs.hostOK("local") || fs.hostOK("") {
		t.Fatal("unlisted local must be denied once an allowlist is configured")
	}
	if !fs.hostOK("user@rohan") {
		t.Fatal("listed remote must be allowed")
	}
	if fs.hostOK("-oProxyCommand=x") {
		t.Fatal("option-like host must be denied")
	}

	fs.SetAllowedHosts([]string{"local", "user@rohan"})
	if !fs.hostOK("local") {
		t.Fatal("listed local must be allowed")
	}
}
