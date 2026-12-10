package poll

import (
	"context"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"herdrem/internal/herdr"
	"herdrem/internal/protocol"
)

const (
	defaultWSGitSoftTTL      = 10 * time.Second
	defaultWSGitHardTTL      = 45 * time.Second
	defaultWSGitFailBackoff  = 15 * time.Second
	wsGitMaxGlobalConcurrent = 4
	wsGitMaxLocalConcurrent  = 2
	wsGitMaxRemoteConcurrent = 1
	wsGitMaxQueueSize        = 64
)

type wsGitBinding struct {
	hasWorktree  bool
	checkoutPath string
}

type wsGitCandKey struct {
	host      string
	startPath string
	bound     bool
}

type wsGitCheckoutKey struct {
	host    string
	topReal string
}

type wsGitCacheEntry struct {
	state     string // dirty | clean | non_git | unknown
	topReal   string
	rootsFP   string
	checkedAt time.Time
	hostGen   uint64
	candGen   uint64
}

type wsGitCheckoutEntry struct {
	state     string // dirty | clean | unknown
	rootsFP   string
	checkedAt time.Time
	hostGen   uint64
	coGen     uint64
}

type wsGitProbeJob struct {
	key        wsGitCandKey
	freshRoots []string
	rootsFP    string
	hostGen    uint64
	candGen    uint64
	coGen      uint64
	knownTop   string
}

type wsGitManager struct {
	mu          sync.Mutex
	hosts       []string // normalized configured host labels ("local", remotes...)
	hostReady   map[string]bool
	hostGen     map[string]uint64
	hostBackoff map[string]time.Time
	bindings    map[string]map[string]wsGitBinding // host -> workspace_id -> binding
	panes       []herdr.Pane                       // latest merged panes (immutable copy)
	enrichOn    bool

	cache         map[wsGitCandKey]*wsGitCacheEntry
	candGen       map[wsGitCandKey]uint64
	checkoutCache map[wsGitCheckoutKey]*wsGitCheckoutEntry
	checkoutGen   map[wsGitCheckoutKey]uint64

	inflightCand     map[wsGitCandKey]bool
	inflightCancel   map[wsGitCandKey]context.CancelFunc
	inflightRootsFP  map[wsGitCandKey]string
	inflightHostGen  map[wsGitCandKey]uint64
	inflightCheckout map[wsGitCheckoutKey]bool
	queuedCand       map[wsGitCandKey]bool
	queue            []wsGitProbeJob
	activeGlobal     int
	activeByHost     map[string]int

	softTTL     time.Duration
	hardTTL     time.Duration
	failBackoff time.Duration
	nowFn       func() time.Time
	probeFn     wsGitProbeFunc

	// Published immutable frame shared by pollOnce, refreshLocal, background
	// probe completions, and initial WS sendAgentsSnapshot + catch-up.
	// Lock ordering: m.mu -> m.pubMu (never reversed). Callbacks are delivered
	// outside m.mu/m.pubMu under pubSendMu in strictly increasing rev order.
	pubMu       sync.RWMutex
	pubRev      int64
	pubPanes    []herdr.Pane
	pubSum      *protocol.WorkspaceGitSummary
	pubHasSum   bool
	pubSendMu   sync.Mutex
	lastSentRev int64

	runCtx    context.Context
	runCancel context.CancelFunc
	onPublish func(snap protocol.AgentsSnapshot)
}

func newWSGitManager(rawHosts []string, onPublish func(snap protocol.AgentsSnapshot)) *wsGitManager {
	seen := make(map[string]bool, len(rawHosts)+1)
	hosts := make([]string, 0, len(rawHosts)+1)
	allowedRemotes := make(map[string]bool, len(rawHosts))
	for _, h := range rawHosts {
		lbl := hostLabel(h)
		if !seen[lbl] {
			seen[lbl] = true
			hosts = append(hosts, lbl)
		}
		if !localHost(h) && !strings.HasPrefix(h, "-") {
			allowedRemotes[h] = true
		}
	}
	if !seen["local"] {
		hosts = append([]string{"local"}, hosts...)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &wsGitManager{
		hosts:            hosts,
		hostReady:        make(map[string]bool, len(hosts)),
		hostGen:          make(map[string]uint64, len(hosts)),
		hostBackoff:      make(map[string]time.Time),
		bindings:         make(map[string]map[string]wsGitBinding, len(hosts)),
		cache:            make(map[wsGitCandKey]*wsGitCacheEntry),
		candGen:          make(map[wsGitCandKey]uint64),
		checkoutCache:    make(map[wsGitCheckoutKey]*wsGitCheckoutEntry),
		checkoutGen:      make(map[wsGitCheckoutKey]uint64),
		inflightCand:     make(map[wsGitCandKey]bool),
		inflightCancel:   make(map[wsGitCandKey]context.CancelFunc),
		inflightRootsFP:  make(map[wsGitCandKey]string),
		inflightHostGen:  make(map[wsGitCandKey]uint64),
		inflightCheckout: make(map[wsGitCheckoutKey]bool),
		queuedCand:       make(map[wsGitCandKey]bool),
		activeByHost:     make(map[string]int),
		softTTL:          defaultWSGitSoftTTL,
		hardTTL:          defaultWSGitHardTTL,
		failBackoff:      defaultWSGitFailBackoff,
		nowFn:            time.Now,
		probeFn:          defaultWorkspaceGitProbe(allowedRemotes),
		runCtx:           ctx,
		runCancel:        cancel,
		onPublish:        onPublish,
	}
	// Publish initial rev=0 frame with all configured hosts marked unknown.
	m.pubSum = m.buildSummaryLocked(nil, m.nowFn())
	m.pubHasSum = true
	return m
}

func (m *wsGitManager) setContext(ctx context.Context) {
	m.mu.Lock()
	if m.runCancel != nil {
		m.runCancel()
	}
	m.runCtx, m.runCancel = context.WithCancel(ctx)
	m.mu.Unlock()
}

func (m *wsGitManager) stop() {
	m.mu.Lock()
	cancel := m.runCancel
	m.queue = nil
	clear(m.queuedCand)
	for _, jc := range m.inflightCancel {
		jc()
	}
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (m *wsGitManager) now() time.Time {
	if m.nowFn != nil {
		return m.nowFn()
	}
	return time.Now()
}

func (m *wsGitManager) setTiming(soft, hard, failBackoff time.Duration) {
	m.mu.Lock()
	if soft > 0 {
		m.softTTL = soft
	}
	if hard > 0 {
		m.hardTTL = hard
	}
	if failBackoff >= 0 {
		m.failBackoff = failBackoff
	}
	m.mu.Unlock()
}

func (m *wsGitManager) setProbeFunc(fn wsGitProbeFunc) {
	m.mu.Lock()
	if fn != nil {
		m.probeFn = fn
	}
	m.mu.Unlock()
}

func extractWorkspaceBindings(wss []herdr.Workspace) map[string]wsGitBinding {
	out := make(map[string]wsGitBinding, len(wss))
	for _, ws := range wss {
		wsID := ws.WorkspaceID
		if wsID == "" {
			wsID = "default"
		}
		b := wsGitBinding{hasWorktree: ws.Worktree != nil}
		if ws.Worktree != nil {
			b.checkoutPath = strings.TrimSpace(ws.Worktree.CheckoutPath)
		}
		out[wsID] = b
	}
	return out
}

func freshRootsByHost(panes []herdr.Pane) map[string][]string {
	byHost := make(map[string][]string)
	seen := make(map[string]map[string]bool)
	for _, p := range panes {
		if p.Stale || strings.TrimSpace(p.Cwd) == "" {
			continue
		}
		h := hostLabel(p.Host)
		if seen[h] == nil {
			seen[h] = make(map[string]bool)
		}
		cwd := strings.TrimSpace(p.Cwd)
		if !seen[h][cwd] {
			seen[h][cwd] = true
			byHost[h] = append(byHost[h], cwd)
		}
	}
	for h := range byHost {
		sort.Strings(byHost[h])
	}
	return byHost
}

func rootsFingerprint(roots []string) string {
	if len(roots) == 0 {
		return ""
	}
	return strings.Join(roots, "\x00")
}

// updateFromPoll records host coverage, workspace bindings, enrichment gate,
// and merged panes from a pollOnce or refreshLocal cycle, schedules any needed
// background probes, and atomically publishes a new frame if panes or summary
// changed. Returns true when a new frame was broadcast.
func (m *wsGitManager) updateFromPoll(
	panes []herdr.Pane,
	hostCoverageUpdates map[string]bool,
	hostBindingsUpdates map[string]map[string]wsGitBinding,
	enrichOn bool,
	panesDirty bool,
) bool {
	m.mu.Lock()
	now := m.now()
	m.enrichOn = enrichOn

	for host, ready := range hostCoverageUpdates {
		h := hostLabel(host)
		prevReady := m.hostReady[h]
		m.hostReady[h] = ready
		if !ready {
			// Host went offline / failed snapshot / in backoff: clear old cache
			// and bump hostGen so in-flight results cannot revive stale state.
			if prevReady || m.hasHostCacheLocked(h) {
				m.invalidateHostLocked(h)
			}
		} else {
			delete(m.hostBackoff, h)
		}
	}
	for host, bmap := range hostBindingsUpdates {
		h := hostLabel(host)
		m.bindings[h] = bmap
	}

	m.panes = append([]herdr.Pane(nil), panes...)
	rootsByHost := freshRootsByHost(m.panes)
	activeCands := m.activeCandidateSetLocked(m.panes)

	// Cancel in-flight probes and drop queued probes whose host lost coverage,
	// whose candidate left the pane set, or whose authorized roots changed.
	m.cancelStaleInflightLocked(rootsByHost, activeCands)
	m.pruneQueueLocked(rootsByHost, activeCands)

	// Continuously prune departed/expired cache entries and unreferenced
	// generation entries so long-lived connections never accumulate dead state.
	m.pruneCacheLocked(now, rootsByHost, activeCands)

	jobs := m.collectProbeJobsLocked(now)
	sum := m.buildSummaryLocked(m.panes, now)
	if enrichOn {
		m.enqueueJobsLocked(jobs)
		m.pumpWorkersLocked()
	}
	snap, cb, published := m.commitPublishLocked(m.panes, sum, panesDirty)
	m.mu.Unlock()

	if published {
		m.deliverPublish(snap, cb)
	}
	return published
}

// onClientConnect is invoked once a WS client registers in the hub: unpauses
// background probing, prunes expired/unauthorized entries, schedules fresh
// probes, and republishes if anything changed.
func (m *wsGitManager) onClientConnect() {
	m.mu.Lock()
	now := m.now()
	m.enrichOn = true
	rootsByHost := freshRootsByHost(m.panes)
	activeCands := m.activeCandidateSetLocked(m.panes)
	m.pruneQueueLocked(rootsByHost, activeCands)
	m.pruneCacheLocked(now, rootsByHost, activeCands)
	jobs := m.collectProbeJobsLocked(now)
	sum := m.buildSummaryLocked(m.panes, now)
	m.enqueueJobsLocked(jobs)
	m.pumpWorkersLocked()
	snap, cb, published := m.commitPublishLocked(m.panes, sum, false)
	m.mu.Unlock()

	if published {
		m.deliverPublish(snap, cb)
	}
}

// invalidatePath immediately invalidates cached status/discovery entries for
// checkouts matching (host, path) by complete directory components (plus any
// enclosing parent checkout for submodules). When no cached entry matches, all
// active entries on host are conservatively invalidated. When clients are
// connected, single-flight re-probes start immediately.
func (m *wsGitManager) invalidatePath(host, path string) {
	h := hostLabel(host)
	clean := filepath.Clean(strings.TrimSpace(path))
	matchPaths := []string{}
	if clean != "" && clean != "." {
		matchPaths = append(matchPaths, clean)
		if localHost(h) {
			if real, err := filepath.EvalSymlinks(clean); err == nil {
				real = filepath.Clean(real)
				if real != clean {
					matchPaths = append(matchPaths, real)
				}
			}
		}
	}

	m.mu.Lock()
	now := m.now()
	matchedTops := make(map[string]bool)
	matchedAny := false

	overlapsAny := func(target string) bool {
		if target == "" {
			return false
		}
		for _, mp := range matchPaths {
			if wsPathContained(mp, target) || wsPathContained(target, mp) {
				return true
			}
		}
		return false
	}

	if len(matchPaths) > 0 {
		for k, e := range m.cache {
			if k.host != h {
				continue
			}
			if overlapsAny(e.topReal) || overlapsAny(k.startPath) {
				matchedAny = true
				if e.topReal != "" {
					matchedTops[e.topReal] = true
				}
				m.candGen[k]++
				delete(m.cache, k)
			}
		}
		for ck := range m.checkoutCache {
			if ck.host != h {
				continue
			}
			if overlapsAny(ck.topReal) {
				matchedAny = true
				matchedTops[ck.topReal] = true
			}
		}
		// Cascade to enclosing parent checkouts (e.g., submodule change dirties
		// parent repo) and any sibling candidates referencing invalidated tops.
		if len(matchedTops) > 0 {
			for ck := range m.checkoutCache {
				if ck.host != h {
					continue
				}
				for sub := range matchedTops {
					if wsPathContained(sub, ck.topReal) || wsPathContained(ck.topReal, sub) {
						matchedTops[ck.topReal] = true
						break
					}
				}
			}
			for top := range matchedTops {
				ck := wsGitCheckoutKey{host: h, topReal: top}
				m.checkoutGen[ck]++
				delete(m.checkoutCache, ck)
			}
			for k, e := range m.cache {
				if k.host == h && e.topReal != "" && matchedTops[e.topReal] {
					m.candGen[k]++
					delete(m.cache, k)
				}
			}
		}
	}

	if !matchedAny {
		m.invalidateHostLocked(h)
	}
	delete(m.hostBackoff, h)

	sum := m.buildSummaryLocked(m.panes, now)
	if m.enrichOn {
		jobs := m.collectProbeJobsLocked(now)
		m.enqueueJobsLocked(jobs)
		m.pumpWorkersLocked()
	}
	snap, cb, published := m.commitPublishLocked(m.panes, sum, false)
	m.mu.Unlock()

	if published {
		m.deliverPublish(snap, cb)
	}
}

func (m *wsGitManager) hasHostCacheLocked(host string) bool {
	for k := range m.cache {
		if k.host == host {
			return true
		}
	}
	for ck := range m.checkoutCache {
		if ck.host == host {
			return true
		}
	}
	return false
}

func (m *wsGitManager) invalidateHostLocked(host string) {
	m.hostGen[host]++
	for k := range m.cache {
		if k.host == host {
			delete(m.cache, k)
		}
	}
	for ck := range m.checkoutCache {
		if ck.host == host {
			delete(m.checkoutCache, ck)
		}
	}
	for k, cancel := range m.inflightCancel {
		if k.host == host {
			cancel()
		}
	}
}

func (m *wsGitManager) activeCandidateSetLocked(panes []herdr.Pane) map[wsGitCandKey]bool {
	byWS, keys := m.deriveWorkspaceCandidatesLocked(panes)
	active := make(map[wsGitCandKey]bool)
	for _, gk := range keys {
		if !m.hostReady[gk.host] {
			continue
		}
		for _, ck := range byWS[gk].cands {
			active[ck] = true
		}
	}
	return active
}

func (m *wsGitManager) cancelStaleInflightLocked(rootsByHost map[string][]string, activeCands map[wsGitCandKey]bool) {
	for k, cancel := range m.inflightCancel {
		fp := rootsFingerprint(rootsByHost[k.host])
		if !m.hostReady[k.host] || !activeCands[k] || m.inflightHostGen[k] != m.hostGen[k.host] || m.inflightRootsFP[k] != fp {
			cancel()
		}
	}
}

func (m *wsGitManager) pruneQueueLocked(rootsByHost map[string][]string, activeCands map[wsGitCandKey]bool) {
	if len(m.queue) == 0 {
		return
	}
	kept := m.queue[:0]
	for _, job := range m.queue {
		if !m.hostReady[job.key.host] || !activeCands[job.key] || len(rootsByHost[job.key.host]) == 0 {
			delete(m.queuedCand, job.key)
			continue
		}
		kept = append(kept, job)
	}
	m.queue = kept
}

func (m *wsGitManager) pruneCacheLocked(now time.Time, rootsByHost map[string][]string, activeCands map[wsGitCandKey]bool) {
	for k, e := range m.cache {
		fp := rootsFingerprint(rootsByHost[k.host])
		departed := !activeCands[k] && !m.inflightCand[k] && !m.queuedCand[k]
		if !m.hostReady[k.host] || e.hostGen != m.hostGen[k.host] || e.rootsFP != fp || now.Sub(e.checkedAt) >= m.hardTTL || departed {
			delete(m.cache, k)
		}
	}
	referencedTops := make(map[wsGitCheckoutKey]bool, len(m.cache)+len(m.inflightCheckout))
	for k, e := range m.cache {
		if e.topReal != "" {
			referencedTops[wsGitCheckoutKey{host: k.host, topReal: e.topReal}] = true
		}
	}
	for ck := range m.inflightCheckout {
		referencedTops[ck] = true
	}
	for _, job := range m.queue {
		if job.knownTop != "" {
			referencedTops[wsGitCheckoutKey{host: job.key.host, topReal: job.knownTop}] = true
		}
	}
	for ck, ce := range m.checkoutCache {
		fp := rootsFingerprint(rootsByHost[ck.host])
		if !m.hostReady[ck.host] || ce.hostGen != m.hostGen[ck.host] || ce.rootsFP != fp || now.Sub(ce.checkedAt) >= m.hardTTL || !referencedTops[ck] {
			delete(m.checkoutCache, ck)
		}
	}
	// Reclaim generation entries only when neither cached, active, queued, nor in-flight.
	for k := range m.candGen {
		if m.cache[k] == nil && !activeCands[k] && !m.inflightCand[k] && !m.queuedCand[k] {
			delete(m.candGen, k)
		}
	}
	for ck := range m.checkoutGen {
		if m.checkoutCache[ck] == nil && !referencedTops[ck] && !m.inflightCheckout[ck] {
			delete(m.checkoutGen, ck)
		}
	}
}

type wsGroupKey struct {
	host string
	wsID string
}

type wsCandidates struct {
	cands      []wsGitCandKey
	unresolved bool
}

func (m *wsGitManager) deriveWorkspaceCandidatesLocked(panes []herdr.Pane) (map[wsGroupKey]wsCandidates, []wsGroupKey) {
	groups := make(map[wsGroupKey][]herdr.Pane)
	for _, p := range panes {
		if p.Stale {
			continue
		}
		h := hostLabel(p.Host)
		wsID := p.WorkspaceID
		if wsID == "" {
			wsID = "default"
		}
		gk := wsGroupKey{host: h, wsID: wsID}
		groups[gk] = append(groups[gk], p)
	}
	keys := make([]wsGroupKey, 0, len(groups))
	for gk := range groups {
		keys = append(keys, gk)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].host != keys[j].host {
			return keys[i].host < keys[j].host
		}
		return keys[i].wsID < keys[j].wsID
	})

	out := make(map[wsGroupKey]wsCandidates, len(groups))
	for _, gk := range keys {
		ps := groups[gk]
		if !m.hostReady[gk.host] {
			out[gk] = wsCandidates{unresolved: true}
			continue
		}
		if bmap := m.bindings[gk.host]; bmap != nil {
			if b, ok := bmap[gk.wsID]; ok && b.hasWorktree {
				if b.checkoutPath == "" {
					out[gk] = wsCandidates{unresolved: true}
				} else {
					out[gk] = wsCandidates{
						cands: []wsGitCandKey{{host: gk.host, startPath: b.checkoutPath, bound: true}},
					}
				}
				continue
			}
		}
		seenCwd := make(map[string]bool, len(ps))
		var wc wsCandidates
		for _, p := range ps {
			cwd := strings.TrimSpace(p.Cwd)
			if cwd == "" {
				wc.unresolved = true
				continue
			}
			if !seenCwd[cwd] {
				seenCwd[cwd] = true
				wc.cands = append(wc.cands, wsGitCandKey{host: gk.host, startPath: cwd, bound: false})
			}
		}
		if len(wc.cands) == 0 {
			wc.unresolved = true
		}
		out[gk] = wc
	}
	return out, keys
}

func (m *wsGitManager) lookupCandidateStateLocked(k wsGitCandKey, fp string, now time.Time) (state string, needProbe bool, knownTop string) {
	e, ok := m.cache[k]
	if !ok || e.hostGen != m.hostGen[k.host] || e.candGen != m.candGen[k] || e.rootsFP != fp || now.Sub(e.checkedAt) >= m.hardTTL {
		return wsGitStateUnknown, true, ""
	}
	age := now.Sub(e.checkedAt)
	if e.topReal != "" {
		ck := wsGitCheckoutKey{host: k.host, topReal: e.topReal}
		if ce, cok := m.checkoutCache[ck]; cok && ce.hostGen == m.hostGen[k.host] && ce.coGen == m.checkoutGen[ck] && ce.rootsFP == fp && now.Sub(ce.checkedAt) < m.hardTTL {
			coAge := now.Sub(ce.checkedAt)
			need := age >= m.softTTL || coAge >= m.softTTL
			return ce.state, need, e.topReal
		}
		return wsGitStateUnknown, true, e.topReal
	}
	return e.state, age >= m.softTTL, ""
}

func (m *wsGitManager) collectProbeJobsLocked(now time.Time) []wsGitProbeJob {
	rootsByHost := freshRootsByHost(m.panes)
	byWS, keys := m.deriveWorkspaceCandidatesLocked(m.panes)
	seenCand := make(map[wsGitCandKey]bool)
	seenTop := make(map[wsGitCheckoutKey]bool)
	var jobs []wsGitProbeJob

	for _, gk := range keys {
		if !m.hostReady[gk.host] {
			continue
		}
		if until, ok := m.hostBackoff[gk.host]; ok && now.Before(until) {
			continue
		}
		roots := rootsByHost[gk.host]
		if len(roots) == 0 {
			continue
		}
		fp := rootsFingerprint(roots)
		for _, ck := range byWS[gk].cands {
			if seenCand[ck] {
				continue
			}
			seenCand[ck] = true
			_, need, knownTop := m.lookupCandidateStateLocked(ck, fp, now)
			if !need {
				continue
			}
			if m.inflightCand[ck] || m.queuedCand[ck] {
				continue
			}
			if knownTop != "" {
				coKey := wsGitCheckoutKey{host: ck.host, topReal: knownTop}
				if seenTop[coKey] || m.inflightCheckout[coKey] {
					continue
				}
				seenTop[coKey] = true
			}
			var coGen uint64
			if knownTop != "" {
				coGen = m.checkoutGen[wsGitCheckoutKey{host: ck.host, topReal: knownTop}]
			}
			jobs = append(jobs, wsGitProbeJob{
				key:        ck,
				freshRoots: append([]string(nil), roots...),
				rootsFP:    fp,
				hostGen:    m.hostGen[ck.host],
				candGen:    m.candGen[ck],
				coGen:      coGen,
				knownTop:   knownTop,
			})
		}
	}
	return jobs
}

func (m *wsGitManager) enqueueJobsLocked(jobs []wsGitProbeJob) {
	for _, job := range jobs {
		if len(m.queue) >= wsGitMaxQueueSize {
			break
		}
		if m.inflightCand[job.key] || m.queuedCand[job.key] {
			continue
		}
		m.queuedCand[job.key] = true
		m.queue = append(m.queue, job)
	}
}

func (m *wsGitManager) hostConcurrencyLimit(host string) int {
	if localHost(host) {
		return wsGitMaxLocalConcurrent
	}
	return wsGitMaxRemoteConcurrent
}

func (m *wsGitManager) pumpWorkersLocked() {
	if !m.enrichOn || m.probeFn == nil {
		return
	}
	if m.runCtx == nil || m.runCtx.Err() != nil {
		return
	}
	now := m.now()
	rootsByHost := freshRootsByHost(m.panes)
	activeCands := m.activeCandidateSetLocked(m.panes)

	i := 0
	for i < len(m.queue) && m.activeGlobal < wsGitMaxGlobalConcurrent {
		job := m.queue[i]
		// Re-validate queued job against live host coverage, backoff, active
		// candidates, and current authorized roots before starting any probe.
		roots := rootsByHost[job.key.host]
		if !m.hostReady[job.key.host] ||
			(m.hostBackoff[job.key.host].After(now)) ||
			!activeCands[job.key] ||
			len(roots) == 0 {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			delete(m.queuedCand, job.key)
			continue
		}
		fp := rootsFingerprint(roots)
		_, need, knownTop := m.lookupCandidateStateLocked(job.key, fp, now)
		if !need {
			m.queue = append(m.queue[:i], m.queue[i+1:]...)
			delete(m.queuedCand, job.key)
			continue
		}
		if m.activeByHost[job.key.host] >= m.hostConcurrencyLimit(job.key.host) {
			i++
			continue
		}
		if knownTop != "" && m.inflightCheckout[wsGitCheckoutKey{host: job.key.host, topReal: knownTop}] {
			i++
			continue
		}
		// Refresh job authorization snapshot from live state right before launch.
		job.freshRoots = append([]string(nil), roots...)
		job.rootsFP = fp
		job.hostGen = m.hostGen[job.key.host]
		job.candGen = m.candGen[job.key]
		job.knownTop = knownTop
		if knownTop != "" {
			job.coGen = m.checkoutGen[wsGitCheckoutKey{host: job.key.host, topReal: knownTop}]
		} else {
			job.coGen = 0
		}

		// Pop job i.
		m.queue = append(m.queue[:i], m.queue[i+1:]...)
		delete(m.queuedCand, job.key)
		m.inflightCand[job.key] = true
		if job.knownTop != "" {
			m.inflightCheckout[wsGitCheckoutKey{host: job.key.host, topReal: job.knownTop}] = true
		}
		m.activeGlobal++
		m.activeByHost[job.key.host]++
		jobCtx, jobCancel := context.WithCancel(m.runCtx)
		m.inflightCancel[job.key] = jobCancel
		m.inflightRootsFP[job.key] = fp
		m.inflightHostGen[job.key] = job.hostGen
		probe := m.probeFn
		go m.runProbeWorker(jobCtx, jobCancel, probe, job)
	}
}

func (m *wsGitManager) runProbeWorker(ctx context.Context, cancel context.CancelFunc, probe wsGitProbeFunc, job wsGitProbeJob) {
	defer cancel()
	outcome := probe(ctx, job.key.host, job.key.startPath, job.key.bound, job.freshRoots)

	m.mu.Lock()
	delete(m.inflightCand, job.key)
	delete(m.inflightCancel, job.key)
	delete(m.inflightRootsFP, job.key)
	delete(m.inflightHostGen, job.key)
	if job.knownTop != "" {
		delete(m.inflightCheckout, wsGitCheckoutKey{host: job.key.host, topReal: job.knownTop})
	}
	m.activeGlobal--
	m.activeByHost[job.key.host]--
	if m.activeByHost[job.key.host] <= 0 {
		delete(m.activeByHost, job.key.host)
	}

	now := m.now()
	rootsByHost := freshRootsByHost(m.panes)
	curFP := rootsFingerprint(rootsByHost[job.key.host])
	activeCands := m.activeCandidateSetLocked(m.panes)

	// Discard stale or canceled results if the job context was canceled, the
	// candidate left the live pane set, host lost readiness, or generations/roots changed.
	stillValid := ctx.Err() == nil &&
		activeCands[job.key] &&
		m.hostReady[job.key.host] &&
		job.hostGen == m.hostGen[job.key.host] &&
		job.candGen == m.candGen[job.key] &&
		job.rootsFP == curFP

	if stillValid && outcome.topReal != "" {
		ck := wsGitCheckoutKey{host: job.key.host, topReal: outcome.topReal}
		if job.knownTop == outcome.topReal && job.coGen != m.checkoutGen[ck] {
			stillValid = false
		}
	}

	if stillValid {
		switch outcome.state {
		case wsGitStateDirty, wsGitStateClean:
			ck := wsGitCheckoutKey{host: job.key.host, topReal: outcome.topReal}
			m.cache[job.key] = &wsGitCacheEntry{
				state:     outcome.state,
				topReal:   outcome.topReal,
				rootsFP:   curFP,
				checkedAt: now,
				hostGen:   job.hostGen,
				candGen:   job.candGen,
			}
			if outcome.topReal != "" {
				coGen := m.checkoutGen[ck]
				m.checkoutCache[ck] = &wsGitCheckoutEntry{
					state:     outcome.state,
					rootsFP:   curFP,
					checkedAt: now,
					hostGen:   job.hostGen,
					coGen:     coGen,
				}
			}
			delete(m.hostBackoff, job.key.host)
		case wsGitStateNonGit:
			m.cache[job.key] = &wsGitCacheEntry{
				state:     wsGitStateNonGit,
				rootsFP:   curFP,
				checkedAt: now,
				hostGen:   job.hostGen,
				candGen:   job.candGen,
			}
			delete(m.hostBackoff, job.key.host)
		default:
			// Unknown/failure: immediately revoke old value so a failed probe
			// never extends an earlier dirty/clean entry.
			delete(m.cache, job.key)
			if job.knownTop != "" {
				delete(m.checkoutCache, wsGitCheckoutKey{host: job.key.host, topReal: job.knownTop})
			}
			if !localHost(job.key.host) && m.failBackoff > 0 {
				m.hostBackoff[job.key.host] = now.Add(m.failBackoff)
			}
		}
	}

	if !stillValid && m.enrichOn && activeCands[job.key] {
		m.enqueueJobsLocked(m.collectProbeJobsLocked(now))
	}

	sum := m.buildSummaryLocked(m.panes, now)
	m.pumpWorkersLocked()
	snap, cb, published := m.commitPublishLocked(m.panes, sum, false)
	m.mu.Unlock()

	if published {
		m.deliverPublish(snap, cb)
	}
}

func (m *wsGitManager) buildSummaryLocked(panes []herdr.Pane, now time.Time) *protocol.WorkspaceGitSummary {
	hosts := make([]protocol.WorkspaceGitHostCoverage, 0, len(m.hosts))
	for _, h := range m.hosts {
		cov := wsGitStateUnknown
		if m.hostReady[h] {
			cov = "ready"
		}
		hosts = append(hosts, protocol.WorkspaceGitHostCoverage{Host: h, Coverage: cov})
	}

	rootsByHost := freshRootsByHost(panes)
	byWS, keys := m.deriveWorkspaceCandidatesLocked(panes)
	workspaces := make([]protocol.WorkspaceGitEntry, 0, len(keys))
	for _, gk := range keys {
		state := wsGitStateUnknown
		if m.hostReady[gk.host] {
			wc := byWS[gk]
			fp := rootsFingerprint(rootsByHost[gk.host])
			hasDirty := false
			hasUnknown := wc.unresolved || len(wc.cands) == 0
			hasClean := false
			for _, ck := range wc.cands {
				st, _, _ := m.lookupCandidateStateLocked(ck, fp, now)
				switch st {
				case wsGitStateDirty:
					hasDirty = true
				case wsGitStateClean:
					hasClean = true
				case wsGitStateNonGit:
					// non_git stays clean unless mixed with dirty/unknown/clean
				default:
					hasUnknown = true
				}
			}
			switch {
			case hasDirty:
				state = wsGitStateDirty
			case hasUnknown:
				state = wsGitStateUnknown
			case hasClean:
				state = wsGitStateClean
			default:
				state = wsGitStateNonGit
			}
		}
		workspaces = append(workspaces, protocol.WorkspaceGitEntry{
			Host:        gk.host,
			WorkspaceID: gk.wsID,
			State:       state,
		})
	}

	return &protocol.WorkspaceGitSummary{
		Hosts:      hosts,
		Workspaces: workspaces,
	}
}

func wsGitSummaryEqual(a, b *protocol.WorkspaceGitSummary) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	if len(a.Hosts) != len(b.Hosts) || len(a.Workspaces) != len(b.Workspaces) {
		return false
	}
	for i := range a.Hosts {
		if a.Hosts[i] != b.Hosts[i] {
			return false
		}
	}
	for i := range a.Workspaces {
		if a.Workspaces[i] != b.Workspaces[i] {
			return false
		}
	}
	return true
}

func cloneWSGitSummary(s *protocol.WorkspaceGitSummary) *protocol.WorkspaceGitSummary {
	if s == nil {
		return nil
	}
	hosts := make([]protocol.WorkspaceGitHostCoverage, len(s.Hosts))
	copy(hosts, s.Hosts)
	workspaces := make([]protocol.WorkspaceGitEntry, len(s.Workspaces))
	copy(workspaces, s.Workspaces)
	return &protocol.WorkspaceGitSummary{
		Rev:        s.Rev,
		Hosts:      hosts,
		Workspaces: workspaces,
	}
}

// commitPublishLocked atomically allocates the next monotonic revision and
// commits the published snapshot while m.mu is still held, eliminating publish
// ordering inversions where an older snapshot could otherwise obtain a higher rev.
func (m *wsGitManager) commitPublishLocked(panes []herdr.Pane, summary *protocol.WorkspaceGitSummary, panesDirty bool) (protocol.AgentsSnapshot, func(protocol.AgentsSnapshot), bool) {
	m.pubMu.Lock()
	defer m.pubMu.Unlock()
	sChanged := !m.pubHasSum || !wsGitSummaryEqual(m.pubSum, summary)
	if !panesDirty && !sChanged {
		return protocol.AgentsSnapshot{}, nil, false
	}
	m.pubRev++
	rev := m.pubRev
	nextSum := cloneWSGitSummary(summary)
	if nextSum != nil {
		nextSum.Rev = rev
	}
	m.pubPanes = append([]herdr.Pane(nil), panes...)
	m.pubSum = nextSum
	m.pubHasSum = true
	snap := protocol.AgentsSnapshot{
		Type:         "agents",
		Agents:       toAny(m.pubPanes),
		WorkspaceGit: cloneWSGitSummary(nextSum),
	}
	return snap, m.onPublish, true
}

func (m *wsGitManager) deliverPublish(snap protocol.AgentsSnapshot, cb func(protocol.AgentsSnapshot)) {
	if cb == nil {
		return
	}
	m.pubSendMu.Lock()
	defer m.pubSendMu.Unlock()
	if snap.WorkspaceGit != nil {
		if snap.WorkspaceGit.Rev <= m.lastSentRev {
			return
		}
		m.lastSentRev = snap.WorkspaceGit.Rev
	}
	cb(snap)
}

func (m *wsGitManager) currentSnapshot() protocol.AgentsSnapshot {
	m.pubMu.RLock()
	defer m.pubMu.RUnlock()
	return protocol.AgentsSnapshot{
		Type:         "agents",
		Agents:       toAny(m.pubPanes),
		WorkspaceGit: cloneWSGitSummary(m.pubSum),
	}
}
