<script setup lang="ts">
import { computed, nextTick, onMounted, onUnmounted, ref, watch } from 'vue';
import {
  useConnectionStore,
  useAgentsStore,
  handleMessage,
  bucket,
  paneKind,
  canMarkRead,
  todoKey,
  spaceKey,
  spaceRefOfPane,
  paneSpaceKey,
} from './stores/connection';
import { useTodoStore } from './stores/todo';
import { useTerminalStore } from './stores/terminal';
import { useRelaysStore } from './stores/relays';
import { usePreviewsStore } from './stores/preview';
import { useFilesStore } from './stores/files';
import { useDiffStore } from './stores/diff';
import { usePrefsStore } from './stores/prefs';
import { useCmdHistoryStore } from './stores/cmdHistory';
import { useTunnelsStore } from './stores/tunnels';
import {
  canMarkCoreSessionRead,
  coreSessionAgentName,
  coreSessionBucket,
  coreSessionKind,
  coreSessionTitle,
  useCoreSessionsStore,
} from './stores/coreSessions';
import { useRegisterSW } from 'virtual:pwa-register/vue';
import { useRelayConnection } from './composables/useRelayConnection';
import { pushOpenPaneId, useNotify } from './composables/useNotify';
import { useHaptic } from './composables/useHaptic';
import { useVisualViewport } from './composables/useVisualViewport';
import { useHistoryTrap, isStandalone } from './composables/useHistoryTrap';
import {
  register,
  setShortcutContext,
  ensureShellShortcuts,
  ensureChordHelp,
  shortcutVersion,
  shortcutChord,
  isShortcutActive,
  closeTopRegisteredLayer,
} from './composables/useShortcuts';
import { ws } from './api/ws';
import { dispatchRespond, promptChecked } from './utils/guard';
import { applySessionMessage, operationFields } from './utils/session';
import { approvalNotes } from './stores/sendAck';
import type { ServerMessage, Pane, CoreSession, SpaceRef } from './api/types';
import { relayHostLabel, relayHttpBase, relayMatchesPageOrigin, relayNeedsToken, sessionTokenFor } from './utils/relay';
import { createAutoHideScroll, autoHideStep, AUTO_HIDE } from './utils/autoHideHeader';
import TermView from './components/term/TermView.vue';
import CoreSessionView from './components/core/CoreSessionView.vue';
import NewCoreSessionModal from './components/core/NewCoreSessionModal.vue';
import AgentFilters from './components/agent/AgentFilters.vue';
import SessionCard from './components/agent/SessionCard.vue';
import {
  coreSessionActivityMs,
  coreSessionToCard,
  coreSessionTodoBinding,
  coreSpaceKeyForInfo,
  coreSpaceKeyForSession,
  coreSpaceTodoBinding,
  tuiPaneToCard,
} from './utils/sessionCard';
import ContextMenu, { type ContextMenuItem } from './components/agent/ContextMenu.vue';
import SpaceView from './components/space/SpaceView.vue';
import CoreSpaceDialog from './components/space/CoreSpaceDialog.vue';
import SettingsPanel from './components/settings/SettingsPanel.vue';
import FileBrowser from './components/files/FileBrowser.vue';
import FilePreview from './components/files/FilePreview.vue';
import DiffPreview from './components/files/DiffPreview.vue';
import TunnelPanel from './components/tunnel/TunnelPanel.vue';
import TodoManager from './components/todo/TodoManager.vue';
import ViewModeControls from './components/agent/ViewModeControls.vue';
import ShortcutHelp from './components/common/ShortcutHelp.vue';
import CommandPalette from './components/common/CommandPalette.vue';

const conn = useConnectionStore();
const agents = useAgentsStore();
const todo = useTodoStore();
const term = useTerminalStore();
const relays = useRelaysStore();
const previews = usePreviewsStore();
const files = useFilesStore();
const diff = useDiffStore();
const prefs = usePrefsStore();
const cmdHistory = useCmdHistoryStore();
const tunnelsStore = useTunnelsStore();
const coreSessions = useCoreSessionsStore();
const { boot, switchTo } = useRelayConnection();
const notify = useNotify();
const { haptic } = useHaptic();
useVisualViewport();
const trap = useHistoryTrap();
const { toasts, justDonePanes } = notify;

// registerType 'prompt': a waiting SW is invisible on its own, so surface it.
// Periodic update() keeps detection alive in long-lived tabs; the reload after
// SKIP_WAITING only happens when the user taps the banner (user-initiated,
// not the forced mid-session reload we removed).
const updateDismissed = ref(false);
const swUpdating = ref(false);
const { needRefresh, updateServiceWorker } = useRegisterSW({
  onNeedRefresh() {
    updateDismissed.value = false;
  },
  onRegisteredSW(_url, r) {
    if (r) setInterval(() => r.update(), 60 * 60 * 1000);
  },
});

// workbox-window posts SKIP_WAITING only while registration.waiting exists.
// When that worker is gone (killed or redundant in a long-lived tab) the post
// is a silent no-op, no 'controlling' event follows, and the click looks dead.
// The button promised a reload, so fall back to one when the event-driven
// reload does not happen first — the timer is moot once the page unloads.
const UPDATE_RELOAD_FALLBACK_MS = 2500;
async function onUpdateReload() {
  if (swUpdating.value) return;
  swUpdating.value = true;
  try {
    await updateServiceWorker();
  } catch {
    // The explicit user action still gets its reload below.
  }
  setTimeout(() => window.location.reload(), UPDATE_RELOAD_FALLBACK_MS);
}

let unsubMsg: (() => void) | null = null;

import { safeStorage } from './utils/storage';

// --- view state ---
// Baked into <title> at build time by HERDREM_PWA_NAME (see pwa-name.ts).
const appTitle = document.title || 'Herdrem';
const view = ref<'list' | 'term'>('list');
const activePaneId = ref('');
const activeCoreSessionId = ref('');
const showNewCoreModal = ref(false);
const showCreateCoreSpace = ref(false);
const newCoreModalOpts = ref<{ instanceId?: string; machineId?: string; spaceId?: string; cwd?: string } | null>(null);
const moveCoreSession = ref<CoreSession | null>(null);
const savedViewMode = safeStorage.getItem('herdrem_viewmode');
const viewMode = ref<'list' | 'spaces'>(savedViewMode === 'spaces' ? 'spaces' : 'list');
const activeSpace = ref<SpaceRef | null>(null);
const activeCoreSpaceKey = ref<string | null>(null);
const showSettings = ref(false);
const showHelp = ref(false);
const showPalette = ref(false);
const paletteNotice = ref('');
let paletteNoticeTimer: ReturnType<typeof setTimeout> | null = null;
// Set by the palette's "New worktree…" row: SpaceView opens that
// workspace's ⋯ menu, then reports back via menu-opened.
const spaceMenuRequest = ref<SpaceRef | null>(null);
const showTodoManager = ref(false);
// When the todo manager is opened while inside a space (TUI or Core), scope it
// to that exact (host, workspace_id) binding if still visible.
const todoScope = computed(() => {
  if (viewMode.value !== 'spaces') return undefined;
  if (activeSpace.value) {
    const wantKey = spaceKey(activeSpace.value);
    const pane = agents.filtered.find((a) => paneSpaceKey(a) === wantKey);
    return pane ? todoKey(pane) : undefined;
  }
  if (activeCoreSpaceKey.value) {
    const sp = coreSessions.spaces.find((x) => coreSpaceKeyForInfo(x) === activeCoreSpaceKey.value);
    if (sp) return coreSpaceTodoBinding(sp, coreSessions.sessions);
    const s = filteredCoreSessions.value.find((x) => coreSpaceKeyForSession(x) === activeCoreSpaceKey.value);
    return s ? coreSessionTodoBinding(s) : undefined;
  }
  return undefined;
});
const uncommittedUnavailableActive = computed(
  () => agents.statusFilter.has('uncommitted') && agents.uncommittedSummary.mode === 'unavailable',
);
const uncommittedOnlyUnavailable = computed(
  () => uncommittedUnavailableActive.value && agents.statusFilter.size === 1,
);
const uncommittedListNotice = computed(() => {
  if (uncommittedUnavailableActive.value && agents.statusFilter.size > 1) {
    return 'Git uncommitted status is temporarily unavailable; showing results for the other active filters. Click changed again to clear it.';
  }
  return '';
});
const uncommittedEmptyText = computed(() =>
  uncommittedOnlyUnavailable.value
    ? 'Git status temporarily unavailable. Click changed again to clear this filter.'
    : '',
);
function showPaletteFilterNotice(msg: string) {
  paletteNotice.value = msg;
  if (view.value === 'term' && !splitMode.value) {
    notify.push({ message: msg, type: 'info' });
  }
  if (paletteNoticeTimer) clearTimeout(paletteNoticeTimer);
  paletteNoticeTimer = setTimeout(() => {
    paletteNotice.value = '';
    paletteNoticeTimer = null;
  }, 4000);
}
const settingsSection = ref<'shell_cmds' | 'skills' | 'agent_cmds' | null>(null);
const showRelaySwitch = ref(false);
const bootToken = ref('');
const revealBootToken = ref(false);
// The token page is only for a credential the server has refused, or one
// we do not have and cannot try (a cross-origin relay with no token).
// A timeout, a refused connection, or any other network failure stays on
// the splash / reconnect path. Cross-origin cannot observe a 401: CORS
// hides /session-auth, and a rejected WS handshake is just close 1006.
// After the boot timer, a saved cross-origin token is checked with
// /healthz in no-cors mode. An answer means the relay is up and the
// missing hello is treated as a rejected token; a network error leaves
// the reconnect path alone. That heuristic does not forget the token.
// The probe itself is capped: a fetch that never settles is unreachable.
const AUTH_PROBE_MS = 3000;
const serverNeedsToken = ref(false);
// Held while the post-timeout probe is in flight so the empty app does
// not flash before we know whether to ask for a token. The cap below
// clears it even when fetch never resolves.
const authProbePending = ref(false);
let authProbeGen = 0;

function probeStillCurrent(gen: number, targetUrl: string): boolean {
  return gen === authProbeGen && conn.url === targetUrl && conn.bootTimedOut;
}

async function relayReachable(targetUrl: string, signal: AbortSignal): Promise<boolean> {
  try {
    // no-cors resolves with an opaque response when the relay answers,
    // including when it sends no CORS headers. A network failure rejects.
    await fetch(`${relayHttpBase(targetUrl)}/healthz`, {
      mode: 'no-cors',
      cache: 'no-store',
      signal,
    });
    return true;
  } catch {
    return false;
  }
}

watch(
  () => conn.bootTimedOut,
  async (timedOut) => {
    const gen = ++authProbeGen;
    serverNeedsToken.value = false;
    if (!timedOut) {
      authProbePending.value = false;
      return;
    }
    const targetUrl = conn.url;
    authProbePending.value = true;
    const ac = new AbortController();
    // Release the splash on our own clock. A mock or a blackhole peer can
    // ignore the abort and leave the fetch pending forever.
    const cap = setTimeout(() => {
      ac.abort();
      if (gen === authProbeGen) authProbePending.value = false;
    }, AUTH_PROBE_MS);
    try {
      let authStatus: number | null = null;
      try {
        const res = await fetch(`${relayHttpBase(targetUrl)}/session-auth`, {
          credentials: 'include',
          signal: ac.signal,
        });
        authStatus = res.status;
      } catch {
        // Cross-origin /session-auth has no CORS, so a rejection and a
        // network failure look the same here. healthz separates them.
        // An abort is a timeout: unreachable, not a rejected token.
        authStatus = null;
      }
      if (ac.signal.aborted || !probeStillCurrent(gen, targetUrl)) return;
      if (authStatus === 401) {
        serverNeedsToken.value = true;
        conn.disconnect();
        return;
      }
      // 429 can come from a tunnel gate or an edge proxy. Stop the retry
      // loop, but it is not evidence the token itself is missing.
      if (authStatus === 429) {
        conn.disconnect();
        return;
      }
      // A definitive 2xx means the credential was accepted, or this relay
      // has no token. A missing hello is not a rejection.
      if (authStatus !== null && authStatus >= 200 && authStatus < 300) return;
      // Same-origin non-2xx is a real HTTP status, not a hidden CORS failure.
      if (relayMatchesPageOrigin(targetUrl)) return;
      const hasCredential = Boolean(conn.token || relays.current()?.token || sessionTokenFor(targetUrl));
      // No token at all is already showBootAuth. Do not invent a rejection.
      if (!hasCredential) return;
      if (
        await relayReachable(targetUrl, ac.signal) &&
        !ac.signal.aborted &&
        probeStillCurrent(gen, targetUrl)
      ) {
        serverNeedsToken.value = true;
        conn.disconnect();
      }
    } finally {
      clearTimeout(cap);
      if (gen === authProbeGen) authProbePending.value = false;
    }
  }
);
const showBootAuth = computed(() => {
  if (conn.status === 'connected') return false;
  if (serverNeedsToken.value) return true;
  const current = relays.current();
  const targetUrl = current?.url || conn.url;
  const hasCredential = Boolean(conn.token || current?.token || sessionTokenFor(targetUrl));
  // Cross-origin has no session cookie to attempt. No token anywhere means
  // the credential is absent; that decision does not depend on the network.
  return !hasCredential && relayNeedsToken(targetUrl) && !relayMatchesPageOrigin(targetUrl);
});
type CtxTarget = { backend: 'tui'; paneId: string } | { backend: 'core'; sessionId: string };
const ctxTarget = ref<CtxTarget | null>(null);
const ctxOpen = ref(false);
const ctxPos = ref({ x: 0, y: 0 });
const showNewPane = ref(false);
const directoryOverPreview = ref(false);
watch([() => files.browserOpen, () => files.preview], ([browser, preview]) => {
  if (!browser || !preview) directoryOverPreview.value = false;
});
// Pane created via pane_create that is waiting for the poller to learn it
// (so hostFor can route read_pane correctly) before we auto-open it.
let pendingOpenPane: string | null = null;
const paneFromURL = new URLSearchParams(window.location.search).get('pane');
if (paneFromURL) pendingOpenPane = paneFromURL;
// Core deep links use `?session=core:...`, isolated from TUI `?pane=`.
let pendingOpenCoreSession: string | null = null;
const sessionFromURL = new URLSearchParams(window.location.search).get('session');
if (sessionFromURL && sessionFromURL.startsWith('core:')) pendingOpenCoreSession = sessionFromURL;
const now = ref(Math.floor(Date.now() / 1000));
let relativeTimeTimer: ReturnType<typeof setInterval> | null = null;

// --- history / back-button management ---
// States: 'root' (list/spaces grid) → 'space' (inside a space) → 'term' (terminal)
// Each push adds a history entry so the browser/PWA back button works.
// At root, first back shows "press again to exit" toast; second back exits.
const exitToast = ref(false);
let exitToastTimer: ReturnType<typeof setTimeout> | null = null;
// Set when the user confirmed exit: cascading pops skip re-showing the toast
// so stale root entries on the stack get drained until the document leaves.
let exiting = false;

function pushHistory(state: string) {
  exiting = false;
  clearExitToast();
  // The installed-app trap owns history: an entry pushed here — maybe with
  // no tap behind it (a notification, a new pane) — would make Chrome skip
  // every entry of the page on the next back (see useHistoryTrap).
  if (trap.isActive()) return;
  if (history.state?.view === state) return;
  history.pushState({ view: state }, '');
}

/** clearExitToast drops any pending "press again to exit" state — any
 *  navigation away from root (or back into it) starts a fresh back sequence,
 *  so a stale toast can never fast-track the next back into exiting. */
function clearExitToast() {
  exitToast.value = false;
  if (exitToastTimer) clearTimeout(exitToastTimer);
  exitToastTimer = null;
}

function currentStateName(): string {
  return view.value === 'term' ? 'term' : activeSpace.value || activeCoreSpaceKey.value ? 'space' : 'root';
}

/** closes a topmost overlay (non-view) layer; returns true if something closed */
function closeTopLayer(): boolean {
  if (showPalette.value) {
    showPalette.value = false;
    return true;
  }
  if (closeTopRegisteredLayer()) return true;
  if (showHelp.value) {
    showHelp.value = false;
    return true;
  }
  if (showTodoManager.value) {
    showTodoManager.value = false;
    return true;
  }
  if (showSettings.value) {
    showSettings.value = false;
    settingsSection.value = null;
    return true;
  }
  if (showNewPane.value) {
    showNewPane.value = false;
    return true;
  }
  if (showNewCoreModal.value) {
    closeNewCoreModal();
    return true;
  }
  if (showCreateCoreSpace.value) {
    closeCreateCoreSpace();
    return true;
  }
  if (moveCoreSession.value) {
    moveCoreSession.value = null;
    return true;
  }
  if (ctxOpen.value) {
    ctxOpen.value = false;
    return true;
  }
  if (showRelaySwitch.value) {
    showRelaySwitch.value = false;
    return true;
  }
  if (diff.open) {
    // A file opened from the status list: back returns to that list.
    // The next back closes the panel.
    if (diff.back()) return true;
    diff.close();
    return true;
  }
  if (files.preview && files.browserOpen && directoryOverPreview.value) {
    files.closeBrowser();
    directoryOverPreview.value = false;
    return true;
  }
  if (files.preview) {
    files.closePreview();
    return true;
  }
  if (files.browserOpen) {
    // System back inside the directory tree climbs one level instead of
    // exiting the file browser; the drawer only closes at the sandbox root.
    if (files.canGoUp) {
      files.goUp();
      return true;
    }
    files.closeBrowser();
    return true;
  }
  return false;
}

function onPopState(ev: PopStateEvent) {
  // While the standalone trap is armed it owns back handling entirely;
  // processing the same pop here too would double-close layers.
  if (trap.isActive()) return;
  // Exit in progress: keep draining stale entries until the document leaves.
  if (exiting) {
    history.back();
    return;
  }
  // Close topmost overlay layers first (file preview → file drawer), re-pushing
  // the current view state so history depth stays consistent with the UI.
  if (closeTopLayer()) {
    history.pushState({ view: currentStateName() }, '');
    return;
  }
  const st = ev.state?.view || 'root';
  if (st === 'term') {
    // Navigated forward to term (shouldn't normally happen via back, but handle it)
    return;
  }
  if (st === 'space') {
    // Back from term to space — close terminal, keep space. Re-push the view
    // state so the history stack stays aligned with the UI and the next back
    // lands on a real entry instead of the first one (which would exit).
    if (view.value === 'term') {
      closeTerminal();
      clearExitToast();
      history.pushState({ view: currentStateName() }, '');
    }
    return;
  }
  // st === 'root'
  if (view.value === 'term') {
    closeTerminal();
    clearExitToast();
    // Push a fresh root entry: the next back then hits the "press again to
    // exit" toast instead of being the last entry and exiting the app.
    history.pushState({ view: currentStateName() }, '');
  } else if (activeSpace.value || activeCoreSpaceKey.value) {
    activeSpace.value = null;
    activeCoreSpaceKey.value = null;
    clearExitToast();
    history.pushState({ view: currentStateName() }, '');
  } else {
    // Already at root — user pressed back again → show exit toast
    if (exitToast.value) {
      exitToast.value = false;
      exiting = true;
      history.back();
    } else {
      history.pushState({ view: 'root' }, '');
      exitToast.value = true;
      if (exitToastTimer) clearTimeout(exitToastTimer);
      exitToastTimer = setTimeout(() => {
        exitToast.value = false;
      }, 2500);
    }
  }
}

const createButtonEl = ref<HTMLElement | null>(null);
function openNewCoreModalForSpace(opts: { instanceId: string; machineId: string; spaceId?: string; cwd?: string }) {
  newCoreModalOpts.value = opts;
  showNewCoreModal.value = true;
}
function closeNewCoreModal() {
  showNewCoreModal.value = false;
  newCoreModalOpts.value = null;
  // Return focus to the trigger so keyboard users don't lose their place;
  // skip when a launched session took over the term view.
  void nextTick(() => {
    if (view.value !== 'term' && createButtonEl.value?.isConnected) createButtonEl.value.focus();
  });
}
function closeCreateCoreSpace() {
  showCreateCoreSpace.value = false;
  void nextTick(() => {
    if (view.value !== 'term' && createButtonEl.value?.isConnected) createButtonEl.value.focus();
  });
}

function onPushMessage(ev: MessageEvent) {
  const id = pushOpenPaneId(ev.data);
  if (!id) return;
  if (id.startsWith('core:')) {
    if (coreSessions.sessions.some((s) => s.session_id === id)) openCoreSession(id);
    else pendingOpenCoreSession = id;
    return;
  }
  if (agents.agents.some((a) => a.pane_id === id)) openTerminal(id);
  else pendingOpenPane = id;
}

function startRelativeTimeTimer() {
  if (relativeTimeTimer) clearInterval(relativeTimeTimer);
  relativeTimeTimer = setInterval(() => {
    now.value = Math.floor(Date.now() / 1000);
  }, isEink.value ? 180_000 : 60_000);
}

onMounted(() => {
  unbindShortcuts = bindShortcuts();
  startRelativeTimeTimer();

  // Ensure root state exists
  if (!history.state?.view) {
    history.replaceState({ view: 'root' }, '');
  }
  window.addEventListener('popstate', onPopState);
  if ('serviceWorker' in navigator) {
    navigator.serviceWorker.addEventListener('message', onPushMessage);
  }
});

onUnmounted(() => {
  unbindShortcuts?.();
  unbindShortcuts = null;
  if (relativeTimeTimer) clearInterval(relativeTimeTimer);
  if (paletteNoticeTimer) clearTimeout(paletteNoticeTimer);
  window.removeEventListener('popstate', onPopState);
  if ('serviceWorker' in navigator) {
    navigator.serviceWorker.removeEventListener('message', onPushMessage);
  }
});

// Push history entry when entering a space (for back-button support)
watch(activeSpace, (sp, oldSp) => {
  if (sp && !oldSp) {
    // Entering a space from grid
    pushHistory('space');
  }
});
watch(activeCoreSpaceKey, (sp, oldSp) => {
  if (sp && !oldSp) {
    pushHistory('space');
  }
});

// When filters or snapshots hide the currently opened space, exit back to the
// spaces grid (without closing an open desktop split terminal) and clear its
// pending menu so stale selection never binds Todo or hops to another host.
watch(
  () => agents.filtered,
  (list) => {
    if (activeSpace.value) {
      const wantKey = spaceKey(activeSpace.value);
      if (!list.some((a) => paneSpaceKey(a) === wantKey)) {
        activeSpace.value = null;
        spaceMenuRequest.value = null;
        if (view.value !== 'term') {
          history.replaceState({ view: 'root' }, '');
        }
      }
    }
    if (spaceMenuRequest.value) {
      const reqKey = spaceKey(spaceMenuRequest.value);
      if (!list.some((a) => paneSpaceKey(a) === reqKey)) {
        spaceMenuRequest.value = null;
      }
    }
  },
);

// Auto-hide topbar on scroll-down (mobile list view). The decision lives in
// utils/autoHideHeader: scrollTop can move without user input (scroll anchoring
// after ws-driven DOM churn, clamping during the expand transition), which a
// bare delta check reads as intent and flip-flops the header — the state
// machine filters those deltas out.
const listScrollEl = ref<HTMLElement | null>(null);
const topbarEl = ref<HTMLElement | null>(null);
const listHeadEl = ref<HTMLElement | null>(null);
const filtersRef = ref<{ $el: HTMLElement } | null>(null);
const hideHeader = ref(false);
const autoHide = createAutoHideScroll();
let contentDirtyAt = 0;
let listObserver: MutationObserver | null = null;

function onListScroll() {
  if (isDesktop.value || isEink.value) return;
  const el = listScrollEl.value;
  if (!el) return;
  const now = performance.now();
  // Hiding the chrome hands its height to the scroller, so the scroll room
  // left once hidden is today's room minus whatever the chrome takes now —
  // exact even mid-transition, as the two heights always add up.
  const chrome = [topbarEl.value, listHeadEl.value, filtersRef.value?.$el].reduce(
    (h, e) => h + (e instanceof HTMLElement ? e.offsetHeight : 0),
    0,
  );
  const maxScroll = el.scrollHeight - el.clientHeight;
  autoHideStep(
    autoHide,
    el.scrollTop,
    maxScroll,
    now,
    now - contentDirtyAt < AUTO_HIDE.dirtyWindow,
    maxScroll - chrome,
  );
  hideHeader.value = autoHide.hidden;
}

watch(listScrollEl, (el, old) => {
  if (old) listObserver?.disconnect();
  listObserver = null;
  if (el) {
    listObserver = new MutationObserver(() => {
      contentDirtyAt = performance.now();
    });
    listObserver.observe(el, { subtree: true, childList: true, attributes: true, characterData: true });
  }
});
onUnmounted(() => listObserver?.disconnect());

import { useLayoutMode } from './composables/useLayoutMode';
import { useTheme } from './composables/useTheme';

const { isDesktop } = useLayoutMode();
const { isEink } = useTheme();
watch([isDesktop, isEink], ([desktop, eink]) => {
  if (desktop || eink) {
    hideHeader.value = false;
    autoHide.hidden = false;
    autoHide.dir = 0;
    autoHide.acc = 0;
  }
});
watch(isEink, () => {
  if (relativeTimeTimer) startRelativeTimeTimer();
});

const splitMode = computed(
  () => isDesktop.value && view.value === 'term' && (activePaneId.value !== '' || activeCoreSessionId.value !== ''),
);
// On mobile, hide the app topbar for full-screen pane/core views and file/diff
// overlays so previews opened from the home list cover the app header too.
const hideTopbarOnMobile = computed(
  () => !isDesktop.value && (view.value === 'term' || Boolean(files.preview) || diff.open || files.browserOpen),
);
const hasCoreFeature = computed(() => conn.hasFeature('core-sessions'));
const hasTUIFeature = computed(() => conn.hasFeature('agents'));
const hasCachedCore = computed(() => coreSessions.sessions.length > 0 || coreSessions.spaces.length > 0);
const hasCachedTUI = computed(() => agents.agents.length > 0);
const hasCachedList = computed(() => hasCachedTUI.value || hasCachedCore.value);
const coreOnly = computed(
  () =>
    (hasCoreFeature.value || (!conn.hasLiveHello && hasCachedCore.value && !hasCachedTUI.value)) &&
    !hasTUIFeature.value,
);
const showTUISessions = computed(() => !coreOnly.value);
const showCoreSessions = computed(
  () => hasCoreFeature.value || (!conn.hasLiveHello && hasCachedCore.value),
);
const filteredCoreSessions = computed<CoreSession[]>(() => {
  if (!showCoreSessions.value) return [];
  const q = agents.search.trim().toLowerCase();
  const list = coreSessions.sessions.filter((s) => {
    if (agents.kindFilter !== 'all' && coreSessionKind(s) !== agents.kindFilter) return false;
    if (agents.typeFilter !== 'all' && coreSessionAgentName(s) !== agents.typeFilter) return false;
    if (agents.statusFilter.size > 0) {
      const matchStatus = agents.statusFilter.has(coreSessionBucket(s));
      const matchUncommitted =
        agents.statusFilter.has('uncommitted') &&
        agents.uncommittedSummary.dirtyKeys.has(coreSpaceKeyForSession(s));
      if (!matchStatus && !matchUncommitted) return false;
    }
    if (!q) return true;
    const hay = [
      coreSessionTitle(s),
      coreSessionAgentName(s),
      s.raw_status?.app,
      s.name,
      s.session_id,
      s.native_address,
      s.machine_id,
      s.cwd,
      s.branch,
      s.space_label,
      s.tab_label,
      s.agent_state,
    ].map((v) => (v || '').toLowerCase());
    return hay.some((v) => v.includes(q));
  });
  return list.slice().sort((a, b) => {
    const ba = a.terminal_state !== 'finished' && a.agent_state === 'blocked' ? 0 : 1;
    const bb = b.terminal_state !== 'finished' && b.agent_state === 'blocked' ? 0 : 1;
    if (ba !== bb) return ba - bb;
    return coreSessionActivityMs(b) - coreSessionActivityMs(a);
  });
});

type UnifiedListEntry =
  | { key: string; backend: 'tui'; pane: Pane; blockedRank: number; activityMs: number }
  | { key: string; backend: 'core'; session: CoreSession; blockedRank: number; activityMs: number };

const unifiedListEntries = computed<UnifiedListEntry[]>(() => {
  const items: UnifiedListEntry[] = [];
  if (showTUISessions.value) {
    for (const pane of agents.filtered) {
      items.push({
        key: `tui:${pane.pane_id}`,
        backend: 'tui',
        pane,
        blockedRank: paneKind(pane) === 'agent' && bucket(pane.status) === 'blocked' ? 0 : 1,
        activityMs: (pane.last_active || 0) * 1000,
      });
    }
  }
  for (const session of filteredCoreSessions.value) {
    items.push({
      key: `core:${session.session_id}`,
      backend: 'core',
      session,
      blockedRank:
        session.terminal_state !== 'finished' && session.agent_state === 'blocked' ? 0 : 1,
      activityMs: coreSessionActivityMs(session),
    });
  }
  return items.sort((a, b) => a.blockedRank - b.blockedRank || b.activityMs - a.activityMs);
});
const hasActiveFilters = computed(
  () =>
    Boolean(agents.search.trim()) ||
    agents.statusFilter.size > 0 ||
    agents.kindFilter !== 'all' ||
    agents.typeFilter !== 'all',
);
const canManageCoreSpaces = computed(
  () =>
    conn.hasFeature('core-spaces') &&
    coreSessions.sources.some((s) => s.health === 'ready' && s.can_manage_spaces),
);
const hasCoreCreate = computed(() => hasCoreFeature.value);
const hasTUICreate = computed(() => showTUISessions.value && conn.hasFeature('pane-create'));
const showCreateSections = computed(() => hasCoreCreate.value && hasTUICreate.value);
const defaultTUISessionTarget = computed<{ workspaceId: string; host?: string } | null>(() => {
  if (activePaneId.value) {
    const active = agents.agents.find((a) => a.pane_id === activePaneId.value);
    if (active?.workspace_id) return { workspaceId: active.workspace_id, host: active.host };
  }
  if (viewMode.value === 'spaces' && activeSpace.value?.workspace_id) {
    return { workspaceId: activeSpace.value.workspace_id, host: activeSpace.value.host };
  }
  let best: Pane | null = null;
  for (const a of agents.agents) {
    if (!a.workspace_id) continue;
    if (!best || (a.last_active || 0) > (best.last_active || 0)) best = a;
  }
  return best?.workspace_id ? { workspaceId: best.workspace_id, host: best.host } : null;
});
watch(showTUISessions, (shown) => {
  if (!shown && activeSpace.value) {
    activeSpace.value = null;
    spaceMenuRequest.value = null;
  }
});
watch(showCoreSessions, (shown) => {
  if (!shown && activeCoreSpaceKey.value) {
    activeCoreSpaceKey.value = null;
  }
});
watch(
  [showCoreSessions, filteredCoreSessions, () => coreSessions.spaces, hasActiveFilters],
  ([shown, sessions, spaces, filtered]) => {
    if (!activeCoreSpaceKey.value) return;
    if (!shown) {
      activeCoreSpaceKey.value = null;
      return;
    }
    const want = activeCoreSpaceKey.value;
    const hasMatchingSession = sessions.some((s) => coreSpaceKeyForSession(s) === want);
    const hasDeclaredSpace = !filtered && spaces.some((sp) => coreSpaceKeyForInfo(sp) === want);
    if (!hasMatchingSession && !hasDeclaredSpace) {
      activeCoreSpaceKey.value = null;
      if (view.value !== 'term') {
        history.replaceState({ view: 'root' }, '');
      }
    }
  },
);
const coreStatusCounts = computed(() => {
  const c = { blocked: 0, working: 0, done: 0 };
  // Like the TUI counts, the toolbar numbers ignore the active status filter.
  for (const s of showCoreSessions.value ? coreSessions.sessions : []) {
    const b = coreSessionBucket(s);
    if (b === 'blocked' || b === 'working' || b === 'done') c[b]++;
  }
  return c;
});
const coreKindCounts = computed(() => {
  let agentCount = 0;
  let shellCount = 0;
  for (const s of showCoreSessions.value ? coreSessions.sessions : []) {
    if (coreSessionKind(s) === 'agent') agentCount++;
    else shellCount++;
  }
  return { agents: agentCount, shells: shellCount };
});
const coreAgentTypes = computed(() => {
  const set = new Set<string>();
  for (const s of showCoreSessions.value ? coreSessions.sessions : []) {
    const name = coreSessionAgentName(s);
    if (name) set.add(name);
  }
  return [...set].sort((x, y) => x.localeCompare(y));
});
const visibleAgentCount = computed(
  () => (showTUISessions.value ? agents.counts.agents : 0) + coreKindCounts.value.agents,
);
const visibleShellCount = computed(
  () => (showTUISessions.value ? agents.counts.shells : 0) + coreKindCounts.value.shells,
);
const visibleBlockedCount = computed(
  () =>
    (showTUISessions.value ? agents.counts.blocked : 0) +
    (showCoreSessions.value ? coreStatusCounts.value.blocked : 0),
);
const listPaneEl = ref<HTMLElement | null>(null);
const swUpdateEl = ref<HTMLElement | null>(null);
const updateBarH = ref(0);
watch(
  swUpdateEl,
  (el, _prev, onCleanup) => {
    if (!el) {
      updateBarH.value = 0;
      return;
    }
    const measure = () => {
      updateBarH.value = el.getBoundingClientRect().height;
    };
    measure();
    let ro: ResizeObserver | null = null;
    if (typeof ResizeObserver !== 'undefined') {
      ro = new ResizeObserver(measure);
      ro.observe(el);
    }
    onCleanup(() => ro?.disconnect());
  },
  { flush: 'post' },
);
const termUnderlayEls = computed<HTMLElement[]>(() => [
  ...(splitMode.value && listPaneEl.value ? [listPaneEl.value] : []),
  ...(swUpdateEl.value ? [swUpdateEl.value] : []),
]);
// The docked/float state is the user's choice, toggled only via the directory
// header dock button. directoryOverPreview controls layering (mobile z-index,
// breadcrumb visibility) but never forces float — opening the directory from
// the preview must not change the user's dock preference.
const directoryDocked = computed(() => isDesktop.value && files.browserDocked);

const currentRelayName = computed(() => {
  const r = relays.current();
  return r ? r.name || relayHostLabel(r.url) : relayHostLabel(conn.url);
});

function setViewMode(m: 'list' | 'spaces') {
  viewMode.value = m;
  safeStorage.setItem('herdrem_viewmode', m);
  if (m !== 'spaces') {
    activeSpace.value = null;
    activeCoreSpaceKey.value = null;
  }
  // Desktop split: entering spaces lands inside the workspace containing the
  // open terminal instead of the grid (if still visible under current filters).
  if (m === 'spaces' && splitMode.value) {
    if (activeCoreSessionId.value) {
      const cs = filteredCoreSessions.value.find((s) => s.session_id === activeCoreSessionId.value);
      activeCoreSpaceKey.value = cs ? coreSpaceKeyForSession(cs) : null;
      activeSpace.value = null;
    } else {
      const pane = agents.agents.find((a) => a.pane_id === activePaneId.value);
      if (pane) {
        const ref = spaceRefOfPane(pane);
        const wantKey = spaceKey(ref);
        activeSpace.value = agents.filtered.some((a) => paneSpaceKey(a) === wantKey) ? ref : null;
        activeCoreSpaceKey.value = null;
      }
    }
  }
}

function openTerminal(paneId: string) {
  activeCoreSessionId.value = '';
  coreSessions.closeSession();
  activePaneId.value = paneId;
  view.value = 'term';
  ctxOpen.value = false;
  closePaneLayers(); // panels of the previous pane
  pushHistory('term');
}

function openCoreSession(sessionId: string) {
  activePaneId.value = '';
  activeCoreSessionId.value = sessionId;
  view.value = 'term';
  ctxOpen.value = false;
  closePaneLayers();
  pushHistory('term');
}

function closeTerminal() {
  if (term.fullscreen) term.toggleFullscreen(false);
  view.value = 'list';
  activePaneId.value = '';
  activeCoreSessionId.value = '';
  coreSessions.closeSession();
  // Desktop split's ‹ calls this directly instead of going through back, so
  // nothing else would close the pane's panels.
  closePaneLayers();
  // Keep activeSpace so SpaceView re-enters the same space on back
}

function openCoreFiles(s: CoreSession) {
  if (!s.capabilities.files || !s.cwd || !conn.hasFeature('files')) return;
  // Canonical `core:*` session id: file panels route fill/comment actions to
  // the Core session draft instead of a TUI pane.
  files.openBrowserAt(s.cwd, s.cwd, s.file_host || 'local', s.session_id);
}

function openCoreGit(s: CoreSession) {
  if (!s.capabilities.git || !s.cwd || !conn.hasFeature('git-diff')) return;
  const mode = conn.hasFeature('git-commit') ? 'status' : 'unstaged';
  diff.openDiff(s.cwd, s.file_host || 'local', mode, '', '', s.session_id);
}

/** The file browser, file preview and diff panel all belong to the open pane. */
function closePaneLayers() {
  files.closeBrowser();
  files.closePreview();
  diff.close();
  directoryOverPreview.value = false;
}

function goBackFromTerm() {
  // Use history.back() so popstate handler closes terminal consistently
  history.back();
}

// Desktop: a floating directory closes when the user clicks outside it.
function onTermAreaClick(e: MouseEvent) {
  if (!isDesktop.value) return;
  const target = e.target as HTMLElement;
  // Ignore clicks on the term header (buttons, title, status badge)
  if (target.closest('.term-head')) return;

  // File browser (float closes on outside click; docked shares the row)
  if (files.browserOpen && !directoryDocked.value) {
    if (target.closest('.fb-drawer')) return; // inside panel
    files.closeBrowser();
    directoryOverPreview.value = false;
    return;
  }
}

// "‹ all spaces" button: jump straight back to the spaces grid. Direct state
// change + replaceState instead of history.back(), because the stack may hold
// stale entries (e.g. split-term's own back button closes the term without
// popping) that would swallow the back without changing the UI.
function onSpaceBack() {
  if (view.value === 'term') closeTerminal();
  activeSpace.value = null;
  activeCoreSpaceKey.value = null;
  history.replaceState({ view: 'root' }, '');
}

/** Create a shell pane in a space. The relay still asks herdr for a tab. */
function onSpaceNewTab(workspaceId: string, host?: string) {
  createPane('tab', { workspaceId, host });
}

function overlayOpen(): boolean {
  return showPalette.value || showHelp.value || showTodoManager.value || showSettings.value || showNewPane.value
    || showNewCoreModal.value || showCreateCoreSpace.value || Boolean(moveCoreSession.value) || ctxOpen.value || showRelaySwitch.value || diff.open || !!files.preview || files.browserOpen;
}

function isShown(el: HTMLElement): boolean {
  if (!el.isConnected) return false;
  // A real layout engine reports painted boxes. jsdom never does, so a
  // connected element that no ancestor hides still counts.
  if (el.getClientRects().length > 0) return true;
  for (let node: HTMLElement | null = el; node; node = node.parentElement) {
    if (getComputedStyle(node).display === 'none') return false;
  }
  return true;
}

const cardSelector = '.agent-card, .g-card, [data-core-session-id]';
function cardID(el: HTMLElement | null | undefined): string {
  return el?.dataset.coreSessionId || el?.dataset.paneId || '';
}

function visibleCards(): HTMLElement[] {
  return [...document.querySelectorAll<HTMLElement>(cardSelector)]
    .filter((el) => cardID(el) && isShown(el));
}

/** Visual order when the list is on screen; otherwise the unified sorted list. */
function paneIdsInOrder(): string[] {
  const cards = visibleCards();
  if (cards.length) return cards.map((el) => cardID(el)).filter(Boolean);
  return unifiedListEntries.value.map((e) => (e.backend === 'core' ? e.session.session_id : e.pane.pane_id));
}

function openSessionByCardID(id: string) {
  if (coreSessions.sessions.some((s) => s.session_id === id)) openCoreSession(id);
  else openTerminal(id);
}

function moveCard(delta: number) {
  const cards = visibleCards();
  if (!cards.length) return;
  const current = document.activeElement?.closest(cardSelector);
  const at = current ? cards.indexOf(current as HTMLElement) : -1;
  const next = at < 0 ? (delta > 0 ? cards[0] : cards[cards.length - 1]) : cards[at + delta];
  if (!next) return;
  next.focus();
  next.scrollIntoView({ block: 'nearest' });
}

function focusNextBlocked() {
  const cards = visibleCards().filter((el) => el.classList.contains('blocked'));
  if (!cards.length) return;
  const current = document.activeElement?.closest(cardSelector);
  const at = current ? cards.indexOf(current as HTMLElement) : -1;
  const next = cards[(at + 1) % cards.length];
  next.focus();
  next.scrollIntoView({ block: 'nearest' });
}

function focusedBlockedId(): string {
  const el = document.activeElement?.closest(cardSelector) as HTMLElement | null;
  if (!el || !el.classList.contains('blocked')) return '';
  return el.dataset.paneId || '';
}

function jumpPane(n: number) {
  const id = paneIdsInOrder()[n - 1];
  if (id) openSessionByCardID(id);
}

function stepPane(delta: number) {
  const ids = paneIdsInOrder();
  if (!ids.length) return;
  const current = activeCoreSessionId.value || activePaneId.value || cardID(document.activeElement?.closest(cardSelector) as HTMLElement | null);
  let at = ids.indexOf(current);
  if (at < 0) at = delta > 0 ? -1 : 0;
  const id = ids[(at + delta + ids.length) % ids.length];
  if (id) openSessionByCardID(id);
}

function onShortcutEsc() {
  if (closeTopLayer()) return;
  if (view.value === 'term') {
    closeTerminal();
    return;
  }
  if (activeSpace.value || activeCoreSpaceKey.value) {
    activeSpace.value = null;
    activeCoreSpaceKey.value = null;
  }
}

function bindShortcuts() {
  setShortcutContext({
    overlay: overlayOpen,
    terminal: () => view.value === 'term',
  });
  ensureShellShortcuts();
  ensureChordHelp();
  const off: Array<() => void> = [];
  const add = (def: Parameters<typeof register>[0]) => off.push(register(def));
  add({ id: 'help', label: 'Keyboard shortcuts', scope: 'global', key: '?', when: () => !showHelp.value, run: () => { showHelp.value = true; } });
  add({ id: 'app.palette', label: 'Command palette', scope: 'global', key: 'k', mod: true, run: () => { showPalette.value = !showPalette.value; } });
  add({ id: 'nav.back', label: 'Close overlay or go back', scope: 'global', key: 'Escape', run: () => onShortcutEsc() });
  add({ id: 'nav.down', label: 'Next card', scope: 'global', key: 'j', when: () => visibleCards().length > 0, run: () => moveCard(1) });
  add({ id: 'nav.up', label: 'Previous card', scope: 'global', key: 'k', when: () => visibleCards().length > 0, run: () => moveCard(-1) });
  add({ id: 'nav.down.arrow', label: 'Next card', scope: 'global', key: 'ArrowDown', when: () => visibleCards().length > 0, run: () => moveCard(1) });
  add({ id: 'nav.up.arrow', label: 'Previous card', scope: 'global', key: 'ArrowUp', when: () => visibleCards().length > 0, run: () => moveCard(-1) });
  add({ id: 'nav.blocked', label: 'Next blocked', scope: 'global', key: 'b', when: () => visibleCards().some((el) => el.classList.contains('blocked')), run: () => focusNextBlocked() });
  add({ id: 'nav.approve', label: 'Approve focused card', scope: 'global', key: 'y', when: () => !!focusedBlockedId(), run: () => quickApprove(focusedBlockedId(), 'y') });
  add({ id: 'nav.deny', label: 'Deny focused card', scope: 'global', key: 'n', when: () => !!focusedBlockedId(), run: () => quickApprove(focusedBlockedId(), 'n') });
  add({ id: 'nav.prev', label: 'Previous pane', scope: 'global', code: 'BracketLeft', alt: true, run: () => stepPane(-1) });
  add({ id: 'nav.next', label: 'Next pane', scope: 'global', code: 'BracketRight', alt: true, run: () => stepPane(1) });
  add({ id: 'nav.prev.mac', label: 'Previous pane', scope: 'global', code: 'BracketLeft', meta: true, shift: true, browserTab: 'mac-blocked', blockedNote: 'In a normal browser tab on Mac, ⌘⇧[ switches tabs. Use Alt+[', run: () => stepPane(-1) });
  add({ id: 'nav.next.mac', label: 'Next pane', scope: 'global', code: 'BracketRight', meta: true, shift: true, browserTab: 'mac-blocked', blockedNote: 'In a normal browser tab on Mac, ⌘⇧] switches tabs. Use Alt+]', run: () => stepPane(1) });
  for (let n = 1; n <= 9; n++) {
    add({
      id: `nav.jump.${n}`,
      label: `Pane ${n}`,
      scope: 'global',
      code: `Digit${n}`,
      alt: true,
      browserTab: 'linux-blocked',
      blockedNote: 'In a normal browser tab on Linux, Alt+number switches browser tabs. Use Alt+[ / Alt+]',
      run: () => jumpPane(n),
    });
  }
  add({
    id: 'nav.view',
    label: 'Toggle list / spaces',
    scope: 'global',
    key: 's',
    run: () => setViewMode(viewMode.value === 'list' ? 'spaces' : 'list'),
  });
  add({
    id: 'app.settings',
    label: 'Open settings',
    scope: 'global',
    key: ',',
    mod: true,
    browserTab: 'mac-blocked',
    blockedNote: 'In a normal browser tab on Mac, ⌘+, opens browser settings. Use the settings button in the top bar',
    run: () => { showSettings.value = true; },
  });
  add({
    id: 'input.blur',
    label: 'Blur the input',
    scope: 'input',
    key: 'Escape',
    run: (e) => {
      const t = e.target;
      if (t instanceof HTMLElement) t.blur();
    },
  });
  return () => off.forEach((fn) => fn());
}

function liveChord(id: string, name: string): string {
  void shortcutVersion.value;
  if (!isShortcutActive(id)) return name;
  const chord = shortcutChord(id);
  return chord ? `${name} (${chord})` : name;
}
const approveTitle = computed(() => liveChord('nav.approve', 'Approve'));
const denyTitle = computed(() => liveChord('nav.deny', 'Deny'));
const settingsTitle = computed(() => liveChord('app.settings', 'Settings'));
const helpTitle = computed(() => liveChord('help', 'Keyboard shortcuts'));

let unbindShortcuts: (() => void) | null = null;

function quickApprove(paneId: string, answer: string) {
  haptic(18);
  const pane = agents.agents.find((a) => a.pane_id === paneId);
  dispatchRespond(paneId, answer, {
    submit: pane ? paneKind(pane) === 'shell' : undefined,
    promptId: pane?.prompt_id,
  });
}

function qaTone(payload: string, label?: string): 'yes' | 'no' | 'neutral' {
  const s = `${payload} ${label || ''}`.toLowerCase();
  if (/\byes\b|approve|allow|accept|^y\b/.test(s)) return 'yes';
  if (/\bno\b|deny|reject|skip|^n\b/.test(s)) return 'no';
  return 'neutral';
}
function qaShort(label: string): string {
  return (label.split(/[,(]/)[0].trim() || label).slice(0, 14);
}

function coreApprovalFor(sessionId: string) {
  if (!conn.hasFeature('core-approval')) return null;
  const ap = coreSessions.getApproval(sessionId);
  return ap && ap.options?.length ? ap : null;
}

function coreQuickApprove(sessionId: string, optionIndex: number) {
  haptic(18);
  const ap = coreApprovalFor(sessionId);
  if (!ap) return;
  coreSessions.approveSession(sessionId, ap.prompt_id, optionIndex);
}

function markRead(paneId: string) {
  haptic(12);
  ws.send({ type: 'mark_pane_read', pane_id: paneId });
}

function markCoreRead(sessionId: string) {
  haptic(12);
  coreSessions.markSessionRead(sessionId);
}

// --- context menu ---
const ctxMenuItems = computed<ContextMenuItem[]>(() => {
  const t = ctxTarget.value;
  if (!t) return [];
  if (t.backend === 'tui') {
    const pane = agents.agents.find((a) => a.pane_id === t.paneId);
    if (!pane) return [];
    const items: ContextMenuItem[] = [
      { id: 'open', label: 'open terminal', icon: '❯' },
      { id: 'refresh', label: 'read output', icon: '⟳' },
    ];
    if (conn.hasFeature('files') && pane.cwd) {
      items.push({ id: 'files', label: 'browse files', icon: '▤' });
    }
    if (conn.hasFeature('git-diff') && pane.cwd) {
      items.push({ id: 'diff', label: 'git diff', icon: '⎇' });
    }
    if (conn.hasFeature('git-commit') && pane.cwd) {
      items.push({ id: 'status', label: 'git status', icon: '±' });
    }
    items.push({ id: 'interrupt', label: 'interrupt (^C)', icon: '⊘' });
    items.push({ id: 'mark-read', label: 'mark as read', icon: '✓' });
    if (paneKind(pane) === 'shell') {
      items.push({ id: 'mark-agent', label: 'mark as agent', icon: '★' });
    }
    return items;
  }

  const s = coreSessions.sessions.find((x) => x.session_id === t.sessionId);
  if (!s) return [];
  const items: ContextMenuItem[] = [
    { id: 'open', label: 'open terminal', icon: '❯' },
  ];
  if (s.capabilities.read !== false) {
    items.push({ id: 'refresh', label: 'read output', icon: '⟳' });
  }
  if (conn.hasFeature('files') && s.capabilities.files && s.cwd) {
    items.push({ id: 'files', label: 'browse files', icon: '▤' });
  }
  if (conn.hasFeature('git-diff') && s.capabilities.git && s.cwd) {
    items.push({ id: 'diff', label: 'git diff', icon: '⎇' });
  }
  if (conn.hasFeature('git-commit') && s.capabilities.git && s.cwd) {
    items.push({ id: 'status', label: 'git status', icon: '±' });
  }
  if (s.capabilities.keys && s.terminal_state !== 'finished') {
    items.push({ id: 'interrupt', label: 'interrupt (^C)', icon: '⊘' });
  }
  if (canMarkCoreSessionRead(s, conn.hasFeature('core-mark-read'))) {
    items.push({ id: 'mark-read', label: 'mark as read', icon: '✓' });
  }
  const src = coreSessions.sources.find((x) => x.instance_id === s.instance_id);
  const hasSameMachineSpaces = coreSessions.spaces.some(
    (sp) => sp.instance_id === s.instance_id && (sp.machine_id || 'local') === (s.machine_id || 'local'),
  );
  if (
    conn.hasFeature('core-spaces') &&
    src?.can_label &&
    s.space_source !== 'app' &&
    (hasSameMachineSpaces || s.space_source === 'herdrem')
  ) {
    items.push({ id: 'move-space', label: 'move to space…', icon: '⇄' });
  }
  if (s.terminal_state === 'finished' && s.capabilities.remove) {
    items.push({ id: 'remove', label: 'delete session', icon: '✕', danger: true });
  }
  return items;
});

function openCtx(pane: Pane, e: Event) {
  e.stopPropagation();
  ctxTarget.value = { backend: 'tui', paneId: pane.pane_id };
  const me = e as MouseEvent;
  ctxPos.value = { x: me.clientX, y: me.clientY };
  ctxOpen.value = true;
}
function openCoreCtx(s: CoreSession, e: Event) {
  e.stopPropagation();
  ctxTarget.value = { backend: 'core', sessionId: s.session_id };
  const me = e as MouseEvent;
  ctxPos.value = { x: me.clientX, y: me.clientY };
  ctxOpen.value = true;
}
function onCtxAction(action: string) {
  const t = ctxTarget.value;
  if (!t) return;
  if (t.backend === 'tui') {
    const pane = agents.agents.find((a) => a.pane_id === t.paneId);
    if (!pane) return;
    switch (action) {
      case 'open':
      case 'refresh':
        openTerminal(pane.pane_id);
        break;
      case 'files':
        if (conn.hasFeature('files') && pane.cwd) {
          openTerminal(pane.pane_id);
          files.openBrowserAt(pane.cwd, pane.cwd, pane.host || 'local', pane.pane_id);
        }
        break;
      case 'interrupt':
        ws.send({ type: 'send_keys', pane_id: pane.pane_id, keys: 'Ctrl+c' });
        break;
      case 'mark-read':
        ws.send({ type: 'mark_pane_read', pane_id: pane.pane_id });
        break;
      case 'mark-agent':
        ws.send({ type: 'kind_override_set', pane_id: pane.pane_id, host: pane.host, display_agent: 'agent' });
        break;
      case 'diff':
        if (conn.hasFeature('git-diff') && pane.cwd) {
          openTerminal(pane.pane_id);
          diff.openDiff(pane.cwd, pane.host || 'local', 'unstaged', '', '', pane.pane_id);
        }
        break;
      case 'status':
        if (conn.hasFeature('git-commit') && pane.cwd) {
          openTerminal(pane.pane_id);
          diff.openDiff(pane.cwd, pane.host || 'local', 'status', '', '', pane.pane_id);
        }
        break;
    }
    return;
  }

  const s = coreSessions.sessions.find((x) => x.session_id === t.sessionId);
  if (!s) return;
  switch (action) {
    case 'open':
      openCoreSession(s.session_id);
      break;
    case 'refresh':
      openCoreSession(s.session_id);
      coreSessions.requestRead(s.session_id);
      break;
    case 'files':
      if (conn.hasFeature('files') && s.capabilities.files && s.cwd) {
        openCoreSession(s.session_id);
        openCoreFiles(s);
      }
      break;
    case 'diff':
      if (conn.hasFeature('git-diff') && s.capabilities.git && s.cwd) {
        openCoreSession(s.session_id);
        diff.openDiff(s.cwd, s.file_host || 'local', 'unstaged', '', '', s.session_id);
      }
      break;
    case 'status':
      if (conn.hasFeature('git-commit') && s.capabilities.git && s.cwd) {
        openCoreSession(s.session_id);
        diff.openDiff(s.cwd, s.file_host || 'local', 'status', '', '', s.session_id);
      }
      break;
    case 'interrupt':
      if (s.capabilities.keys && s.terminal_state !== 'finished') {
        coreSessions.sendKeys(s.session_id, ['ctrl+c']);
      }
      break;
    case 'mark-read':
      if (canMarkCoreSessionRead(s, conn.hasFeature('core-mark-read'))) {
        markCoreRead(s.session_id);
      }
      break;
    case 'move-space':
      moveCoreSession.value = s;
      break;
    case 'remove':
      if (s.terminal_state === 'finished' && s.capabilities.remove) {
        void removeCoreSession(s.session_id);
      }
      break;
  }
}

async function removeCoreSession(sessionId: string) {
  const res = await coreSessions.removeSession(sessionId);
  if (res.ok) {
    if (activeCoreSessionId.value === sessionId) {
      if (splitMode.value) closeTerminal();
      else goBackFromTerm();
    }
  } else if (res.error === 'Not connected.') {
    notify.push({ message: res.error, type: 'info' });
  }
}

/** Create a new shell (split), workspace, or tab pane */
function createPane(
  mode: 'shell' | 'workspace' | 'tab',
  opts: {
    fromPaneId?: string;
    workspaceId?: string;
    direction?: 'right' | 'down';
    host?: string;
    cwd?: string;
    label?: string;
  } = {},
) {
  showNewPane.value = false;
  ws.send({
    type: 'pane_create',
    mode,
    pane_id: opts.fromPaneId,
    workspace_id: opts.workspaceId,
    host: opts.host,
    direction: opts.direction,
    cwd: opts.cwd,
    label: opts.label,
    ...operationFields(),
  });
}

// --- command palette ---
function onPaletteOpenSpace(ref: SpaceRef) {
  const wantKey = spaceKey(ref);
  if (!agents.filtered.some((a) => paneSpaceKey(a) === wantKey)) {
    showPaletteFilterNotice(`Workspace "${ref.workspace_id}" (${ref.host}) is hidden by the current home filters. Clear or adjust filters to open it.`);
    return;
  }
  paletteNotice.value = '';
  if (view.value === 'term' && !splitMode.value) closeTerminal();
  setViewMode('spaces');
  activeCoreSpaceKey.value = null;
  activeSpace.value = ref;
}
function onPaletteOpenCoreSpace(key: string) {
  const hasVisibleSession = filteredCoreSessions.value.some((s) => coreSpaceKeyForSession(s) === key);
  const hasDeclaredSpace = !hasActiveFilters.value && coreSessions.spaces.some((sp) => coreSpaceKeyForInfo(sp) === key);
  if (!hasVisibleSession && !hasDeclaredSpace) {
    showPaletteFilterNotice('Core space is hidden by the current home filters. Clear or adjust filters to open it.');
    return;
  }
  paletteNotice.value = '';
  if (view.value === 'term' && !splitMode.value) closeTerminal();
  setViewMode('spaces');
  activeSpace.value = null;
  activeCoreSpaceKey.value = key;
}
function onPaletteCommand(id: string) {
  if (id === 'new-workspace') createPane('workspace');
  else if (id === 'new-shell') newTUISession();
  else if (id === 'new-core-space') showCreateCoreSpace.value = true;
  else if (id === 'new-core-session') {
    newCoreModalOpts.value = null;
    showNewCoreModal.value = true;
  }
}
function onPaletteWorkspaceMenu(ref: SpaceRef) {
  const wantKey = spaceKey(ref);
  if (!agents.filtered.some((a) => paneSpaceKey(a) === wantKey)) {
    showPaletteFilterNotice(`Workspace "${ref.workspace_id}" (${ref.host}) is hidden by the current home filters. Clear or adjust filters to open its menu.`);
    return;
  }
  paletteNotice.value = '';
  if (view.value === 'term' && !splitMode.value) closeTerminal();
  setViewMode('spaces');
  activeSpace.value = null;
  activeCoreSpaceKey.value = null;
  spaceMenuRequest.value = ref;
}

/** Open the tunnel manager panel from the + dropdown */
function openTunnelPanel() {
  showNewPane.value = false;
  tunnelsStore.togglePanel();
}

/** Create a new tab session in the active (or most recent) TUI space. */
function newTUISession() {
  const target = defaultTUISessionTarget.value;
  if (!target) return;
  createPane('tab', { workspaceId: target.workspaceId, host: target.host });
}

// --- relay switching ---
function onSwitchRelay(id: string) {
  showRelaySwitch.value = false;
  view.value = 'list';
  activeSpace.value = null;
  activeCoreSpaceKey.value = null;
  showCreateCoreSpace.value = false;
  moveCoreSession.value = null;
  spaceMenuRequest.value = null;
  paletteNotice.value = '';
  bootToken.value = '';
  revealBootToken.value = false;
  switchTo(id);
}

function submitBootToken() {
  const token = bootToken.value.trim();
  if (token) {
    boot(token);
    bootToken.value = '';
    revealBootToken.value = false;
  }
}
function onEditCommands(section: 'shell_cmds' | 'skills' | 'agent_cmds') {
  settingsSection.value = section;
  showSettings.value = true;
}
function onSettingsSwitched() {
  view.value = 'list';
  activeSpace.value = null;
  activeCoreSpaceKey.value = null;
  showCreateCoreSpace.value = false;
  moveCoreSession.value = null;
  spaceMenuRequest.value = null;
  paletteNotice.value = '';
  bootToken.value = '';
  revealBootToken.value = false;
}

// --- file open (M3 preview) ---
function onOpenFile(p: { path: string; line: number | null; paneId: string }) {
  if (!conn.hasFeature('files')) {
    notify.push({ message: `file preview needs relay "files" (M3): ${p.path.split('/').pop()}`, type: 'info' });
    return;
  }
  const pane = agents.agents.find((a) => a.pane_id === p.paneId);
  // resolve relative paths against the pane's cwd
  let full = p.path;
  if (!full.startsWith('/') && pane?.cwd) {
    full = (pane.cwd.replace(/\/+$/, '') + '/' + full).replace(/\/+/g, '/');
  }
  files.openPath(full, pane?.cwd || '/', pane?.host || 'local', p.line, p.paneId);
}

function onOpenCoreFile(p: { path: string; line: number | null; sessionId: string }) {
  if (!conn.hasFeature('files')) {
    notify.push({ message: `file preview needs relay "files" (M3): ${p.path.split('/').pop()}`, type: 'info' });
    return;
  }
  const s = coreSessions.sessions.find((x) => x.session_id === p.sessionId);
  if (!s || !s.capabilities.files || !s.cwd) return;
  let full = p.path;
  if (!full.startsWith('/')) {
    full = (s.cwd.replace(/\/+$/, '') + '/' + full).replace(/\/+/g, '/');
  }
  files.openPath(full, s.cwd, s.file_host || 'local', p.line, s.session_id);
}

// Opening the directory from the preview (path node or toggle) raises it above
// the preview on every layout: on mobile via the .directory-over-preview class
// (drops the preview z-index), on desktop by rendering the browser as a float
// overlay (z-index 80 > preview 75) through the docked-prop override below.
function onOpenPreviewDirectory(p: { path: string; root: string; host: string }) {
  files.openBrowserAt(p.path, p.root, p.host, files.preview?.paneId || '');
  directoryOverPreview.value = true;
}

function onTogglePreviewDirectory(p: { path: string; root: string; host: string }) {
  if (files.browserOpen) {
    files.closeBrowser();
    directoryOverPreview.value = false;
    return;
  }
  onOpenPreviewDirectory(p);
}

// The directory is a temporary picker next to the preview: once a file is
// opened from it, dismiss it so the preview is visible instead of hiding
// behind the overlay. Only a docked desktop directory stays (it shares the
// row with the preview); on mobile the panel is always an overlay, so it
// closes in every state.
function onPreviewOpenedFromBrowser() {
  if (!directoryDocked.value) {
    files.closeBrowser();
  }
  directoryOverPreview.value = false;
}

// Dock button: the only place that toggles the user's docked/float preference.
function onBrowserDock() {
  files.toggleDocked();
}

onMounted(() => {
  unsubMsg = ws.onMessage((msg: ServerMessage) => {
    handleMessage(msg);
    applySessionMessage(msg);
    if (msg.type === 'error' && (msg.op === 'session_rename' || msg.op === 'workspace_move' || msg.op === 'session_close' || msg.op === 'worktree_list' || msg.op === 'worktree_create' || msg.op === 'worktree_open' || msg.op === 'worktree_remove')) {
      notify.push({ message: msg.message, type: 'info' });
    }
    if (msg.type === 'todos') todo.setAll(msg.todos);
    if (msg.type === 'todo_updated') {
      todo.updateItem(msg.todo, msg.deleted);
      if (msg.req_id) todo.confirm(msg.req_id);
    }
    if (msg.type === 'error' && msg.op === 'todo_set') {
      todo.fail(msg.req_id, msg.message);
      notify.push({ message: `todo failed: ${msg.message}`, type: 'info' });
    }
    if (msg.type === 'history') cmdHistory.applySnapshot(msg.entries);
    if (msg.type === 'history_added') cmdHistory.applyAdded(msg.entry);
    if (msg.type === 'history_removed') cmdHistory.applyRemoved(msg.kind, msg.text);
    if (msg.type === 'history_cleared') cmdHistory.applyCleared(msg.kind, msg.host, msg.workspace_id);
    if (msg.type === 'history_favorited') cmdHistory.applyFavorited(msg.kind, msg.text, msg.favorite, msg.host, msg.workspace_id, msg.everywhere);
    if (msg.type === 'tunnels') tunnelsStore.setTunnels(msg.tunnels || []);
    if (msg.type === 'tunnel_updated') {
      tunnelsStore.updateTunnel(msg.tunnel);
      if (msg.req_id) tunnelsStore.confirm(msg.req_id);
    }
    if (msg.type === 'pane_content') {
      // route preview reads to the previews store, terminal reads to the terminal
      if (msg.purpose === 'preview') previews.setPreview(msg.pane_id, msg.content);
      else if (conn.hasFeature('incremental-terminal'))
        term.setContent(
          msg.pane_id,
          msg.content,
          msg.append === true,
          msg.rev,
          msg.base_rev,
          msg.poll === true,
          msg.gen,
          msg.base_gen,
          msg.epoch,
        );
      else term.setContent(msg.pane_id, msg.content);
    }
    if (msg.type === 'agents') {
      notify.processSnapshot(msg.agents || []);
      // Open the terminal for a freshly created pane once it appears in an
      // agents snapshot (poller has learned its host by then).
      if (pendingOpenPane && msg.agents?.some((a) => a.pane_id === pendingOpenPane)) {
        openTerminal(pendingOpenPane);
        pendingOpenPane = null;
      }
    }
    if (msg.type === 'prefs' || msg.type === 'prefs_updated') prefs.setPrefs(msg.prefs);
    if (msg.type === 'prefs_updated') prefs.confirmSaves(msg.req_id);
    if (msg.type === 'error' && msg.op === 'prefs_set') {
      prefs.failSaves(msg.message, msg.req_id);
      notify.push({ message: `save failed: ${msg.message}`, type: 'info' });
    }
    if (msg.type === 'file_listing') files.setListing(msg.path, msg.entries || [], msg.req_id);
    if (msg.type === 'file_content') files.setContent(msg);
    if (msg.type === 'git_diff_content') diff.setDiffContent(msg);
    if (msg.type === 'git_log_result') diff.setLogResult(msg);
    if (msg.type === 'git_log_view_result') diff.setLogViewResult(msg);
    if (msg.type === 'git_blame_result') files.setBlameResult(msg);
    if (msg.type === 'git_status_result') diff.setStatusResult(msg);
    if (msg.type === 'git_commit_result') diff.setCommitResult(msg);
    if (msg.type === 'git_sync_result') diff.setSyncResult(msg);
    if (msg.type === 'error' && (msg.op === 'git_status' || msg.op === 'git_stage' || msg.op === 'git_discard')) diff.setStatusError(msg.req_id, msg.message);
    if (msg.type === 'error' && msg.op === 'git_sync') diff.setSyncError(msg.req_id, msg.message);
    if (msg.type === 'error' && msg.op === 'file_list') files.setListError(msg.req_id);
    // A term link may point at a directory: the relay reports key "is_dir"
    // and the pending preview becomes a directory-panel open instead.
    if (msg.type === 'error' && msg.op === 'file_read') {
      if (msg.key === 'is_dir') files.previewIsDir(msg.req_id);
      else files.setPreviewError(msg.req_id);
    }
    if (msg.type === 'error' && msg.op === 'git_diff') diff.setDiffError(msg.req_id);
    if (msg.type === 'error' && msg.op === 'git_log') diff.setLogError(msg.req_id);
    if (msg.type === 'error' && msg.op === 'git_log_view') diff.setLogViewError(msg.req_id);
    if (msg.type === 'error' && msg.op === 'git_blame') files.setBlameError(msg.req_id, msg.message);
    if (msg.type === 'error' && (msg.op === 'mark_pane_read' || msg.op === 'core_session_mark_read')) {
      notify.push({ message: `failed to mark idle: ${msg.message}`, type: 'info' });
    }
    if (msg.type === 'pane_created') {
      // The poller learns the new pane on its next poll (~3s). Prefer opening
      // immediately when the pane is already in the agents store (the snapshot
      // may have arrived before pane_created); otherwise wait for a
      // snapshot containing it.
      if (agents.agents.some((a) => a.pane_id === msg.pane_id)) {
        openTerminal(msg.pane_id);
      } else {
        pendingOpenPane = msg.pane_id;
      }
      const label = msg.mode === 'workspace' ? 'space' : msg.mode === 'tab' ? 'session' : 'shell';
      notify.push({ message: `new ${label} created`, type: 'info' });
    }
    if (msg.type === 'error' && msg.op === 'pane_create') {
      notify.push({ message: `failed to create pane: ${msg.message}`, type: 'info' });
    }
    if (msg.type === 'error' && msg.op === 'tunnel_create') {
      // A req-scoped error belongs to exactly one pending op and surfaces
      // through it — a stale or foreign req_id must not overwrite the legacy
      // lastCreateError slot that an unrelated in-flight create reads.
      if (msg.req_id) tunnelsStore.fail(msg.req_id, msg.message);
      else tunnelsStore.handleCreateError(msg.message);
      notify.push({ message: `failed to create tunnel: ${msg.message}`, type: 'info' });
    }
    if (msg.type === 'core_sessions') {
      coreSessions.applySnapshot(msg);
      notify.processCoreSnapshot(msg.sessions || []);
      if (pendingOpenCoreSession && msg.sessions?.some((s) => s.session_id === pendingOpenCoreSession)) {
        openCoreSession(pendingOpenCoreSession);
        pendingOpenCoreSession = null;
      }
    }
    if (msg.type === 'core_session_detail') coreSessions.applyDetail(msg);
    if (msg.type === 'core_session_content') coreSessions.applyContent(msg);
    if (msg.type === 'core_session_ack') coreSessions.applyAck(msg);
    if (msg.type === 'core_attach_opened') coreSessions.applyAttachOpened(msg);
    if (msg.type === 'core_attach_resize') coreSessions.applyAttachResize(msg);
    if (msg.type === 'core_attach_data') coreSessions.applyAttachData(msg);
    if (msg.type === 'core_attach_closed') coreSessions.applyAttachClosed(msg);
    if (msg.type === 'core_session_started') {
      coreSessions.applyStarted(msg);
      if (msg.session?.session_id && coreSessions.sessions.some((s) => s.session_id === msg.session.session_id)) {
        openCoreSession(msg.session.session_id);
      }
      if (msg.note) notify.push({ message: msg.note, type: 'info' });
    }
    if (msg.type === 'error' && msg.op.startsWith('core_')) {
      coreSessions.applyError(msg);
      // A not_found on close/focus/resize just means the attach stream is
      // already gone server-side — the store already reconciled state.
      if (msg.key === 'not_found' && ['core_attach_close', 'core_attach_focus', 'core_attach_resize'].includes(msg.op)) return;
      notify.push({ message: msg.message, type: 'info' });
    }
  });
  notify.ensurePermission();
  // PWA: intercept the back button in the installed app
  if (isStandalone()) {
    // a tap that refills the trap makes the next back show the toast again
    trap.arm(backHandler, backDepth, clearExitToast);
    // Opening a layer happens inside the tap that opened it, so the entries
    // for the new depth still count as user-initiated (the trap checks).
    watch(backDepth, () => trap.topUp());
  }
  boot();

  // Desktop: global click handler to close TodoPanel when clicking outside it.
  // (Settings already has its own backdrop; FileBrowser is handled by onTermAreaClick.)
  function onDocClick(e: MouseEvent) {
    if (!isDesktop.value) return;
    const target = e.target as HTMLElement;
    // Ignore clicks on disconnected elements (unmounted during click handler, e.g. edit button in Todo)
    if (!target || !target.isConnected) return;
    // Ignore clicks on the term header — those are panel toggle buttons
    if (target.closest('.term-head')) return;
    // Close todo panel if open and click is outside it
    const todoPanel = document.querySelector('.todo-panel');
    if (todoPanel && !todoPanel.contains(target)) {
      document.dispatchEvent(new CustomEvent('close-todo-panel'));
    }
  }
  document.addEventListener('click', onDocClick);
});

/** backDepth counts the back presses backHandler needs to reach the root view
 *  (mirrors closeTopLayer + term + space). */
function backDepth(): number {
  const layers = [
    showHelp.value,
    showTodoManager.value,
    showSettings.value,
    showNewPane.value,
    showNewCoreModal.value,
    showCreateCoreSpace.value,
    Boolean(moveCoreSession.value),
    ctxOpen.value,
    showRelaySwitch.value,
    diff.open,
    !!files.preview,
    files.browserOpen,
  ];
  let n = layers.filter(Boolean).length;
  if (files.browserOpen) n += files.breadcrumbs.length; // one back per directory level
  if (diff.canBack) n++; // file diff opened from status returns there first
  if (view.value === 'term') n++;
  if (activeSpace.value || activeCoreSpaceKey.value) n++;
  return n;
}

/** closes the topmost UI layer on back; returns true if something was closed */
function backHandler(): boolean {
  // replaceState normalizes the popped-to entry so stale view entries
  // (e.g. a 'term' entry left after closeTerminal) can't confuse later backs.
  if (closeTopLayer()) {
    history.replaceState({ view: currentStateName() }, '');
    return true;
  }
  if (view.value === 'term') {
    closeTerminal();
    clearExitToast();
    history.replaceState({ view: currentStateName() }, '');
    return true;
  }
  if (activeSpace.value || activeCoreSpaceKey.value) {
    activeSpace.value = null;
    activeCoreSpaceKey.value = null;
    clearExitToast();
    history.replaceState({ view: currentStateName() }, '');
    return true;
  }
  // At root: first back shows the exit toast, second back exits for real
  if (exitToast.value) {
    exitToast.value = false;
    exiting = true;
    history.back(); // pop the remaining root entry → actually leave the PWA
    return false; // disarm the trap
  }
  exitToast.value = true;
  if (exitToastTimer) clearTimeout(exitToastTimer);
  exitToastTimer = null;
  // With the trap's last entry spent, the next system back leaves at once
  // and nothing can be pushed until the user taps. A toast that timed out
  // would hide that, so it stays until a tap refills the trap and clears it
  // (the back after that shows it again).
  if (trap.hasCredit()) {
    exitToastTimer = setTimeout(() => {
      exitToast.value = false;
    }, 2500);
  }
  return true;
}

onUnmounted(() => {
  unsubMsg?.();
  trap.disarm();
  conn.disconnect();
});
</script>

<template>
  <div v-if="showBootAuth" class="boot-splash">
    <div class="boot-splash-inner">
      <img src="/brand-mark.png" alt="" width="64" height="58" aria-hidden="true" />
      <form class="relay-auth-form" @submit.prevent="submitBootToken">
        <h2>relay token required</h2>
        <p class="relay-auth-target">
          <strong class="relay-auth-name">{{ currentRelayName }}</strong>
          <span class="relay-auth-url">{{ conn.url }}</span>
        </p>
        <p>Enter HERDREM_TOKEN for this relay.</p>
        <label for="boot-relay-token">Relay token</label>
        <input
          id="boot-relay-token"
          v-model="bootToken"
          class="relay-auth-input"
          :type="revealBootToken ? 'text' : 'password'"
          autocomplete="current-password"
          required
          autofocus
        />
        <button
          type="button"
          class="relay-token-toggle"
          :aria-pressed="revealBootToken"
          @click="revealBootToken = !revealBootToken"
        >{{ revealBootToken ? 'hide token' : 'show token' }}</button>
        <button class="relay-auth-button" type="submit">connect</button>
      </form>
      <div class="boot-relay-list" aria-label="Other relays">
        <button
          v-for="r in relays.relays.filter((relay) => relay.id !== relays.currentId)"
          :key="r.id"
          :data-relay-id="r.id"
          type="button"
          @click="onSwitchRelay(r.id)"
        >switch to {{ r.name || relayHostLabel(r.url) }}</button>
        <button type="button" @click="showSettings = true">manage relays…</button>
      </div>
    </div>
  </div>
  <!-- Boot splash: shown until the first WS hello arrives, and while the
       post-timeout auth probe is still in flight, so a cross-origin
       rejection does not flash the empty app. The gate is !booted (not
       status==='connecting') so the reconnect loop of a rejected or
       restarting relay keeps the splash instead of oscillating
       splash ↔ empty app on every retry. If hello doesn't arrive within 5s
       (see connection.ts bootTimer), booted becomes true. The auth probe
       that follows is capped (AUTH_PROBE_MS); when that fetch never
       settles the main UI still renders so the user can access relay
       switch and settings. A timed-out probe is unreachable: no token
       page and no disconnect. -->
  <div v-else-if="(!conn.booted || authProbePending) && !hasCachedList" class="boot-splash">
    <div class="boot-splash-inner">
      <img src="/brand-mark.png" alt="" width="64" height="58" aria-hidden="true" />
      <div class="boot-spinner"></div>
    </div>
  </div>
  <div v-else class="app">
    <header
      ref="topbarEl"
      class="topbar"
      :class="{
        'hide-mobile': hideTopbarOnMobile,
        'auto-hidden': hideHeader,
        'dropdown-open': showRelaySwitch || showNewPane,
      }"
    >
      <div class="brand">
        <img class="brand-mark" src="/brand-mark.png" alt="" width="24" height="22" aria-hidden="true" />
        <h1 :title="appTitle">{{ appTitle }}</h1>
      </div>

      <div class="topbar-right">
        <div class="relay-chip-wrap">
          <button
            class="relay-chip"
            :class="conn.status"
            aria-label="Switch relay"
            @click="showRelaySwitch = !showRelaySwitch"
          >
            <span class="rc-dot" aria-hidden="true"></span>
            <span class="rc-name">{{ currentRelayName }}</span>
            <span class="rc-caret">▾</span>
          </button>
          <div v-if="showRelaySwitch" class="relay-pop" @click.stop>
            <button
              v-for="r in relays.relays"
              :key="r.id"
              class="relay-pop-item"
              :class="{ on: r.id === relays.currentId }"
              @click="onSwitchRelay(r.id)"
            >
              {{ r.name || relayHostLabel(r.url) }}
            </button>
            <button
              class="relay-pop-item manage"
              @click="
                showRelaySwitch = false;
                showSettings = true;
              "
            >
              manage…
            </button>
          </div>
        </div>

        <div v-if="hasTUICreate || hasCoreCreate || conn.hasFeature('tunnels')" class="new-pane-wrap">
          <button
            ref="createButtonEl"
            class="top-icon"
            :class="{ 'has-badge': tunnelsStore.activeCount > 0 }"
            type="button"
            aria-label="Create"
            title="Create"
            :aria-expanded="showNewPane"
            :aria-controls="showNewPane ? 'app-create-menu' : undefined"
            @click="showNewPane = !showNewPane"
          >
            +
          </button>
          <div v-if="showNewPane" id="app-create-menu" class="new-pane-pop" @click.stop>
            <template v-if="hasCoreCreate">
              <div v-if="showCreateSections" class="new-pane-section" role="presentation">Core</div>
              <button
                v-if="canManageCoreSpaces"
                type="button"
                class="new-pane-item"
                data-create="core-space"
                @click="showNewPane = false; showCreateCoreSpace = true"
              >
                <span class="np-icon" aria-hidden="true">⊞</span>
                <span class="np-label">New space</span>
              </button>
              <button
                type="button"
                class="new-pane-item"
                data-create="core-session"
                @click="showNewPane = false; newCoreModalOpts = null; showNewCoreModal = true"
              >
                <span class="np-icon" aria-hidden="true">◉</span>
                <span class="np-label">New session</span>
              </button>
            </template>

            <template v-if="hasTUICreate">
              <div v-if="showCreateSections" class="new-pane-section" role="presentation">TUI</div>
              <button type="button" class="new-pane-item" data-create="tui-space" @click="createPane('workspace')">
                <span class="np-icon" aria-hidden="true">⊞</span>
                <span class="np-label">New space</span>
              </button>
              <button
                v-if="defaultTUISessionTarget"
                type="button"
                class="new-pane-item"
                data-create="tui-session"
                @click="newTUISession"
              >
                <span class="np-icon" aria-hidden="true">◉</span>
                <span class="np-label">New session</span>
              </button>
            </template>

            <template v-if="conn.hasFeature('tunnels')">
              <div v-if="hasCoreCreate || hasTUICreate" class="new-pane-sep" role="separator"></div>
              <button type="button" class="new-pane-item" data-create="tunnel" @click="openTunnelPanel">
                <span class="np-icon" aria-hidden="true">⊕</span>
                <span class="np-label">Tunnel</span>
              </button>
            </template>
          </div>
        </div>

        <button v-if="isDesktop" class="top-icon" aria-label="Keyboard shortcuts" :title="helpTitle" @click="showHelp = true">?</button>
        <button class="top-icon" aria-label="Settings" :title="settingsTitle" @click="showSettings = true">⚙</button>
      </div>
    </header>

    <main
      class="main"
      :class="{
        split: splitMode,
        'files-docked': files.browserOpen && directoryDocked,
        'has-file-preview': files.preview,
        'directory-over-preview': directoryOverPreview,
      }"
    >
      <div v-if="view === 'term' && !splitMode" class="term-wrap" @click="onTermAreaClick">
        <CoreSessionView
          v-if="activeCoreSessionId"
          :key="activeCoreSessionId"
          :session-id="activeCoreSessionId"
          :underlay-els="termUnderlayEls"
          @back="goBackFromTerm"
          @open-files="openCoreFiles"
          @open-git="openCoreGit"
          @open-file="onOpenCoreFile"
          @edit-commands="onEditCommands"
          @open-settings="showSettings = true"
        />
        <TermView
          v-else
          :pane-id="activePaneId"
          :underlay-els="termUnderlayEls"
          @back="goBackFromTerm"
          @open-file="onOpenFile"
          @edit-commands="onEditCommands"
          @open-settings="showSettings = true"
        />
      </div>

      <!-- Agent list / unified Workstream -->
      <div
        v-if="splitMode || view !== 'term'"
        ref="listPaneEl"
        :class="splitMode ? 'split-list' : 'list-wrap'"
        @click="
          showRelaySwitch = false;
          showNewPane = false;
          files.closeBrowser();
        "
      >
        <div class="list-view view-enter">
          <div ref="listHeadEl" class="list-head" :class="{ 'auto-hidden': hideHeader }">
            <div class="head-counts">
              <span class="count-group"
                ><span class="count agents">{{ visibleAgentCount }}</span
                ><span class="label">agents</span></span
              >
              <span class="count-sep">·</span>
              <span class="count-group"
                ><span class="count shells">{{ visibleShellCount }}</span
                ><span class="label">shells</span></span
              >
            </div>
            <div class="head-actions">
              <span v-if="visibleBlockedCount" class="blocked-note">⚠ {{ visibleBlockedCount }}</span>
              <ViewModeControls
                :mode="viewMode"
                @change="setViewMode"
                @manage-todos="showTodoManager = true"
              />
            </div>
          </div>

          <AgentFilters
            ref="filtersRef"
            :class="{ 'auto-hidden': hideHeader }"
            :core-counts="coreStatusCounts"
            :extra-agent-types="coreAgentTypes"
          />

          <div v-if="hasCoreFeature && (coreSessions.degradedSources.length > 0 || coreSessions.runNote)" class="core-source-bar">
            <div
              v-for="src in coreSessions.degradedSources"
              :key="src.instance_id"
              class="source-alert"
              :class="src.health"
              role="status"
            >
              Core <strong>{{ src.instance_id }}</strong>
              {{ src.health === 'incompatible' ? 'Incompatible' : 'Offline (reconnecting)' }}
              <span v-if="src.detail">— {{ src.detail }}</span>
            </div>
            <div v-if="coreSessions.runNote" class="source-alert warn" role="status">
              {{ coreSessions.runNote }}
            </div>
          </div>

          <div ref="listScrollEl" class="list-scroll" @scroll.passive="onListScroll">
            <p v-if="paletteNotice" class="filter-notice" role="status">{{ paletteNotice }}</p>
            <SpaceView
              v-if="viewMode === 'spaces'"
              v-model="activeSpace"
              v-model:core-space="activeCoreSpaceKey"
              :agents="showTUISessions ? agents.filtered : []"
              :core-sessions="filteredCoreSessions"
              :core-spaces="showCoreSessions ? coreSessions.spaces : []"
              :core-sources="showCoreSessions ? coreSessions.sources : []"
              :now="now"
              :active-pane-id="splitMode ? activePaneId : ''"
              :active-core-session-id="splitMode ? activeCoreSessionId : ''"
              :can-create-pane="showTUISessions && conn.hasFeature('pane-create')"
              :can-manage="showTUISessions && conn.hasFeature('session-manage')"
              :can-worktree="showTUISessions && conn.hasFeature('worktree')"
              :include-empty-core-spaces="showCoreSessions && !hasActiveFilters"
              :can-manage-core-spaces="showCoreSessions && canManageCoreSpaces"
              :can-core-approve="conn.hasFeature('core-approval')"
              :can-core-mark-read="conn.hasFeature('core-mark-read')"
              :just-done-ids="justDonePanes"
              :menu-space="spaceMenuRequest"
              :uncommitted-notice="uncommittedListNotice"
              :uncommitted-empty-message="uncommittedEmptyText"
              @open-terminal="openTerminal"
              @open-core="openCoreSession"
              @open-core-ctx="openCoreCtx"
              @back="onSpaceBack"
              @new-tab="onSpaceNewTab"
              @new-core-session="openNewCoreModalForSpace"
              @menu-opened="spaceMenuRequest = null"
            />

            <div v-else class="agent-list">
              <div v-if="uncommittedListNotice && unifiedListEntries.length > 0" class="filter-notice" role="status">
                {{ uncommittedListNotice }}
              </div>
              <div
                v-if="(!showTUISessions || agents.filtered.length === 0) && filteredCoreSessions.length === 0"
                class="empty"
                role="status"
              >
                <div class="glyph" aria-hidden="true">⌀</div>
                <div class="title">{{ uncommittedOnlyUnavailable ? 'Git status temporarily unavailable' : 'No agents match' }}</div>
                <div class="hint">{{ uncommittedOnlyUnavailable ? 'Click changed again to clear this filter.' : 'Adjust filters, start herdr, or install a notification plugin.' }}</div>
              </div>

              <template v-for="entry in unifiedListEntries" :key="entry.key">
                <SessionCard
                  v-if="entry.backend === 'core'"
                  :item="coreSessionToCard(entry.session)"
                  :active="splitMode && entry.session.session_id === activeCoreSessionId"
                  :just-done="justDonePanes.has(entry.session.session_id)"
                  :now="now"
                  :aria-label="`Open Core session ${coreSessionTitle(entry.session)}`"
                  @open="openCoreSession(entry.session.session_id)"
                >
                  <template #extra>
                    <p v-if="entry.session.agent_state === 'blocked' && entry.session.raw_status?.msg" class="qa-note">
                      {{ entry.session.raw_status.msg }}
                    </p>
                    <template v-if="entry.session.terminal_state !== 'finished' && entry.session.agent_state === 'blocked' && coreApprovalFor(entry.session.session_id)">
                      <span class="qa-checked">Verified</span>
                      <p v-if="coreSessions.approvalNote(entry.session.session_id)" class="qa-note" role="status">
                        {{ coreSessions.approvalNote(entry.session.session_id) }}
                      </p>
                      <div class="quick-approve" @click.stop>
                        <button
                          v-for="opt in coreApprovalFor(entry.session.session_id)!.options.slice(0, 3)"
                          :key="opt.index"
                          type="button"
                          class="qa-btn"
                          :class="opt.tone === 'yes' || opt.tone === 'no' ? opt.tone : 'neutral'"
                          :disabled="coreSessions.isApproving(entry.session.session_id)"
                          :title="opt.full || opt.label"
                          @click="coreQuickApprove(entry.session.session_id, opt.index)"
                        >
                          {{ qaShort(opt.label) }}
                        </button>
                      </div>
                    </template>
                  </template>
                  <template #right>
                    <button
                      v-if="canMarkCoreSessionRead(entry.session, conn.hasFeature('core-mark-read'))"
                      class="mark-read"
                      aria-label="Mark as read"
                      title="Mark as read"
                      @click.stop="markCoreRead(entry.session.session_id)"
                    >
                      ✓
                    </button>
                    <button
                      v-else
                      class="ctx-trigger"
                      aria-label="More actions"
                      title="More actions"
                      @click="openCoreCtx(entry.session, $event)"
                    >
                      ⋯
                    </button>
                  </template>
                </SessionCard>

                <SessionCard
                  v-else
                  :item="tuiPaneToCard(entry.pane)"
                  :active="splitMode && entry.pane.pane_id === activePaneId"
                  :just-done="justDonePanes.has(entry.pane.pane_id)"
                  :now="now"
                  :aria-label="`Open terminal for ${entry.pane.project || entry.pane.agent || entry.pane.pane_id}`"
                  @open="openTerminal(entry.pane.pane_id)"
                >
                  <template #extra>
                    <pre v-if="bucket(entry.pane.status) === 'blocked' && entry.pane.prompt" class="qa-prompt">{{ entry.pane.prompt }}</pre>
                    <span v-if="bucket(entry.pane.status) === 'blocked' && promptChecked(entry.pane)" class="qa-checked">Verified</span>
                    <p v-if="bucket(entry.pane.status) === 'blocked' && approvalNotes[entry.pane.pane_id]" class="qa-note" role="status">
                      {{ approvalNotes[entry.pane.pane_id] }}
                    </p>

                    <div v-if="bucket(entry.pane.status) === 'blocked'" class="quick-approve" @click.stop>
                      <template v-if="entry.pane.options && entry.pane.options.length">
                        <button
                          v-for="(opt, i) in entry.pane.options.slice(0, 3)"
                          :key="opt"
                          class="qa-btn"
                          :class="qaTone(opt, entry.pane.option_labels?.[i])"
                          @click="quickApprove(entry.pane.pane_id, opt)"
                        >
                          {{ qaShort(entry.pane.option_labels?.[i] || opt) }}
                        </button>
                      </template>
                      <template v-else>
                        <button
                          class="qa-btn yes"
                          aria-label="Approve"
                          :title="approveTitle"
                          @click="quickApprove(entry.pane.pane_id, 'y')"
                        >
                          y
                        </button>
                        <button class="qa-btn no" aria-label="Deny" :title="denyTitle" @click="quickApprove(entry.pane.pane_id, 'n')">
                          n
                        </button>
                      </template>
                    </div>
                  </template>

                  <template #right>
                    <button
                      v-if="canMarkRead(entry.pane)"
                      class="mark-read"
                      aria-label="Mark as read"
                      title="Mark as read"
                      @click.stop="markRead(entry.pane.pane_id)"
                    >
                      ✓
                    </button>
                    <button
                      v-else
                      class="ctx-trigger"
                      aria-label="More actions"
                      title="More actions"
                      @click="openCtx(entry.pane, $event)"
                    >
                      ⋯
                    </button>
                  </template>
                </SessionCard>
              </template>
            </div>
          </div>
        </div>
      </div>

      <div v-if="splitMode" class="split-term" @click="onTermAreaClick">
        <CoreSessionView
          v-if="activeCoreSessionId"
          :key="activeCoreSessionId"
          :session-id="activeCoreSessionId"
          :underlay-els="termUnderlayEls"
          @back="closeTerminal"
          @open-files="openCoreFiles"
          @open-git="openCoreGit"
          @open-file="onOpenCoreFile"
          @edit-commands="onEditCommands"
          @open-settings="showSettings = true"
        />
        <TermView
          v-else
          :key="activePaneId"
          :pane-id="activePaneId"
          :underlay-els="termUnderlayEls"
          @back="closeTerminal"
          @open-file="onOpenFile"
          @open-settings="showSettings = true"
        />
      </div>
      <FileBrowser
        v-if="files.browserOpen"
        :docked="directoryDocked"
        @close="
          files.closeBrowser();
          directoryOverPreview = false;
        "
        @preview-opened="onPreviewOpenedFromBrowser"
        @dock="onBrowserDock"
      />
      <div v-if="files.preview" class="file-preview-panel">
        <FilePreview
          :directory-open="files.browserOpen"
          @close="files.closePreview()"
          @open-directory="onOpenPreviewDirectory"
          @toggle-directory="onTogglePreviewDirectory"
        />
      </div>
      <div v-if="diff.open" class="diff-preview-panel">
        <DiffPreview />
      </div>
    </main>

    <div v-if="needRefresh && !updateDismissed" ref="swUpdateEl" class="sw-update" role="status">
      <span>new version available</span>
      <button class="sw-update-go" type="button" :disabled="swUpdating" @click="onUpdateReload">
        {{ swUpdating ? 'updating…' : 'update & reload' }}
      </button>
      <button
        class="sw-update-x"
        type="button"
        aria-label="Dismiss update notice"
        @click="updateDismissed = true"
      >
        ✕
      </button>
    </div>

    <ContextMenu
      v-if="ctxMenuItems.length > 0"
      :items="ctxMenuItems"
      :open="ctxOpen"
      :pos="ctxPos"
      @close="ctxOpen = false"
      @action="onCtxAction"
    />
    <TunnelPanel v-if="tunnelsStore.showPanel" />
    <NewCoreSessionModal
      v-if="showNewCoreModal"
      :initial-instance-id="newCoreModalOpts?.instanceId"
      :initial-machine-id="newCoreModalOpts?.machineId"
      :initial-space-id="newCoreModalOpts?.spaceId"
      :initial-cwd="newCoreModalOpts?.cwd"
      @close="closeNewCoreModal"
    />
    <CoreSpaceDialog
      v-if="showCreateCoreSpace"
      mode="create"
      @close="closeCreateCoreSpace"
    />
    <CoreSpaceDialog
      v-if="moveCoreSession"
      mode="move"
      :session="moveCoreSession"
      @close="moveCoreSession = null"
    />
    <TodoManager v-if="showTodoManager" :initial-binding="todoScope" @close="showTodoManager = false" />
    <ShortcutHelp v-if="showHelp" @close="showHelp = false" />
    <CommandPalette
      v-if="showPalette"
      :panes="showTUISessions ? agents.agents : []"
      :core-sessions="showCoreSessions ? coreSessions.sessions : []"
      :core-spaces="showCoreSessions ? coreSessions.spaces : []"
      :can-create="showTUISessions && conn.hasFeature('pane-create')"
      :can-create-core="hasCoreCreate"
      :can-create-core-space="canManageCoreSpaces"
      :can-worktree="conn.hasFeature('worktree')"
      @close="showPalette = false"
      @open-pane="openTerminal"
      @open-core="openCoreSession"
      @open-space="onPaletteOpenSpace"
      @open-core-space="onPaletteOpenCoreSpace"
      @command="onPaletteCommand"
      @workspace-menu="onPaletteWorkspaceMenu"
    />

    <div class="toast-stack" :style="{ '--update-bar-h': updateBarH + 'px' }" aria-live="polite">
      <div v-for="t in toasts" :key="t.id" class="toast" :class="t.type" @click="notify.dismissToast(t.id)">
        {{ t.message }}
      </div>
      <div v-if="exitToast" class="toast exit-toast" @click="exitToast = false">press back again to exit</div>
    </div>
  </div>
  <SettingsPanel
    v-if="showSettings"
    :focus-section="settingsSection"
    @close="
      showSettings = false;
      settingsSection = null;
    "
    @switched="onSettingsSwitched"
  />
</template>

<style scoped>
.relay-chip-wrap {
  position: relative;
}
.core-source-bar {
  padding: 0 18px 8px;
  display: flex;
  flex-direction: column;
  gap: 6px;
}
.source-alert {
  font-size: var(--text-2xs);
  padding: 6px 10px;
  border-radius: var(--radius);
  border: 1px solid var(--orange);
  background: var(--orange-soft, rgba(251, 146, 60, 0.12));
  color: var(--text);
}
.source-alert.incompatible {
  border-color: var(--red);
  background: var(--red-soft, rgba(248, 113, 113, 0.14));
}

/* Desktop split layout — JS-controlled via useLayoutMode; no CSS fallback needed
   since .main.split class is only applied when isDesktop is true. */
.main.split {
  flex-direction: row;
}
.term-wrap {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
}
.list-wrap {
  flex: 1;
  min-height: 0;
  display: flex;
  flex-direction: column;
  background: var(--pane-bg);
  backdrop-filter: var(--glass);
  -webkit-backdrop-filter: var(--glass);
}
.split-list {
  width: 340px;
  flex-shrink: 0;
  border-right: 1px solid var(--border);
  background: var(--pane-bg);
  backdrop-filter: var(--glass);
  -webkit-backdrop-filter: var(--glass);
  display: flex;
  flex-direction: column;
  min-height: 0;
}
.split-list .list-view {
  flex: 1;
  min-height: 0;
}
.split-term {
  flex: 1;
  min-width: 0;
  display: flex;
  flex-direction: column;
}
.filter-notice {
  margin: 0 0 10px;
  padding: 7px 10px;
  font-size: var(--text-xs);
  color: var(--muted);
  background: var(--surface);
  border: 1px solid var(--border);
  border-radius: var(--radius);
}
.file-preview-panel {
  position: absolute;
  inset: 0 0 0 auto;
  z-index: 75;
  width: min(960px, 100%);
  display: flex;
  min-width: 0;
  background: var(--bg);
  border-left: 1px solid var(--border);
  box-shadow: var(--drawer-shadow);
}
/* Diff preview overlays the file preview (and the directory), so it sits
   above both. Like the file preview it covers the terminal area. */
.diff-preview-panel {
  position: absolute;
  inset: 0 0 0 auto;
  z-index: 70;
  width: min(960px, 100%);
  display: flex;
  min-width: 0;
  background: var(--bg);
  border-left: 1px solid var(--border);
  box-shadow: var(--drawer-shadow);
}
/* A float (non-docked) directory overlays the preview on every layout, so it
   must sit above the preview panel. :deep() is required because FileBrowser is
   a fragment component (two roots: <aside> + <Teleport>), so Vue does NOT add
   this file's scope attribute to its root <aside> — a plain scoped selector
   would silently fail to match. The desktop docked layout instead shares the
   row (file-preview-panel right: 360px).
   top: 49px keeps the preview path bar visible above a floating drawer.
   Docked desktop panels sit side by side and do not use this offset. On a
   phone the drawer is an overlay, so the offset stacks a second path under
   the preview path; the mobile rule below resets top to 0 and covers it. */
.main.has-file-preview > :deep(.fb-drawer:not(.docked)) {
  top: 49px;
  z-index: 80;
}
@media (min-width: 900px) {
  .main.split .file-preview-panel {
    left: 340px;
    width: auto;
  }
  .main.files-docked .file-preview-panel {
    right: 360px;
  }
  .main.split .diff-preview-panel {
    left: 340px;
    width: auto;
  }
  .main.files-docked .diff-preview-panel {
    right: 360px;
  }
}
@media (max-width: 899px) {
  .main.directory-over-preview .file-preview-panel {
    z-index: 65;
  }
  /* Cover the preview path bar. The drawer is already full width below 639px;
     above that (still mobile layout) stretch it so the bar is covered entirely
     instead of leaving the left part of the preview path beside the directory. */
  .main.has-file-preview.directory-over-preview > :deep(.fb-drawer:not(.docked)) {
    top: 0;
    width: 100%;
  }
  .diff-preview-panel {
    width: 100%;
  }
}
.relay-chip {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  color: var(--text-dim);
  background: var(--surface);
  border: var(--ui-bw, 1px) solid var(--border);
  border-radius: 999px;
  padding: 4px 11px;
  max-width: 200px;
  transition:
    color 0.25s,
    border-color 0.25s,
    background 0.25s;
}
.relay-chip:hover {
  border-color: var(--border-strong);
  color: var(--text);
}
.rc-dot {
  width: 6px;
  height: 6px;
  border-radius: 50%;
  background: var(--faint);
  flex-shrink: 0;
  transition: background 0.25s;
}
.relay-chip.connected {
  color: var(--green);
  border-color: var(--green-border, rgba(52, 211, 153, 0.35));
  background: var(--green-soft);
}
.relay-chip.connected .rc-dot {
  background: var(--green);
}
.relay-chip.connecting {
  color: var(--orange);
  border-color: var(--orange-border, rgba(251, 146, 60, 0.35));
  background: var(--orange-soft);
}
.relay-chip.connecting .rc-dot {
  background: var(--orange);
}
.relay-chip.disconnected .rc-dot {
  background: var(--red);
}
.rc-name {
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.rc-caret {
  color: var(--faint);
}
.relay-pop {
  position: absolute;
  top: calc(100% + 6px);
  right: 0;
  z-index: 50;
  min-width: 180px;
  background: var(--surface-2);
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-lg);
  box-shadow: var(--shadow-2);
  padding: 5px;
  animation: view-in 0.14s ease both;
}
.relay-pop-item {
  display: block;
  width: 100%;
  text-align: left;
  font-family: var(--font-mono);
  font-size: var(--text-xs);
  color: var(--text-dim);
  background: transparent;
  border: none;
  border-radius: var(--radius);
  padding: 8px 11px;
}
.relay-pop-item:hover {
  background: var(--surface-3);
  color: var(--text);
}
.relay-pop-item.on {
  color: var(--green);
}
.relay-pop-item.manage {
  color: var(--blue);
  border-top: 1px solid var(--border);
  border-radius: 0 0 var(--radius) var(--radius);
}

/* New-pane popover */
.new-pane-wrap {
  position: relative;
}
.new-pane-pop {
  position: absolute;
  top: calc(100% + 6px);
  right: 0;
  z-index: 50;
  min-width: 200px;
  background: var(--surface-2);
  border: 1px solid var(--border-strong);
  border-radius: var(--radius-lg);
  box-shadow: var(--shadow-2);
  padding: 5px;
  animation: view-in 0.14s ease both;
}
.new-pane-section {
  font-family: var(--font-mono);
  font-size: var(--text-2xs);
  font-weight: 700;
  text-transform: uppercase;
  letter-spacing: 0.08em;
  color: var(--faint);
  padding: 6px 11px 3px;
}
.new-pane-section:not(:first-child) {
  border-top: 1px solid var(--border);
  margin-top: 4px;
  padding-top: 8px;
}
.new-pane-sep {
  border-top: 1px solid var(--border);
  margin: 4px 0;
}
.new-pane-item {
  display: flex;
  align-items: center;
  gap: 8px;
  width: 100%;
  text-align: left;
  background: transparent;
  border: none;
  border-radius: var(--radius);
  padding: 9px 11px;
  transition: background 0.12s;
}
.new-pane-item:hover {
  background: var(--surface-3);
}
.new-pane-item .np-icon {
  width: 16px;
  text-align: center;
  color: var(--muted);
  font-size: var(--text-md);
  flex-shrink: 0;
}
.new-pane-item .np-label {
  font-family: var(--font-display);
  font-size: var(--text-sm);
  color: var(--text);
  font-weight: 600;
}

.top-icon {
  width: 32px;
  height: 32px;
  display: grid;
  place-items: center;
  font-size: var(--text-md);
  color: var(--muted);
  background: var(--surface);
  border: var(--ui-bw, 1px) solid var(--border);
  border-radius: var(--radius);
}
.top-icon:hover {
  color: var(--text);
}
.top-icon.has-badge {
  color: var(--sky-fg, #38bdf8);
  border-color: var(--blue-border, rgba(56, 189, 248, 0.35));
}

.head-actions {
  display: flex;
  align-items: center;
  gap: 10px;
}

.host {
  color: var(--amber);
}
.branch {
  color: var(--blue);
}
.ws-label {
  color: var(--text-dim);
  font-weight: 600;
}
.kind-tag {
  font-weight: 600;
}
.kind-tag.shell {
  color: var(--muted);
}
.kind-tag.agent {
  color: var(--green);
}
.shell-label {
  color: var(--text-dim);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
  max-width: 120px;
}
.card-right {
  display: flex;
  flex-direction: column;
  align-items: flex-end;
  gap: 4px;
  flex-shrink: 0;
}
.last-active {
  color: var(--faint);
  font-size: var(--text-2xs);
  font-family: var(--font-mono);
}
.head-counts {
  display: flex;
  align-items: baseline;
  gap: 4px;
}
.count-group {
  display: inline-flex;
  align-items: baseline;
  gap: 4px;
}
.count-sep {
  color: var(--faint);
}

.ctx-trigger {
  width: 30px;
  height: 30px;
  display: grid;
  place-items: center;
  flex-shrink: 0;
  color: var(--faint);
  background: transparent;
  border: none;
  border-radius: var(--radius);
  font-size: var(--text-lg);
  line-height: 1;
}
.ctx-trigger:hover {
  color: var(--text);
  background: var(--surface-3);
}

.agent-card.just-done {
  animation: done-flash 1.5s ease both;
}
@keyframes done-flash {
  0%,
  100% {
    box-shadow: none;
  }
  25%,
  60% {
    box-shadow:
      0 0 0 2px rgba(52, 211, 153, 0.7),
      0 0 18px rgba(52, 211, 153, 0.4);
  }
}

.toast-stack {
  position: fixed;
  bottom: calc(18px + var(--update-bar-h, 0px));
  left: 50%;
  transform: translateX(-50%);
  z-index: 90;
  display: flex;
  flex-direction: column;
  gap: 8px;
  align-items: center;
  pointer-events: none;
}
.toast {
  pointer-events: auto;
  cursor: pointer;
  font-family: var(--font-mono);
  font-size: var(--text-xs);
  color: var(--text);
  background: var(--surface-2);
  border: var(--ui-bw, 1px) solid var(--border-strong);
  border-radius: 999px;
  padding: 8px 16px;
  box-shadow: var(--shadow-2);
  animation: view-in 0.2s ease both;
  max-width: min(90vw, 480px);
  white-space: nowrap;
  overflow: hidden;
  text-overflow: ellipsis;
}
.toast.blocked {
  border-color: var(--red-border, rgba(248, 113, 113, 0.5));
  color: var(--toast-blocked-fg, #ffd9d9);
}
.toast.done {
  border-color: var(--green-border, rgba(52, 211, 153, 0.5));
  color: var(--toast-done-fg, #c9f5e3);
}
.toast.exit-toast {
  border-color: var(--amber-border, rgba(251, 191, 36, 0.5));
  color: var(--toast-warn-fg, #fde68a);
}
/* In-flow bottom bar inside .app (flex column): it takes layout space below
   .main so it can never cover the terminal input row, unlike the floating
   .toast-stack. Only tokens from base.css :root are used — --accent/--accent-2
   exist only in the modern-* themes and would silently drop these rules in
   the 12 other themes. */
.sw-update {
  display: flex;
  align-items: center;
  justify-content: center;
  flex-wrap: wrap;
  column-gap: 10px;
  row-gap: 4px;
  font-family: var(--font-mono);
  font-size: var(--text-xs);
  color: var(--text);
  background: var(--surface-2);
  border-top: 1px solid var(--border-strong);
  padding: 8px 12px calc(8px + env(safe-area-inset-bottom, 0px));
}
.sw-update-go {
  font: inherit;
  color: var(--text);
  background: var(--surface-3);
  border: 1px solid var(--border-strong);
  border-radius: 999px;
  padding: 0 16px;
  min-height: 44px;
  display: inline-flex;
  align-items: center;
  cursor: pointer;
}
.sw-update-go:hover:not(:disabled) {
  background: var(--border-strong);
}
.sw-update-go:disabled {
  opacity: 0.65;
  cursor: default;
}
.sw-update-x {
  font: inherit;
  color: var(--muted);
  background: none;
  border: 0;
  min-width: 44px;
  min-height: 44px;
  display: inline-flex;
  align-items: center;
  justify-content: center;
  cursor: pointer;
  opacity: 0.7;
}
.sw-update-x:hover {
  opacity: 1;
}

/* Boot splash — shown until the first WS hello arrives. Matches the inline
   splash in index.html so the transition from pre-Vue to Vue is seamless. */
.boot-splash {
  position: fixed;
  inset: 0;
  display: flex;
  align-items: center;
  justify-content: center;
  background: var(--bg);
  z-index: 79;
}
.boot-splash-inner {
  display: flex;
  flex-direction: column;
  align-items: center;
  gap: 24px;
}
.boot-spinner {
  width: 48px;
  height: 48px;
  border: 3px solid var(--border);
  border-top-color: var(--blue);
  border-radius: 50%;
  animation: bp-spin 0.8s linear infinite;
}
.relay-auth-form {
  display: flex;
  flex-direction: column;
  gap: 10px;
  width: min(86vw, 360px);
  color: var(--text-dim);
  text-align: left;
}
.relay-auth-form h2 {
  margin: 0;
  color: var(--text);
  font-size: var(--text-lg);
  text-align: center;
}
.relay-auth-form p {
  margin: 0 0 4px;
  font-size: var(--text-sm);
  text-align: center;
}
.relay-auth-target {
  display: flex;
  flex-direction: column;
  gap: 2px;
  align-items: center;
}
.relay-auth-name {
  color: var(--text);
  font-size: var(--text-md);
  font-weight: 600;
}
.relay-auth-url {
  font-family: var(--font-mono);
  font-size: var(--text-xs);
  color: var(--muted);
  word-break: break-all;
}
.relay-auth-form label {
  font-family: var(--font-mono);
  font-size: var(--text-xs);
  color: var(--muted);
}
.relay-auth-input {
  width: 100%;
  box-sizing: border-box;
  padding: 10px 12px;
  color: var(--text);
  background: var(--term-bg);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  font-family: var(--font-mono);
  outline: none;
}
.relay-auth-input:focus { border-color: var(--blue-border, rgba(96,165,250,.5)); }
.relay-token-toggle {
  align-self: flex-end;
  color: var(--blue);
  background: transparent;
  border: 0;
  font-family: var(--font-mono);
  cursor: pointer;
}
.boot-relay-list {
  display: flex;
  flex-direction: column;
  gap: 8px;
  width: min(86vw, 360px);
}
.boot-relay-list button {
  padding: 8px;
  color: var(--text);
  background: var(--surface-2);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  cursor: pointer;
}
.relay-auth-button {
  padding: 10px 12px;
  color: var(--bg);
  background: var(--blue);
  border: 0;
  border-radius: var(--radius);
  font-family: var(--font-mono);
  font-weight: 700;
}
@keyframes bp-spin {
  to {
    transform: rotate(360deg);
  }
}
</style>
