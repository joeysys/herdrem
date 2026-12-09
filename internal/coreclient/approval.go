package coreclient

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"herdrem/internal/herdr"
)

// ApprovalOption describes one reliably parsed approval option for a blocked
// Core session. Keys/SendText are server-only and never serialized to or
// trusted from clients.
type ApprovalOption struct {
	Index    int      `json:"index"`
	Label    string   `json:"label"`
	Full     string   `json:"full"`
	Tone     string   `json:"tone"` // "yes" | "no" | "neutral"
	Sticky   bool     `json:"sticky,omitempty"`
	Action   string   `json:"action"` // "keys" | "send"
	Keys     []string `json:"-"`
	SendText string   `json:"-"`
}

// ApprovalPrompt carries server-verified approval options and the read→send
// prompt fingerprint (`PromptID`) bound to the visible screen, turn, and parsed
// option list.
type ApprovalPrompt struct {
	PromptID string           `json:"prompt_id"`
	Turn     uint64           `json:"turn"`
	Kind     string           `json:"kind"` // "numbered" | "cursor" | "shortcuts" | "yn"
	Options  []ApprovalOption `json:"options"`
}

var (
	// Matches single-line explicit shortcut menus like "(y)es (n)o (a)lways" or "[y]es [n]o"
	// with matching delimiters and NO whitespace between delimiter and word tail,
	// so prose like "the (a) and (b) flags" never matches.
	coreShortcutTokenRE = regexp.MustCompile(`(?i)(?:^|[\s/,|:;])(?:\(([a-z0-9])\)|\[([a-z0-9])\])([a-z][a-z0-9_-]*)`)
	// Matches explicit yes/no confirmation suffixes like "[y/N]", "[Y/n]", "(y/n)", "(yes/no)".
	coreYNPromptRE = regexp.MustCompile(`(?i)(?:\[\s*y\s*/\s*n\s*\]|\(\s*y\s*/\s*n\s*\)|\[\s*yes\s*/\s*no\s*\]|\(\s*yes\s*/\s*no\s*\))\s*[:?]?\s*$`)
	// Matches a cursor-highlighted menu line (e.g. "❯ Allow once", "> Reject").
	coreCursorLineRE = regexp.MustCompile(`^[\s│|┃╎┆]*([❯>›»▶])?\s*([A-Za-z][A-Za-z0-9 ,/'()-]{1,64}?)[\s│|┃╎┆]*$`)
	coreStickyRE     = regexp.MustCompile(`(?i)always|don'?t ask|trust|remember|forever`)
)

// InspectApproval strictly detects approval options on the current visible
// screen of a blocked, live Core session and computes a deterministic prompt
// fingerprint (`PromptID`).
//
// Unlike legacy TUI fallbacks, this function NEVER guesses generic y/n options
// when no explicit menu/prompt is reliably recognized on screen — returning nil
// causes the UI to keep approval inside the terminal.
func InspectApproval(view SessionView, screenText string) *ApprovalPrompt {
	if strings.EqualFold(view.TerminalState, "finished") || !strings.EqualFold(view.AgentState, "blocked") {
		return nil
	}
	visible := visibleScreenTail(screenText)
	if strings.TrimSpace(visible) == "" {
		return nil
	}

	agentHint := deriveCoreAgentHint(view)
	kind, options := detectCoreApprovalOptions(visible, agentHint)
	if len(options) < 2 {
		return nil
	}

	promptID := computeCorePromptID(visible, agentHint, view.Turn, kind, options)
	return &ApprovalPrompt{
		PromptID: promptID,
		Turn:     view.Turn,
		Kind:     kind,
		Options:  options,
	}
}

func visibleScreenTail(raw string) string {
	clean := herdr.StripANSI(raw)
	clean = strings.ReplaceAll(clean, "\r\n", "\n")
	clean = strings.ReplaceAll(clean, "\r", "\n")
	lines := strings.Split(clean, "\n")
	if len(lines) > herdr.VisibleScreenLines {
		lines = lines[len(lines)-herdr.VisibleScreenLines:]
	}
	return strings.Join(lines, "\n")
}

func deriveCoreAgentHint(view SessionView) string {
	candidates := []string{
		view.ForegroundName,
		view.Template,
	}
	if view.RawStatus != nil && view.RawStatus.App != "" {
		candidates = append([]string{view.RawStatus.App}, candidates...)
	}
	if len(view.Argv) > 0 && view.Argv[0] != "" {
		candidates = append(candidates, filepath.Base(view.Argv[0]))
	}
	fallback := ""
	for _, c := range candidates {
		c = strings.ToLower(strings.TrimSpace(c))
		if c == "" {
			continue
		}
		if strings.Contains(c, "claude") {
			return "claude"
		}
		if strings.Contains(c, "cursor") {
			return "cursor"
		}
		if fallback == "" {
			fallback = c
		}
	}
	return fallback
}

func detectCoreApprovalOptions(visible, agentHint string) (string, []ApprovalOption) {
	// 1. Numbered TUI select menu (Claude Code, Codex, Bubbletea, Ink, etc.):
	//    Requires an unbroken 1..N block with >=2 items.
	if payloads, labels := herdr.ParseNumberedMenu(visible); len(payloads) >= 2 && len(payloads) == len(labels) {
		opts := make([]ApprovalOption, 0, len(payloads))
		for i, payload := range payloads {
			full := strings.TrimSpace(labels[i])
			opts = append(opts, ApprovalOption{
				Index:  i,
				Label:  shortApprovalLabel(full, payload),
				Full:   full,
				Tone:   approvalTone(payload, full),
				Sticky: coreStickyRE.MatchString(full),
				Action: "keys",
				Keys:   []string{payload},
			})
		}
		return "numbered", opts
	}

	// 2. Explicit Cursor arrow-selection menu ("Allow once" / "Allow always" / "Reject")
	//    with an unambiguous focus indicator on one of the parsed rows.
	if opts := parseCursorArrowMenu(visible, agentHint); len(opts) >= 2 {
		return "cursor", opts
	}

	// 3. Explicit single-line parenthesized/bracketed shortcuts near the bottom
	//    (e.g. "(y)es  (n)o  (a)lways" or "[y]es / [n]o").
	if opts := parseInlineShortcutLine(visible); len(opts) >= 2 {
		return "shortcuts", opts
	}

	// 4. Explicit "[y/N]" / "[Y/n]" / "(y/n)" / "(yes/no)" confirmation prompt
	//    at the end of the visible screen.
	if opts := parseExplicitYNPrompt(visible); len(opts) >= 2 {
		return "yn", opts
	}

	return "", nil
}

func parseCursorArrowMenu(visible, agentHint string) []ApprovalOption {
	type item struct {
		label   string
		focused bool
	}
	lines := strings.Split(visible, "\n")
	var items []item
	prevIdx := -1

	isKnownCursorItem := func(low string) bool {
		return strings.HasPrefix(low, "allow once") ||
			strings.HasPrefix(low, "allow always") ||
			strings.HasPrefix(low, "run once") ||
			strings.HasPrefix(low, "reject") ||
			strings.HasPrefix(low, "deny") ||
			strings.HasPrefix(low, "skip")
	}

	for i, line := range lines {
		m := coreCursorLineRE.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		focused := m[1] != ""
		text := strings.TrimSpace(m[2])
		low := strings.ToLower(text)
		if !isKnownCursorItem(low) {
			continue
		}
		if prevIdx != -1 && i-prevIdx == 2 && strings.TrimSpace(lines[prevIdx+1]) != "" {
			return nil
		}
		if prevIdx != -1 && i-prevIdx > 2 {
			// Start a fresh contiguous block nearer the bottom.
			items = nil
		}
		items = append(items, item{label: text, focused: focused})
		prevIdx = i
	}
	if len(items) < 2 || len(items) > 5 {
		return nil
	}
	// Require an unambiguous focus cursor so relative Up/Down movement is exact.
	focusIdx := -1
	for i, it := range items {
		if it.focused {
			if focusIdx != -1 {
				return nil // ambiguous multiple focus markers
			}
			focusIdx = i
		}
	}
	if focusIdx == -1 {
		// Without an explicit focus indicator, only allow if cursor agent explicitly
		// shows the full canonical triad and we still refuse to guess cursor row.
		_ = agentHint
		return nil
	}

	opts := make([]ApprovalOption, 0, len(items))
	for i, it := range items {
		var keys []string
		if i > focusIdx {
			for step := 0; step < i-focusIdx; step++ {
				keys = append(keys, "down")
			}
		} else if i < focusIdx {
			for step := 0; step < focusIdx-i; step++ {
				keys = append(keys, "up")
			}
		}
		keys = append(keys, "enter")
		opts = append(opts, ApprovalOption{
			Index:  i,
			Label:  shortApprovalLabel(it.label, it.label),
			Full:   it.label,
			Tone:   approvalTone("", it.label),
			Sticky: coreStickyRE.MatchString(it.label),
			Action: "keys",
			Keys:   keys,
		})
	}
	return opts
}

func parseInlineShortcutLine(visible string) []ApprovalOption {
	nonEmpty := trailingNonEmptyLines(visible, 5)
	for i := len(nonEmpty) - 1; i >= 0; i-- {
		line := nonEmpty[i]
		matches := coreShortcutTokenRE.FindAllStringSubmatch(line, -1)
		if len(matches) < 2 {
			continue
		}
		seen := make(map[string]bool)
		var opts []ApprovalOption
		for _, m := range matches {
			key := strings.ToLower(m[1])
			if key == "" {
				key = strings.ToLower(m[2])
			}
			suffix := strings.TrimSpace(m[3])
			// Require a word tail like "(y)es" / "[n]o" so bare parenthesized tokens aren't matched.
			if key == "" || suffix == "" || seen[key] {
				continue
			}
			seen[key] = true
			full := key + suffix
			opts = append(opts, ApprovalOption{
				Index:  len(opts),
				Label:  key + " · " + full,
				Full:   full,
				Tone:   approvalTone(key, full),
				Sticky: coreStickyRE.MatchString(full),
				Action: "keys",
				Keys:   []string{key, "enter"},
			})
			if len(opts) == 5 {
				break
			}
		}
		if len(opts) >= 2 {
			return opts
		}
	}
	return nil
}

func parseExplicitYNPrompt(visible string) []ApprovalOption {
	nonEmpty := trailingNonEmptyLines(visible, 3)
	for i := len(nonEmpty) - 1; i >= 0; i-- {
		if coreYNPromptRE.MatchString(nonEmpty[i]) {
			return []ApprovalOption{
				{
					Index:  0,
					Label:  "y · Yes",
					Full:   "Yes (y)",
					Tone:   "yes",
					Action: "keys",
					Keys:   []string{"y", "enter"},
				},
				{
					Index:  1,
					Label:  "n · No",
					Full:   "No (n)",
					Tone:   "no",
					Action: "keys",
					Keys:   []string{"n", "enter"},
				},
			}
		}
	}
	return nil
}

func trailingNonEmptyLines(text string, max int) []string {
	lines := strings.Split(text, "\n")
	var out []string
	for i := len(lines) - 1; i >= 0 && len(out) < max; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	// Reverse to top-to-bottom order.
	for l, r := 0, len(out)-1; l < r; l, r = l+1, r-1 {
		out[l], out[r] = out[r], out[l]
	}
	return out
}

func shortApprovalLabel(full, fallback string) string {
	s := strings.TrimSpace(full)
	if s == "" {
		return fallback
	}
	if i := strings.IndexAny(s, ",("); i > 0 {
		head := strings.TrimSpace(s[:i])
		if head != "" {
			s = head
		}
	}
	if rs := []rune(s); len(rs) > 28 {
		s = strings.TrimSpace(string(rs[:27])) + "…"
	}
	return s
}

func approvalTone(payload, full string) string {
	s := strings.ToLower(strings.TrimSpace(payload + " " + full))
	if strings.Contains(s, "deny") || strings.Contains(s, "reject") ||
		strings.Contains(s, "abort") || strings.Contains(s, "cancel") ||
		strings.Contains(s, "skip") || hasWord(s, "no") || strings.HasPrefix(s, "n ") || s == "n" {
		return "no"
	}
	if strings.Contains(s, "approve") || strings.Contains(s, "allow") ||
		strings.Contains(s, "accept") || strings.Contains(s, "continue") ||
		hasWord(s, "yes") || strings.HasPrefix(s, "y ") || s == "y" {
		return "yes"
	}
	return "neutral"
}

func hasWord(s, word string) bool {
	for _, f := range strings.FieldsFunc(s, func(r rune) bool {
		return !((r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'))
	}) {
		if f == word {
			return true
		}
	}
	return false
}

func computeCorePromptID(visible, agentHint string, turn uint64, kind string, options []ApprovalOption) string {
	base := herdr.PromptID(visible, agentHint)
	var b strings.Builder
	b.WriteString("core-approval-v1|")
	b.WriteString(strconv.FormatUint(turn, 10))
	b.WriteByte('|')
	b.WriteString(kind)
	b.WriteByte('|')
	b.WriteString(base)
	for _, opt := range options {
		b.WriteByte('|')
		b.WriteString(strconv.Itoa(opt.Index))
		b.WriteByte(':')
		b.WriteString(opt.Action)
		b.WriteByte(':')
		b.WriteString(strings.Join(opt.Keys, ","))
		b.WriteByte(':')
		b.WriteString(opt.SendText)
		b.WriteByte(':')
		b.WriteString(opt.Full)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}
