package herdrop

import (
	"context"
	"os/exec"
	"testing"

	"herdrem/internal/herdr"
)

func TestSupportsTextRead(t *testing.T) {
	cases := []struct {
		ver  string
		want bool
	}{
		{"0.9.5", true},
		{"v0.9.5", true},
		{"0.9.6-beta.1", true},
		{"0.10.0", true},
		{"1.0.0", true},
		{"fake", true},
		{"0.9.4", false},
		{"0.9.0", false},
		{"0.8.9", false},
		{"", false},
		{"invalid", false},
	}
	for _, tc := range cases {
		if got := SupportsTextRead(tc.ver); got != tc.want {
			t.Errorf("SupportsTextRead(%q) = %v, want %v", tc.ver, got, tc.want)
		}
	}
}

func TestFormatResponseText(t *testing.T) {
	if got := FormatResponseText(" 2 ", false); got != "2" {
		t.Fatalf("numeric choice got %q, want %q", got, "2")
	}
	if got := FormatResponseText("y", false); got != "y\n" {
		t.Fatalf("y/n got %q, want %q", got, "y\\n")
	}
	if got := FormatResponseText("2", true); got != "2\n" {
		t.Fatalf("explicit submit got %q, want %q", got, "2\\n")
	}
}

func TestPromptStaleAndParseApproval(t *testing.T) {
	fc := &herdr.FakeClient{
		ReadContent: "Allow running tests?\n❯ 1. Yes, allow once\n  2. No, deny\n",
	}
	pid, summary, payloads, labels := ParseApprovalScreen(fc.ReadContent, "claude")
	if pid == "" || summary == "" {
		t.Fatalf("expected non-empty promptID and summary")
	}
	if len(payloads) != 2 || len(labels) != 2 {
		t.Fatalf("got payloads=%v labels=%v", payloads, labels)
	}
	stale, err := PromptStale(context.Background(), fc, "local", "p1", "claude", pid)
	if err != nil || stale {
		t.Fatalf("PromptStale same screen = (%v, %v), want (false, nil)", stale, err)
	}
	fc.ReadContent = "Different prompt?\n❯ 1. Continue\n  2. Abort\n"
	stale, err = PromptStale(context.Background(), fc, "local", "p1", "claude", pid)
	if err != nil || !stale {
		t.Fatalf("PromptStale changed screen = (%v, %v), want (true, nil)", stale, err)
	}
}

func TestValidateAndStartAgent(t *testing.T) {
	if err := ValidateAgentKind("claude"); err != nil {
		t.Fatalf("expected claude valid: %v", err)
	}
	if err := ValidateAgentKind("nonexistent"); err == nil {
		t.Fatalf("expected unknown agent invalid")
	}
	fc := &herdr.FakeClient{}
	if err := StartAgent(context.Background(), fc, "local", "p1", "codex", 0); err != nil {
		t.Fatalf("StartAgent failed: %v", err)
	}
}

func TestInspectGitLocalRepo(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v (%s)", args, err, string(out))
		}
	}
	run("init")
	run("config", "user.email", "test@example.com")
	run("config", "user.name", "Test")
	run("commit", "--allow-empty", "-m", "init")

	snap, err := InspectGit(context.Background(), "local", dir)
	if err != nil {
		t.Fatalf("InspectGit: %v", err)
	}
	if snap.Head == "" || snap.Dirty {
		t.Fatalf("unexpected clean snap: %+v", snap)
	}
}
