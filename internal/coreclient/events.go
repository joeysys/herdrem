package coreclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"herdrem/internal/scopedpath"
)

const (
	defaultInitialBackoff = 1 * time.Second
	defaultMaxBackoff     = 30 * time.Second
	remoteAuthCacheTTL    = 60 * time.Second
	maxRemoteAuthEntries  = 1024
	remoteCheckTimeout    = 5 * time.Second
	branchCacheTTL        = 15 * time.Second
	maxBranchEntries      = 1024
	branchCheckTimeout    = 3 * time.Second
)

// RemoteRootChecker verifies on the target remote host whether path resolves
// (through symlinks on that host) inside one of roots. Implementations must
// fail closed (return false) when verification cannot be confirmed.
type RemoteRootChecker func(ctx context.Context, host, path string, roots []string) bool

// BranchResolver returns the current git branch for (host, cwd), or "" when
// cwd is not inside a git worktree or the lookup fails.
type BranchResolver func(ctx context.Context, host, cwd string) string

// InstanceOptions configures one managed Core instance.
type InstanceOptions struct {
	ID                string
	Client            *Client
	AllowedRoots      []string          // Optional approved cwd roots for File/Git & terminal.run
	MachineHostMap    map[string]string // Optional machine alias -> relay host mapping for remote File/Git
	RemoteRootChecker RemoteRootChecker // Optional override for testing remote root resolution
	BranchResolver    BranchResolver    // Optional override for testing git branch resolution
	InitialBackoff    time.Duration
	MaxBackoff        time.Duration
	Logger            *slog.Logger
}

type remoteAuthEntry struct {
	ok        bool
	expiresAt time.Time
}

type branchCacheEntry struct {
	branch    string
	expiresAt time.Time
}

type machineLayout struct {
	spaces   []SpaceInfo
	spaceMap map[string]spaceMeta // spaceID -> meta
	tabMap   map[string]tabMeta   // tabID -> meta
	addrTab  map[string]tabMeta   // qualified nativeAddress -> tabMeta
}

// ScopedCwdRoot pairs a Core session's authorized working directory with the
// instance's configured approved roots (HERDREM_CORE_ROOTS). FileService
// enforces BOTH Path and ApprovedRoots at actual File/Git operation time so a
// later symlink retarget can never escape the approved roots.
type ScopedCwdRoot struct {
	Path          string
	ApprovedRoots []string
}

// Instance maintains one persistent `events.subscribe` connection, local
// terminal snapshot, and read-only `herdr-app` layout metadata for a single
// herdr-core instance.
type Instance struct {
	id                string
	client            *Client
	allowedRoots      []string
	machineHostMap    map[string]string
	remoteRootChecker RemoteRootChecker
	branchResolver    BranchResolver
	initialBackoff    time.Duration
	maxBackoff        time.Duration
	logger            *slog.Logger

	mu            sync.RWMutex
	status        SourceStatus
	terminals     map[string]Terminal // native address -> Terminal
	lastSeq       uint64
	subGen        uint64            // monotonic subscription mutation generation
	snapGen       uint64            // subGen of most recent full snapshot / missed rebuild
	termGen       map[string]uint64 // native address -> subGen of most recent event
	removedGen    map[string]uint64 // native address -> subGen of most recent removed event
	pendingRuns    int // terminal.run RPCs currently in flight
	hasDocGet      bool
	hasDocSet      bool
	hasTermLabel   bool
	hasAttach      bool
	machines       []MachineView
	knownMachines  map[string]struct{}
	layouts        map[string]machineLayout // machineID -> parsed herdr-app layout
	managedLayouts map[string]managedLayout // machineID -> parsed herdrem-spaces doc
	spaces         []SpaceInfo
	addrTab        map[string]tabMeta // qualified nativeAddress -> tabMeta across all machines

	remoteMu       sync.Mutex
	remoteAuth     map[string]remoteAuthEntry // "host\x00cwd" -> UI capability verdict
	remoteInFlight map[string]bool            // "host\x00cwd" -> async probe running
	probeCtx       context.Context

	branchMu       sync.Mutex
	branchCache    map[string]branchCacheEntry // "host\x00cwd" -> cached git branch
	branchInFlight map[string]bool             // "host\x00cwd" -> async branch lookup running

	onChange func()
}

type spaceMeta struct {
	id    string
	label string
}

type tabMeta struct {
	spaceID    string
	spaceLabel string
	tabID      string
	tabLabel   string
}

// NewInstance constructs an Instance with its initial state set to connecting.
func NewInstance(opts InstanceOptions) *Instance {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	initBackoff := opts.InitialBackoff
	if initBackoff <= 0 {
		initBackoff = defaultInitialBackoff
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = defaultMaxBackoff
	}
	id := strings.TrimSpace(opts.ID)
	if id == "" {
		id = "local"
	}
	checker := opts.RemoteRootChecker
	if checker == nil {
		checker = checkRemotePathWithinRoots
	}
	branchRes := opts.BranchResolver
	if branchRes == nil {
		branchRes = resolveGitBranch
	}
	return &Instance{
		id:                id,
		client:            opts.Client,
		allowedRoots:      cleanRoots(opts.AllowedRoots),
		machineHostMap:    cloneStringMap(opts.MachineHostMap),
		remoteRootChecker: checker,
		branchResolver:    branchRes,
		initialBackoff:    initBackoff,
		maxBackoff:        maxBackoff,
		logger:            logger,
		status: SourceStatus{
			InstanceID: id,
			Health:     SourceConnecting,
		},
		terminals:      make(map[string]Terminal),
		termGen:        make(map[string]uint64),
		removedGen:     make(map[string]uint64),
		knownMachines:  make(map[string]struct{}),
		layouts:        make(map[string]machineLayout),
		managedLayouts: make(map[string]managedLayout),
		addrTab:        make(map[string]tabMeta),
		remoteAuth:     make(map[string]remoteAuthEntry),
		remoteInFlight: make(map[string]bool),
		branchCache:    make(map[string]branchCacheEntry),
		branchInFlight: make(map[string]bool),
		probeCtx:       context.Background(),
	}
}

func cleanRoots(roots []string) []string {
	var out []string
	for _, r := range roots {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		out = append(out, filepath.Clean(r))
	}
	return out
}

func cloneStringMap(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ID returns the configured instance ID.
func (inst *Instance) ID() string { return inst.id }

// Client returns the underlying Core OpenRPC client.
func (inst *Instance) Client() *Client { return inst.client }

// SetOnChange registers a callback invoked after state or snapshot changes.
func (inst *Instance) SetOnChange(fn func()) {
	inst.mu.Lock()
	inst.onChange = fn
	inst.mu.Unlock()
}

func (inst *Instance) notifyChange() {
	inst.mu.RLock()
	fn := inst.onChange
	inst.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// Run maintains the event subscription loop until ctx is cancelled.
// Disconnects or incompatible Core instances never crash the caller.
func (inst *Instance) Run(ctx context.Context) {
	inst.remoteMu.Lock()
	inst.probeCtx = ctx
	inst.remoteMu.Unlock()

	backoff := inst.initialBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		connected, incompat := inst.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = inst.initialBackoff
		}
		wait := backoff
		if incompat && wait < 10*time.Second && inst.maxBackoff >= 10*time.Second {
			wait = 10 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		backoff *= 2
		if backoff > inst.maxBackoff {
			backoff = inst.maxBackoff
		}
	}
}

func (inst *Instance) runOnce(ctx context.Context) (wasReady bool, incompatible bool) {
	// Keep the dialed stream lifetime tied to connCtx (the subscription session),
	// NOT a short dial-only timeout: StdioTransport binds its child process to
	// the Dial context, so cancelling a dial timeout would kill `hc connect`
	// before `hello` even begins. UnixTransport enforces its own connect timeout.
	connCtx, cancelConn := context.WithCancel(ctx)
	defer cancelConn()

	rc, err := inst.client.dialRPC(connCtx)
	if err != nil {
		inst.setHealth(SourceOffline, err.Error(), nil)
		return false, false
	}
	defer rc.Close()

	helloCtx, cancelHello := context.WithTimeout(connCtx, 10*time.Second)
	var hello HelloResult
	err = rc.call(helloCtx, "hello", map[string]any{"generation": SupportedGeneration}, &hello)
	cancelHello()
	if err != nil {
		var rpcErr *RPCError
		if errors.As(err, &rpcErr) && rpcErr.Kind() == "unsupported_generation" {
			inst.setHealth(SourceIncompatible, err.Error(), nil)
			return false, true
		}
		inst.setHealth(SourceOffline, err.Error(), nil)
		return false, false
	}
	if _, compatErr := ValidateHello(hello); compatErr != nil {
		inst.setHealth(SourceIncompatible, compatErr.Error(), &hello)
		return false, true
	}

	subCtx, cancelSub := context.WithTimeout(connCtx, 10*time.Second)
	var sub SubscribeResult
	err = rc.call(subCtx, "events.subscribe", map[string]any{}, &sub)
	cancelSub()
	if err != nil {
		inst.setHealth(SourceOffline, fmt.Sprintf("events.subscribe: %v", err), &hello)
		return false, false
	}

	// Reset sequence baseline for this Core connection and apply initial snapshot.
	// Publish terminals immediately before refreshing layout docs so a slow
	// remote `doc.get` / `terminal.list` never delays initial session visibility.
	inst.applySnapshot(hello, sub.Seq, sub.Terminals)

	// Serialized, coalescing layout/machine refresh worker bound to this
	// connection: `doc` events and `missed` snapshots queue refreshes instead
	// of blocking the event loop on slow remote doc.get calls.
	refresh := make(chan struct{}, 1)
	queueRefresh := func() {
		select {
		case refresh <- struct{}{}:
		default:
		}
	}
	layoutDone := make(chan struct{})
	go func() {
		defer close(layoutDone)
		branchTicker := time.NewTicker(branchCacheTTL)
		defer branchTicker.Stop()
		for {
			select {
			case <-connCtx.Done():
				return
			case <-refresh:
				if connCtx.Err() != nil {
					return
				}
				inst.refreshAllLayouts(connCtx)
				if connCtx.Err() == nil {
					inst.notifyChange()
				}
			case <-branchTicker.C:
				if connCtx.Err() != nil {
					return
				}
				inst.scheduleBranchRefreshes()
			}
		}
	}()
	defer func() {
		cancelConn()
		<-layoutDone
	}()
	queueRefresh()
	inst.notifyChange()

	// Abort blocking read on ctx cancellation; wait for the watcher goroutine
	// before runOnce returns so no background close races with shutdown.
	doneRead := make(chan struct{})
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-connCtx.Done():
			_ = rc.Close()
		case <-doneRead:
		}
	}()
	defer func() {
		close(doneRead)
		_ = rc.Close()
		<-watcherDone
	}()

	for {
		line, err := readLineLimited(rc.r, maxRPCLineBytes)
		if err != nil {
			if ctx.Err() == nil {
				inst.setHealth(SourceOffline, fmt.Sprintf("event stream closed: %v", err), &hello)
			}
			return true, false
		}
		var msg rpcResponse
		if err := json.Unmarshal(line, &msg); err != nil {
			inst.logger.Warn("core event decode error", "instance", inst.id, "err", err)
			continue
		}
		switch msg.Method {
		case "heartbeat":
			continue
		case "missed":
			handled, missErr := inst.handleMissedNotification(connCtx, msg.Params)
			if missErr != nil {
				// Resubscribe rather than applying deltas on a torn baseline.
				if ctx.Err() == nil {
					inst.setHealth(SourceOffline, fmt.Sprintf("missed snapshot: %v", missErr), &hello)
				}
				return true, false
			}
			if handled {
				inst.notifyChange()
				queueRefresh()
			}
		case "event":
			if len(msg.Params) == 0 {
				continue
			}
			var ev EventParams
			if err := json.Unmarshal(msg.Params, &ev); err != nil {
				inst.logger.Warn("core event params decode error", "instance", inst.id, "err", err)
				continue
			}
			if inst.handleEvent(connCtx, ev) {
				if ev.Type == "doc" {
					queueRefresh()
				} else {
					inst.notifyChange()
					if ev.Type == "created" {
						inst.mu.RLock()
						canAuto := inst.hasDocGet && inst.hasDocSet
						inst.mu.RUnlock()
						if canAuto {
							queueRefresh()
						}
					}
				}
			}
		}
	}
}

func (inst *Instance) setHealth(health SourceHealth, detail string, hello *HelloResult) {
	inst.mu.Lock()
	changed := inst.status.Health != health || inst.status.Detail != detail
	inst.status.Health = health
	inst.status.Detail = detail
	if hello != nil {
		inst.status.CoreID = hello.Core.ID
		inst.status.CoreName = hello.Core.Name
		inst.status.Version = hello.Version
		inst.status.Generation = hello.Generation
	}
	inst.mu.Unlock()
	if changed {
		inst.notifyChange()
	}
}

func (inst *Instance) applySnapshot(hello HelloResult, seq uint64, terminals []Terminal) {
	inst.mu.Lock()
	defer inst.mu.Unlock()
	inst.status = SourceStatus{
		InstanceID: inst.id,
		CoreID:     hello.Core.ID,
		CoreName:   hello.Core.Name,
		Version:    hello.Version,
		Generation: hello.Generation,
		Health:     SourceReady,
		Detail:     "",
	}
	inst.hasDocGet = hello.HasMethod("doc.get")
	inst.hasDocSet = hello.HasMethod("doc.set")
	inst.hasTermLabel = hello.HasMethod("terminal.label")
	inst.hasAttach = hello.HasMethod("terminal.attach")
	inst.status.CanManageSpaces = inst.hasDocGet && inst.hasDocSet
	inst.status.CanLabel = inst.hasTermLabel
	if !inst.hasDocGet {
		// No layout document on this Core: drop stale layout/machine state
		// from a previous connection. The worker refreshes machines
		// independently of doc.get.
		inst.machines = nil
		inst.layouts = make(map[string]machineLayout)
		inst.managedLayouts = make(map[string]managedLayout)
		inst.spaces = nil
		inst.addrTab = make(map[string]tabMeta)
	}
	inst.applyTerminalsLocked(seq, terminals)
}

// applyTerminalsLocked installs an authoritative terminal snapshot (subscribe
// or `missed` rebuild). Callers must hold inst.mu. termGen/knownMachines are
// rebuilt from the snapshot; removed terminals leave a removedGen tombstone
// only while a terminal.run RPC is in flight so RunTerminalWithRev can still
// detect create-then-remove-before-return races.
func (inst *Instance) applyTerminalsLocked(seq uint64, terminals []Terminal) {
	inst.lastSeq = seq
	inst.subGen++
	inst.snapGen = inst.subGen
	inst.termGen = make(map[string]uint64, len(terminals))
	inst.knownMachines = make(map[string]struct{})
	next := make(map[string]Terminal, len(terminals))
	for _, t := range terminals {
		if t.Address != "" {
			next[t.Address] = t
			inst.termGen[t.Address] = inst.subGen
		}
	}
	for oldAddr := range inst.terminals {
		if _, stillPresent := next[oldAddr]; !stillPresent && inst.pendingRuns > 0 {
			inst.removedGen[oldAddr] = inst.subGen
		}
	}
	inst.terminals = next
}

// handleMissedNotification applies Core 0.1.21's top-level JSON-RPC `missed`
// notification (`{"method":"missed","params":{"seq":57,"terminals":[...]}}`).
// An empty `terminals: []` slice is a valid authoritative snapshot meaning no
// terminals remain. Layout documents are refetched on local and all watched
// machines because `missed` snapshots contain terminals only.
func (inst *Instance) handleMissedNotification(ctx context.Context, rawParams json.RawMessage) (bool, error) {
	var payload struct {
		Seq       uint64     `json:"seq"`
		Terminals []Terminal `json:"terminals"`
	}
	if len(rawParams) == 0 {
		return false, errors.New("missed notification: empty params")
	}
	if err := json.Unmarshal(rawParams, &payload); err != nil {
		return false, fmt.Errorf("missed notification: decode params: %w", err)
	}
	snapTerms := payload.Terminals
	if snapTerms == nil {
		// Field omitted entirely: fall back to terminal.list(all=true). Kept
		// synchronous on this exceptional path to preserve event ordering.
		listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		res, err := inst.client.ListTerminals(listCtx, true)
		cancel()
		if err != nil {
			return false, fmt.Errorf("missed notification: terminal.list fallback: %w", err)
		}
		snapTerms = res.Terminals
	}

	inst.mu.Lock()
	inst.applyTerminalsLocked(payload.Seq, snapTerms)
	inst.mu.Unlock()
	return true, nil
}

func (inst *Instance) effectiveTermGenLocked(addr string) uint64 {
	g := inst.snapGen
	if tg := inst.termGen[addr]; tg > g {
		g = tg
	}
	return g
}

func (inst *Instance) markTermUpdatedLocked(addr string) {
	inst.subGen++
	inst.termGen[addr] = inst.subGen
}

func (inst *Instance) handleEvent(_ context.Context, ev EventParams) bool {
	if ev.Type == "heartbeat" {
		return false
	}

	inst.mu.Lock()
	// Ignore events whose seq is not strictly above the current baseline.
	if ev.Seq > 0 && ev.Seq <= inst.lastSeq {
		inst.mu.Unlock()
		return false
	}
	if ev.Seq > inst.lastSeq {
		inst.lastSeq = ev.Seq
	}

	switch ev.Type {
	case "created", "restarted":
		var t Terminal
		if json.Unmarshal(ev.Data, &t) == nil && t.Address != "" {
			inst.terminals[t.Address] = t
			inst.markTermUpdatedLocked(t.Address)
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "removed":
		addr := ev.Terminal
		if addr != "" {
			delete(inst.terminals, addr)
			inst.subGen++
			delete(inst.termGen, addr)
			// Tombstone only matters while a terminal.run RPC could still
			// return this address; otherwise snapGen already covers staleness.
			if inst.pendingRuns > 0 {
				inst.removedGen[addr] = inst.subGen
			}
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "lost":
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		var lost struct {
			Reason     string  `json:"reason"`
			ExitCode   *int    `json:"exit_code"`
			Signal     *int    `json:"signal"`
			FinishedMS *uint64 `json:"finished_ms"`
		}
		if json.Unmarshal(ev.Data, &lost) == nil {
			t.State = "live"
			t.Reason = lost.Reason
			t.ExitCode = lost.ExitCode
			t.Signal = lost.Signal
			t.FinishedMS = lost.FinishedMS
			t.PID = nil
			t.Foreground = nil
			t.Status = nil
			t.StatusMS = nil
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "keep":
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		var d struct {
			Keep bool `json:"keep"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			t.Keep = d.Keep
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "size":
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		var d struct {
			Cols int `json:"cols"`
			Rows int `json:"rows"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			t.Cols = d.Cols
			t.Rows = d.Rows
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "finished":
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		var fin struct {
			ExitCode   *int    `json:"exit_code"`
			Signal     *int    `json:"signal"`
			Reason     string  `json:"reason"`
			FinishedMS *uint64 `json:"finished_ms"`
		}
		if json.Unmarshal(ev.Data, &fin) == nil {
			t.State = "finished"
			t.ExitCode = fin.ExitCode
			t.Signal = fin.Signal
			if fin.Reason != "" {
				t.Reason = fin.Reason
			}
			t.FinishedMS = fin.FinishedMS
			t.Status = nil
			t.Foreground = nil
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "status":
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		trimmed := bytes.TrimSpace(ev.Data)
		if bytes.Equal(trimmed, []byte("null")) {
			t.Status = nil
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		// Core 0.1.21 status event payload: {"status": Status|null, "records": {...}, "reported": bool}
		// Must honor explicit `"status": null` to clear a previous status.
		var rawMap map[string]json.RawMessage
		if json.Unmarshal(trimmed, &rawMap) != nil {
			inst.mu.Unlock()
			return false
		}
		if statusRaw, hasStatus := rawMap["status"]; hasStatus {
			if bytes.Equal(bytes.TrimSpace(statusRaw), []byte("null")) {
				t.Status = nil
			} else {
				var st Status
				if json.Unmarshal(statusRaw, &st) == nil {
					t.Status = &st
				}
			}
		} else if _, hasState := rawMap["state"]; hasState {
			var st Status
			if json.Unmarshal(trimmed, &st) == nil && st.State != "" {
				t.Status = &st
				t.Reported = true
			}
		}
		if repRaw, hasRep := rawMap["reported"]; hasRep {
			var rep bool
			if json.Unmarshal(repRaw, &rep) == nil {
				t.Reported = rep
			}
		}
		if msRaw, hasMS := rawMap["status_ms"]; hasMS {
			if bytes.Equal(bytes.TrimSpace(msRaw), []byte("null")) {
				t.StatusMS = nil
			} else {
				var ms uint64
				if json.Unmarshal(msRaw, &ms) == nil {
					t.StatusMS = &ms
				}
			}
		}
		if turnRaw, hasTurn := rawMap["turn"]; hasTurn {
			var turn uint64
			if json.Unmarshal(turnRaw, &turn) == nil {
				t.Turn = turn
			}
		}
		inst.terminals[ev.Terminal] = t
		inst.markTermUpdatedLocked(ev.Terminal)
		inst.mu.Unlock()
		return true

	case "turn":
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		var d struct {
			Turn uint64 `json:"turn"`
		}
		if json.Unmarshal(ev.Data, &d) == nil {
			t.Turn = d.Turn
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "title":
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		var titleStr string
		if json.Unmarshal(ev.Data, &titleStr) == nil {
			t.Title = titleStr
		} else {
			var obj struct {
				Title string `json:"title"`
			}
			if json.Unmarshal(ev.Data, &obj) == nil {
				t.Title = obj.Title
			}
		}
		inst.terminals[ev.Terminal] = t
		inst.markTermUpdatedLocked(ev.Terminal)
		inst.mu.Unlock()
		return true

	case "labels":
		// Labels stays raw so an explicit `"labels": null` (clear-all) is
		// distinguishable from the field being absent.
		var obj struct {
			Labels json.RawMessage `json:"labels"`
			Record *Terminal       `json:"record"`
		}
		if json.Unmarshal(ev.Data, &obj) == nil && (len(obj.Labels) > 0 || obj.Record != nil) {
			if obj.Record != nil && obj.Record.Address != "" {
				inst.terminals[obj.Record.Address] = *obj.Record
				inst.markTermUpdatedLocked(obj.Record.Address)
				inst.mu.Unlock()
				return true
			}
			var labels map[string]string
			if bytes.Equal(bytes.TrimSpace(obj.Labels), []byte("null")) {
				labels = nil
			} else if err := json.Unmarshal(obj.Labels, &labels); err != nil {
				inst.mu.Unlock()
				return false
			}
			t, ok := inst.terminals[ev.Terminal]
			if !ok {
				inst.mu.Unlock()
				return false
			}
			t.Labels = labels
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		var labels map[string]string
		if json.Unmarshal(ev.Data, &labels) == nil {
			t.Labels = labels
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "foreground":
		t, ok := inst.terminals[ev.Terminal]
		if !ok {
			inst.mu.Unlock()
			return false
		}
		trimmed := bytes.TrimSpace(ev.Data)
		if bytes.Equal(trimmed, []byte("null")) {
			// Clear foreground while preserving base terminal Cwd intact.
			t.Foreground = nil
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		var fg Foreground
		if json.Unmarshal(trimmed, &fg) == nil && (fg.Name != "" || fg.PID != 0) {
			// Keep t.Cwd (terminal's base directory) separate from t.Foreground.Cwd.
			t.Foreground = &fg
			inst.terminals[ev.Terminal] = t
			inst.markTermUpdatedLocked(ev.Terminal)
			inst.mu.Unlock()
			return true
		}
		inst.mu.Unlock()
		return false

	case "doc":
		// Record the machine and let the caller queue a coalesced refresh; no
		// synchronous doc.get RPC on the event loop.
		var d struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(ev.Data, &d) != nil ||
			(d.Name != "" && d.Name != HerdrAppDocName && d.Name != HerdremSpacesDocName) {
			inst.mu.Unlock()
			return false
		}
		if machine := strings.TrimSpace(ev.Machine); machine != "" && machine != "local" && len(inst.knownMachines) < 256 {
			inst.knownMachines[machine] = struct{}{}
		}
		inst.mu.Unlock()
		return true

	default:
		inst.mu.Unlock()
		return false
	}
}

// refreshAllLayouts reads `doc.get("herdr-app", on)` for local and every
// connected/known remote machine on this Core instance (per Core 0.1.21
// Documents spec: refetch all watched machines after subscribe or `missed`).
func (inst *Instance) refreshAllLayouts(ctx context.Context) {
	// Machine list is refreshed regardless; doc.get fan-out only when the
	// connected hello advertised the method.
	machines := inst.collectLayoutMachines(ctx)
	inst.mu.RLock()
	hasDocGet := inst.hasDocGet
	inst.mu.RUnlock()
	if !hasDocGet {
		return
	}
	active := make(map[string]bool, len(machines))
	for _, m := range machines {
		if ctx.Err() != nil {
			return
		}
		active[m] = true
		inst.refreshLayoutForMachine(ctx, m)
		inst.refreshManagedSpacesForMachine(ctx, m)
		inst.ensureDefaultSpacesForMachine(ctx, m)
	}
	if ctx.Err() != nil {
		return
	}
	inst.mu.Lock()
	for m := range inst.layouts {
		if !active[m] {
			delete(inst.layouts, m)
		}
	}
	for m := range inst.managedLayouts {
		if !active[m] {
			delete(inst.managedLayouts, m)
		}
	}
	inst.rebuildMergedLayoutsLocked()
	inst.mu.Unlock()
}

func (inst *Instance) collectLayoutMachines(ctx context.Context) []string {
	set := map[string]struct{}{"local": {}}
	// Consume pending doc-event machine hints into this refresh's set; hints
	// arriving during terminal.list stay queued for the next refresh.
	inst.mu.Lock()
	for addr := range inst.terminals {
		if m, _ := SplitMachineAddress(addr); m != "" {
			set[m] = struct{}{}
		}
	}
	for m := range inst.knownMachines {
		if m != "" {
			set[m] = struct{}{}
		}
	}
	clear(inst.knownMachines)
	inst.mu.Unlock()
	for m := range inst.machineHostMap {
		if m != "" {
			set[m] = struct{}{}
		}
	}

	// Also discover added remote machines via terminal.list (which returns
	// `machines` even before any terminal exists on a connected machine).
	listCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	res, err := inst.client.ListTerminals(listCtx, false)
	cancel()
	if err == nil {
		inst.mu.Lock()
		if ctx.Err() == nil {
			inst.machines = append([]MachineView(nil), res.Machines...)
		}
		inst.mu.Unlock()
		for _, mv := range res.Machines {
			name := strings.TrimSpace(mv.Name)
			if name != "" && !strings.EqualFold(mv.State, "disconnected") {
				set[name] = struct{}{}
			}
		}
	}

	out := make([]string, 0, len(set))
	for m := range set {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i] == "local" {
			return true
		}
		if out[j] == "local" {
			return false
		}
		return out[i] < out[j]
	})
	return out
}

func (inst *Instance) refreshLayoutForMachine(ctx context.Context, machineID string) {
	if machineID == "" {
		machineID = "local"
	}
	on := ""
	if machineID != "local" {
		on = machineID
	}
	docCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	res, err := inst.client.GetDoc(docCtx, "herdr-app", on)
	cancel()
	inst.mu.Lock()
	defer inst.mu.Unlock()
	if ctx.Err() != nil {
		return
	}
	if err != nil || len(res.Value) == 0 || bytes.Equal(bytes.TrimSpace(res.Value), []byte("null")) {
		delete(inst.layouts, machineID)
		inst.rebuildMergedLayoutsLocked()
		return
	}
	spaces, spaceMap, tabMap, addrTab := parseHerdrAppLayout(inst.id, machineID, res.Value)
	inst.layouts[machineID] = machineLayout{
		spaces:   spaces,
		spaceMap: spaceMap,
		tabMap:   tabMap,
		addrTab:  addrTab,
	}
	inst.rebuildMergedLayoutsLocked()
}

func (inst *Instance) rebuildMergedLayoutsLocked() {
	mset := make(map[string]struct{}, len(inst.layouts)+len(inst.managedLayouts))
	for m := range inst.layouts {
		mset[m] = struct{}{}
	}
	for m := range inst.managedLayouts {
		mset[m] = struct{}{}
	}
	machines := make([]string, 0, len(mset))
	for m := range mset {
		machines = append(machines, m)
	}
	sort.Slice(machines, func(i, j int) bool {
		if machines[i] == "local" {
			return true
		}
		if machines[j] == "local" {
			return false
		}
		return machines[i] < machines[j]
	})
	var spaces []SpaceInfo
	addrTab := make(map[string]tabMeta)
	for _, m := range machines {
		ml := inst.layouts[m]
		appIDs := make(map[string]struct{}, len(ml.spaces))
		for _, sp := range ml.spaces {
			sp.Source = SpaceSourceApp
			appIDs[sp.ID] = struct{}{}
			spaces = append(spaces, sp)
		}
		for addr, tm := range ml.addrTab {
			addrTab[addr] = tm
		}
		managed := inst.managedLayouts[m]
		for _, rec := range managed.spaces {
			if _, dup := appIDs[rec.ID]; dup {
				continue
			}
			ord := rec.Order
			spaces = append(spaces, SpaceInfo{
				InstanceID: inst.id,
				MachineID:  m,
				ID:         rec.ID,
				Label:      rec.Label,
				Source:     SpaceSourceHerdrem,
				Cwd:        rec.Cwd,
				Order:      &ord,
			})
		}
	}
	inst.spaces = spaces
	inst.addrTab = addrTab
}

type layoutContent struct {
	Terminal string `json:"terminal"`
}

type layoutFloat struct {
	ID      string        `json:"id"`
	Content layoutContent `json:"content"`
}

// layoutNode mirrors herdr-app 0.1.16's recursive layout::Node tree
// (block | row | column | stack, each with optional floating blocks).
type layoutNode struct {
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Content  *layoutContent `json:"content"`
	Children []*layoutNode  `json:"children"`
	Floating []layoutFloat  `json:"floating"`
}

func collectNodeTerminals(n *layoutNode, out *[]string) {
	if n == nil {
		return
	}
	if n.Content != nil && strings.TrimSpace(n.Content.Terminal) != "" {
		*out = append(*out, strings.TrimSpace(n.Content.Terminal))
	}
	for _, fl := range n.Floating {
		if strings.TrimSpace(fl.Content.Terminal) != "" {
			*out = append(*out, strings.TrimSpace(fl.Content.Terminal))
		}
	}
	for _, child := range n.Children {
		collectNodeTerminals(child, out)
	}
}

// parseHerdrAppLayout extracts read-only Space/Tab structure and terminal
// attribution from the shared `herdr-app` 0.1.16 Core document (`tabs[].root`
// recursive node tree + floating blocks).
func parseHerdrAppLayout(instanceID, machineID string, raw json.RawMessage) ([]SpaceInfo, map[string]spaceMeta, map[string]tabMeta, map[string]tabMeta) {
	spaceMap := make(map[string]spaceMeta)
	tabMap := make(map[string]tabMeta)
	addrTab := make(map[string]tabMeta)

	var doc struct {
		Spaces []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Label string `json:"label"`
			Title string `json:"title"`
			Tabs  []struct {
				ID    string      `json:"id"`
				Name  string      `json:"name"`
				Label string      `json:"label"`
				Title string      `json:"title"`
				Root  *layoutNode `json:"root"`
			} `json:"tabs"`
		} `json:"spaces"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, spaceMap, tabMap, addrTab
	}

	qualify := func(addr string) string {
		if machineID == "" || machineID == "local" || strings.Contains(addr, "/") {
			return addr
		}
		return machineID + "/" + addr
	}

	spaces := make([]SpaceInfo, 0, len(doc.Spaces))
	for _, sp := range doc.Spaces {
		if sp.ID == "" {
			continue
		}
		spLabel := firstNonEmpty(sp.Name, sp.Label, sp.Title, sp.ID)
		spaceMap[sp.ID] = spaceMeta{id: sp.ID, label: spLabel}
		spInfo := SpaceInfo{
			InstanceID: instanceID,
			MachineID:  machineID,
			ID:         sp.ID,
			Label:      spLabel,
			Source:     SpaceSourceApp,
		}
		for _, tb := range sp.Tabs {
			if tb.ID == "" {
				continue
			}
			tbLabel := firstNonEmpty(tb.Name, tb.Label, tb.Title, tb.ID)
			tm := tabMeta{
				spaceID:    sp.ID,
				spaceLabel: spLabel,
				tabID:      tb.ID,
				tabLabel:   tbLabel,
			}
			tabMap[tb.ID] = tm
			spInfo.Tabs = append(spInfo.Tabs, SpaceTabInfo{ID: tb.ID, Label: tbLabel})
			var addrs []string
			collectNodeTerminals(tb.Root, &addrs)
			for _, addr := range addrs {
				addrTab[qualify(addr)] = tm
			}
		}
		spaces = append(spaces, spInfo)
	}
	return spaces, spaceMap, tabMap, addrTab
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// Status returns the current SourceStatus of this instance.
func (inst *Instance) Status() SourceStatus {
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	st := inst.status
	if len(inst.machines) > 0 {
		st.Machines = append([]MachineView(nil), inst.machines...)
	}
	return st
}

// Spaces returns a copy of the read-only herdr-app layout Spaces.
func (inst *Instance) Spaces() []SpaceInfo {
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	out := make([]SpaceInfo, len(inst.spaces))
	copy(out, inst.spaces)
	return out
}

// authorizeFileHostNonBlocking determines the File/Git capability hint for
// SessionView without EVER blocking on remote SSH/network I/O.
//   - Local targets check the local filesystem synchronously.
//   - Remote targets with allowedRoots configured fail closed (false) until an
//     asynchronous background probe confirms them; actual File/Git operations
//     still re-verify approved roots atomically on the target host at operation
//     time via FileService ScopedRoot enforcement.
func (inst *Instance) authorizeFileHostNonBlocking(machineID, cwd string) (string, bool) {
	if strings.TrimSpace(cwd) == "" {
		return "", false
	}
	if machineID == "local" && inst.client.Transport().IsLocal() {
		if len(inst.allowedRoots) > 0 && !pathWithinAllowedRoots(cwd, inst.allowedRoots) {
			return "", false
		}
		return "local", true
	}
	host, ok := inst.machineHostMap[machineID]
	host = strings.TrimSpace(host)
	if !ok || host == "" || strings.HasPrefix(host, "-") {
		return "", false
	}
	if len(inst.allowedRoots) == 0 {
		return host, true
	}
	if inst.checkRemoteRootNonBlocking(host, cwd) {
		return host, true
	}
	return "", false
}

func (inst *Instance) checkRemoteRootNonBlocking(host, cwd string) bool {
	key := host + "\x00" + cwd
	now := time.Now()
	inst.remoteMu.Lock()
	ent, hasEntry := inst.remoteAuth[key]
	fresh := hasEntry && now.Before(ent.expiresAt)
	if fresh {
		inst.remoteMu.Unlock()
		return ent.ok
	}
	if hasEntry {
		delete(inst.remoteAuth, key)
	}
	if !inst.remoteInFlight[key] {
		inst.remoteInFlight[key] = true
		parentCtx := inst.probeCtx
		if parentCtx == nil {
			parentCtx = context.Background()
		}
		go inst.runRemoteRootProbe(parentCtx, key, host, cwd)
	}
	inst.remoteMu.Unlock()
	// Fail closed while unconfirmed or expired.
	return false
}

func (inst *Instance) runRemoteRootProbe(parentCtx context.Context, key, host, cwd string) {
	checkCtx, cancel := context.WithTimeout(parentCtx, remoteCheckTimeout)
	ok := inst.remoteRootChecker(checkCtx, host, cwd, inst.allowedRoots)
	cancel()

	inst.remoteMu.Lock()
	if parentCtx.Err() == nil {
		now := time.Now()
		if len(inst.remoteAuth) >= maxRemoteAuthEntries {
			var oldestKey string
			var oldest time.Time
			for k, e := range inst.remoteAuth {
				if !now.Before(e.expiresAt) {
					delete(inst.remoteAuth, k)
					continue
				}
				if oldest.IsZero() || e.expiresAt.Before(oldest) {
					oldestKey = k
					oldest = e.expiresAt
				}
			}
			if len(inst.remoteAuth) >= maxRemoteAuthEntries {
				delete(inst.remoteAuth, oldestKey)
			}
		}
		inst.remoteAuth[key] = remoteAuthEntry{ok: ok, expiresAt: now.Add(remoteAuthCacheTTL)}
	}
	delete(inst.remoteInFlight, key)
	inst.remoteMu.Unlock()

	if parentCtx.Err() == nil && ok {
		// An unconfirmed probe already published a false verdict; only a
		// successful verdict can transition the UI capability back.
		inst.notifyChange()
	}
}

// checkRemotePathWithinRoots resolves path and each root through symlinks ON
// the remote SSH host (matching internal/service/files.go's POSIX resolution)
// and fails closed if SSH is unreachable or the resolved path lies outside roots.
func checkRemotePathWithinRoots(ctx context.Context, host, path string, roots []string) bool {
	if host == "" || strings.HasPrefix(host, "-") || !filepath.IsAbs(path) || len(roots) == 0 {
		return false
	}
	var b strings.Builder
	b.WriteString("p=")
	b.WriteString(shellQuote(path))
	b.WriteString(scopedpath.ResolveShell)
	b.WriteString(` ok=0; for R in`)
	for _, root := range roots {
		b.WriteString(" ")
		b.WriteString(shellQuote(filepath.Clean(root)))
	}
	b.WriteString(`; do if RR=$(resolve_dir "$R"); then RR=${RR%??}; else continue; fi; if within_root "$RR"; then ok=1; fi; done; [ "$ok" = 1 ]`)

	cmd := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=3", host, b.String())
	return cmd.Run() == nil
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func (inst *Instance) getProbeCtx() context.Context {
	inst.remoteMu.Lock()
	ctx := inst.probeCtx
	inst.remoteMu.Unlock()
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

// lookupBranchNonBlocking returns the cached git branch for an authorized
// (host, cwd) pair without ever blocking on git or SSH I/O. Missing or expired
// entries trigger a coalesced background lookup that notifies listeners only
// when the resolved branch actually changes.
func (inst *Instance) lookupBranchNonBlocking(host, cwd string) string {
	if host == "" || strings.TrimSpace(cwd) == "" {
		return ""
	}
	key := host + "\x00" + cwd
	now := time.Now()
	parentCtx := inst.getProbeCtx()
	inst.branchMu.Lock()
	ent, hasEntry := inst.branchCache[key]
	fresh := hasEntry && now.Before(ent.expiresAt)
	if fresh {
		inst.branchMu.Unlock()
		return ent.branch
	}
	if !inst.branchInFlight[key] {
		inst.branchInFlight[key] = true
		go inst.runBranchProbe(parentCtx, key, host, cwd)
	}
	inst.branchMu.Unlock()
	// Keep the last known branch while a background refresh is in flight so
	// cards never flicker blank on cache expiry.
	return ent.branch
}

func (inst *Instance) runBranchProbe(parentCtx context.Context, key, host, cwd string) {
	probeCtx, cancel := context.WithTimeout(parentCtx, branchCheckTimeout)
	branch := inst.branchResolver(probeCtx, host, cwd)
	cancel()

	changed := false
	inst.branchMu.Lock()
	if parentCtx.Err() == nil {
		prev := inst.branchCache[key].branch
		now := time.Now()
		if len(inst.branchCache) >= maxBranchEntries {
			var oldestKey string
			var oldest time.Time
			for k, e := range inst.branchCache {
				if !now.Before(e.expiresAt) {
					delete(inst.branchCache, k)
					continue
				}
				if oldest.IsZero() || e.expiresAt.Before(oldest) {
					oldestKey = k
					oldest = e.expiresAt
				}
			}
			if len(inst.branchCache) >= maxBranchEntries && oldestKey != "" {
				delete(inst.branchCache, oldestKey)
			}
		}
		inst.branchCache[key] = branchCacheEntry{branch: branch, expiresAt: now.Add(branchCacheTTL)}
		changed = branch != prev
	}
	delete(inst.branchInFlight, key)
	inst.branchMu.Unlock()

	if parentCtx.Err() == nil && changed {
		inst.notifyChange()
	}
}

func (inst *Instance) scheduleBranchRefreshes() {
	snap := inst.captureSnapshot()
	seen := make(map[string]struct{}, len(snap.terminals))
	for _, t := range snap.terminals {
		cwd := t.Cwd
		if t.Foreground != nil && t.Foreground.Cwd != "" {
			cwd = t.Foreground.Cwd
		}
		if strings.TrimSpace(cwd) == "" {
			continue
		}
		machineID, _ := SplitMachineAddress(t.Address)
		fileHost, fileOK := inst.authorizeFileHostNonBlocking(machineID, cwd)
		if !fileOK {
			continue
		}
		key := fileHost + "\x00" + cwd
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		inst.lookupBranchNonBlocking(fileHost, cwd)
	}
}

func resolveGitBranch(ctx context.Context, host, cwd string) string {
	cwd = strings.TrimSpace(cwd)
	if host == "" || cwd == "" || strings.HasPrefix(host, "-") {
		return ""
	}
	if host == "local" {
		abs, err := filepath.Abs(cwd)
		if err != nil {
			return ""
		}
		if info, err := os.Stat(abs); err != nil || !info.IsDir() {
			return ""
		}
		cmd := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", abs, "branch", "--show-current")
		cmd.Cancel = func() error { return cmd.Process.Kill() }
		out, err := cmd.Output()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(out))
	}
	if !filepath.IsAbs(cwd) {
		return ""
	}
	remoteCmd := "git --no-optional-locks -C " + shellQuote(cwd) + " branch --show-current"
	cmd := exec.CommandContext(ctx, "ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=3", host, remoteCmd)
	cmd.Cancel = func() error { return cmd.Process.Kill() }
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// AllowedCwdForRun performs a fresh verification at launch time of whether cwd
// is permitted for `terminal.run` on the target machine (`on` or local).
// Never relies on cached positive authorization verdicts; remote targets are
// always verified directly on the target host and fail closed if unconfirmed.
func (inst *Instance) AllowedCwdForRun(ctx context.Context, on, cwd string) error {
	if len(inst.allowedRoots) == 0 {
		return nil
	}
	if !filepath.IsAbs(cwd) {
		return fmt.Errorf("an absolute cwd is required when HERDREM_CORE_ROOTS is configured")
	}
	targetMachine := strings.TrimSpace(on)
	if targetMachine == "" {
		targetMachine = "local"
	}
	if targetMachine == "local" && inst.client.Transport().IsLocal() {
		real, err := filepath.EvalSymlinks(cwd)
		if err != nil || !pathWithinAllowedRoots(real, inst.allowedRoots) {
			return fmt.Errorf("cwd %q is outside approved core roots", cwd)
		}
		return nil
	}
	host, ok := inst.machineHostMap[targetMachine]
	host = strings.TrimSpace(host)
	if !ok || host == "" || strings.HasPrefix(host, "-") {
		return fmt.Errorf("cwd %q cannot be verified on unmapped remote machine %q", cwd, targetMachine)
	}
	checkCtx, cancel := context.WithTimeout(ctx, remoteCheckTimeout)
	allowed := inst.remoteRootChecker(checkCtx, host, cwd, inst.allowedRoots)
	cancel()
	if !allowed {
		return fmt.Errorf("cwd %q is outside approved core roots on remote machine %q", cwd, targetMachine)
	}
	return nil
}

// evalPathStrict resolves path through symlinks, walking up to the deepest
// existing ancestor when the leaf does not exist yet so a symlinked parent can
// never escape allowed roots.
func evalPathStrict(p string) (string, bool) {
	cur := filepath.Clean(p)
	var tail []string
	for {
		real, err := filepath.EvalSymlinks(cur)
		if err == nil {
			return filepath.Join(append([]string{real}, tail...)...), true
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		// cur exists but did not resolve (dangling symlink, cycle, or a
		// permission/denied lstat) — fail closed rather than walk past it.
		if _, err := os.Lstat(cur); !errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
}

func pathWithinAllowedRoots(path string, roots []string) bool {
	clean, ok := evalPathStrict(path)
	if !ok {
		return false
	}
	for _, root := range roots {
		r, rok := evalPathStrict(root)
		if !rok {
			continue
		}
		if scopedpath.Contains(r, clean) {
			return true
		}
	}
	return false
}

type instanceSnapshot struct {
	status         SourceStatus
	hasAttach      bool
	terminals      []Terminal
	layouts        map[string]machineLayout
	managedLayouts map[string]managedLayout
	addrTab        map[string]tabMeta
}

func (inst *Instance) captureSnapshot() instanceSnapshot {
	inst.mu.RLock()
	defer inst.mu.RUnlock()
	terms := make([]Terminal, 0, len(inst.terminals))
	for _, t := range inst.terminals {
		terms = append(terms, t)
	}
	layouts := make(map[string]machineLayout, len(inst.layouts))
	for m, ml := range inst.layouts {
		sm := make(map[string]spaceMeta, len(ml.spaceMap))
		for k, v := range ml.spaceMap {
			sm[k] = v
		}
		tm := make(map[string]tabMeta, len(ml.tabMap))
		for k, v := range ml.tabMap {
			tm[k] = v
		}
		at := make(map[string]tabMeta, len(ml.addrTab))
		for k, v := range ml.addrTab {
			at[k] = v
		}
		layouts[m] = machineLayout{spaceMap: sm, tabMap: tm, addrTab: at}
	}
	managedLayouts := make(map[string]managedLayout, len(inst.managedLayouts))
	for m, ml := range inst.managedLayouts {
		managedLayouts[m] = cloneManagedLayout(ml)
	}
	at := make(map[string]tabMeta, len(inst.addrTab))
	for k, v := range inst.addrTab {
		at[k] = v
	}
	return instanceSnapshot{
		status:         inst.status,
		hasAttach:      inst.hasAttach,
		terminals:      terms,
		layouts:        layouts,
		managedLayouts: managedLayouts,
		addrTab:        at,
	}
}

// Sessions returns normalized SessionViews for all terminals known to this instance.
// Never blocks on remote network/SSH checks.
func (inst *Instance) Sessions() []SessionView {
	snap := inst.captureSnapshot()
	out := make([]SessionView, 0, len(snap.terminals))
	for _, t := range snap.terminals {
		out = append(out, inst.buildSessionView(t, snap.status, snap.hasAttach, snap.layouts, snap.managedLayouts, snap.addrTab))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedMS != out[j].CreatedMS {
			return out[i].CreatedMS > out[j].CreatedMS
		}
		return out[i].SessionID < out[j].SessionID
	})
	return out
}

func (inst *Instance) buildSessionView(
	t Terminal,
	status SourceStatus,
	hasAttach bool,
	layouts map[string]machineLayout,
	managedLayouts map[string]managedLayout,
	addrTab map[string]tabMeta,
) SessionView {
	machineID, nativeID := SplitMachineAddress(t.Address)
	sessionID := EncodeSessionID(inst.id, machineID, nativeID)
	live := !strings.EqualFold(t.State, "finished")

	cwd := t.Cwd
	fgName := ""
	if t.Foreground != nil {
		fgName = t.Foreground.Name
		if t.Foreground.Cwd != "" {
			cwd = t.Foreground.Cwd
		}
	}

	fileHost, fileOK := inst.authorizeFileHostNonBlocking(machineID, cwd)
	branch := ""
	if fileOK {
		branch = inst.lookupBranchNonBlocking(fileHost, cwd)
	}

	// Resolve Space/Tab attribution without duplicating sessions:
	//   1. herdr-app layout tree (read-only App ownership)
	//   2. herdr.space / herdr.tab label matching herdr-app layout (or explicit label)
	//   3. herdrem.space label matching herdrem-spaces doc
	//   4. cwd matching an existing herdrem-spaces entry on this machine
	var spaceID, spaceLabel, spaceSource, tabID, tabLabel string
	ml := layouts[machineID]
	managed := managedLayouts[machineID]
	if tm, ok := addrTab[t.Address]; ok {
		spaceID, spaceLabel, tabID, tabLabel = tm.spaceID, tm.spaceLabel, tm.tabID, tm.tabLabel
		spaceSource = SpaceSourceApp
	} else {
		if t.Labels != nil {
			if sid := strings.TrimSpace(t.Labels["herdr.space"]); sid != "" {
				spaceID = sid
				spaceSource = SpaceSourceApp
				if sm, ok := ml.spaceMap[sid]; ok {
					spaceLabel = sm.label
				}
			}
			if tid := strings.TrimSpace(t.Labels["herdr.tab"]); tid != "" {
				tabID = tid
				if tm, ok := ml.tabMap[tid]; ok {
					tabLabel = tm.tabLabel
					if spaceID == "" {
						spaceID = tm.spaceID
						spaceLabel = tm.spaceLabel
						spaceSource = SpaceSourceApp
					}
				}
			}
			if spaceID == "" {
				if hsid := strings.TrimSpace(t.Labels[HerdremSpaceLabel]); hsid != "" {
					if rec, ok := managed.byID[hsid]; ok {
						spaceID = rec.ID
						spaceLabel = rec.Label
						spaceSource = SpaceSourceHerdrem
					}
				}
			}
		}
		if spaceID == "" && len(managed.byCwd) > 0 {
			for _, cand := range []string{normalizeSpaceCwd(t.Cwd), normalizeSpaceCwd(cwd)} {
				if cand == "" {
					continue
				}
				if rec, ok := managed.byCwd[cand]; ok {
					spaceID = rec.ID
					spaceLabel = rec.Label
					spaceSource = SpaceSourceHerdrem
					break
				}
			}
		}
	}

	var labelsCopy map[string]string
	if len(t.Labels) > 0 {
		labelsCopy = cloneStringMap(t.Labels)
	}
	var rawStatusCopy *Status
	if t.Status != nil {
		cp := *t.Status
		rawStatusCopy = &cp
	}

	return SessionView{
		SessionID:      sessionID,
		Source:         "core",
		InstanceID:     inst.id,
		CoreID:         status.CoreID,
		CoreName:       status.CoreName,
		MachineID:      machineID,
		NativeAddress:  t.Address,
		Name:           t.Name,
		Title:          t.Title,
		Cwd:            cwd,
		Branch:         branch,
		Argv:           append([]string(nil), t.Argv...),
		Template:       t.Template,
		Labels:         labelsCopy,
		TerminalState:  t.State,
		AgentState:     DeriveAgentState(t),
		RawStatus:      rawStatusCopy,
		Reported:       t.Reported,
		Keep:           t.Keep,
		Turn:           t.Turn,
		Cols:           t.Cols,
		Rows:           t.Rows,
		ExitCode:       t.ExitCode,
		Signal:         t.Signal,
		Reason:         t.Reason,
		ForegroundName: fgName,
		SpaceID:        spaceID,
		SpaceLabel:     spaceLabel,
		SpaceSource:    spaceSource,
		TabID:          tabID,
		TabLabel:       tabLabel,
		CreatedMS:      t.CreatedMS,
		StatusMS:       t.StatusMS,
		FinishedMS:     t.FinishedMS,
		FileHost:       fileHost,
		Capabilities: SessionCapabilities{
			Read:    true,
			Send:    live,
			Keys:    live,
			Attach:  live && hasAttach,
			Approve: live,
			Files:   fileOK,
			Git:     fileOK,
		},
	}
}

// SessionRoute resolves one session_id back to its Core instance and native address.
type SessionRoute struct {
	Instance      *Instance
	InstanceID    string
	MachineID     string
	NativeAddress string
	View          SessionView
}

// Manager aggregates all configured Core instances, maintains the server-side
// session routing table, and dispatches Core session operations.
type Manager struct {
	rebuildMu sync.Mutex // serializes rebuildRoutes so stale snapshots never overwrite newer routes
	mu        sync.RWMutex
	instances []*Instance
	byID      map[string]*Instance
	routes    map[string]SessionRoute // session_id -> route
	rev       uint64                  // monotonic route/snapshot revision
	onChange  func()
}

// NewManager creates a Core Manager from a slice of Instances.
// Duplicate instance IDs are ignored so every Core instance has one access path.
func NewManager(instances []*Instance) *Manager {
	m := &Manager{
		byID:   make(map[string]*Instance, len(instances)),
		routes: make(map[string]SessionRoute),
	}
	for _, inst := range instances {
		if inst == nil || m.byID[inst.ID()] != nil {
			continue
		}
		m.instances = append(m.instances, inst)
		m.byID[inst.ID()] = inst
		inst.SetOnChange(m.handleInstanceChange)
	}
	m.rebuildRoutes()
	return m
}

// SetOnChange registers a callback invoked whenever any Core instance updates
// its sessions, sources, or layout.
func (m *Manager) SetOnChange(fn func()) {
	m.mu.Lock()
	m.onChange = fn
	m.mu.Unlock()
}

func (m *Manager) handleInstanceChange() {
	m.rebuildRoutes()
	m.mu.RLock()
	fn := m.onChange
	m.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (m *Manager) rebuildRoutes() ([]SessionView, uint64) {
	m.rebuildMu.Lock()
	defer m.rebuildMu.Unlock()

	routes := make(map[string]SessionRoute)
	allSessions := make([]SessionView, 0)
	for _, inst := range m.instances {
		views := inst.Sessions()
		allSessions = append(allSessions, views...)
		for _, view := range views {
			routes[view.SessionID] = SessionRoute{
				Instance:      inst,
				InstanceID:    inst.ID(),
				MachineID:     view.MachineID,
				NativeAddress: view.NativeAddress,
				View:          view,
			}
		}
	}
	m.mu.Lock()
	m.routes = routes
	m.rev++
	rev := m.rev
	m.mu.Unlock()
	return allSessions, rev
}

// Rev returns the current monotonic snapshot/route revision.
func (m *Manager) Rev() uint64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rev
}

// Run starts all instance event loops and blocks until ctx is cancelled.
func (m *Manager) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, inst := range m.instances {
		wg.Add(1)
		go func(i *Instance) {
			defer wg.Done()
			i.Run(ctx)
		}(inst)
	}
	wg.Wait()
}

// Snapshot returns all current Core sessions, source health states, and
// read-only herdr-app Spaces.
func (m *Manager) Snapshot() (sessions []SessionView, sources []SourceStatus, spaces []SpaceInfo) {
	sessions, sources, spaces, _ = m.SnapshotWithRev()
	return sessions, sources, spaces
}

// SnapshotWithRev returns all current Core sessions, source health states,
// read-only herdr-app Spaces, and the monotonic snapshot revision.
func (m *Manager) SnapshotWithRev() (sessions []SessionView, sources []SourceStatus, spaces []SpaceInfo, rev uint64) {
	sessions, rev = m.rebuildRoutes()
	sources = make([]SourceStatus, 0, len(m.instances))
	spaces = make([]SpaceInfo, 0)
	for _, inst := range m.instances {
		sources = append(sources, inst.Status())
		spaces = append(spaces, inst.Spaces()...)
	}
	return sessions, sources, spaces, rev
}

// Resolve looks up a core: session_id in the routing table.
func (m *Manager) Resolve(sessionID string) (SessionRoute, bool) {
	m.mu.RLock()
	r, ok := m.routes[sessionID]
	m.mu.RUnlock()
	return r, ok
}

// InstanceByID returns the configured instance with id, or the first instance
// if id is empty.
func (m *Manager) InstanceByID(id string) (*Instance, bool) {
	if id == "" {
		if len(m.instances) == 0 {
			return nil, false
		}
		return m.instances[0], true
	}
	inst, ok := m.byID[id]
	return inst, ok
}

// CwdRoots returns authorized working directories for FileService on host.
// Only Core sessions whose machine/cwd passed authorization contribute roots.
func (m *Manager) CwdRoots(host string) []string {
	scoped := m.ScopedCwdRoots(host)
	out := make([]string, 0, len(scoped))
	for _, sr := range scoped {
		out = append(out, sr.Path)
	}
	return out
}

// ScopedCwdRoots returns authorized Core working directories on host paired
// with each instance's approved roots (HERDREM_CORE_ROOTS), so FileService
// enforces BOTH the session directory and approved roots at operation time.
func (m *Manager) ScopedCwdRoots(host string) []ScopedCwdRoot {
	if host == "" {
		host = "local"
	}
	type dedupKey struct {
		path     string
		approved string
	}
	seen := make(map[dedupKey]bool)
	var out []ScopedCwdRoot
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, r := range m.routes {
		if !r.View.Capabilities.Files || r.View.FileHost != host || r.View.Cwd == "" {
			continue
		}
		var approved []string
		if r.Instance != nil && len(r.Instance.allowedRoots) > 0 {
			approved = append([]string(nil), r.Instance.allowedRoots...)
		}
		k := dedupKey{path: r.View.Cwd, approved: strings.Join(approved, "\x00")}
		if !seen[k] {
			seen[k] = true
			out = append(out, ScopedCwdRoot{
				Path:          r.View.Cwd,
				ApprovedRoots: approved,
			})
		}
	}
	return out
}

// AllowedHosts returns all relay hosts authorized by Core machine host mappings
// (plus "local" when any local Core instance exists).
func (m *Manager) AllowedHosts() []string {
	seen := make(map[string]bool)
	var out []string
	for _, inst := range m.instances {
		if inst.client.Transport().IsLocal() && !seen["local"] {
			seen["local"] = true
			out = append(out, "local")
		}
		for _, host := range inst.machineHostMap {
			if host != "" && !seen[host] {
				seen[host] = true
				out = append(out, host)
			}
		}
	}
	return out
}

// Read reads terminal text for sessionID.
func (m *Manager) Read(ctx context.Context, sessionID string, lines int) (ReadResult, error) {
	route, ok := m.Resolve(sessionID)
	if !ok {
		return ReadResult{}, fmt.Errorf("unknown core session %q", sessionID)
	}
	return route.Instance.Client().ReadTerminal(ctx, route.NativeAddress, lines)
}

// ReadScreen reads ONLY the current visible screen (`lines: 0`) for sessionID,
// used for approval menu parsing and secret-prompt tail verification without
// scrollback history noise.
func (m *Manager) ReadScreen(ctx context.Context, sessionID string) (ReadResult, error) {
	return m.Read(ctx, sessionID, 0)
}

// Attach opens a framed `terminal.attach` VT byte stream to sessionID.
func (m *Manager) Attach(ctx context.Context, sessionID string, params AttachParams) (*AttachStream, SessionRoute, error) {
	route, ok := m.Resolve(sessionID)
	if !ok {
		return nil, SessionRoute{}, fmt.Errorf("unknown core session %q", sessionID)
	}
	params.Terminal = route.NativeAddress
	stream, err := route.Instance.Client().Attach(ctx, params)
	if err != nil {
		return nil, SessionRoute{}, err
	}
	return stream, route, nil
}

// Get fetches fresh details for sessionID without allowing a delayed RPC
// response to overwrite newer subscription state, return stale state, or
// resurrect a removed session.
func (m *Manager) Get(ctx context.Context, sessionID string) (SessionView, error) {
	view, _, err := m.GetWithRev(ctx, sessionID)
	return view, err
}

// GetWithRev fetches fresh details for sessionID and returns the authoritative
// (SessionView, rev) pair read atomically from the same route snapshot, so the
// returned view can never be stamped with a newer snapshot's rev after removal
// or concurrent update.
func (m *Manager) GetWithRev(ctx context.Context, sessionID string) (SessionView, uint64, error) {
	route, ok := m.Resolve(sessionID)
	if !ok {
		return SessionView{}, 0, fmt.Errorf("unknown core session %q", sessionID)
	}
	inst := route.Instance
	inst.mu.RLock()
	genBefore := inst.effectiveTermGenLocked(route.NativeAddress)
	inst.mu.RUnlock()

	term, err := inst.Client().GetTerminal(ctx, route.NativeAddress)
	if err != nil {
		return SessionView{}, 0, err
	}

	updated := false
	inst.mu.Lock()
	_, exists := inst.terminals[route.NativeAddress]
	if inst.effectiveTermGenLocked(route.NativeAddress) == genBefore {
		if !exists {
			inst.mu.Unlock()
			return SessionView{}, 0, fmt.Errorf("unknown core session %q", sessionID)
		}
		inst.terminals[route.NativeAddress] = term
		updated = true
	} else if !exists {
		inst.mu.Unlock()
		return SessionView{}, 0, fmt.Errorf("unknown core session %q", sessionID)
	}
	inst.mu.Unlock()

	if updated {
		m.handleInstanceChange()
	} else {
		// A concurrent rebuild may have dropped the stale route before the
		// terminal.get landed; rebuild so the post-write read below always
		// reflects the freshest route table.
		m.rebuildRoutes()
	}
	// Read the authoritative view and rev together under one lock so they
	// always describe the exact same snapshot state.
	m.mu.RLock()
	curRoute, ok := m.routes[sessionID]
	rev := m.rev
	m.mu.RUnlock()
	if !ok {
		return SessionView{}, 0, fmt.Errorf("unknown core session %q", sessionID)
	}
	return curRoute.View, rev, nil
}

// Send submits text once via `terminal.send`. Never auto-retries on timeout.
func (m *Manager) Send(ctx context.Context, sessionID, text string, force bool) (SendResult, error) {
	route, ok := m.Resolve(sessionID)
	if !ok {
		return SendResult{}, fmt.Errorf("unknown core session %q", sessionID)
	}
	return route.Instance.Client().SendText(ctx, SendParams{
		Terminal: route.NativeAddress,
		Text:     text,
		Force:    force,
	})
}

// Keys presses named keys via `terminal.keys`.
func (m *Manager) Keys(ctx context.Context, sessionID string, keys []string) (KeysResult, error) {
	route, ok := m.Resolve(sessionID)
	if !ok {
		return KeysResult{}, fmt.Errorf("unknown core session %q", sessionID)
	}
	return route.Instance.Client().SendKeys(ctx, KeysParams{
		Terminal: route.NativeAddress,
		Keys:     keys,
	})
}

// RunTerminal starts a new terminal on the target Core instance, validating cwd
// against approved roots (freshly on the target host for remote machines) and
// checking optional Space/Tab attribution without letting an older RPC response
// clobber or return stale state over newer subscription events.
func (m *Manager) RunTerminal(ctx context.Context, instanceID string, params RunParams) (SessionView, string, error) {
	view, note, _, err := m.RunTerminalWithRev(ctx, instanceID, params)
	return view, note, err
}

// RunTerminalWithRev starts a new terminal and returns the authoritative
// (SessionView, note, rev) tuple read atomically from the route table so the
// returned view and rev always describe the same snapshot state.
func (m *Manager) RunTerminalWithRev(ctx context.Context, instanceID string, params RunParams) (SessionView, string, uint64, error) {
	inst, ok := m.InstanceByID(instanceID)
	if !ok {
		return SessionView{}, "", 0, fmt.Errorf("unknown core instance %q", instanceID)
	}
	targetMachine := strings.TrimSpace(params.On)
	if targetMachine == "" {
		targetMachine = "local"
	}
	// Resolve optional Space/Tab attribution against BOTH herdr-app (read-only)
	// and herdrem-spaces (managed) BEFORE AllowedCwdForRun so a herdrem Space's
	// default cwd is also checked against approved roots.
	var note string
	if params.Labels != nil {
		params.Labels = maps.Clone(params.Labels)
		inst.mu.RLock()
		ml := inst.layouts[targetMachine]
		managed := inst.managedLayouts[targetMachine]
		hasAppSpaces := len(ml.spaceMap) > 0
		hasAnySpaces := hasAppSpaces || len(managed.byID) > 0
		sid := strings.TrimSpace(params.Labels["herdr.space"])
		if sid == "" {
			sid = strings.TrimSpace(params.Labels[HerdremSpaceLabel])
		}
		if sid != "" {
			if _, isApp := ml.spaceMap[sid]; isApp {
				params.Labels["herdr.space"] = sid
				delete(params.Labels, HerdremSpaceLabel)
				if tid := params.Labels["herdr.tab"]; tid != "" {
					if tm, ok := ml.tabMap[tid]; !ok || tm.spaceID != sid {
						delete(params.Labels, "herdr.tab")
						note = "requested tab expired; started in target space"
					}
				}
			} else if rec, isManaged := managed.byID[sid]; isManaged {
				delete(params.Labels, "herdr.space")
				delete(params.Labels, "herdr.tab")
				params.Labels[HerdremSpaceLabel] = sid
				if strings.TrimSpace(params.Cwd) == "" && rec.Cwd != "" {
					params.Cwd = rec.Cwd
				}
			} else {
				delete(params.Labels, "herdr.space")
				delete(params.Labels, "herdr.tab")
				delete(params.Labels, HerdremSpaceLabel)
				if hasAnySpaces {
					note = "requested space not found; started as standalone Core session"
				} else {
					note = "no herdr-app layout available; started as standalone Core session"
				}
			}
		} else if params.Labels["herdr.tab"] != "" {
			delete(params.Labels, "herdr.tab")
			note = "requested tab requires a space; started as standalone Core session"
		}
		inst.mu.RUnlock()
	}
	if err := inst.AllowedCwdForRun(ctx, params.On, params.Cwd); err != nil {
		return SessionView{}, "", 0, err
	}

	inst.mu.Lock()
	genBefore := inst.subGen
	inst.pendingRuns++
	inst.mu.Unlock()
	defer func() {
		inst.mu.Lock()
		inst.pendingRuns--
		if inst.pendingRuns == 0 {
			clear(inst.removedGen)
		}
		inst.mu.Unlock()
	}()

	term, err := inst.Client().RunTerminal(ctx, params)
	if err != nil {
		return SessionView{}, note, 0, err
	}
	if term.Address == "" {
		// A run that returned no address may still have created the terminal
		// server-side; surface it as uncertain instead of seeding junk state.
		return SessionView{}, note, 0, &UncertainOutcomeError{
			Op:     "terminal.run",
			Detail: "core returned no terminal address; check before retrying",
		}
	}

	seeded := false
	needVerifyAfterSnap := false
	var verifyGen uint64
	inst.mu.Lock()
	if _, already := inst.terminals[term.Address]; !already {
		if inst.removedGen[term.Address] > genBefore || inst.termGen[term.Address] > genBefore {
			// Terminal was observed on the subscription stream and subsequently
			// removed (either via an explicit `removed` event or an authoritative
			// `missed`/reconnect snapshot) before terminal.run returned.
			inst.mu.Unlock()
			return SessionView{}, note, 0, fmt.Errorf("unknown core session %q (already removed)", term.Address)
		}
		if inst.snapGen > genBefore {
			// An authoritative `missed`/reconnect snapshot arrived while
			// terminal.run was in flight without this terminal appearing in it:
			// verify against Core before seeding so a terminal created and
			// removed prior to `missed` can never be resurrected.
			needVerifyAfterSnap = true
			verifyGen = inst.effectiveTermGenLocked(term.Address)
		} else {
			inst.terminals[term.Address] = term
			seeded = true
		}
	}
	inst.mu.Unlock()

	if needVerifyAfterSnap {
		freshTerm, gerr := inst.Client().GetTerminal(ctx, term.Address)
		if gerr != nil {
			return SessionView{}, note, 0, fmt.Errorf("unknown core session %q (already removed): %w", term.Address, gerr)
		}
		inst.mu.Lock()
		if _, already := inst.terminals[term.Address]; !already {
			if inst.removedGen[term.Address] > verifyGen || inst.effectiveTermGenLocked(term.Address) != verifyGen {
				inst.mu.Unlock()
				return SessionView{}, note, 0, fmt.Errorf("unknown core session %q (already removed)", term.Address)
			}
			inst.terminals[term.Address] = freshTerm
			seeded = true
		}
		inst.mu.Unlock()
	}

	if seeded {
		m.handleInstanceChange()
	}

	machineID, nativeID := SplitMachineAddress(term.Address)
	sid := EncodeSessionID(inst.id, machineID, nativeID)
	m.mu.RLock()
	curRoute, ok := m.routes[sid]
	rev := m.rev
	m.mu.RUnlock()
	if !ok {
		// Subscription created event may not have completed rebuildRoutes yet,
		// or the session was removed concurrently. Rebuild once to observe the
		// exact authoritative (routes, rev) pair.
		m.rebuildRoutes()
		m.mu.RLock()
		curRoute, ok = m.routes[sid]
		rev = m.rev
		m.mu.RUnlock()
		if !ok {
			return SessionView{}, note, 0, fmt.Errorf("unknown core session %q (already removed)", sid)
		}
	}
	return curRoute.View, note, rev, nil
}
