package protocol

import "herdrem/internal/coreclient"

// --- herdr-core sessions (feature "core-sessions") ---
// Strictly isolated from legacy TUI `agents` / `pane_*` messages.

// CoreSessionsSnapshot broadcasts all known Core sessions, source health
// states, and read-only herdr-app Spaces (type "core_sessions").
type CoreSessionsSnapshot struct {
	Type           string                    `json:"type"`
	Sessions       []coreclient.SessionView  `json:"sessions"`
	Sources        []coreclient.SourceStatus `json:"sources"`
	Spaces         []coreclient.SpaceInfo    `json:"spaces,omitempty"`
	Rev            uint64                    `json:"rev,omitempty"`
	ReqID          string                    `json:"req_id,omitempty"`
	CreatedSpaceID string                    `json:"created_space_id,omitempty"`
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
// When the session is blocked and explicit options are reliably detected on the
// visible screen, Approval carries the server-verified options and prompt_id.
type CoreSessionContent struct {
	Type      string                     `json:"type"`
	SessionID string                     `json:"session_id"`
	Text      string                     `json:"text"`
	How       string                     `json:"how"`
	Complete  bool                       `json:"complete"`
	Why       string                     `json:"why,omitempty"`
	Approval  *coreclient.ApprovalPrompt `json:"approval,omitempty"`
	ReqID     string                     `json:"req_id,omitempty"`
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

// --- M3: Core verified quick approval (feature "core-approval") ---

// CoreSessionApprove executes one server-verified approval option after
// re-reading the visible screen and verifying PromptID.
type CoreSessionApprove struct {
	Type        string `json:"type"`
	SessionID   string `json:"session_id"`
	PromptID    string `json:"prompt_id"`
	OptionIndex int    `json:"option_index"`
	OperationID string `json:"operation_id,omitempty"`
	BootID      string `json:"boot_id,omitempty"`
	RequestID   string `json:"request_id,omitempty"`
	ReqID       string `json:"req_id,omitempty"`
}

// CoreSessionMarkRead marks a completed ("done") Core agent session as read
// so it projects as "idle" until the agent starts new activity.
type CoreSessionMarkRead struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	ReqID     string `json:"req_id,omitempty"`
}

// CoreSessionRemove deletes an exited ("finished") Core terminal via `terminal.rm`.
type CoreSessionRemove struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	ReqID     string `json:"req_id,omitempty"`
}

// --- M3: Core framed terminal.attach streams (feature "core-attach") ---

// CoreAttachOpen requests opening a framed `terminal.attach` VT stream.
// Mode must be "observe" (read-only grid follower) or "interactive".
type CoreAttachOpen struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	Mode      string `json:"mode"` // "observe" | "interactive"
	Cols      int    `json:"cols,omitempty"`
	Rows      int    `json:"rows,omitempty"`
	History   int    `json:"history,omitempty"`
	Resumed   bool   `json:"resumed,omitempty"`
	ReqID     string `json:"req_id,omitempty"`
}

// CoreAttachOpened acknowledges an opened `terminal.attach` stream (S→C).
type CoreAttachOpened struct {
	Type                string `json:"type"` // "core_attach_opened"
	AttachID            string `json:"attach_id"`
	SessionID           string `json:"session_id"`
	Mode                string `json:"mode"`
	Cols                int    `json:"cols"`
	Rows                int    `json:"rows"`
	ResizeNotifications bool   `json:"resize_notifications"`
	AutomaticInput      bool   `json:"automatic_input"`
	ReqID               string `json:"req_id,omitempty"`
}

// CoreAttachData delivers raw VT stream bytes base64-encoded in stream order (S→C).
type CoreAttachData struct {
	Type      string `json:"type"` // "core_attach_data"
	AttachID  string `json:"attach_id"`
	SessionID string `json:"session_id"`
	DataB64   string `json:"data_b64"`
}

// CoreAttachResize notifies an observe viewer of a grid resize ahead of its
// replacement paint (S→C).
type CoreAttachResize struct {
	Type      string `json:"type"` // "core_attach_resize"
	AttachID  string `json:"attach_id"`
	SessionID string `json:"session_id"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
}

// CoreAttachClosed announces that an attach stream ended (S→C).
type CoreAttachClosed struct {
	Type      string `json:"type"` // "core_attach_closed"
	AttachID  string `json:"attach_id"`
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
	ExitCode  *int   `json:"exit_code,omitempty"`
	Signal    *int   `json:"signal,omitempty"`
	Detail    string `json:"detail,omitempty"`
	ReqID     string `json:"req_id,omitempty"`
}

// CoreAttachClose detaches an active attach stream (C→S).
type CoreAttachClose struct {
	Type     string `json:"type"`
	AttachID string `json:"attach_id"`
	ReqID    string `json:"req_id,omitempty"`
}

// CoreAttachInput sends raw key bytes, controlled pre-fill text, or verified
// secret input over an interactive attach stream (C→S).
type CoreAttachInput struct {
	Type       string `json:"type"`
	AttachID   string `json:"attach_id"`
	DataB64    string `json:"data_b64,omitempty"`
	Text       string `json:"text,omitempty"`
	Paste      bool   `json:"paste,omitempty"`
	Submit     bool   `json:"submit,omitempty"`
	Automatic  bool   `json:"automatic,omitempty"`
	ExpectTail string `json:"expect_tail,omitempty"`
	Secret     bool   `json:"secret,omitempty"`
	RequestID  string `json:"request_id,omitempty"`
	ReqID      string `json:"req_id,omitempty"`
}

// CoreAttachResizeReq resizes an interactive attach stream (C→S).
type CoreAttachResizeReq struct {
	Type     string `json:"type"`
	AttachID string `json:"attach_id"`
	Cols     int    `json:"cols"`
	Rows     int    `json:"rows"`
}

// CoreAttachFocus reports viewer focus gain/loss on an interactive attach stream (C→S).
type CoreAttachFocus struct {
	Type     string `json:"type"`
	AttachID string `json:"attach_id"`
	Focused  bool   `json:"focused"`
}

// --- Core Space management (feature "core-spaces") ---
// Persists herdrem-managed Spaces in `doc("herdrem-spaces")` and terminal
// attribution via `herdrem.space` label, keeping `doc("herdr-app")` read-only.

// CoreSpaceCreate creates a herdrem-managed Space on a Core instance/machine.
type CoreSpaceCreate struct {
	Type       string `json:"type"`
	InstanceID string `json:"instance_id,omitempty"`
	MachineID  string `json:"machine_id,omitempty"`
	Label      string `json:"label"`
	Cwd        string `json:"cwd,omitempty"`
	ReqID      string `json:"req_id,omitempty"`
}

// CoreSpaceRename renames a herdrem-managed Space (herdr-app Spaces are rejected).
type CoreSpaceRename struct {
	Type       string `json:"type"`
	InstanceID string `json:"instance_id,omitempty"`
	MachineID  string `json:"machine_id,omitempty"`
	SpaceID    string `json:"space_id"`
	Label      string `json:"label"`
	ReqID      string `json:"req_id,omitempty"`
}

// CoreSpaceReorder moves a herdrem-managed Space to insert_index within its machine.
type CoreSpaceReorder struct {
	Type        string `json:"type"`
	InstanceID  string `json:"instance_id,omitempty"`
	MachineID   string `json:"machine_id,omitempty"`
	SpaceID     string `json:"space_id"`
	InsertIndex int    `json:"insert_index"`
	ReqID       string `json:"req_id,omitempty"`
}

// CoreSpaceDelete deletes an empty herdrem-managed Space.
type CoreSpaceDelete struct {
	Type       string `json:"type"`
	InstanceID string `json:"instance_id,omitempty"`
	MachineID  string `json:"machine_id,omitempty"`
	SpaceID    string `json:"space_id"`
	ReqID      string `json:"req_id,omitempty"`
}

// CoreSessionMoveSpace updates a Core session's Space attribution via `terminal.label`.
type CoreSessionMoveSpace struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	SpaceID   string `json:"space_id"`
	ReqID     string `json:"req_id,omitempty"`
}
