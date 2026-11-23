package protocol

import "herdrem/internal/coreclient"

// --- herdr-core sessions (feature "core-sessions") ---
// Strictly isolated from legacy TUI `agents` / `pane_*` messages.

// CoreSessionsSnapshot broadcasts all known Core sessions, source health
// states, and read-only herdr-app Spaces (type "core_sessions").
type CoreSessionsSnapshot struct {
	Type     string                    `json:"type"`
	Sessions []coreclient.SessionView  `json:"sessions"`
	Sources  []coreclient.SourceStatus `json:"sources"`
	Spaces   []coreclient.SpaceInfo    `json:"spaces,omitempty"`
	Rev      uint64                    `json:"rev,omitempty"`
	ReqID    string                    `json:"req_id,omitempty"`
}

// CoreSessionDetail returns one refreshed Core session (type "core_session_detail").
type CoreSessionDetail struct {
	Type    string                 `json:"type"`
	Session coreclient.SessionView `json:"session"`
	Rev     uint64                 `json:"rev,omitempty"`
	ReqID   string                 `json:"req_id,omitempty"`
}

// CoreSessionStarted acknowledges a `core_session_run` launch (type "core_session_started").
type CoreSessionStarted struct {
	Type    string                 `json:"type"`
	Session coreclient.SessionView `json:"session"`
	Note    string                 `json:"note,omitempty"`
	Rev     uint64                 `json:"rev,omitempty"`
	ReqID   string                 `json:"req_id,omitempty"`
}

// CoreSessionContent returns plain-text output from `terminal.read`
// (type "core_session_content"), preserving Core's `how`, `complete`, and `why`.
type CoreSessionContent struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	How       string `json:"how"`
	Complete  bool   `json:"complete"`
	Why       string `json:"why,omitempty"`
	ReqID     string `json:"req_id,omitempty"`
}

// CoreSessionAck acknowledges `core_session_send` or `core_session_keys`
// (type "core_session_ack").
type CoreSessionAck struct {
	Type      string `json:"type"`
	Op        string `json:"op"`
	SessionID string `json:"session_id"`
	Started   *bool  `json:"started,omitempty"`
	Status    string `json:"status,omitempty"`
	Turn      uint64 `json:"turn"`
	RequestID string `json:"request_id,omitempty"`
	ReqID     string `json:"req_id,omitempty"`
}

// --- C→S requests ---

// CoreSessionsList requests the current Core sessions snapshot.
type CoreSessionsList struct {
	Type  string `json:"type"`
	ReqID string `json:"req_id,omitempty"`
}

// CoreSessionGet requests a fresh `terminal.get` for one Core session.
type CoreSessionGet struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	ReqID     string `json:"req_id,omitempty"`
}

// CoreSessionRun requests launching a new Core terminal (`terminal.run`).
type CoreSessionRun struct {
	Type       string   `json:"type"`
	InstanceID string   `json:"instance_id,omitempty"`
	Cwd        string   `json:"cwd,omitempty"`
	Argv       []string `json:"argv,omitempty"`
	Line       string   `json:"line,omitempty"`
	Agent      string   `json:"agent,omitempty"`
	Name       string   `json:"name,omitempty"`
	SpaceID    string   `json:"space_id,omitempty"`
	TabID      string   `json:"tab_id,omitempty"`
	Keep       bool     `json:"keep,omitempty"`
	On         string   `json:"on,omitempty"`
	ReqID      string   `json:"req_id,omitempty"`
}

// CoreSessionRead requests plain-text screen/history for one Core session.
type CoreSessionRead struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Lines     int    `json:"lines,omitempty"`
	ReqID     string `json:"req_id,omitempty"`
}

// CoreSessionSend requests a single paste+submit via `terminal.send`.
// Submit=false is explicitly rejected by the server because Core 0.1.21
// `terminal.send` always submits.
type CoreSessionSend struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
	Submit    *bool  `json:"submit,omitempty"`
	Force     bool   `json:"force,omitempty"`
	RequestID string `json:"request_id,omitempty"`
	ReqID     string `json:"req_id,omitempty"`
}

// CoreSessionKeys sends named keypresses via `terminal.keys`.
type CoreSessionKeys struct {
	Type      string   `json:"type"`
	SessionID string   `json:"session_id"`
	Keys      []string `json:"keys"`
	RequestID string   `json:"request_id,omitempty"`
	ReqID     string   `json:"req_id,omitempty"`
}
