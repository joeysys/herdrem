package coreclient

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// SupportedGeneration is the herdr-core OpenRPC protocol generation supported
// by this client (Core 0.1.21 baseline).
const SupportedGeneration = 1

// RequiredMethods are the Core OpenRPC methods probed during handshake before
// marking a Core source ready.
var RequiredMethods = []string{
	"terminal.list",
	"terminal.get",
	"terminal.run",
	"terminal.read",
	"terminal.send",
	"terminal.keys",
	"events.subscribe",
}

// SourceHealth is the availability/compatibility state of one Core instance.
type SourceHealth string

const (
	SourceConnecting   SourceHealth = "connecting"
	SourceReady        SourceHealth = "ready"
	SourceOffline      SourceHealth = "offline"
	SourceIncompatible SourceHealth = "incompatible"
)

// ErrIncompatible reports that a reachable Core instance failed protocol
// generation or required-method capability checks.
var ErrIncompatible = errors.New("herdr-core incompatible")

// ErrOffline reports that a Core instance is currently unreachable.
var ErrOffline = errors.New("herdr-core offline")

// ErrUncertainOutcome reports that a mutating Core call timed out and snapshot
// reconciliation could not confirm whether it took effect. Callers must NOT
// blindly retry the mutation.
var ErrUncertainOutcome = errors.New("herdr-core outcome uncertain")

// ErrObserveOnly reports an attempt to send input, resize, or focus on a
// read-only observe attach stream.
var ErrObserveOnly = errors.New("herdr-core attach stream is observe-only")

// Space management sentinel errors mapped cleanly to WS error keys by Service.
var (
	ErrSpaceReadOnly    = errors.New("herdr-app spaces are read-only in herdrem")
	ErrSpaceNotEmpty    = errors.New("space is not empty; move or finish its sessions first")
	ErrSpaceNotFound    = errors.New("space not found")
	ErrSpaceInvalid     = errors.New("invalid space parameters")
	ErrTerminalLive     = errors.New("core terminal is still live")
	ErrSpaceUnsupported = errors.New("core instance does not support space management")
)

// Frame kinds for herdr-core framed mode (Core 0.1.21 schema/README.md).
const (
	FrameData           uint8 = 0
	FrameCredit         uint8 = 1
	FrameClose          uint8 = 2
	FrameResize         uint8 = 3
	FrameFocus          uint8 = 4
	FrameFacts          uint8 = 5
	FrameAutomaticInput uint8 = 6

	MaxFramePayload     = 16 << 20  // 16 MiB protocol limit
	AttachInitialCredit = 256 << 10 // 256 KiB initial per-stream credit
)

// UncertainOutcomeError carries reconciliation details when a write times out.
type UncertainOutcomeError struct {
	Op       string
	Detail   string
	Observed string
	Cause    error
}

func (e *UncertainOutcomeError) Error() string {
	if e.Observed != "" {
		return fmt.Sprintf("%s outcome uncertain (%s; observed: %s)", e.Op, e.Detail, e.Observed)
	}
	return fmt.Sprintf("%s outcome uncertain (%s)", e.Op, e.Detail)
}

func (e *UncertainOutcomeError) Unwrap() error { return ErrUncertainOutcome }

// RPCError represents a JSON-RPC 2.0 error returned by herdr-core.
type RPCError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Kind() string {
	if len(e.Data) == 0 {
		return ""
	}
	var d struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(e.Data, &d) == nil {
		return d.Kind
	}
	return ""
}

func (e *RPCError) Error() string {
	if k := e.Kind(); k != "" && k != e.Message {
		return fmt.Sprintf("core rpc %s (%d): %s", k, e.Code, e.Message)
	}
	return fmt.Sprintf("core rpc (%d): %s", e.Code, e.Message)
}

// CoreInfo identifies a herdr-core daemon.
type CoreInfo struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// HelloResult is the result of `hello`.
type HelloResult struct {
	Core       CoreInfo `json:"core"`
	Version    string   `json:"version"`
	Generation int      `json:"generation"`
	Framed     bool     `json:"framed"`
	Methods    []string `json:"methods"`
	Features   []string `json:"features"`
}

// HasMethod reports whether method is advertised in HelloResult.Methods.
func (h HelloResult) HasMethod(method string) bool {
	for _, m := range h.Methods {
		if m == method {
			return true
		}
	}
	return false
}

// HasFeature reports whether feature is advertised in HelloResult.Features.
func (h HelloResult) HasFeature(feature string) bool {
	for _, f := range h.Features {
		if f == feature {
			return true
		}
	}
	return false
}

// MissingRequiredMethods returns any RequiredMethods absent from h.Methods.
func (h HelloResult) MissingRequiredMethods() []string {
	var missing []string
	for _, req := range RequiredMethods {
		if !h.HasMethod(req) {
			missing = append(missing, req)
		}
	}
	return missing
}

// StatusResult is the result of `server.status`.
type StatusResult struct {
	Core     CoreInfo `json:"core"`
	Version  string   `json:"version"`
	PID      int      `json:"pid"`
	UptimeMS uint64   `json:"uptime_ms"`
	Live     int      `json:"live"`
	Finished int      `json:"finished"`
}

// Status is the OSC 7501 status record reported by an agent/program.
type Status struct {
	State    string `json:"state"` // idle, working, done, blocked, error
	Kind     string `json:"kind,omitempty"`
	Msg      string `json:"msg,omitempty"`
	App      string `json:"app,omitempty"`
	Title    string `json:"title,omitempty"`
	Progress *int   `json:"progress,omitempty"`
}

// Foreground describes the process currently running in the terminal.
type Foreground struct {
	PID  int      `json:"pid"`
	Name string   `json:"name"`
	Argv []string `json:"argv"`
	Cwd  string   `json:"cwd"`
}

// Terminal matches herdr-core's Terminal schema.
type Terminal struct {
	Address    string            `json:"address"`
	Name       string            `json:"name,omitempty"`
	Argv       []string          `json:"argv"`
	Cwd        string            `json:"cwd"`
	State      string            `json:"state"` // "live" | "finished"
	Title      string            `json:"title,omitempty"`
	Labels     map[string]string `json:"labels"`
	Template   string            `json:"template,omitempty"`
	Parent     string            `json:"parent,omitempty"`
	Keep       bool              `json:"keep"`
	Reported   bool              `json:"reported"`
	Status     *Status           `json:"status,omitempty"`
	StatusMS   *uint64           `json:"status_ms,omitempty"`
	Turn       uint64            `json:"turn"`
	CreatedMS  uint64            `json:"created_ms"`
	FinishedMS *uint64           `json:"finished_ms,omitempty"`
	ExitCode   *int              `json:"exit_code,omitempty"`
	Signal     *int              `json:"signal,omitempty"`
	Reason     string            `json:"reason,omitempty"`
	Screen     string            `json:"screen"`
	Cols       int               `json:"cols"`
	Rows       int               `json:"rows"`
	PID        *int              `json:"pid,omitempty"`
	Foreground *Foreground       `json:"foreground,omitempty"`
}

// MachineView matches herdr-core's MachineView schema.
type MachineView struct {
	Name    string `json:"name"`
	Target  string `json:"target"`
	ID      string `json:"id"`
	Host    string `json:"host"`
	Version string `json:"version"`
	State   string `json:"state"`
	Why     string `json:"why,omitempty"`
}

// ListResult matches `terminal.list`.
type ListResult struct {
	Terminals      []Terminal    `json:"terminals"`
	HiddenFinished int           `json:"hidden_finished"`
	Machines       []MachineView `json:"machines"`
}

// ReadResult matches `terminal.read`.
type ReadResult struct {
	Text     string `json:"text"`
	Complete bool   `json:"complete"`
	How      string `json:"how"` // "screen" | "history" | "stitched"
	Why      string `json:"why,omitempty"`
}

// RunParams are the parameters for `terminal.run`.
type RunParams struct {
	Argv   []string          `json:"argv,omitempty"`
	Line   string            `json:"line,omitempty"`
	Cwd    string            `json:"cwd,omitempty"`
	Name   string            `json:"name,omitempty"`
	Labels map[string]string `json:"labels,omitempty"`
	Keep   bool              `json:"keep,omitempty"`
	On     string            `json:"on,omitempty"`
}

// SendParams are the parameters for `terminal.send`.
type SendParams struct {
	Terminal string `json:"terminal"`
	Text     string `json:"text"`
	Force    bool   `json:"force,omitempty"`
}

// SendResult matches `terminal.send`.
type SendResult struct {
	Started *bool  `json:"started,omitempty"`
	Status  string `json:"status,omitempty"`
	Turn    uint64 `json:"turn"`
}

// KeysParams are the parameters for `terminal.keys`.
type KeysParams struct {
	Terminal string   `json:"terminal"`
	Keys     []string `json:"keys"`
}

// KeysResult matches `terminal.keys`.
type KeysResult struct {
	Status string `json:"status,omitempty"`
	Turn   uint64 `json:"turn"`
}

// RemoveResult matches `terminal.rm`.
type RemoveResult struct {
	Removed string `json:"removed"`
}

// SubscribeResult matches `events.subscribe`.
type SubscribeResult struct {
	Channel   *uint32    `json:"channel,omitempty"`
	Seq       uint64     `json:"seq"`
	Terminals []Terminal `json:"terminals"`
}

// EventParams is the `params` object of a Core `event` notification.
type EventParams struct {
	Seq       uint64          `json:"seq"`
	Type      string          `json:"type"`
	Terminal  string          `json:"terminal,omitempty"`
	Machine   string          `json:"machine,omitempty"` // present on doc events from an added remote machine
	Data      json.RawMessage `json:"data,omitempty"`
	Terminals []Terminal      `json:"terminals,omitempty"` // present on missed snapshot if top-level
}

// Display reports optional viewer display colors and cell metrics (`FACTS` / `terminal.attach`).
type Display struct {
	FG     string   `json:"fg,omitempty"`
	BG     string   `json:"bg,omitempty"`
	Cursor string   `json:"cursor,omitempty"`
	Cell   []uint32 `json:"cell,omitempty"`
}

// AttachParams are the parameters for `terminal.attach` on a framed connection.
type AttachParams struct {
	Terminal            string   `json:"terminal"`
	Cols                uint16   `json:"cols"`
	Rows                uint16   `json:"rows"`
	History             uint     `json:"history,omitempty"`
	Observe             bool     `json:"observe,omitempty"`
	ResizeNotifications bool     `json:"resize_notifications,omitempty"`
	Resumed             bool     `json:"resumed,omitempty"`
	Display             *Display `json:"display,omitempty"`
}

// AttachResult matches `terminal.attach`.
type AttachResult struct {
	Channel             uint32   `json:"channel"`
	Terminal            Terminal `json:"terminal"`
	ResizeNotifications bool     `json:"resize_notifications"`
	AutomaticInput      bool     `json:"automatic_input"`
}

// AttachCloseReason decodes the optional JSON payload on a Core-sent CLOSE frame.
type AttachCloseReason struct {
	Reason   string `json:"reason,omitempty"`
	ExitCode *int   `json:"exit_code,omitempty"`
	Signal   *int   `json:"signal,omitempty"`
}

// DocGetResult matches `doc.get`.
type DocGetResult struct {
	Value   json.RawMessage `json:"value"`
	Version uint64          `json:"version"`
}

// DocSetResult matches `doc.set`.
type DocSetResult struct {
	Version uint64 `json:"version"`
}

// ProbeResult summarizes a diagnostic handshake against one Core instance.
type ProbeResult struct {
	InstanceID     string
	Address        string
	Health         SourceHealth
	Hello          *HelloResult
	ServerStatus   *StatusResult
	MissingMethods []string
	Detail         string
	Err            error
}

// SourceStatus is the runtime health summary reported to the PWA for one Core
// backend instance.
type SourceStatus struct {
	InstanceID      string        `json:"instance_id"`
	CoreID          string        `json:"core_id,omitempty"`
	CoreName        string        `json:"core_name,omitempty"`
	Version         string        `json:"version,omitempty"`
	Generation      int           `json:"generation,omitempty"`
	Health          SourceHealth  `json:"health"` // ready | connecting | offline | incompatible
	Detail          string        `json:"detail,omitempty"`
	Machines        []MachineView `json:"machines,omitempty"`
	CanManageSpaces bool          `json:"can_manage_spaces,omitempty"`
	CanLabel        bool          `json:"can_label,omitempty"`
}

// SpaceTabInfo describes a herdr-app tab inside a Space (read-only).
type SpaceTabInfo struct {
	ID    string `json:"id"`
	Label string `json:"label,omitempty"`
}

// SpaceInfo describes a Space on a Core instance/machine, either read-only from
// `doc("herdr-app")` (Source="app") or managed by herdrem in `doc("herdrem-spaces")`
// (Source="herdrem").
type SpaceInfo struct {
	InstanceID string         `json:"instance_id"`
	MachineID  string         `json:"machine_id"`
	ID         string         `json:"id"`
	Label      string         `json:"label"`
	Source     string         `json:"source,omitempty"` // "app" | "herdrem"
	Cwd        string         `json:"cwd,omitempty"`
	Order      *int           `json:"order,omitempty"`
	Tabs       []SpaceTabInfo `json:"tabs,omitempty"`
}

// SessionCapabilities advertises which relay actions are permitted for one Core
// session. Files/Git are disabled unless the session's machine and cwd map to
// an authorized host/root.
type SessionCapabilities struct {
	Read    bool `json:"read"`
	Send    bool `json:"send"`
	Keys    bool `json:"keys"`
	Attach  bool `json:"attach"`
	Approve bool `json:"approve"`
	Files   bool `json:"files"`
	Git     bool `json:"git"`
	Remove  bool `json:"remove,omitempty"`
}

// Git status constants reported on SessionView.GitState.
const (
	GitStateDirty   = "dirty"
	GitStateClean   = "clean"
	GitStateNonGit  = "non_git"
	GitStateUnknown = "unknown"
)

// SessionView is the normalized Core session exposed by the relay to the PWA.
type SessionView struct {
	SessionID      string              `json:"session_id"`
	Source         string              `json:"source"` // always "core"
	InstanceID     string              `json:"instance_id"`
	CoreID         string              `json:"core_id,omitempty"`
	CoreName       string              `json:"core_name,omitempty"`
	MachineID      string              `json:"machine_id"`
	NativeAddress  string              `json:"native_address"`
	Name           string              `json:"name,omitempty"`
	Title          string              `json:"title,omitempty"`
	Cwd            string              `json:"cwd,omitempty"`
	Branch         string              `json:"branch,omitempty"`
	GitState       string              `json:"git_state,omitempty"` // "dirty" | "clean" | "non_git" | "unknown"
	Argv           []string            `json:"argv,omitempty"`
	Template       string              `json:"template,omitempty"`
	Labels         map[string]string   `json:"labels,omitempty"`
	TerminalState  string              `json:"terminal_state"` // "live" | "finished"
	AgentState     string              `json:"agent_state"`    // "working" | "blocked" | "done" | "idle" | "error" | "no_agent" | "recovered_shell" | "finished"
	RawStatus      *Status             `json:"raw_status,omitempty"`
	Reported       bool                `json:"reported"`
	Keep           bool                `json:"keep"`
	Turn           uint64              `json:"turn"`
	Cols           int                 `json:"cols,omitempty"`
	Rows           int                 `json:"rows,omitempty"`
	ExitCode       *int                `json:"exit_code,omitempty"`
	Signal         *int                `json:"signal,omitempty"`
	Reason         string              `json:"reason,omitempty"`
	ForegroundName string              `json:"foreground_name,omitempty"`
	SpaceID        string              `json:"space_id,omitempty"`
	SpaceLabel     string              `json:"space_label,omitempty"`
	SpaceSource    string              `json:"space_source,omitempty"` // "app" | "herdrem" | ""
	TabID          string              `json:"tab_id,omitempty"`
	TabLabel       string              `json:"tab_label,omitempty"`
	CreatedMS      uint64              `json:"created_ms"`
	StatusMS       *uint64             `json:"status_ms,omitempty"`
	FinishedMS     *uint64             `json:"finished_ms,omitempty"`
	FileHost       string              `json:"file_host,omitempty"`
	Capabilities   SessionCapabilities `json:"capabilities"`
}

// DeriveAgentState classifies a Core terminal's program/agent status while
// preserving terminal liveness separately:
//   - finished terminal -> "finished"
//   - live terminal with OSC 7501 status -> raw status state (working/blocked/done/idle/error)
//   - live terminal recovered to shell (keep + prior program loss/exit) -> "recovered_shell"
//   - live terminal with no OSC 7501 report -> "no_agent"
func DeriveAgentState(t Terminal) string {
	if strings.EqualFold(t.State, "finished") {
		return "finished"
	}
	if t.Status != nil && strings.TrimSpace(t.Status.State) != "" {
		return strings.ToLower(strings.TrimSpace(t.Status.State))
	}
	if t.Keep && (t.Reason != "" || t.Reported) {
		return "recovered_shell"
	}
	return "no_agent"
}

// SplitMachineAddress separates a Core terminal address into (machineID, nativeID).
// Local terminals ("t7") yield ("local", "t7"); remote terminals ("rohan/t7")
// yield ("rohan", "t7").
func SplitMachineAddress(addr string) (machineID, nativeID string) {
	if m, rest, ok := strings.Cut(addr, "/"); ok && m != "" && rest != "" {
		return m, rest
	}
	return "local", addr
}

// EncodeSessionID builds a stable, injective "core:" namespaced session_id for
// (instanceID, machineID, nativeAddress).
func EncodeSessionID(instanceID, machineID, nativeAddress string) string {
	return "core:" + escapeIDPart(instanceID) + ":" + escapeIDPart(machineID) + ":" + escapeIDPart(nativeAddress)
}

func escapeIDPart(s string) string {
	s = strings.ReplaceAll(s, "%", "%25")
	s = strings.ReplaceAll(s, ":", "%3A")
	return s
}

// IsCoreSessionID reports whether id carries the core: namespace prefix.
func IsCoreSessionID(id string) bool {
	return strings.HasPrefix(id, "core:")
}
