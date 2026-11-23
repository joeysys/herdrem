package service

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// maxDiffBytes caps how many bytes a single diff response may return.
// A diff can be very large for big changes; cap it so a single request
// cannot tie up the relay or blow up the client.
const maxDiffBytes = 1 << 20 // 1 MiB

// maxLogCommits caps how many commits git_log returns.
const maxLogCommits = 100

// commitRe matches a full 40-character lowercase hex object ID. The commit
// selector is populated from `git log --pretty=%H`, so only full SHAs are
// accepted — this prevents option injection (e.g. --output=...) via the
// commit field.
var commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// CommitEntry is one row of the git log shown in the commit selector.
type CommitEntry struct {
	Hash    string `json:"hash"`
	Author  string `json:"author"`
	Date    string `json:"date"` // human-readable, e.g. "2026-08-26 14:04"
	Subject string `json:"subject"`
}

// GitDiffMode selects which diff to produce.
type GitDiffMode string

const (
	GitDiffUnstaged GitDiffMode = "unstaged" // git diff
	GitDiffCached   GitDiffMode = "cached"   // git diff --cached
	GitDiffCommit   GitDiffMode = "commit"   // git show <commit>
	GitDiffRange    GitDiffMode = "range"    // git diff <commit> <commit2> (feature "git-range")
)

// GitDiff runs `git diff` (or --cached / show <commit>) inside cwd and
// returns the diff text. cwd must resolve inside the host's allowed roots.
// The diff is limited to files under cwd (via `-- .` pathspec) so the
// preview respects the same sandbox boundary as the file browser.
// nameStatus swaps the patch for `--name-status` (one "<status>\t<path>"
// line per file; commit mode keeps the commit header above them).
// commit2 is the second full hash for range mode (git diff commit commit2).
func (fs *FileService) checkHostPath(host, path string) error {
	_, err := fs.resolveAuthorizedRoots(host, path)
	return err
}

func (fs *FileService) GitDiff(ctx context.Context, host, cwd string, mode GitDiffMode, commit, commit2 string, nameStatus bool) (string, error) {
	if !fs.hostOK(host) {
		return "", fmt.Errorf("unauthorized host %q", host)
	}
	if err := fs.checkHostPath(host, cwd); err != nil {
		return "", err
	}
	// --no-ext-diff/--no-textconv pin the diff to builtin text diffing: repo
	// or user config could otherwise name a diff.external command or a
	// diff.<driver>.textconv helper, which git would execute.
	// --relative keeps patch paths relative to cwd — parseStatusV2 strips the
	// same prefix, so GitStatusView/DiffPreview paths line up when the pane's
	// cwd is a subdirectory of the repo.
	args := []string{"--no-pager", "diff", "--no-color", "--no-ext-diff", "--no-textconv", "--relative"}
	switch mode {
	case GitDiffCached:
		args = append(args, "--cached")
	case GitDiffCommit:
		if commit == "" {
			return "", fmt.Errorf("commit ref required for commit mode")
		}
		if !commitRe.MatchString(commit) {
			return "", fmt.Errorf("invalid commit ref: %q", commit)
		}
		// `git show` includes the commit header + diff; use --format= to keep
		// the subject line so the user sees what they picked, then the patch.
		args = []string{"--no-pager", "show", "--no-color", "--format=fuller", "--no-ext-diff", "--no-textconv", "--relative", commit}
	case GitDiffRange:
		// Both ends are full hashes from the same selector as commit mode, so
		// a value like --output=... never reaches git's argv.
		if !commitRe.MatchString(commit) || !commitRe.MatchString(commit2) {
			return "", fmt.Errorf("two full commit hashes required for range mode")
		}
		args = append(args, commit, commit2)
	case GitDiffUnstaged, "":
		// plain diff
	default:
		return "", fmt.Errorf("invalid diff mode: %q", mode)
	}
	if nameStatus {
		// quotePath=false keeps non-ASCII names readable instead of octal
		// escapes; only control characters, quotes and backslashes stay quoted.
		args = append([]string{"-c", "core.quotePath=false"}, args...)
		args = append(args, "--name-status")
	}
	// Limit the diff to files under cwd so the preview stays within the
	// pane's sandbox boundary (consistent with the file browser).
	args = append(args, "--", ".")
	out, err := fs.runGit(ctx, host, cwd, args...)
	if err != nil {
		return "", err
	}
	if len(out) > maxDiffBytes {
		out = out[:maxDiffBytes]
	}
	return string(out), nil
}

// GitLog returns the most recent commits for the repo at cwd, newest first.
// cwd must resolve inside the host's allowed roots.
func (fs *FileService) GitLog(ctx context.Context, host, cwd string) ([]CommitEntry, error) {
	if !fs.hostOK(host) {
		return nil, fmt.Errorf("unauthorized host %q", host)
	}
	if err := fs.checkHostPath(host, cwd); err != nil {
		return nil, err
	}
	// %x1f (unit separator) delimits fields; %x1e (record separator) delimits
	// records. Subject is the final field so embedded newlines in the body
	// (rare in a one-line subject) don't break parsing.
	format := "%H%x1f%an%x1f%ad%x1f%s%x1e"
	args := []string{"--no-pager", "log", "--no-color", "--no-ext-diff", "--no-textconv", "-n", fmt.Sprintf("%d", maxLogCommits), "--date=short", "--pretty=format:" + format}
	out, err := fs.runGit(ctx, host, cwd, args...)
	if err != nil {
		return nil, err
	}
	return parseGitLog(out), nil
}

// maxLogViewCommits bounds the log view (feature "git-log-view").
const maxLogViewCommits = 300

// GitLogOptions are the log view's switches. They map to fixed flags only;
// nothing from the client reaches git's argv as text.
type GitLogOptions struct {
	Oneline bool
	Graph   bool
	All     bool
}

// GitLogView runs `git log` for the log view and returns git's own text, at
// most maxLogViewCommits commits. Hashes are always full (the view links each
// one to `git show`, which only takes a full hash); the client shortens them
// for display. truncated reports that the output hit the byte cap.
func (fs *FileService) GitLogView(ctx context.Context, host, cwd string, o GitLogOptions) (content string, truncated bool, err error) {
	if !fs.hostOK(host) {
		return "", false, fmt.Errorf("unauthorized host %q", host)
	}
	if err := fs.checkHostPath(host, cwd); err != nil {
		return "", false, err
	}
	// Pin everything user config could change: format.pretty, log.abbrevCommit,
	// log.decorate, color, and log.showSignature (which would run gpg).
	pretty := "--pretty=medium"
	if o.Oneline {
		pretty = "--pretty=oneline"
	}
	args := []string{"--no-pager", "log", "--no-color", "--no-show-signature", "--no-abbrev-commit",
		"--decorate=short", pretty, "-n", fmt.Sprintf("%d", maxLogViewCommits)}
	if o.Graph {
		args = append(args, "--graph")
	}
	if o.All {
		args = append(args, "--all")
	}
	out, err := fs.runGit(ctx, host, cwd, args...)
	if err != nil {
		return "", false, err
	}
	return string(out), len(out) >= maxDiffBytes, nil
}

// GitBlame runs `git blame` for a single file at HEAD and returns git's own
// text. path must be absolute and resolve inside the host's allowed roots.
// The output reflects the committed version, never the preview's worktree text.
func (fs *FileService) GitBlame(ctx context.Context, host, path string) (string, bool, error) {
	if !fs.hostOK(host) {
		return "", false, fmt.Errorf("unauthorized host %q", host)
	}
	if !filepath.IsAbs(path) || strings.ContainsAny(path, "\x00\r\n") {
		return "", false, fmt.Errorf("git blame requires an absolute file path without line breaks")
	}
	roots := fs.effectiveRoots(host)
	if len(roots) == 0 {
		return "", false, fmt.Errorf("path outside allowed roots")
	}
	// HEAD keeps the source tied to the attribution and avoids worktree filters.
	// Ignore config that can read auxiliary paths or add terminal escapes.
	args := []string{"-c", "color.ui=false", "-c", "blame.coloring=none",
		"-c", "mailmap.file=", "-c", "mailmap.blob=", "-c", "core.fsmonitor=false",
		"--no-pager", "--literal-pathspecs", "blame", "--no-textconv", "--no-ignore-revs-file",
		"--date=short", "--abbrev=8", "HEAD", "--"}
	var out []byte
	var err error
	if isLocal(host) {
		real, resolveErr := filepath.EvalSymlinks(filepath.Clean(path))
		if resolveErr != nil {
			if safetyErr := pathInScopedRoots(filepath.Clean(path), roots); safetyErr != nil {
				return "", false, safetyErr
			}
			return "", false, resolveErr
		}
		if safetyErr := pathInScopedRoots(real, roots); safetyErr != nil {
			return "", false, safetyErr
		}
		info, statErr := os.Stat(real)
		if statErr != nil {
			return "", false, statErr
		}
		if !info.Mode().IsRegular() {
			return "", false, fmt.Errorf("git blame requires a regular file")
		}
		out, err = fs.runGit(ctx, host, filepath.Dir(real), append(args, "./"+filepath.Base(real))...)
	} else {
		ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		var script strings.Builder
		script.WriteString(remoteResolveScriptWithPolicy(filepath.Clean(path), roots, ""))
		script.WriteString(` [ -f "$r" ] || { echo "git blame requires a regular file" >&2; exit 1; }; `)
		remoteGitEnv(&script)
		script.WriteString(`git -C "$rd"`)
		for _, arg := range args {
			script.WriteString(" ")
			script.WriteString(shellQuote(arg))
		}
		script.WriteString(` "./$b"`)
		cmd := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=5", host, script.String())
		out, err = collectGitOutput(cmd, cancel, "blame")
	}
	if err != nil {
		return "", false, err
	}
	return string(out), len(out) >= maxDiffBytes, nil
}

func parseGitLog(out []byte) []CommitEntry {
	trimmed := bytes.TrimRight(out, "\x1e\n")
	if len(trimmed) == 0 {
		return nil
	}
	records := bytes.Split(trimmed, []byte{0x1e})
	entries := make([]CommitEntry, 0, len(records))
	for _, rec := range records {
		rec = bytes.TrimSpace(rec)
		if len(rec) == 0 {
			continue
		}
		fields := bytes.SplitN(rec, []byte{0x1f}, 4)
		if len(fields) != 4 {
			continue
		}
		entries = append(entries, CommitEntry{
			Hash:    string(fields[0]),
			Author:  string(fields[1]),
			Date:    string(fields[2]),
			Subject: string(fields[3]),
		})
	}
	return entries
}

// cancelOnFullWriter wraps boundedWriter and cancels the context once the
// limit is reached, so a process producing unbounded output is killed early
// instead of keeping the relay's pipe buffer full. It always reports a full
// write so the producing process is never blocked on a write we chose not
// to store.
type cancelOnFullWriter struct {
	boundedWriter
	cancel   context.CancelFunc
	overflow bool
}

func (w *cancelOnFullWriter) Write(p []byte) (int, error) {
	n, _ := w.boundedWriter.Write(p)
	if w.boundedWriter.buf.Len() >= w.boundedWriter.limit && !w.overflow {
		w.overflow = true
		w.cancel()
	}
	return n, nil
}

// gitUnsafeEnv lists environment variables that could alter diff plumbing or
// spawn helper processes; they are scrubbed from git invocations. Repo or
// user config exec vectors are additionally pinned off via --no-ext-diff and
// --no-textconv on every git command.
var gitUnsafeEnv = []string{
	"GIT_EXTERNAL_DIFF",
	"GIT_DIFF_OPTS",
	"GIT_PAGER",
	"PAGER",
	"GIT_CONFIG_COUNT",
	"GIT_CONFIG_PARAMETERS",
}

// gitSafeEnv returns the process environment without variables that could
// redirect git's diff/config machinery.
func gitSafeEnv() []string {
	blocked := make(map[string]bool, len(gitUnsafeEnv))
	for _, n := range gitUnsafeEnv {
		blocked[n] = true
	}
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if blocked[name] || strings.HasPrefix(name, "GIT_CONFIG_KEY_") || strings.HasPrefix(name, "GIT_CONFIG_VALUE_") {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// runGit executes `git <args...>` with cwd as the working directory, locally
// or over SSH for remote hosts. The cwd has already been validated against
// the sandbox roots by the caller. stdout and stderr are capped at
// maxDiffBytes / maxStderrBytes respectively; if stdout overflows, the
// process is killed early to avoid unbounded memory use.
var remoteGitCommand = func(ctx context.Context, host, cwd string, args ...string) *exec.Cmd {
	if isLocal(host) {
		gitArgs := append([]string{"-C", cwd}, args...)
		cmd := exec.CommandContext(ctx, "git", gitArgs...)
		// Never block the relay on a credential prompt.
		cmd.Env = append(gitSafeEnv(), "GIT_TERMINAL_PROMPT=0")
		return cmd
	}
	// For SSH remotes, OpenSSH concatenates all args after the host into a
	// single shell command string. Each argument must be shell-quoted to
	// prevent injection and word-splitting on the remote side. `env -u`
	// scrubs the same diff/config env knobs on the remote.
	var remoteCmd strings.Builder
	remoteGitEnv(&remoteCmd)
	remoteCmd.WriteString("git ")
	remoteCmd.WriteString(shellQuote("-C"))
	remoteCmd.WriteString(" ")
	remoteCmd.WriteString(shellQuote(cwd))
	for _, a := range args {
		remoteCmd.WriteString(" ")
		remoteCmd.WriteString(shellQuote(a))
	}
	sshArgs := []string{
		"-o", "BatchMode=yes",
		"-o", "ConnectTimeout=5",
		host,
		remoteCmd.String(),
	}
	return exec.CommandContext(ctx, "ssh", sshArgs...)
}

// remoteGitEnv writes the env-scrub prefix shared by remote git invocations:
// `env -u` for each unsafe variable plus GIT_TERMINAL_PROMPT=0, without the
// `git` command itself, so callers can embed it in a larger remote script.
func remoteGitEnv(b *strings.Builder) {
	for _, n := range gitUnsafeEnv {
		b.WriteString("env -u ")
		b.WriteString(n)
		b.WriteString(" ")
	}
	b.WriteString("GIT_TERMINAL_PROMPT=0 ")
}

func (fs *FileService) runGit(ctx context.Context, host, cwd string, args ...string) ([]byte, error) {
	return fs.runGitT(ctx, 15*time.Second, host, cwd, args...)
}

// prepareGitCommand re-authorizes (host, cwd) at the execution boundary right
// before spawning git. Empty or revoked roots fail closed without starting a
// process; remote hosts ALWAYS resolve cwd and enforce matching ScopedRoot
// policies inside the same SSH invocation (no unchecked fallback).
func (fs *FileService) prepareGitCommand(ctx context.Context, host, cwd string, args ...string) (*exec.Cmd, error) {
	matching, err := fs.resolveAuthorizedRoots(host, cwd)
	if err != nil {
		return nil, err
	}
	if !isLocal(host) {
		return remoteGitCommandWithPolicy(ctx, host, cwd, matching, args...), nil
	}
	return remoteGitCommand(ctx, host, cwd, args...), nil
}

func remoteGitCommandWithPolicy(ctx context.Context, host, cwd string, roots []ScopedRoot, args ...string) *exec.Cmd {
	var remoteCmd strings.Builder
	remoteCmd.WriteString(remoteResolveScriptWithPolicy(filepath.Clean(cwd), roots, ""))
	remoteCmd.WriteString(" ")
	remoteGitEnv(&remoteCmd)
	remoteCmd.WriteString(`git -C "$r"`)
	for _, a := range args {
		remoteCmd.WriteString(" ")
		remoteCmd.WriteString(shellQuote(a))
	}
	return remotePolicySSHCommand(ctx, host, remoteCmd.String())
}

// runGitT is runGit with an explicit timeout (staging a large tree can take
// longer than a read).
func (fs *FileService) runGitT(ctx context.Context, timeout time.Duration, host, cwd string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd, err := fs.prepareGitCommand(ctx, host, cwd, args...)
	if err != nil {
		return nil, err
	}
	return collectGitOutput(cmd, cancel, strings.Join(args, " "))
}

// collectGitOutput runs a git (or ssh-wrapped git) command with bounded
// stdout/stderr capture. stdout is capped at maxDiffBytes and the process is
// killed early on overflow (the truncated buffer is returned without error);
// stderr is capped at maxStderrBytes. op names the operation for error
// messages.
func collectGitOutput(cmd *exec.Cmd, cancel context.CancelFunc, op string) ([]byte, error) {
	stdout := &cancelOnFullWriter{
		boundedWriter: boundedWriter{limit: maxDiffBytes + 1},
		cancel:        cancel,
	}
	stderr := &boundedWriter{limit: maxStderrBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	waitErr := cmd.Run()

	if stdout.overflow {
		return stdout.buf.Bytes()[:maxDiffBytes], nil
	}

	if waitErr != nil {
		stderrStr := strings.TrimSpace(stderr.String())
		// git diff exits with 0; a non-zero exit usually means not a git repo,
		// bad ref, or ssh failure. Surface a concise message.
		if stderrStr == "" {
			return nil, fmt.Errorf("git %s: %w", op, waitErr)
		}
		return nil, fmt.Errorf("git %s: %w (%s)", op, waitErr, stderrStr)
	}
	return stdout.buf.Bytes(), nil
}
