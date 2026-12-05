package herdrop

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"herdrem/internal/herdr"
)

// ErrUnsupportedAgent is returned when an unknown agent kind is requested.
var ErrUnsupportedAgent = errors.New("unsupported agent")

var agentKinds = map[string]struct{}{
	"pi": {}, "claude": {}, "codex": {}, "gemini": {}, "cursor": {}, "devin": {},
	"agy": {}, "cline": {}, "omp": {}, "mastracode": {}, "opencode": {}, "copilot": {},
	"kimi": {}, "kiro": {}, "droid": {}, "amp": {}, "grok": {}, "hermes": {},
	"kilo": {}, "qodercli": {}, "qwen": {}, "letta": {}, "maki": {}, "muse": {},
}

// SupportedAgentKinds returns a sorted copy of all supported herdr agent kinds.
func SupportedAgentKinds() []string {
	out := make([]string, 0, len(agentKinds))
	for k := range agentKinds {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ValidateAgentKind verifies kind is empty, "shell", or a supported herdr agent kind.
func ValidateAgentKind(kind string) error {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" || kind == "shell" {
		return nil
	}
	if _, ok := agentKinds[kind]; !ok {
		return ErrUnsupportedAgent
	}
	return nil
}

// NewAgentName mints a unique agent session name for `herdr agent start`.
func NewAgentName() (string, error) {
	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("agent-%08x", binary.BigEndian.Uint32(b[:])), nil
}

// StartAgent runs `herdr agent start` on a shell pane and handles transient
// launcher mis-detection (agent_kind_mismatch) by polling until settleFor.
func StartAgent(ctx context.Context, client herdr.Client, host, paneID, kind string, settleFor time.Duration) error {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if err := ValidateAgentKind(kind); err != nil {
		return err
	}
	if kind == "" || kind == "shell" {
		return nil
	}
	if paneID == "" {
		return fmt.Errorf("missing pane id")
	}
	name, err := NewAgentName()
	if err != nil {
		return err
	}
	if err := client.AgentStart(ctx, host, paneID, name, kind); err != nil {
		if agentStartKindMismatch(err, kind) && paneAgentSettles(ctx, client, host, paneID, kind, settleFor) {
			return nil
		}
		return err
	}
	return nil
}

func agentStartKindMismatch(err error, kind string) bool {
	if err == nil {
		return false
	}
	text := err.Error()
	if strings.Contains(text, "agent_kind_mismatch") {
		return true
	}
	return strings.Contains(strings.ToLower(text), "expected "+kind+", detected ")
}

func paneAgentSettles(ctx context.Context, client herdr.Client, host, paneID, kind string, settleFor time.Duration) bool {
	deadline := time.Now().Add(settleFor)
	for {
		if paneHasAgent(ctx, client, host, paneID, kind) {
			return true
		}
		if !time.Now().Before(deadline) || ctx.Err() != nil {
			return false
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

func paneHasAgent(ctx context.Context, client herdr.Client, host, paneID, kind string) bool {
	panes, err := client.ListPanes(ctx, host)
	if err != nil {
		return false
	}
	for _, pane := range panes {
		if pane.PaneID == paneID && strings.EqualFold(pane.Agent, kind) {
			return true
		}
	}
	return false
}
