package herdr

import "context"

// MinProtocol is the lowest supported herdr protocol (herdr 0.9.0). The relay
// relies on `api snapshot` and the AgentInfo.state_change_seq field, both of
// which only exist at protocol >= 22.
const MinProtocol = 22

// AgentSessionRef is the structured session binding a backend may report for a
// pane/agent: a provider session id ("kind":"id") or a transcript path
// ("kind":"path"), tagged with the agent kind and its reporting source. It is
// metadata only — the value is never trusted as an authorization source.
type AgentSessionRef struct {
	Agent  string `json:"agent"`
	Kind   string `json:"kind"`
	Source string `json:"source"`
	Value  string `json:"value"`
}

// Pane represents a single tmux pane / agent session.
type Pane struct {
	PaneID                string           `json:"pane_id"`
	TerminalID            string           `json:"terminal_id,omitempty"`
	Agent                 string           `json:"agent,omitempty"`
	AgentSession          *AgentSessionRef `json:"agent_session,omitempty"`
	DisplayAgent          string           `json:"display_agent,omitempty"` // after kind_override
	Project               string           `json:"project,omitempty"`
	Cwd                   string           `json:"cwd,omitempty"`
	Host                  string           `json:"host,omitempty"`
	Status                string           `json:"status,omitempty"`
	AgentStatus           string           `json:"agent_status,omitempty"` // herdr 0.9+ field; mapped onto Status
	WorkspaceID           string           `json:"workspace_id,omitempty"`
	WorkspaceLabel        string           `json:"workspace_label,omitempty"`
	Kind                  string           `json:"kind,omitempty"` // "agent" | "shell"
	TerminalTitle         string           `json:"terminal_title,omitempty"`
	TerminalTitleStripped string           `json:"terminal_title_stripped,omitempty"`
	Branch                string           `json:"branch,omitempty"`
	Prompt                string           `json:"prompt,omitempty"`
	Options               []string         `json:"options,omitempty"`       // approval payloads
	OptionLabels          []string         `json:"option_labels,omitempty"` // approval display labels
	PromptID              string           `json:"prompt_id,omitempty"`     // sha256 of the visible screen at menu parse; feature prompt-guard
	TabID                 string           `json:"tab_id,omitempty"`
	Name                  string           `json:"name,omitempty"`       // agent/pane name from snapshot agents[].name
	Label                 string           `json:"label,omitempty"`
	TabLabel              string           `json:"tab_label,omitempty"`  // filled from the snapshot tabs[], not a herdr pane field
	WorkspaceOrder        *int             `json:"workspace_order,omitempty"`  // herdr workspace number; nil when this poll did not see the workspace
	WorkspaceLinked       bool             `json:"workspace_linked,omitempty"` // worktree.is_linked_worktree; false is a primary checkout
	LastActive            int64            `json:"last_active,omitempty"`      // epoch seconds of last content change
	Revision              int              `json:"revision,omitempty"`         // herdr pane revision (content version)
	StateChangeSeq        int              `json:"state_change_seq,omitempty"` // herdr agent state change sequence; in 0.9+ it lives on AgentInfo and is merged onto Pane from the api snapshot
	Stale                 bool             `json:"stale,omitempty"`            // retained from the last successful poll of a currently unreachable host
	ValidPaths            []string         `json:"valid_paths"`                // file paths in last content that exist on disk
	Scroll                *ScrollInfo      `json:"scroll,omitempty"`           // terminal scrollback/offset info
}

// ScrollInfo carries herdr's terminal scroll state. max_offset_from_bottom
// is 0 for full-screen TUI panes (no scrollback), which tells the relay that
// the pane redraws in place and incremental append is not meaningful.
type ScrollInfo struct {
	MaxOffsetFromBottom int `json:"max_offset_from_bottom,omitempty"`
	OffsetFromBottom    int `json:"offset_from_bottom,omitempty"`
	ViewportRows        int `json:"viewport_rows,omitempty"`
}

// Agent is one entry of the agents[] array in `herdr api snapshot` /
// `herdr agent list` (herdr 0.9+). It carries state_change_seq, which PaneInfo
// no longer returns — the poller merges it back onto Pane by pane_id.
type Agent struct {
	PaneID         string           `json:"pane_id"`
	TerminalID     string           `json:"terminal_id,omitempty"`
	Name           string           `json:"name,omitempty"`
	Agent          string           `json:"agent,omitempty"`
	AgentSession   *AgentSessionRef `json:"agent_session,omitempty"`
	AgentStatus    string           `json:"agent_status,omitempty"`
	StateChangeSeq int              `json:"state_change_seq,omitempty"`
	Revision       int              `json:"revision,omitempty"`
	WorkspaceID    string           `json:"workspace_id,omitempty"`
	TabID          string           `json:"tab_id,omitempty"`
	Cwd            string           `json:"cwd,omitempty"`
	Focused        bool             `json:"focused,omitempty"`
}

// Tab is one entry of the tabs[] array in `herdr api snapshot` (herdr 0.9+).
type Tab struct {
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id,omitempty"`
	Label       string `json:"label,omitempty"`
	Number      int    `json:"number,omitempty"`
	PaneCount   int    `json:"pane_count,omitempty"`
	AgentStatus string `json:"agent_status,omitempty"`
	Focused     bool   `json:"focused,omitempty"`
}

// Snapshot is the result.snapshot payload of `herdr api snapshot` (0.9+):
// panes + agents (with state_change_seq) + workspaces + tabs in one call.
type Snapshot struct {
	Panes              []Pane      `json:"panes"`
	Agents             []Agent     `json:"agents"`
	Workspaces         []Workspace `json:"workspaces"`
	Tabs               []Tab       `json:"tabs"`
	Version            string      `json:"version"`
	Protocol           int         `json:"protocol"`
	FocusedPaneID      string      `json:"focused_pane_id,omitempty"`
	FocusedTabID       string      `json:"focused_tab_id,omitempty"`
	FocusedWorkspaceID string      `json:"focused_workspace_id,omitempty"`
}

// Workspace represents a herdr workspace (from `herdr workspace list`).
type Workspace struct {
	WorkspaceID string             `json:"workspace_id"`
	Label       string             `json:"label"`
	Number      int                `json:"number"`
	PaneCount   int                `json:"pane_count"`
	TabCount    int                `json:"tab_count"`
	AgentStatus string             `json:"agent_status"`
	Focused     bool               `json:"focused"`
	ActiveTabID string             `json:"active_tab_id"`
	Worktree    *WorkspaceWorktree `json:"worktree,omitempty"`
}

// WorkspaceWorktree is the snapshot's workspace.worktree object.
// Absent or is_linked_worktree false means the primary checkout.
type WorkspaceWorktree struct {
	IsLinkedWorktree bool   `json:"is_linked_worktree,omitempty"`
	RepoRoot         string `json:"repo_root,omitempty"`
	CheckoutPath     string `json:"checkout_path,omitempty"`
	RepoKey          string `json:"repo_key,omitempty"`
	RepoName         string `json:"repo_name,omitempty"`
}

// WorktreeEntry is one row of `herdr worktree list`.
type WorktreeEntry struct {
	Path            string `json:"path"`
	Branch          string `json:"branch,omitempty"`
	Label           string `json:"label,omitempty"`
	OpenWorkspaceID string `json:"open_workspace_id,omitempty"`
	Linked          bool   `json:"is_linked_worktree,omitempty"`
}

// WorktreeCreateOpts are the flags for `herdr worktree create`.
// The CLI is always invoked with --no-focus.
type WorktreeCreateOpts struct {
	WorkspaceID string
	Branch      string
	Base        string
	Label       string
}

// WorktreeOpenOpts are the flags for `herdr worktree open`.
type WorktreeOpenOpts struct {
	WorkspaceID string
	Path        string
	Branch      string
	Label       string
}

// WorktreeResult is the workspace and root pane a create or open call returned.
type WorktreeResult struct {
	WorkspaceID string
	PaneID      string
	Branch      string
	Path        string
	AlreadyOpen bool
}

// StatusServerResult is the parsed output of `herdr status server --json`.
// Compatible is a pointer because the field does not exist on herdr < 0.9;
// nil means "field absent" and must not be read as incompatible.
type StatusServerResult struct {
	Running    bool   `json:"running"`
	Version    string `json:"version,omitempty"`
	Protocol   int    `json:"protocol,omitempty"`
	Compatible *bool  `json:"compatible,omitempty"`
	Socket     string `json:"socket,omitempty"`
}

// Client is the interface for all herdr CLI interactions.
// host is "" or "local" for the local machine, or an SSH target for remotes.
type Client interface {
	// Alive checks if herdr server is running on the given host.
	Alive(ctx context.Context, host string) (bool, error)
	// ListPanes returns all panes for a host.
	ListPanes(ctx context.Context, host string) ([]Pane, error)
	// ListWorkspaces returns all workspaces for a host.
	ListWorkspaces(ctx context.Context, host string) ([]Workspace, error)
	// Snapshot returns the single-call full snapshot (panes + agents +
	// workspaces + tabs) for a host. herdr 0.9+ only.
	Snapshot(ctx context.Context, host string) (*Snapshot, error)
	// ReadPane returns the current content of a pane (last `lines` lines).
	ReadPane(ctx context.Context, host, paneID string, lines int) (string, error)
	// SendText sends raw text to a pane.
	SendText(ctx context.Context, host, paneID, text string) error
	// SendKeys sends key sequences to a pane.
	SendKeys(ctx context.Context, host, paneID, keys string) error
	// StatusServer checks if herdr server is running.
	StatusServer(ctx context.Context, host string) (bool, error)
	// ServerStatus returns the full `status server --json` payload including
	// version, protocol, compatibility flag, and socket path.
	ServerStatus(ctx context.Context, host string) (StatusServerResult, error)
	// PaneSplit splits an existing pane and returns the new pane's ID.
	// If fromPaneID is empty, the current pane is split.
	// direction is "right" or "down". cwd overrides the new pane's working dir.
	PaneSplit(ctx context.Context, host, fromPaneID, direction, cwd string) (string, error)
	// WorkspaceCreate creates a new workspace with a root shell pane and returns the new pane's ID.
	// label and cwd are optional.
	WorkspaceCreate(ctx context.Context, host, label, cwd string) (string, error)
	// TabCreate creates a new tab (with a root shell pane) in the given workspace
	// and returns the new pane's ID. workspaceID is required.
	TabCreate(ctx context.Context, host, workspaceID, cwd string) (string, error)
	// RenameWorkspace renames a workspace. The label is one argument.
	RenameWorkspace(ctx context.Context, host, id, label string) error
	// RenameTab renames a tab.
	RenameTab(ctx context.Context, host, id, label string) error
	// RenamePane renames a pane. clear uses `pane rename --clear` and ignores label.
	RenamePane(ctx context.Context, host, id, label string, clear bool) error
	// CloseWorkspace closes a workspace. group passes --group, which also
	// closes linked worktree workspaces and leaves the checkouts on disk.
	CloseWorkspace(ctx context.Context, host, id string, group bool) error
	CloseTab(ctx context.Context, host, id string) error
	ClosePane(ctx context.Context, host, id string) error
	// MoveWorkspace reorders a workspace. insertIndex is forwarded unchanged:
	// herdr treats it as the index before the item is removed.
	MoveWorkspace(ctx context.Context, host, id string, insertIndex int) error
	WorktreeList(ctx context.Context, host, workspaceID string) ([]WorktreeEntry, error)
	WorktreeCreate(ctx context.Context, host string, opts WorktreeCreateOpts) (WorktreeResult, error)
	WorktreeOpen(ctx context.Context, host string, opts WorktreeOpenOpts) (WorktreeResult, error)
	WorktreeRemove(ctx context.Context, host, workspaceID string, force bool) error
	// AgentStart runs `herdr agent start` in a pane that is at a shell prompt.
	AgentStart(ctx context.Context, host, paneID, name, kind string) error
}

// AgentPrompter submits a prepared prompt to an agent pane — `agent prompt
// PANE_ID TEXT` queues the text and Enter in order (herdr 0.9.5+).
// SendText alone only stages the input editor: the model never receives it.
// Optional: callers verify support and otherwise use a separately gated
// send-text + Enter pair or fail closed.
type AgentPrompter interface {
	AgentPrompt(ctx context.Context, host, paneID, text string) error
}

// InstanceTarget is the expected binding, not a wire request. In particular,
// a terminal ID outlives individual agent processes in that terminal.
type InstanceTarget struct {
	WorkspaceID, Cwd, CheckoutKey string
	PaneID, TerminalID            string
	Session                       AgentSessionRef
}

// InstancePrompter must reject a changed receiver or target, or a receiver
// that is no longer ready, before writing anything. A resumed conversation
// is not proof of the same live receiver. Herdr 0.9.5's CLIClient deliberately
// does not implement this interface: agent.prompt only orders PTY writes.
type InstancePrompter interface {
	SupportsInstancePrompt(host, agent string) bool
	PromptInstance(ctx context.Context, host string, target InstanceTarget, text string) error
}

// ArgsStarter is an optional Client extension that forwards extra agent
// argv after `--` (e.g. `--session-id <uuid>` for controlled local launches).
// Implemented by *CLIClient. Callers must only pass server-generated args —
// never arbitrary user input.
type ArgsStarter interface {
	AgentStartWithArgs(ctx context.Context, host, paneID, name, kind string, args []string) error
}

// PaneRouter resolves which host a pane lives on, for command routing.
type PaneRouter interface {
	RemoteForPane(paneID string) string
}

// TextReader is an optional Client extension for plain-text pane reads using
// `--format text` and `--source <visible|recent-unwrapped>` (herdr >= 0.9.5).
type TextReader interface {
	ReadPaneText(ctx context.Context, host, paneID, source string, lines int) (string, error)
}

// PaneProcessInfoProcess is one foreground process entry reported by
// `herdr pane process-info`.
type PaneProcessInfoProcess struct {
	PID     int      `json:"pid"`
	Name    string   `json:"name"`
	Argv0   string   `json:"argv0,omitempty"`
	Argv    []string `json:"argv,omitempty"`
	Cmdline string   `json:"cmdline,omitempty"`
	Cwd     string   `json:"cwd,omitempty"`
}

// PaneProcessInfo is the parsed payload of `herdr pane process-info`.
type PaneProcessInfo struct {
	PaneID                   string                   `json:"pane_id"`
	ShellPID                 int                      `json:"shell_pid,omitempty"`
	ForegroundProcessGroupID int                      `json:"foreground_process_group_id,omitempty"`
	ForegroundProcesses      []PaneProcessInfoProcess `json:"foreground_processes,omitempty"`
	TTY                      string                   `json:"tty,omitempty"`
}

// PaneProcessInspector is an optional Client extension for querying live
// process ownership of a pane via `herdr pane process-info`.
type PaneProcessInspector interface {
	PaneProcessInfo(ctx context.Context, host, paneID string) (PaneProcessInfo, error)
}
