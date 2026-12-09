package coreclient

import (
	"reflect"
	"strings"
	"testing"
)

func blockedView(turn uint64, app string) SessionView {
	return SessionView{
		SessionID:     "core:local:local:t1",
		Source:        "core",
		TerminalState: "live",
		AgentState:    "blocked",
		Turn:          turn,
		RawStatus:     &Status{State: "blocked", App: app},
	}
}

func TestInspectApproval_GatingAndNoGuessing(t *testing.T) {
	// Non-blocked or finished sessions never produce approval prompts.
	working := blockedView(1, "claude")
	working.AgentState = "working"
	if p := InspectApproval(working, "1. Yes\n2. No\n"); p != nil {
		t.Fatalf("working session should not get approval: %+v", p)
	}

	finished := blockedView(1, "claude")
	finished.TerminalState = "finished"
	if p := InspectApproval(finished, "1. Yes\n2. No\n"); p != nil {
		t.Fatalf("finished session should not get approval: %+v", p)
	}

	// Blocked session with prose only (no explicit recognizable menu) MUST return nil (no y/n guessing).
	prose := "Waiting for your input.\nPlease review the diff and tell me how to proceed.\nThe (a) and (b) flags are optional.\n"
	if p := InspectApproval(blockedView(1, "codex"), prose); p != nil {
		t.Fatalf("expected nil approval for unrecognizable prompt, got %+v", p)
	}
}

func TestInspectApproval_NumberedMenuAndClaudeSpinnerStability(t *testing.T) {
	v := blockedView(4, "claude")
	screen1 := "" +
		"✢ Tempering… (1m 10s · ↓ 2.1k tokens · esc to interrupt)\n" +
		"╭──────────────────────────────────────────╮\n" +
		"│ Run command: rm -rf ./dist               │\n" +
		"│ ❯ 1. Yes                                 │\n" +
		"│   2. Yes, don't ask again for rm         │\n" +
		"│   3. No                                  │\n" +
		"╰──────────────────────────────────────────╯\n"

	p1 := InspectApproval(v, screen1)
	if p1 == nil {
		t.Fatal("expected numbered approval prompt")
	}
	if p1.Kind != "numbered" || len(p1.Options) != 3 {
		t.Fatalf("unexpected prompt: %+v", p1)
	}
	if !reflect.DeepEqual(p1.Options[0].Keys, []string{"1"}) || p1.Options[0].Tone != "yes" {
		t.Fatalf("opt[0] = %+v", p1.Options[0])
	}
	if !p1.Options[1].Sticky {
		t.Fatalf("opt[1] should be sticky: %+v", p1.Options[1])
	}
	if !reflect.DeepEqual(p1.Options[2].Keys, []string{"3"}) || p1.Options[2].Tone != "no" {
		t.Fatalf("opt[2] = %+v", p1.Options[2])
	}

	// Claude's ticking working spinner line must keep the same PromptID.
	screen2 := "" +
		"✳ Tempering… (1m 25s · ↓ 2.5k tokens · esc to interrupt)\n" +
		"╭──────────────────────────────────────────╮\n" +
		"│ Run command: rm -rf ./dist               │\n" +
		"│ ❯ 1. Yes                                 │\n" +
		"│   2. Yes, don't ask again for rm         │\n" +
		"│   3. No                                  │\n" +
		"╰──────────────────────────────────────────╯\n"
	p2 := InspectApproval(v, screen2)
	if p2 == nil || p2.PromptID != p1.PromptID {
		t.Fatalf("PromptID should tolerate Claude spinner tick: p1=%v p2=%v", p1.PromptID, p2)
	}

	// Changing the command or the turn MUST change the PromptID.
	screenDifferentCmd := "" +
		"✳ Tempering… (1m 25s · ↓ 2.5k tokens · esc to interrupt)\n" +
		"╭──────────────────────────────────────────╮\n" +
		"│ Run command: rm -rf /                    │\n" +
		"│ ❯ 1. Yes                                 │\n" +
		"│   2. Yes, don't ask again for rm         │\n" +
		"│   3. No                                  │\n" +
		"╰──────────────────────────────────────────╯\n"
	p3 := InspectApproval(v, screenDifferentCmd)
	if p3 == nil || p3.PromptID == p1.PromptID {
		t.Fatal("PromptID must change when prompt content changes")
	}

	pNextTurn := InspectApproval(blockedView(5, "claude"), screen1)
	if pNextTurn == nil || pNextTurn.PromptID == p1.PromptID {
		t.Fatal("PromptID must change when turn changes")
	}
}

func TestInspectApproval_CursorArrowMenuAndShortcutsAndYN(t *testing.T) {
	// Cursor arrow menu with focus on row 1 ("Allow always")
	cursorScreen := "Tool wants to run shell command\n  Allow once\n❯ Allow always\n  Reject\n"
	cp := InspectApproval(blockedView(2, "cursor"), cursorScreen)
	if cp == nil || cp.Kind != "cursor" || len(cp.Options) != 3 {
		t.Fatalf("cursor prompt = %+v", cp)
	}
	if !reflect.DeepEqual(cp.Options[0].Keys, []string{"up", "enter"}) ||
		!reflect.DeepEqual(cp.Options[1].Keys, []string{"enter"}) ||
		!reflect.DeepEqual(cp.Options[2].Keys, []string{"down", "enter"}) {
		t.Fatalf("cursor keys mismatch: %+v", cp.Options)
	}

	// Cursor menu WITHOUT focus marker must fail closed (never guess cursor row).
	noFocus := "Tool wants to run shell command\n  Allow once\n  Allow always\n  Reject\n"
	if p := InspectApproval(blockedView(2, "cursor"), noFocus); p != nil {
		t.Fatalf("expected nil without unambiguous focus marker, got %+v", p)
	}

	// An unrecognized row between two menu rows must break the block rather
	// than let a one-line gap bridge unrelated options.
	if p := parseCursorArrowMenu("  Allow once\n  Review details\n❯ Reject", "cursor"); p != nil {
		t.Fatalf("unexpected shortcut across an unrecognized row: %+v", p)
	}

	// Single-line paren shortcuts
	shortcutScreen := "Apply patch to main.go?\n(y)es  (n)o  (a)lways\n"
	sp := InspectApproval(blockedView(3, "aider"), shortcutScreen)
	if sp == nil || sp.Kind != "shortcuts" || len(sp.Options) != 3 {
		t.Fatalf("shortcuts prompt = %+v", sp)
	}
	if !reflect.DeepEqual(sp.Options[0].Keys, []string{"y", "enter"}) ||
		!reflect.DeepEqual(sp.Options[2].Keys, []string{"a", "enter"}) ||
		!sp.Options[2].Sticky {
		t.Fatalf("shortcut options = %+v", sp.Options)
	}

	// Explicit [y/N] confirmation prompt
	ynScreen := "Deploy release v0.3.0 to production? [y/N] "
	yp := InspectApproval(blockedView(3, "codex"), ynScreen)
	if yp == nil || yp.Kind != "yn" || len(yp.Options) != 2 {
		t.Fatalf("yn prompt = %+v", yp)
	}
	if !reflect.DeepEqual(yp.Options[0].Keys, []string{"y", "enter"}) ||
		!reflect.DeepEqual(yp.Options[1].Keys, []string{"n", "enter"}) {
		t.Fatalf("yn options = %+v", yp.Options)
	}
}

func TestDeriveCoreAgentHint_RecognizedBeatsFallback(t *testing.T) {
	// An unrecognized foreground must not short-circuit a later recognized
	// candidate; it only serves as fallback when nothing recognized appears.
	if got := deriveCoreAgentHint(SessionView{ForegroundName: "node", Template: "claude-1"}); got != "claude" {
		t.Fatalf("hint = %q, want claude", got)
	}
	if got := deriveCoreAgentHint(SessionView{ForegroundName: "node", Template: "npm"}); got != "node" {
		t.Fatalf("hint = %q, want node fallback", got)
	}
}

func TestShortApprovalLabel_UnicodeTruncatesAtRunes(t *testing.T) {
	got := shortApprovalLabel(strings.Repeat("中", 40), "fallback")
	if rs := []rune(got); len(rs) != 28 || !strings.HasSuffix(got, "…") {
		t.Fatalf("label = %q (%d runes), want 27 runes + ellipsis", got, len(rs))
	}
}
