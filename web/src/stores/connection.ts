import { defineStore } from 'pinia';
import { ref, computed, watch } from 'vue';
import { ws } from '../api/ws';
import { useTodoStore } from './todo';
import { useRelaysStore } from './relays';
import { normalizeRelayScope, useCoreSessionsStore } from './coreSessions';
import type { ServerMessage, Pane, TodoBinding, WorkspaceGitSummary, SpaceRef } from '../api/types';
import { safeStorage } from '../utils/storage';
import { applyServerMessage, noteDisconnect, syncApprovalNotes } from './sendAck';
import { notePendingDisconnect } from './pendingOps';
import { extractRelayCredentials, sessionTokenFor, saveSessionToken } from '../utils/relay';
import { normalizeAgentName } from '../utils/agentName';

export const useConnectionStore = defineStore('connection', () => {
  const status = ref<'disconnected' | 'connecting' | 'connected'>('disconnected');
  const features = ref<string[]>([]);
  const hasLiveHello = ref(false);
  const bootId = ref('');
  const serverVersion = ref('');
  // True once the first WS hello has been received — gates the main UI
  // to avoid a flash of the empty agent list before data arrives.
  const booted = ref(false);
  // Safety timeout so a missing hello (server bug, slow relay, auth
  // failure after upgrade) doesn't permanently trap the user behind the
  // boot splash. If hello doesn't arrive within 5s, reveal the main UI
  // so the relay switch and settings remain accessible for self-recovery.
  let bootTimer: ReturnType<typeof setTimeout> | null = null;
  const bootTimedOut = ref(false);
  // Default: derive same-origin /ws from current page (works with tunnel + embed)
  const defaultUrl = (() => {
    const proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    return `${proto}//${location.host}/ws`;
  })();
  const storedUrl = safeStorage.getItem('herdrem_url');
  const storedCreds = storedUrl ? extractRelayCredentials(storedUrl) : { url: '', token: '' };
  if (storedCreds.url && storedCreds.url !== storedUrl) {
    safeStorage.setItem('herdrem_url', storedCreds.url);
  }
  const url = ref(storedCreds.url || defaultUrl);
  // Legacy localStorage token keys are scrubbed — relay tokens live in
  // sessionStorage (survives reload incl. server restarts, dies with the
  // tab) and same-origin reconnects prefer the HttpOnly session cookie.
  safeStorage.removeItem('herdrem_token');
  const token = ref(storedCreds.token || sessionTokenFor(url.value));

  let unsubStatus: (() => void) | null = null;
  // Bumped per connect/disconnect so a stale async auth probe cannot apply
  // its verdict to a newer connection attempt.
  let connectSeq = 0;

  function hasFeature(f: string): boolean {
    return features.value.includes(f);
  }

  function sessionHttpBase(): string | null {
    try {
      const httpBase = url.value.replace(/^ws/i, 'http').replace(/\/ws$/i, '');
      if (new URL(httpBase).origin !== window.location.origin) return null;
      return httpBase;
    } catch {
      return null;
    }
  }

  function mintSessionCookie() {
    if (typeof window === 'undefined' || !token.value) return;
    const httpBase = sessionHttpBase();
    if (!httpBase) return;
    const seq = connectSeq;
    // Bearer header keeps the relay token out of the URL (history/logs);
    // the cookie the server sets carries an opaque session id, not the token.
    void fetch(`${httpBase}/session-auth`, {
      credentials: 'include',
      headers: { Authorization: `Bearer ${token.value}` },
    }).then((res) => {
      if (seq !== connectSeq) return;
      // A 401 means the token itself was rejected — fail fast to the auth
      // prompt instead of letting the WS retry loop cycle under the splash.
      // 2xx only sets the cookie; nothing local needs to record that.
      if (res.status === 401 || res.status === 429) failBootToAuth(seq, res.status === 401);
    }).catch(() => {
      /* ignore mint failures; the WS subprotocol still authenticates */
    });
  }

  // failBootToAuth converts a same-origin 401 during connect into the token
  // prompt: flag the boot as timed out (App.vue's watcher re-probes
  // /session-auth for the local-relay case) and stop the WS retry loop —
  // retrying a rejected credential only flickers the splash.
  // On first boot, booted stays false while that re-probe lands.
  function failBootToAuth(seq: number, invalidToken: boolean) {
    if (seq !== connectSeq) return;
    // A rejected token must not be replayed on the next reload.
    if (invalidToken) {
      useRelaysStore().forgetToken(url.value);
      token.value = '';
    }
    bootTimedOut.value = true;
    disconnect();
  }

  // probeSessionAuth rides alongside a tokenless same-origin connect — the
  // WS dial then relies on the HttpOnly session cookie, and a 401 means the
  // cookie is dead (expired, revoked, or signed under a rotated token).
  // Failing fast here turns a ~5s splash/retry oscillation into a single
  // splash → token-prompt transition.
  function probeSessionAuth(seq: number) {
    const httpBase = sessionHttpBase();
    if (!httpBase) return;
    void fetch(`${httpBase}/session-auth`, { credentials: 'include' })
      .then((res) => {
        if (res.status === 401 || res.status === 429) failBootToAuth(seq, res.status === 401);
      })
      .catch(() => {
        /* relay unreachable — the WS retry loop keeps trying */
      });
  }

  // slideTimer re-mints the session cookie while the WS stays connected.
  // The signed server cookie has a fixed expiry (no server-side slide), so
  // each mint rolls a fresh sessionTTL window. Connect-time renewal is
  // already handled by mintSessionCookie / probeSessionAuth in connect();
  // this interval timer renews long-running active connections.
  let slideTimer: ReturnType<typeof setInterval> | null = null;

  function slideSession() {
    const httpBase = sessionHttpBase();
    if (!httpBase || status.value !== 'connected') return;
    // A 2xx rolls the cookie. A 401 only matters on the next reload, which
    // probes /session-auth itself. The live WS stays open either way.
    void fetch(`${httpBase}/session-auth`, { credentials: 'include' }).catch(() => {
      /* retry on the next interval, or the next connect */
    });
  }

  function startSessionSlide() {
    // Same-origin only — a remote relay never carries the session cookie.
    if (slideTimer || typeof window === 'undefined' || !sessionHttpBase()) return;
    slideTimer = setInterval(slideSession, 30 * 60 * 1000); // comfortably under the signed sessionTTL
  }

  function stopSessionSlide() {
    if (slideTimer) {
      clearInterval(slideTimer);
      slideTimer = null;
    }
  }

  // Re-auth mints a fresh server-side session; revoke the previous one so a
  // stolen/rotated cookie stops working immediately.
  function revokeSessionCookie(): Promise<void> {
    const httpBase = typeof window === 'undefined' ? null : sessionHttpBase();
    if (!httpBase) return Promise.resolve();
    return fetch(`${httpBase}/session-logout`, { method: 'POST', credentials: 'include' })
      .then(() => undefined)
      .catch(() => {
        /* ignore revoke failures; the new session still mints */
      });
  }

  function logout(): Promise<void> {
    useRelaysStore().forgetToken(url.value);
    token.value = '';
    useAgentsStore().clearScopeCache(url.value);
    useCoreSessionsStore().clearScopeCache(url.value);
    disconnect();
    return revokeSessionCookie();
  }

  function persistRelayUrl(raw: string): string {
    const creds = extractRelayCredentials(raw);
    const clean = creds.url || raw;
    url.value = clean;
    safeStorage.setItem('herdrem_url', clean);
    return creds.token;
  }

  function prepareAuth(targetUrl: string) {
    const fromQuery = persistRelayUrl(targetUrl);
    token.value = fromQuery;
    if (bootTimer) {
      clearTimeout(bootTimer);
      bootTimer = null;
    }
    bootTimedOut.value = false;
    disconnect();
  }

  function connect(targetUrl?: string, targetToken?: string) {
    const mySeq = ++connectSeq;
    let fromQuery = '';
    if (targetUrl) {
      fromQuery = persistRelayUrl(targetUrl);
    }

    if (targetToken === undefined && fromQuery) token.value = fromQuery;
    if (targetToken !== undefined) {
      token.value = targetToken;
      safeStorage.removeItem('herdrem_token');
    }
    if (targetToken) {
      // Explicit re-auth: drop the previous session server-side before
      // minting, so the old cookie cannot linger as a live credential.
      // (Tokenless connects must NOT revoke — the session cookie is the
      // credential the WS dial is about to rely on.)
      void revokeSessionCookie().then(mintSessionCookie);
    } else {
      // Tokenless dial: a session-stored token for this relay (survives
      // reload incl. server restarts) beats the cookie path entirely.
      if (!token.value) token.value = sessionTokenFor(url.value);
      mintSessionCookie();
      // Still tokenless = the WS relies on the session cookie; probe it in
      // parallel so a dead session fails fast instead of cycling retries.
      // (A token lifted from the URL query counts as a credential — the
      // mintSessionCookie fetch above already carries it as Bearer.)
      if (!token.value) probeSessionAuth(mySeq);
    }
    if (token.value) saveSessionToken(url.value, token.value);
    // Scope agent and core session stores to this relay, hydrating any
    // locally cached list for offline/weak-network browsing while clearing
    // connection-ephemeral state (git dirty summary, approvals, pending ops).
    const agents = useAgentsStore();
    agents.setRelayScope(url.value);
    syncApprovalNotes([]);
    useCoreSessionsStore().setRelayScope(url.value);
    features.value = [];
    hasLiveHello.value = false;
    bootId.value = '';
    if (unsubStatus) unsubStatus();
    // Arm the boot timeout so a missing hello doesn't permanently
    // trap the user behind the boot splash.
    if (bootTimer) clearTimeout(bootTimer);
    bootTimedOut.value = false;
    bootTimer = setTimeout(() => {
      bootTimer = null;
      booted.value = true;
      bootTimedOut.value = true;
      // No hello yet is not an auth verdict. A dead session is a 401 from
      // /session-auth; a timeout is often just the network.
    }, 5000);
    ws.connect(url.value, token.value);
    unsubStatus = ws.onStatus((s) => {
      if (mySeq !== connectSeq) return;
      status.value = s as typeof status.value;
      if (s === 'connected') startSessionSlide();
      else stopSessionSlide();
      if (s === 'disconnected') {
        bootId.value = '';
        features.value = [];
        hasLiveHello.value = false;
        useAgentsStore().noteDisconnect();
        noteDisconnect();
        notePendingDisconnect();
        useCoreSessionsStore().noteDisconnect();
      }
    });
  }

  function disconnect() {
    connectSeq++; // invalidate in-flight auth probes from prior connects
    stopSessionSlide();
    features.value = [];
    hasLiveHello.value = false;
    bootId.value = '';
    useAgentsStore().resetConnectionState();
    useCoreSessionsStore().reset();
    ws.disconnect();
  }

  function setHello(version: string, feats: string[], boot = '') {
    if (bootTimer) {
      clearTimeout(bootTimer);
      bootTimer = null;
    }
    const nextFeats = feats || [];
    serverVersion.value = version;
    features.value = nextFeats;
    hasLiveHello.value = true;
    bootId.value = boot || '';
    booted.value = true;
    bootTimedOut.value = false;
    const core = useCoreSessionsStore();
    core.noteHello();
    const hasCore = nextFeats.includes('core-sessions');
    const hasTUI = !hasCore || nextFeats.includes('agents');
    if (!hasCore) {
      core.clearScopeCache(url.value);
      if (core.sessions.length > 0 || core.spaces.length > 0) {
        core.reset();
      }
    }
    if (!hasTUI) {
      const agents = useAgentsStore();
      agents.clearScopeCache(url.value);
      if (agents.agents.length > 0) {
        agents.resetConnectionState();
      }
    }
  }

  return {
    status,
    features,
    hasLiveHello,
    serverVersion,
    booted,
    bootTimedOut,
    url,
    token,
    connect,
    disconnect,
    logout,
    prepareAuth,
    hasFeature,
    setHello,
    bootId,
  };
});

function parseWorkspaceGitSummary(raw: unknown): WorkspaceGitSummary | null {
  if (!raw || typeof raw !== 'object') return null;
  const obj = raw as Record<string, unknown>;
  if (typeof obj.rev !== 'number' || !Number.isInteger(obj.rev) || obj.rev <= 0) return null;
  if (!Array.isArray(obj.hosts) || !Array.isArray(obj.workspaces)) return null;
  const hosts: WorkspaceGitSummary['hosts'] = [];
  for (const h of obj.hosts) {
    if (!h || typeof h !== 'object') return null;
    const hr = h as Record<string, unknown>;
    if (typeof hr.host !== 'string' || !hr.host) return null;
    if (hr.coverage !== 'ready' && hr.coverage !== 'unknown') return null;
    hosts.push({ host: hr.host, coverage: hr.coverage });
  }
  const workspaces: WorkspaceGitSummary['workspaces'] = [];
  for (const w of obj.workspaces) {
    if (!w || typeof w !== 'object') return null;
    const wr = w as Record<string, unknown>;
    if (typeof wr.host !== 'string' || typeof wr.workspace_id !== 'string' || typeof wr.state !== 'string') return null;
    workspaces.push({
      host: wr.host || 'local',
      workspace_id: wr.workspace_id || 'default',
      state:
        wr.state === 'dirty' || wr.state === 'clean' || wr.state === 'non_git' || wr.state === 'unknown'
          ? wr.state
          : 'unknown',
    });
  }
  return { rev: obj.rev, hosts, workspaces };
}

export interface UncommittedSummary {
  dirtyKeys: Set<string>;
  count: number;
  complete: boolean;
  canEnable: boolean;
  mode: 'exact' | 'partial' | 'unavailable';
  display: string;
}

const AGENTS_CACHE_KEY = 'herdrem_agents_cache';
const MAX_AGENT_CACHE_RELAYS = 10;

interface AgentsListCacheEntry {
  panes: Pane[];
  ts: number;
}

function sanitizePaneForCache(p: Pane): Pane {
  const {
    prompt: _prompt,
    options: _options,
    option_labels: _labels,
    prompt_id: _promptId,
    valid_paths: _validPaths,
    stale: _stale,
    ...rest
  } = p;
  return rest;
}

function loadAgentsCacheMap(): Record<string, AgentsListCacheEntry> {
  try {
    const raw = safeStorage.getItem(AGENTS_CACHE_KEY);
    if (!raw) return {};
    const parsed = JSON.parse(raw) as Record<string, AgentsListCacheEntry>;
    return parsed && typeof parsed === 'object' ? parsed : {};
  } catch {
    return {};
  }
}

function writeAgentsCacheMap(map: Record<string, AgentsListCacheEntry>) {
  try {
    const entries = Object.entries(map)
      .sort((a, b) => (b[1]?.ts || 0) - (a[1]?.ts || 0))
      .slice(0, MAX_AGENT_CACHE_RELAYS);
    if (entries.length === 0) {
      safeStorage.removeItem(AGENTS_CACHE_KEY);
      return;
    }
    safeStorage.setItem(AGENTS_CACHE_KEY, JSON.stringify(Object.fromEntries(entries)));
  } catch {
    /* ignore quota errors */
  }
}

function loadAgentsCacheEntry(scope: string): Pane[] | null {
  const ent = loadAgentsCacheMap()[scope];
  if (!ent || !Array.isArray(ent.panes)) return null;
  return ent.panes;
}

function saveAgentsCacheEntry(scope: string, list: Pane[]) {
  const map = loadAgentsCacheMap();
  if (list.length === 0) {
    if (scope in map) {
      delete map[scope];
      writeAgentsCacheMap(map);
    }
    return;
  }
  map[scope] = {
    panes: list.map(sanitizePaneForCache),
    ts: Date.now(),
  };
  writeAgentsCacheMap(map);
}

function removeAgentsCacheEntry(scope: string) {
  const map = loadAgentsCacheMap();
  if (scope in map) {
    delete map[scope];
    writeAgentsCacheMap(map);
  }
}

export const useAgentsStore = defineStore('agents', () => {
  const relayScope = ref('default');
  const agents = ref<Pane[]>([]);
  const hasSnapshot = ref(false);
  const workspaceGit = ref<WorkspaceGitSummary | null>(null);
  const workspaceGitRev = ref(0);
  const kindFilter = ref<'all' | 'agent' | 'shell'>(
    (safeStorage.getItem('herdrem_kind_filter') as 'all' | 'agent' | 'shell') || 'all',
  );
  const statusFilter = ref<Set<string>>(new Set());
  const typeFilter = ref<string>('all');
  const search = ref('');

  // Persist kindFilter
  watch(kindFilter, (v) => {
    safeStorage.setItem('herdrem_kind_filter', v);
  });

  // Cache the last serialized snapshot to skip redundant updates.
  // The backend polls every 3s and broadcasts even when nothing changed;
  // without this, every snapshot triggers computed re-evaluation + Vue re-render.
  let lastSnapshotKey = '';
  let lastWorkspaceGitKey = '';

  function setAgents(list: Pane[]) {
    // Serialize the whole pane object: a hand-picked field list silently drops
    // enrichment updates — e.g. a blocked snapshot may arrive before attachMenu
    // fills prompt/options/option_labels, and the follow-up snapshot would be
    // deduped away while status/last_active stay identical.
    const key = list.map((a) => JSON.stringify(a)).join('|');
    if (key === lastSnapshotKey) return;
    lastSnapshotKey = key;
    agents.value = list;
  }

  /** Atomically apply one authentic WS agents frame (panes + workspace_git). */
  function applyAgentsSnapshot(list: Pane[], rawSummary?: WorkspaceGitSummary) {
    const parsed = rawSummary === undefined ? null : parseWorkspaceGitSummary(rawSummary);
    if (parsed !== null && hasSnapshot.value && workspaceGitRev.value > 0 && parsed.rev <= workspaceGitRev.value) {
      return;
    }
    const panesKey = list.map((a) => JSON.stringify(a)).join('|');
    const gitKey = parsed ? JSON.stringify(parsed) : '';
    if (hasSnapshot.value && panesKey === lastSnapshotKey && gitKey === lastWorkspaceGitKey) {
      return;
    }
    lastSnapshotKey = panesKey;
    lastWorkspaceGitKey = gitKey;
    agents.value = list;
    workspaceGit.value = parsed;
    if (parsed !== null) {
      workspaceGitRev.value = parsed.rev;
    }
    hasSnapshot.value = true;
    saveAgentsCacheEntry(relayScope.value, list);
  }

  function clearEphemeralState() {
    lastSnapshotKey = '';
    lastWorkspaceGitKey = '';
    hasSnapshot.value = false;
    workspaceGit.value = null;
    workspaceGitRev.value = 0;
    if (statusFilter.value.has('uncommitted')) {
      const next = new Set(statusFilter.value);
      next.delete('uncommitted');
      statusFilter.value = next;
    }
  }

  /** Called on transient WS disconnect: clears connection-scoped snapshot and
   *  git dirty state while preserving the rendered list so cached terminals
   *  remain reachable offline and during reconnects. */
  function noteDisconnect() {
    clearEphemeralState();
  }

  /** Scope the agents store to a relay URL, hydrating any locally cached pane
   *  list for offline/weak-network browsing and dropping ephemeral state. */
  function setRelayScope(targetUrl: string) {
    const normalized = normalizeRelayScope(targetUrl);
    relayScope.value = normalized;
    clearEphemeralState();
    agents.value = loadAgentsCacheEntry(normalized) || [];
  }

  /** Clear in-memory list and connection-scoped snapshot state (explicit
   *  disconnect, auth failure, relay switch, or logout).
   *  Drops only 'uncommitted' from statusFilter; other filters remain intact. */
  function resetConnectionState() {
    agents.value = [];
    clearEphemeralState();
  }

  function clearScopeCache(targetUrl?: string) {
    removeAgentsCacheEntry(targetUrl ? normalizeRelayScope(targetUrl) : relayScope.value);
  }

  function clearAllCache() {
    safeStorage.removeItem(AGENTS_CACHE_KEY);
  }

  /** Reset the snapshot dedup key (call on WS reconnect to force next update through). */
  function resetSnapshotKey() {
    lastSnapshotKey = '';
    lastWorkspaceGitKey = '';
  }

  function buildUncommittedSummary(dirtyKeys: Set<string>, complete: boolean): UncommittedSummary {
    const count = dirtyKeys.size;
    if (complete) {
      return {
        dirtyKeys,
        count,
        complete: true,
        canEnable: true,
        mode: 'exact',
        display: String(count),
      };
    }
    if (count > 0) {
      return {
        dirtyKeys,
        count,
        complete: false,
        canEnable: true,
        mode: 'partial',
        display: `${count}+`,
      };
    }
    return {
      dirtyKeys,
      count: 0,
      complete: false,
      canEnable: false,
      mode: 'unavailable',
      display: '—',
    };
  }

  const uncommittedSummary = computed<UncommittedSummary>(() => {
    const conn = useConnectionStore();
    if (!conn.hasFeature('workspace-git-summary')) {
      return buildUncommittedSummary(new Set<string>(), false);
    }

    const hasCore = conn.hasFeature('core-sessions');
    const hasTUI = !hasCore || conn.hasFeature('agents');

    const tuiDirty = new Set<string>();
    let tuiComplete = false;
    if (hasTUI) {
      const summary = workspaceGit.value;
      if (hasSnapshot.value && summary) {
        const hostCov = new Map<string, 'ready' | 'unknown'>();
        for (const h of summary.hosts) {
          hostCov.set(h.host || 'local', h.coverage);
        }
        tuiComplete = summary.hosts.length > 0 && summary.hosts.every((h) => h.coverage === 'ready');

        const wsStateByKey = new Map<string, WorkspaceGitSummary['workspaces'][number]['state']>();
        for (const w of summary.workspaces) {
          wsStateByKey.set(spaceKey({ host: w.host || 'local', workspace_id: w.workspace_id || 'default' }), w.state);
        }

        const activeWorkspaces = new Map<string, string>(); // spaceKey -> host
        for (const a of agents.value) {
          if (a.stale) {
            tuiComplete = false;
            continue;
          }
          const ref = spaceRefOfPane(a);
          const k = spaceKey(ref);
          if (!activeWorkspaces.has(k)) activeWorkspaces.set(k, ref.host);
        }

        for (const [k, host] of activeWorkspaces) {
          if (hostCov.get(host) !== 'ready') {
            tuiComplete = false;
            continue;
          }
          const st = wsStateByKey.get(k);
          if (st === 'dirty') {
            tuiDirty.add(k);
          } else if (st !== 'clean' && st !== 'non_git') {
            tuiComplete = false;
          }
        }
      }
    }

    if (!hasCore) {
      return buildUncommittedSummary(tuiDirty, tuiComplete);
    }

    const coreSum = useCoreSessionsStore().uncommittedSummary;
    if (!hasTUI) {
      return coreSum;
    }

    const mergedDirty = new Set<string>(tuiDirty);
    for (const k of coreSum.dirtyKeys) {
      mergedDirty.add(k);
    }
    return buildUncommittedSummary(mergedDirty, tuiComplete && coreSum.complete);
  });

  /** distinct agent type names for the type filter dropdown */
  const agentTypes = computed(() => {
    const set = new Set<string>();
    for (const a of agents.value) {
      const name = agentTypeName(a);
      if (name) set.add(name);
    }
    return [...set].sort((x, y) => x.localeCompare(y));
  });

  /** reactive filtered list: kind AND status AND type AND search, sorted by last_active desc */
  const filtered = computed<Pane[]>(() => {
    const q = search.value.trim().toLowerCase();
    const sf = statusFilter.value;
    const dirtyKeys = uncommittedSummary.value.dirtyKeys;
    const list = agents.value.filter((a) => {
      if (kindFilter.value !== 'all' && paneKind(a) !== kindFilter.value) return false;
      if (sf.size > 0) {
        const b = bucket(a.status);
        const matchStatus = sf.has(b);
        const matchUncommitted = sf.has('uncommitted') && !a.stale && dirtyKeys.has(paneSpaceKey(a));
        if (!matchStatus && !matchUncommitted) return false;
      }
      if (typeFilter.value !== 'all' && agentTypeName(a) !== typeFilter.value) return false;
      if (q) {
        const hay = [
          a.project,
          displayAgent(a),
          a.pane_id,
          a.name,
          a.label,
          a.tab_label,
          a.host,
          a.workspace_label,
        ].map((s) => (s || '').toLowerCase());
        if (!hay.some((s) => s.includes(q))) return false;
      }
      return true;
    });
    // Blocked agents first (approval inbox), then last_active descending.
    // Shells never pin — they are tools, not approval targets.
    list.sort((a, b) => {
      const ba = paneKind(a) === 'agent' && bucket(a.status) === 'blocked' ? 0 : 1;
      const bb = paneKind(b) === 'agent' && bucket(b.status) === 'blocked' ? 0 : 1;
      return ba - bb || (b.last_active || 0) - (a.last_active || 0);
    });
    return list;
  });

  const counts = computed(() => {
    const todo = useTodoStore();
    const c = {
      all: agents.value.length,
      agents: 0,
      shells: 0,
      blocked: 0,
      working: 0,
      done: 0,
      todo: 0,
      uncommitted: uncommittedSummary.value.count,
    };
    const todoWorkspaces = new Set<string>();
    for (const a of agents.value) {
      if (paneKind(a) === 'shell') c.shells++;
      else c.agents++;
      const b = bucket(a.status);
      if (b === 'blocked') c.blocked++;
      else if (b === 'working') c.working++;
      else if (b === 'done') c.done++;
      const binding = todoKey(a);
      if (todo.hasItems(binding)) todoWorkspaces.add(spaceKey({ host: binding.host, workspace_id: binding.workspace_id }));
    }
    c.todo = todoWorkspaces.size;
    return c;
  });

  /** Toggle a status filter on/off (multi-select). Creates a new Set for reactivity. */
  function toggleStatusFilter(v: string) {
    const next = new Set(statusFilter.value);
    if (next.has(v)) {
      next.delete(v);
      statusFilter.value = next;
      return;
    }
    if (v === 'uncommitted' && !uncommittedSummary.value.canEnable) {
      return;
    }
    next.add(v);
    statusFilter.value = next;
  }

  return {
    agents,
    hasSnapshot,
    workspaceGit,
    workspaceGitRev,
    uncommittedSummary,
    kindFilter,
    statusFilter,
    typeFilter,
    search,
    setAgents,
    applyAgentsSnapshot,
    noteDisconnect,
    setRelayScope,
    resetConnectionState,
    clearScopeCache,
    clearAllCache,
    agentTypes,
    filtered,
    counts,
    toggleStatusFilter,
    resetSnapshotKey,
  };
});

export function paneKind(a: Pane): 'agent' | 'shell' {
  // Backend now sets kind explicitly. Fall back to agent presence for older relays.
  if (a.kind === 'shell') return 'shell';
  if (a.kind === 'agent') return 'agent';
  return a.agent ? 'agent' : 'shell';
}

export function displayAgent(a: Pane): string {
  return normalizeAgentName(String(a.display_agent || a.agent || ''));
}

/** agentTypeName returns the name used by the type filter.
 *  Only the commandcode display convention "cmd•model" is grouped as "cmd";
 *  other custom display names remain exact filter values. */
export function agentTypeName(a: Pane): string {
  const name = displayAgent(a);
  return name.startsWith('cmd•') ? 'cmd' : name;
}

/** paneTitle returns the best display title for a pane.
 *  Agents: terminal_title_stripped (herdr's own title) → project → agent → pane_id
 *  Shells: cwd basename → terminal_title_stripped → pane_id */
export function paneTitle(a: Pane): string {
  const stripped = String(a.terminal_title_stripped || '').trim();
  if (paneKind(a) === 'shell') {
    if (a.cwd) {
      const base = a.cwd.replace(/\/+$/, '').split('/').pop();
      if (base) return base;
    }
    if (stripped) return stripped;
    return a.pane_id;
  }
  if (stripped) return stripped;
  if (a.project) return a.project;
  if (a.agent) return a.agent;
  return a.pane_id;
}

/** workspaceLabel returns the workspace name for a pane, or the id as fallback. */
export function workspaceLabel(a: Pane): string {
  return a.workspace_label || a.workspace_id || '';
}

/** spaceTitle returns a workspace label from the first pane's workspace_label. */
export function spaceTitle(panes: Pane[]): string {
  if (!panes.length) return 'default';
  return panes[0].workspace_label || panes[0].workspace_id || 'default';
}

/** cwdBase returns the basename of a pane's cwd, or ''. */
export function cwdBase(a: Pane): string {
  if (!a.cwd) return '';
  return a.cwd.replace(/\/+$/, '').split('/').pop() || '';
}

export function bucket(status?: string): string {
  if (!status) return 'idle';
  const s = status.toLowerCase();
  if (s === 'unknown') return 'idle';
  // Match the relay's isBlocked (poller.go): block/wait/confirm are all
  // approval states that carry prompt + options for quick-approve.
  if (s.includes('block') || s.includes('wait') || s.includes('confirm')) return 'blocked';
  if (s.includes('work') || s.includes('run') || s.includes('think')) return 'working';
  if (s.includes('done') || s.includes('complete') || s.includes('finish')) return 'done';
  return 'idle';
}

/** canMarkRead reports whether the relay accepts mark_pane_read for this pane:
 *  AckDone requires kind 'agent' AND the canonical status 'done' — the wider
 *  bucket synonyms (completed/finished) are rejected by the backend. */
export function canMarkRead(a: Pane): boolean {
  return paneKind(a) === 'agent' && (a.status || '').toLowerCase() === 'done';
}

/** shellLabel returns a short label for shell panes based on terminal_title_stripped.
 *  Returns '' if the title is just a cwd path (no meaningful program name). */
export function shellLabel(a: Pane): string {
  const t = (a.terminal_title_stripped || '').trim();
  if (!t) return '';
  // Strip cwd path that herdr appends (e.g. "nvim . ~/workspace/demo" → "nvim .")
  const parts = t.split(/\s+/);
  while (parts.length > 1 && (parts[parts.length - 1].startsWith('~') || parts[parts.length - 1].startsWith('/'))) {
    parts.pop();
  }
  const result = parts.join(' ');
  // If what remains is itself a path, there's no meaningful program name
  if (result.startsWith('~') || result.startsWith('/')) return '';
  return result;
}

/** relTime returns a short relative time string from an epoch seconds timestamp.
 *  e.g. "3m", "2h", "5d", "" if no timestamp. */
export function relTime(epoch?: number, now = Math.floor(Date.now() / 1000)): string {
  if (!epoch) return '';
  const diff = now - epoch;
  if (diff < 60) return 'now';
  if (diff < 3600) return `${Math.floor(diff / 60)}m`;
  if (diff < 86400) return `${Math.floor(diff / 3600)}h`;
  if (diff < 604800) return `${Math.floor(diff / 86400)}d`;
  return `${Math.floor(diff / 604800)}w`;
}

/** normalizeSpaceRef normalizes a (host, workspace_id) pair. */
export function normalizeSpaceRef(host?: string, workspaceId?: string): SpaceRef {
  return {
    host: host || 'local',
    workspace_id: workspaceId || 'default',
  };
}

/** spaceRefOfPane returns the composite workspace reference for a pane. */
export function spaceRefOfPane(a: Pane): SpaceRef {
  return normalizeSpaceRef(a.host, a.workspace_id);
}

/** spaceKey returns a collision-free serialized key for a (host, workspace_id) pair. */
export function spaceKey(ref: SpaceRef): string {
  return JSON.stringify([ref.host || 'local', ref.workspace_id || 'default']);
}

/** paneSpaceKey returns the composite workspace key for a pane. */
export function paneSpaceKey(a: Pane): string {
  return spaceKey(spaceRefOfPane(a));
}

/** todoKey returns the workspace binding for a pane. */
export function todoKey(a: Pane): TodoBinding {
  return {
    host: a.host || 'local',
    workspace_id: a.workspace_id || 'default',
    workspace_label: a.workspace_label,
  };
}

// Global message handler — dispatches to stores
export function handleMessage(msg: ServerMessage) {
  const agents = useAgentsStore();
  const conn = useConnectionStore();
  switch (msg.type) {
    case 'agents':
      agents.applyAgentsSnapshot(msg.agents || [], msg.workspace_git);
      syncApprovalNotes(msg.agents || []);
      break;
    case 'hello':
      conn.setHello(msg.server_version, msg.features || [], msg.boot_id || '');
      break;
    case 'sent':
      applyServerMessage(msg);
      break;
    case 'error':
      console.error('server error:', msg.op, msg.message);
      applyServerMessage(msg);
      break;
  }
}
