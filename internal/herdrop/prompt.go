package herdrop

import (
	"context"
	"strconv"
	"strings"

	"herdrem/internal/herdr"
)

// IsNumericChoice reports whether s represents a numeric option selection (e.g. "1", "2").
// Interactive TUI select menus trigger immediately on the digit keypress without Enter.
func IsNumericChoice(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return false
	}
	for _, r := range trimmed {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// FormatResponseText normalizes an approval or prompt response payload before SendText.
func FormatResponseText(text string, submit bool) string {
	if submit {
		if text != "" && text[len(text)-1] != '\n' {
			return text + "\n"
		}
		return text
	}
	if IsNumericChoice(text) {
		return strings.TrimSpace(text)
	}
	if text != "" && text[len(text)-1] != '\n' {
		return text + "\n"
	}
	return text
}

// PromptStale re-reads the visible screen via client and reports whether promptID
// no longer matches. Read errors are returned rather than treated as stale.
func PromptStale(ctx context.Context, client herdr.Client, host, paneID, agent, promptID string) (bool, error) {
	screen, err := client.ReadPane(ctx, host, paneID, herdr.VisibleScreenLines)
	if err != nil {
		return false, err
	}
	return herdr.PromptID(screen, agent) != promptID, nil
}

// ParseApprovalScreen extracts the prompt fingerprint, a compact summary, and
// detected options from a visible pane screen.
func ParseApprovalScreen(screen, agent string) (promptID, summary string, payloads, labels []string) {
	promptID = herdr.PromptID(screen, agent)
	plain := herdr.StripANSI(screen)
	payloads, labels = herdr.DetectMenu(plain, agent)
	summary = summarizePrompt(plain)
	return promptID, summary, payloads, labels
}

func summarizePrompt(plain string) string {
	lines := strings.Split(strings.ReplaceAll(plain, "\r\n", "\n"), "\n")
	var kept []string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			continue
		}
		kept = append(kept, t)
	}
	if len(kept) > 8 {
		kept = kept[len(kept)-8:]
	}
	out := strings.Join(kept, "\n")
	if len(out) > 600 {
		out = out[len(out)-600:]
	}
	return out
}

// SupportsTextRead reports whether a herdr server version supports `--format text`
// and `--source visible|recent-unwrapped` (introduced by herdr 0.9.5).
// The dev/test "fake" version is treated as capable.
func SupportsTextRead(ver string) bool {
	v := strings.TrimSpace(strings.TrimPrefix(strings.ToLower(ver), "v"))
	if v == "fake" {
		return true
	}
	if v == "" {
		return false
	}
	// Strip prerelease/build suffix.
	if i := strings.IndexAny(v, "-+ "); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 3 {
		return false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	if maj != 0 {
		return maj > 0
	}
	if min != 9 {
		return min > 9
	}
	return pat >= 5
}
