package herdrop

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// GitSnapshot is a read-only point-in-time summary of a git checkout.
type GitSnapshot struct {
	Head           string    `json:"head,omitempty"`
	Branch         string    `json:"branch,omitempty"`
	Dirty          bool      `json:"dirty"`
	ChangedFiles   []string  `json:"changed_files,omitempty"`
	DiffStat       string    `json:"diff_stat,omitempty"`
	WorktreeDigest string    `json:"worktree_digest,omitempty"`
	CapturedAt     time.Time `json:"captured_at"`
}

// InspectGit gathers read-only HEAD, branch, porcelain status, and diff stat
// for cwd on host ("" or "local" runs locally; otherwise runs over ssh).
func InspectGit(ctx context.Context, host, cwd string) (GitSnapshot, error) {
	snap := GitSnapshot{CapturedAt: time.Now().UTC()}
	if strings.TrimSpace(cwd) == "" {
		return snap, fmt.Errorf("git inspect: empty cwd")
	}
	if host != "" && host != "local" && strings.HasPrefix(host, "-") {
		return snap, fmt.Errorf("git inspect: invalid host")
	}
	head, err := runGit(ctx, host, cwd, "rev-parse", "--short", "HEAD")
	if err == nil {
		snap.Head = strings.TrimSpace(head)
	}
	branch, err := runGit(ctx, host, cwd, "rev-parse", "--abbrev-ref", "HEAD")
	if err == nil {
		snap.Branch = strings.TrimSpace(branch)
	}
	statusOut, err := runGit(ctx, host, cwd, "status", "--porcelain")
	if err != nil {
		return snap, fmt.Errorf("git status: %w", err)
	}
	for _, line := range strings.Split(strings.TrimRight(statusOut, "\r\n"), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		snap.Dirty = true
		snap.ChangedFiles = append(snap.ChangedFiles, strings.TrimSpace(line))
		if len(snap.ChangedFiles) >= 50 {
			break
		}
	}
	if statOut, err := runGit(ctx, host, cwd, "diff", "--stat"); err == nil {
		snap.DiffStat = strings.TrimSpace(statOut)
	}
	// Hash porcelain status + unstaged diff + staged diff so pre-existing dirty
	// checkouts can be distinguished from new round edits.
	diffUnstaged, errU := runGit(ctx, host, cwd, "diff", "--no-ext-diff")
	diffStaged, errS := runGit(ctx, host, cwd, "diff", "--cached", "--no-ext-diff")
	if errU == nil && errS == nil {
		h := sha256.New()
		h.Write([]byte(statusOut))
		h.Write([]byte{0})
		h.Write([]byte(diffUnstaged))
		h.Write([]byte{0})
		h.Write([]byte(diffStaged))
		snap.WorktreeDigest = hex.EncodeToString(h.Sum(nil))
	}
	return snap, nil
}

func runGit(ctx context.Context, host, cwd string, gitArgs ...string) (string, error) {
	var cmd *exec.Cmd
	if host == "" || host == "local" {
		args := append([]string{"-C", cwd}, gitArgs...)
		cmd = exec.CommandContext(ctx, "git", args...)
	} else {
		// Quote each argument safely for the remote shell.
		parts := make([]string, 0, len(gitArgs)+3)
		parts = append(parts, "git", "-C", shellQuote(cwd))
		for _, a := range gitArgs {
			parts = append(parts, shellQuote(a))
		}
		cmd = exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "--", host, strings.Join(parts, " "))
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("%w: %s", err, msg)
		}
		return "", err
	}
	return stdout.String(), nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
