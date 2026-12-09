<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useFilesStore } from '../../stores/files'
import { useConnectionStore } from '../../stores/connection'
import { useTerminalStore } from '../../stores/terminal'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import { useTunnelsStore, fileScope } from '../../stores/tunnels'
import { useHaptic } from '../../composables/useHaptic'
import { usePreviewWidth } from '../../composables/usePreviewWidth'
import { renderMarkdown } from '../../utils/markdown'
import { highlight, langForPath } from '../../utils/highlight'
import { relayFileUrl, relayHttpBase } from '../../utils/relay'
import { applyHighlights, clearHighlights, matchesQuery, setActiveGroup, MAX_HITS } from '../../utils/domHighlight'
import FindBar from '../common/FindBar.vue'
import TermIcon from '../term/TermIcon.vue'
import LineCommentBar from './LineCommentBar.vue'
import { addOverlaySource, isShortcutActive, register, shortcutChord, shortcutVersion } from '../../composables/useShortcuts'

const files = useFilesStore()
const conn = useConnectionStore()
const term = useTerminalStore()
const coreSessions = useCoreSessionsStore()
const tunnels = useTunnelsStore()
const { haptic } = useHaptic()
const props = defineProps<{ directoryOpen: boolean }>()
const emit = defineEmits<{
  close: []
  openDirectory: [payload: { path: string; root: string; host: string }]
  toggleDirectory: [payload: { path: string; root: string; host: string }]
}>()

const preview = computed(() => files.preview)
const isMd = computed(() => /\.(md|markdown)$/i.test(preview.value?.path || ''))
const isHtml = computed(() => /\.(html|htm)$/i.test(preview.value?.path || ''))
const isSvg = computed(() => /\.svg$/i.test(preview.value?.path || ''))
const hasScripts = computed(() => {
  if (!isHtml.value) return false
  if (preview.value?.truncated) return true
  const c = preview.value?.content
  if (!c) return false
  return /<script\b|\bon[a-z]{3,}\s*=|javascript\s*:/i.test(c)
})
// Remote CSS/images/scripts need the open tier's wider subresource CSP;
// script-less pages with CDN references otherwise render unstyled in the
// static sandbox with no way out.
const hasRemoteResources = computed(() => {
  if (!isHtml.value) return false
  if (preview.value?.truncated) return true
  const c = preview.value?.content
  if (!c) return false
  return /(?:src|href)\s*=\s*["']?\s*https?:\/\/|url\(\s*["']?\s*https?:/i.test(c)
})
const needsAuthorization = computed(() => hasScripts.value || hasRemoteResources.value)

const copyStatus = ref<'idle' | 'copied' | 'error'>('idle')
let copyTimer: ReturnType<typeof setTimeout> | null = null

const canCopy = computed(() => {
  const p = preview.value
  if (!p || !p.loaded || p.truncated || p.error) return false
  if (p.isImage && !isSvg.value) return false
  return p.isText || isSvg.value
})

const copyTitle = computed(() => {
  if (preview.value?.error) return 'File content unavailable'
  if (preview.value && !preview.value.loaded) return 'Reading file content'
  if (preview.value?.truncated) return 'File content truncated'
  if (copyStatus.value === 'copied') return 'Copied to clipboard'
  if (copyStatus.value === 'error') return 'Failed to copy'
  return 'Copy file content'
})

const copyIcon = computed((): 'copy' | 'check' | 'warn' => {
  if (copyStatus.value === 'copied') return 'check'
  if (copyStatus.value === 'error') return 'warn'
  return 'copy'
})

// Phone header keeps only the path and a more menu; every action lives in that
// menu. Desktop shows the same actions inline. Same breakpoint as the terminal.
const showMenu = ref(false)
function closeMenu() {
  showMenu.value = false
}
const tipDismissed = ref(false)

// --- line selection → comment to the agent (C4) ---
// Click a line-number gutter to select it; Shift+click extends the range.
// The selection is comment-only state: it never mutates the file (no editor).
const selAnchor = ref(0)
const selEnd = ref(0)

// Roving tab stop: only the current line's number button is tabbable (a large
// file must not add thousands of Tab stops); ArrowUp/Down move the stop,
// Enter/Space/click select.
const lnFocus = ref(1)

function moveLnFocus(delta: number, e: KeyboardEvent) {
  const total = lines.value.length
  if (!total) return
  lnFocus.value = Math.min(Math.max(lnFocus.value + delta, 1), total)
  nextTick(() => {
    ((e.target as HTMLElement).closest('table')?.querySelector('button.lnb[tabindex="0"]') as HTMLElement | null)?.focus()
  })
}

function onLineClick(n: number, e: MouseEvent | KeyboardEvent) {
  lnFocus.value = n
  if (e.shiftKey && selAnchor.value) {
    selEnd.value = n
    return
  }
  selAnchor.value = n
  selEnd.value = n
}

function clearSel() {
  selAnchor.value = 0
  selEnd.value = 0
}

function inSel(n: number): boolean {
  if (!selAnchor.value) return false
  return n >= Math.min(selAnchor.value, selEnd.value) && n <= Math.max(selAnchor.value, selEnd.value)
}

// Every open gets a fresh reqId — even a same-path re-read, whose content may
// differ. A different file or re-read means a different coordinate space:
// never carry a stale selection, tab stop, or path reference across previews.
watch(() => preview.value?.reqId, () => {
  clearSel()
  lnFocus.value = 1
})

function fallbackCopy(text: string): boolean {
  try {
    const textarea = document.createElement('textarea')
    textarea.value = text
    textarea.readOnly = true // select without raising the soft keyboard
    textarea.style.position = 'fixed'
    textarea.style.left = '-9999px'
    textarea.style.top = '-9999px'
    textarea.style.opacity = '0'
    document.body.appendChild(textarea)
    textarea.focus()
    textarea.select()
    const result = typeof document.execCommand === 'function' ? document.execCommand('copy') : false
    document.body.removeChild(textarea)
    return result
  } catch {
    return false
  }
}

async function copyContent() {
  haptic()
  if (!preview.value || !canCopy.value) return
  if (copyTimer) clearTimeout(copyTimer)

  const textToCopy = preview.value.content ?? ''
  let success = false

  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(textToCopy)
      success = true
    } else {
      success = fallbackCopy(textToCopy)
    }
  } catch {
    success = fallbackCopy(textToCopy)
  }

  if (success) {
    copyStatus.value = 'copied'
  } else {
    copyStatus.value = 'error'
  }

  copyTimer = setTimeout(() => {
    copyStatus.value = 'idle'
  }, 2000)
}

const findTitle = computed(() => {
  void shortcutVersion.value
  return isShortcutActive('file.find') ? `Search file (${shortcutChord('file.find')})` : 'Search file'
})

let offFind: (() => void) | null = null
let offOverlay: (() => void) | null = null
let pathObserver: ResizeObserver | null = null
onBeforeUnmount(() => {
  if (copyTimer) clearTimeout(copyTimer)
  if (findDebounce) clearTimeout(findDebounce)
  pathObserver?.disconnect()
  pathObserver = null
  window.removeEventListener('resize', syncViewportTier)
  document.removeEventListener('click', closeMenu)
  offFind?.()
  offFind = null
  offOverlay?.()
  offOverlay = null
})
onMounted(() => {
  window.addEventListener('resize', syncViewportTier)
  syncViewportTier()
  if (pathNav.value && typeof ResizeObserver !== 'undefined') {
    pathObserver = new ResizeObserver(() => pinPathEnd())
    pathObserver.observe(pathNav.value)
  }
  document.addEventListener('click', closeMenu)
  offOverlay = addOverlaySource(() => !!preview.value)
  offFind = register({
    id: 'file.find',
    label: 'Search file',
    scope: 'overlay',
    key: 'f',
    mod: true,
    browserTab: 'blocked',
    blockedNote: 'In a normal browser tab, Ctrl/⌘+F is the browser find. Use the search button',
    when: () => {
      if (!preview.value || !searchable.value) return false
      const active = document.activeElement
      return !active || active === document.body || !!rootEl.value?.contains(active)
    },
    run: () => openFind(),
  })
})

const fileName = computed(() => {
  const full = preview.value?.path || ''
  const root = preview.value?.root || '/'
  // Show relative path if under root, otherwise just basename
  const rel = full.startsWith(root + '/') ? full.slice(root.length + 1) : full
  return rel.split('/').pop() || ''
})

const previewRelPath = computed(() => {
  const full = preview.value?.path || ''
  const root = (preview.value?.root || '/').replace(/\/+$/, '')
  if (!full) return ''
  if (full.startsWith(root + '/')) return full.slice(root.length + 1)
  return full
})

const previewDirs = computed(() => {
  const p = preview.value
  if (!p) return []
  const root = p.root.replace(/\/+$/, '') || '/'
  const parent = p.path.replace(/\/[^/]*$/, '') || '/'
  const rel = parent === root ? '' : parent.startsWith(root + '/') ? parent.slice(root.length + 1) : parent
  const dirs = [{ name: '⌂', path: root }]
  let current = root === '/' ? '' : root
  for (const name of rel.split('/').filter(Boolean)) {
    current += `/${name}`
    dirs.push({ name, path: current })
  }
  return dirs
})

function openDirectory(path: string) {
  const p = preview.value
  if (p) emit('openDirectory', { path, root: p.root, host: p.host })
}

function toggleDirectory() {
  const p = preview.value
  const dir = previewDirs.value[previewDirs.value.length - 1]
  if (p && dir) emit('toggleDirectory', { path: dir.path, root: p.root, host: p.host })
}

function fillPreviewPath() {
  haptic()
  if (!previewRelPath.value) return
  const id = preview.value?.paneId || ''
  // A `core:*` target fills the Core session draft — never the TUI pane.
  if (id.startsWith('core:')) {
    coreSessions.fillDraftPath(id, previewRelPath.value)
    return
  }
  term.fillPath(previewRelPath.value)
}

const lang = computed(() => langForPath(preview.value?.path || ''))

// Code line width setting: 'screen' wraps at the panel edge; a number pins
// wrapping to that many characters; 'none' disables wrapping so one real line
// stays one visual line. The width constraint must live on an inner block
// inside the cell — in auto table layout a td's own width is only a floor,
// so a long line would stretch the column instead of wrapping at N chars.
const { previewWidth } = usePreviewWidth()
const codeWidthClass = computed(() => {
  const w = previewWidth.value
  if (w === 'none') return 'w-none'
  if (w === 'screen') return ''
  return 'w-num'
})
const codeCellStyle = computed(() =>
  codeWidthClass.value === 'w-num' ? { width: `${previewWidth.value}ch` } : undefined,
)

// markdown & html preview modes
const mdRendered = ref(true)
const htmlRendered = ref(true)
const viewportWidth = ref<'100%' | '768px' | '375px'>('100%')
type ViewportTier = 'phone' | 'tablet' | 'desktop'
function readViewportTier(): ViewportTier {
  const w = typeof window === 'undefined' ? 1200 : window.innerWidth
  if (w <= 639) return 'phone'
  if (w < 900) return 'tablet'
  return 'desktop'
}
const viewportTier = ref<ViewportTier>(readViewportTier())
function syncViewportTier() {
  const tier = readViewportTier()
  viewportTier.value = tier
  if (tier === 'phone') viewportWidth.value = '100%'
  else if (tier === 'tablet' && viewportWidth.value === '768px') viewportWidth.value = '100%'
}
const frameWidth = computed(() => (viewportTier.value === 'phone' ? '100%' : viewportWidth.value))
const showMobileWidth = computed(() => viewportTier.value !== 'phone')
const showTabletWidth = computed(() => viewportTier.value === 'desktop')
const authReady = ref(false)
const authError = ref('')

watch(preview, (p) => {
  mdRendered.value = !(p && p.targetLine != null && isMd.value)
  htmlRendered.value = true
  copyStatus.value = 'idle'
  if (copyTimer) clearTimeout(copyTimer)
})

// Markdown and HTML share one toggle: T offers the source, the eye offers the
// rendered or preview view. The icon is the destination, not an on/off state.
const hasModeToggle = computed(() => (isMd.value && !preview.value?.isImage) || isHtml.value)
const showingRich = computed(() => (isHtml.value ? htmlRendered.value : mdRendered.value))
const modeLabel = computed(() => {
  if (showingRich.value) return 'Show source'
  return isHtml.value ? 'Show preview' : 'Show rendered'
})
const modeMenuLabel = computed(() => {
  if (showingRich.value) return 'Source'
  return isHtml.value ? 'Preview' : 'Rendered'
})
function toggleMode() {
  if (isHtml.value) htmlRendered.value = !htmlRendered.value
  else mdRendered.value = !mdRendered.value
}

const lines = computed(() => {
  if (!preview.value || (preview.value.isImage && !isSvg.value)) return []
  return highlight(preview.value.content, lang.value)
})

const renderedMd = computed(() => {
  if (!preview.value || !isMd.value || !mdRendered.value) return ''
  return renderMarkdown(preview.value.content)
})

// previewUrl uses a path-based URL (/preview/<path>) so that relative URLs in
// HTML documents (CSS, JS, images) resolve against the file's directory.
// The URL carries only a short-lived preview capability, never the relay token.
// `capability` (host-scoped) drives the default static preview — a sandboxed
// doc cannot leak it, and ../ resources keep working. `run_capability`
// (dir-scoped) goes only into script-executing run URLs.
const previewCapability = ref('')
const runCapability = ref('')
function buildPreviewUrl(capability: string, route = 'preview') {
  if (!preview.value?.path) return ''
  const base = relayHttpBase(conn.url)
  const encodedHost = btoa(preview.value.host || 'local').replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')
  const encodedPath = preview.value.path.replace(/^\/+/, '').split('/').map(encodeURIComponent).join('/')
  const cap = capability ? `${capability}/` : ''
  return `${base}/${route}/${cap}${encodedHost}/${encodedPath}`
}
const previewUrl = computed(() => buildPreviewUrl(previewCapability.value))

// previewAuthUrl mints a scoped preview capability via a same-origin fetch.
// The relay token stays in this parent-page request's Authorization header,
// never in a URL or the iframe URL.
const previewAuthUrl = computed(() => {
  const base = relayHttpBase(conn.url)
  const filePath = preview.value?.path || '/'
  const dir = filePath.slice(0, filePath.lastIndexOf('/')) || '/'
  const params = new URLSearchParams({ host: preview.value?.host || 'local', dir })
  return `${base}/preview-auth?${params.toString()}`
})

const fileTunnel = computed(() => {
  if (!preview.value?.path) return null
  return tunnels.getFileTunnel(preview.value.path, preview.value.host || 'local')
})

const fullTunnelUrl = computed(() => {
  if (!fileTunnel.value?.public_url) return ''
  if (fileTunnel.value.auth_mode === 'token_gate' && fileTunnel.value.token) {
    const sep = fileTunnel.value.public_url.includes('?') ? '&' : '?'
    return `${fileTunnel.value.public_url}${sep}token=${encodeURIComponent(fileTunnel.value.token)}`
  }
  return fileTunnel.value.public_url
})

const tunnelStarting = ref(false)
const copiedTunnelUrl = ref(false)
const tunnelCreateError = ref<string | null>(null)
const tunnelLive = computed(() => {
  if (tunnelCreateError.value) return true
  const status = fileTunnel.value?.status
  return !!status && status !== 'closed'
})
const showSandboxBar = computed(() => !needsAuthorization.value || !tipDismissed.value || tunnelLive.value)
let tunnelStartingTimer: ReturnType<typeof setTimeout> | null = null

function clearTunnelStartingTimer() {
  if (tunnelStartingTimer) {
    clearTimeout(tunnelStartingTimer)
    tunnelStartingTimer = null
  }
}

// With req-echo the file-scope op carries the request's fate — including its
// own 10s timeout — so the local starting spinner must not double as the
// protocol timeout. It only arms for legacy relays that never echo.
const filePending = computed(() => {
  const p = preview.value
  return p?.path ? tunnels.pendingFor(fileScope(p.host || 'local', p.path)) : undefined
})
// `${reqId}:${outcome}` last consumed, so a late transition (unconfirmed →
// confirmed) is reprocessed while a repeated same-outcome record is not.
let fileHandledKey = ''

watch(filePending, (op) => {
  if (!op || op.outcome === 'pending') return
  const key = `${op.reqId}:${op.outcome}`
  if (key === fileHandledKey) return
  fileHandledKey = key
  tunnelStarting.value = false
  clearTunnelStartingTimer()
  if (op.outcome !== 'confirmed') tunnelCreateError.value = op.message
}, { immediate: true })

function startTunnelPreview() {
  haptic()
  if (!preview.value?.path) return
  if (fileTunnel.value?.status === 'active') {
    if (fullTunnelUrl.value) {
      window.open(fullTunnelUrl.value, '_blank')
    }
    return
  }
  tunnelCreateError.value = null
  tunnelStarting.value = true
  clearTunnelStartingTimer()
  const res = tunnels.createFileTunnel(preview.value.path, preview.value.host || 'local', 'token_gate')
  if (!res.ok) {
    tunnelStarting.value = false
    clearTunnelStartingTimer()
    tunnelCreateError.value = res.reason === 'busy'
      ? 'A tunnel request for this file is already in flight.'
      : 'not connected — the tunnel request was not sent'
    return
  }
  if (!res.reqId) {
    tunnelStartingTimer = setTimeout(() => {
      tunnelStarting.value = false
    }, 15000)
  }
}

function dismissTunnelError() {
  tunnelCreateError.value = null
  if (fileTunnel.value?.id) {
    tunnels.dismissTunnel(fileTunnel.value.id)
  }
}

async function copyTunnelUrl() {
  haptic()
  if (!fullTunnelUrl.value) return
  try {
    await navigator.clipboard.writeText(fullTunnelUrl.value)
    copiedTunnelUrl.value = true
    setTimeout(() => {
      copiedTunnelUrl.value = false
    }, 2000)
  } catch {
    copiedTunnelUrl.value = false
  }
}

watch(
  () => fileTunnel.value?.status,
  (status) => {
    if (status === 'active' || status === 'error') {
      tunnelStarting.value = false
      clearTunnelStartingTimer()
    }
  },
)

watch(
  () => tunnels.lastCreateError,
  (err) => {
    if (err && tunnelStarting.value) {
      tunnelStarting.value = false
      clearTunnelStartingTimer()
      tunnelCreateError.value = err.message
    }
  },
)

watch(
  () => preview.value?.path,
  () => {
    tunnelStarting.value = false
    tunnelCreateError.value = null
    clearTunnelStartingTimer()
  },
)

// Mint the preview capability before loading the iframe.
// Gate iframe rendering on authReady to avoid a capability race.
// Show visible error if capability minting fails.
// Preview auth can only be minted same-origin — the relay refuses
// cross-origin requests rather than reflecting credentialed CORS.
const relayOrigin = computed(() => {
  const base = conn.url.replace(/^ws/, 'http').replace(/\/ws$/, '').replace(/\/$/, '')
  try {
    return new URL(base).origin
  } catch {
    return ''
  }
})
const isCrossOrigin = computed(() => {
  const o = relayOrigin.value
  return !!o && typeof window !== 'undefined' && o !== window.location.origin
})

// rawFileUrl never carries the relay token. Same-origin /file uses the
// HttpOnly session cookie; cross-origin image tags cannot send headers, so
// they only work when the relay is same-origin (or token-less local dev).
const rawFileUrl = computed(() => {
  if (!preview.value?.path) return ''
  return relayFileUrl(conn.url, preview.value.path, preview.value.host)
})

// authReady stays false on any failure, so the iframe is never rendered
// into a known-broken state; the message below explains what to do instead.
// runScripts resets per file: script execution is a per-document choice,
// not a session-wide mode the next HTML inherits silently.
const runScripts = ref(false)
// authSeq drops /preview-auth responses that arrive after the user moved on:
// a slow mint for an earlier file (say, a wider parent dir) must never land
// its capability on the file opened since.
let authSeq = 0
// Server capabilities expire after ~10 minutes (previewCapabilityTTL). The
// preview can sit open far longer than that before the user clicks ▶,
// Reload, or Open in new tab — so capabilities are re-minted at use time
// once they approach expiry instead of trusting the open-time mint.
let capabilityMintedAt = 0
const CAP_REFRESH_MS = 8 * 60_000

// mintCapabilities performs the /preview-auth round-trip. It does NOT clear
// the existing capabilities up front: a failed re-mint leaves the previous
// (possibly still valid) ones in place, while a watch-driven mint clears
// them before calling. Returns true when usable capabilities are in place.
async function mintCapabilities(): Promise<boolean> {
  const seq = ++authSeq
  authError.value = ''
  if (!preview.value?.path) return false

  if (isCrossOrigin.value) {
    authError.value =
      `Rendered HTML preview needs a same-origin Relay. This Web App is on ${window.location.origin} ` +
      `but the Relay is ${relayOrigin.value}, so the preview capability cannot be minted. ` +
      'Open the Relay URL directly to use rendered preview — or use the "source" toggle above, which works anywhere.'
    return false
  }

  try {
    const resp = await fetch(previewAuthUrl.value, {
      credentials: 'include',
      headers: conn.token ? { Authorization: `Bearer ${conn.token}` } : undefined,
    })
    if (seq !== authSeq) return false
    if (!resp.ok && resp.status !== 204) {
      authError.value =
        `Preview auth failed (${resp.status}). The Relay rejected the capability request. ` +
        'Use the "source" toggle above to view the file contents.'
      return false
    }
    if (resp.status !== 204) {
      const body = (await resp.json()) as { capability?: unknown; run_capability?: unknown }
      if (seq !== authSeq) return false
      if (typeof body.capability !== 'string' || !body.capability) {
        authError.value = 'Preview auth returned no capability. Use the "source" toggle above to view the file contents.'
        return false
      }
      previewCapability.value = body.capability
      runCapability.value = typeof body.run_capability === 'string' ? body.run_capability : ''
    }
  } catch {
    if (seq !== authSeq) return false
    authError.value =
      'Preview auth unreachable — /preview-auth did not respond. If the Relay was rebuilt, restart it; ' +
      'in dev mode make sure vite proxies /preview and /preview-auth. Use the "source" toggle meanwhile.'
    return false
  }
  capabilityMintedAt = Date.now()
  authReady.value = true
  return true
}

// ensureFreshCapability re-mints only when the current pair approaches the
// server-side TTL; callers at use time (▶, Reload, new tab) go through it.
// authReady is part of the gate: after a file switch cleared the pair, the
// inherited timestamp must not let a re-mint be skipped.
async function ensureFreshCapability(): Promise<boolean> {
  if (authReady.value && capabilityMintedAt && Date.now() - capabilityMintedAt < CAP_REFRESH_MS) return true
  return mintCapabilities()
}

watch([() => preview.value?.path, () => preview.value?.host, () => conn.url], () => {
  runScripts.value = false
  previewCapability.value = ''
  runCapability.value = ''
  authReady.value = false
  void mintCapabilities()
}, { immediate: true })

// Authorization is bound to the content the user saw: a rewritten file
// (agent regeneration, or a fresh file_read pushing a new body) revokes it
// and drops the preview back to the static sandbox tier.
watch(() => preview.value?.content, (c, prev) => {
  if (prev !== undefined && c !== prev) runScripts.value = false
})

const imageUrl = computed(() => {
  if (!preview.value?.isImage && !isSvg.value) return ''
  return rawFileUrl.value
})

const iframeRef = ref<HTMLIFrameElement | null>(null)
// Reload re-serves the file currently on disk, which may differ from what
// the user authorized — so it drops back to the static tier and re-mints:
// the capability minted at file-open may be past its TTL by now.
async function reloadIframe() {
  haptic()
  runScripts.value = false
  await ensureFreshCapability()
  if (iframeRef.value) {
    iframeRef.value.src = iframeUrl.value
  }
}

// Run mode flips the iframe to sandbox="allow-scripts" and uses a
// dir-scoped run URL: the server answers ?run=1 with CSP
// `sandbox allow-scripts`, so scripts execute in an opaque origin — iframe
// or new tab alike — with no relay cookies, parent DOM, or credentialed
// calls. connect-src/img-src keep subresources on the relay; remote
// <script> URLs and navigation can still leave the page, which is why only
// the dir-scoped capability ever appears in a script-readable URL. Relays
// without the preview-run feature keep the static sandbox everywhere.
const canRun = computed(() => conn.hasFeature('preview-run') && (hasScripts.value || Boolean(openUrl.value)))
const runUrl = computed(() => {
  if (!canRun.value || !previewUrl.value) return previewUrl.value
  return buildPreviewUrl(runCapability.value || previewCapability.value) + '?run=1'
})
// Authorized remote-resource pages use the open tier in the iframe as well:
// run mode's self-only subresource CSP could never render their CDN
// styles/images, and the authorization already covers remote resources.
// Script-only pages stay on the tighter run tier in-app.
const iframeUrl = computed(() => {
  if (!runScripts.value) return previewUrl.value
  if (hasRemoteResources.value && openUrl.value) return openUrl.value
  return runUrl.value
})

// /preview-open/ serves local files for a top-level tab: still
// `sandbox allow-scripts` (opaque origin — relay credentials can never ride
// along), but remote https: subresources (CDN scripts/styles/images) are
// allowed so CDN-backed pages can render. The mode lives in the
// path (not a query flag) so relative links and iframes keep it across
// navigation inside a multi-page site. Requires the dir-scoped run
// capability on token relays — a host-scoped legacy cap gets refused and the
// server falls back to the static sandbox. Remote hosts keep the sandbox:
// they have no local file to "open", so the button just stays on runUrl.
const isLocalFile = computed(() => !preview.value?.host || preview.value.host === 'local')
const openUrl = computed(() => {
  if (!conn.hasFeature('preview-open') || !isLocalFile.value || !previewUrl.value) return ''
  if (previewCapability.value && !runCapability.value) return ''
  return buildPreviewUrl(runCapability.value, 'preview-open')
})
// Gated by explicit user authorization: scripts are disabled by default.
// When the relay supports /preview-tab, unauthorized new tabs open the same-origin
// sandboxed shell so the user can enable scripts directly inside that tab; older
// relays fall back to the static previewUrl. Once authorized via "▶ Run scripts",
// the new tab links straight to the isolated-origin authorizedUrl.
const canPreviewTab = computed(() =>
  conn.hasFeature('preview-tab') && !isCrossOrigin.value && canRun.value && needsAuthorization.value,
)
const previewTabUrl = computed(() => {
  if (!canPreviewTab.value || !preview.value?.path) return ''
  const base = relayHttpBase(conn.url)
  const params = new URLSearchParams({
    host: preview.value.host || 'local',
    path: preview.value.path,
  })
  if (!hasScripts.value && hasRemoteResources.value) params.set('mode', 'remote')
  return `${base}/preview-tab?${params.toString()}`
})
const authorizedUrl = computed(() => openUrl.value || runUrl.value)
const newTabUrl = computed(() => {
  if (runScripts.value) return authorizedUrl.value
  if (previewTabUrl.value) return previewTabUrl.value
  return previewUrl.value
})
const newTabLabel = computed(() => {
  if (!needsAuthorization.value || runScripts.value) return 'Open in new tab'
  return hasScripts.value ? 'Open in new tab (no JS)' : 'Open in new tab (sandboxed)'
})
const newTabTitle = computed(() => {
  if (!runScripts.value) {
    if (previewTabUrl.value) {
      return hasScripts.value
        ? 'Open HTML in a new tab (still sandboxed — enable scripts in the new tab or click Run scripts first)'
        : 'Open HTML in a new tab (still sandboxed — enable remote resources in the new tab or click Load remote resources first)'
    }
    return 'Open HTML in a new tab (still sandboxed — no JavaScript)'
  }
  if (openUrl.value) return 'Open in new tab — scripts and remote resources run on an isolated origin'
  return canRun.value ? 'Larger view — scripts run in an isolated origin' : 'Larger view — still sandboxed'
})
// One authorization covers the executable tier: scripts here, and — where
// the relay offers preview-open — remote resources in a new tab. The label
// and title say so up front, not only in a post-authorization tooltip.
const runLabel = computed(() => (hasScripts.value ? 'Run scripts' : 'Load remote resources'))
const runTitle = computed(() => {
  const base = hasScripts.value ? 'Run scripts in this preview' : 'Allow remote resources'
  if (openUrl.value) return `${base} — "Open in new tab" then also allows remote resources (isolated origin)`
  return `${base} in an isolated origin`
})

// toggleRun mints a fresh capability before flipping on: the pair minted
// when the file opened may be past its 10-minute TTL by the time the user
// finishes reading and authorizes.
async function toggleRun() {
  haptic()
  if (runScripts.value) {
    runScripts.value = false
    return
  }
  if (await ensureFreshCapability()) runScripts.value = true
}

// openInNewTab keeps the plain-anchor path while the capability is fresh.
// Near expiry it steers a placeholder tab opened inside the gesture —
// awaiting /preview-auth before window.open would trip popup blockers.
async function openInNewTab(ev: MouseEvent) {
  if (!runScripts.value && previewTabUrl.value) return
  if (authReady.value && capabilityMintedAt && Date.now() - capabilityMintedAt < CAP_REFRESH_MS) return
  ev.preventDefault()
  haptic()
  const win = window.open('about:blank', '_blank')
  if (!win) {
    authError.value = 'Popup blocked — allow popups for this app to open the preview in a new tab.'
    return
  }
  win.opener = null
  const ok = await mintCapabilities()
  const url = ok ? newTabUrl.value : ''
  if (!url) {
    win.close()
    return
  }
  win.location.href = url
}

const scroller = ref<HTMLElement | null>(null)
const pathNav = ref<HTMLElement | null>(null)

// Scroll the preview path bar to the right so the file name (the last element)
// is visible rather than the leading directory segments. Double rAF after
// nextTick ensures the browser has finished layout (scrollWidth is stable)
// before we set scrollLeft — a single rAF can fire mid-layout and leave the
// bar a few characters short of the right edge.
function pinPathEnd() {
  const el = pathNav.value
  if (!el) return
  el.scrollLeft = el.scrollWidth
}
async function scrollPathToRight() {
  await nextTick()
  pinPathEnd()
  requestAnimationFrame(() => {
    pinPathEnd()
    requestAnimationFrame(pinPathEnd)
  })
}
// Re-scroll when the preview file changes or when the directory panel
// opens/closes (docked), since that changes the preview panel width.
watch(
  [() => preview.value?.path, () => props.directoryOpen],
  scrollPathToRight,
  { immediate: true },
)

async function scrollToTarget() {
  const p = preview.value
  if (!p || p.targetLine == null || !scroller.value) return
  await nextTick()
  const el = scroller.value.querySelector(`#L${p.targetLine}`) as HTMLElement | null
  if (el) {
    const container = scroller.value
    const containerRect = container.getBoundingClientRect()
    const elRect = el.getBoundingClientRect()
    const relativeTop = elRect.top - containerRect.top + container.scrollTop
    container.scrollTop = Math.max(0, relativeTop - container.clientHeight / 2 + elRect.height / 2)
  }
}
watch(
  [() => preview.value?.content, () => preview.value?.targetLine],
  scrollToTarget,
  { immediate: true },
)

// --- find in file ---
// Searches what is on screen: the syntax-highlighted source, or the rendered
// markdown. A rendered HTML preview lives in a sandboxed iframe we cannot look
// into, so searching it switches to the source view (and back on close).
// Only the loaded text is searched — file_read stops at 1 MiB.
const findOpen = ref(false)
const findQuery = ref('')
const appliedFind = ref('')
const findHits = ref(0)
const findIndex = ref(0)
const findRef = ref<InstanceType<typeof FindBar> | null>(null)
const rootEl = ref<HTMLElement | null>(null)
let findGroups: HTMLElement[][] = []
let findDebounce: ReturnType<typeof setTimeout> | null = null
let pendingJump = false
let htmlSwitched = false

const blame = computed(() => files.blame)
const canBlame = computed(() => {
  const p = preview.value
  return conn.hasFeature('git-blame') && !!p?.loaded && p.isText && !p.isImage && !p.error
})

function toggleBlame() {
  if (blame.value) {
    files.closeBlame()
    return
  }
  if (!canBlame.value) return
  if (findOpen.value) closeFind()
  files.openBlame()
}

const searchable = computed(() => {
  if (blame.value) return false
  const p = preview.value
  return !!p && !p.error && !!p.content && !p.isImage
})
const showsMarkdown = computed(() => searchable.value && isMd.value && mdRendered.value)
const showsCode = computed(() => searchable.value && !showsMarkdown.value && !(isHtml.value && htmlRendered.value))

watch(findQuery, (q) => {
  if (findDebounce) clearTimeout(findDebounce)
  if (!q) {
    appliedFind.value = ''
    findHits.value = 0
    return
  }
  findDebounce = setTimeout(() => {
    pendingJump = true
    appliedFind.value = q
  }, 120)
})

function runFind() {
  const root = scroller.value
  if (!root) return
  clearHighlights(root)
  findGroups = []
  const q = findOpen.value ? appliedFind.value : ''
  if (q) {
    if (showsMarkdown.value) {
      const md = root.querySelector<HTMLElement>('.fp-markdown')
      if (md) findGroups = applyHighlights(md, q)
    } else if (showsCode.value) {
      // Only touch the lines that contain the query; the line-number gutter is
      // outside .lcw so it can never match.
      let budget = MAX_HITS
      for (const cell of root.querySelectorAll<HTMLElement>('.lcw')) {
        if (budget <= 0) break
        if (!matchesQuery(cell.textContent ?? '', q)) continue
        const g = applyHighlights(cell, q, budget)
        findGroups.push(...g)
        budget -= g.length
      }
    }
  }
  findHits.value = findGroups.length
  if (!findGroups.length) {
    findIndex.value = 0
    return
  }
  const jump = pendingJump
  pendingJump = false
  findIndex.value = jump ? 0 : Math.min(findIndex.value, findGroups.length - 1)
  const mark = setActiveGroup(findGroups, findIndex.value)
  if (jump) mark?.scrollIntoView?.({ block: 'center', inline: 'nearest' })
}
watch(
  [appliedFind, findOpen, () => preview.value?.content, mdRendered, htmlRendered, lines],
  runFind,
  { flush: 'post' },
)

function openFind() {
  if (!searchable.value) return
  if (findOpen.value) {
    findRef.value?.focus()
    return
  }
  if (isHtml.value && htmlRendered.value) {
    htmlRendered.value = false
    htmlSwitched = true
  }
  findOpen.value = true
  pendingJump = true
  nextTick(() => findRef.value?.focus())
}

function closeFind(restoreHtml = true) {
  if (findDebounce) clearTimeout(findDebounce)
  findOpen.value = false
  findQuery.value = ''
  appliedFind.value = ''
  findHits.value = 0
  findIndex.value = 0
  pendingJump = false
  if (htmlSwitched && restoreHtml) htmlRendered.value = true
  htmlSwitched = false
}

function stepFind(delta: number) {
  const n = findHits.value
  if (!n) return
  findIndex.value = (findIndex.value + delta + n) % n
  setActiveGroup(findGroups, findIndex.value)?.scrollIntoView?.({ block: 'center', inline: 'nearest' })
}

// Showing the rendered HTML again while searching leaves nothing to search.
watch(htmlRendered, (v) => {
  if (v && findOpen.value) closeFind(false)
  if (!v) tipDismissed.value = false
})
// A different file starts a fresh search.
watch(() => preview.value?.path, () => {
  closeFind(false)
  closeMenu()
  tipDismissed.value = false
})



function fmtSize(bytes: number): string {
  if (!bytes) return ''
  if (bytes < 1024) return `${bytes}B`
  if (bytes < 1024 * 1024) return `${(bytes / 1024).toFixed(1)}K`
  return `${(bytes / 1024 / 1024).toFixed(1)}M`
}
</script>

<template>
  <section v-if="preview" ref="rootEl" class="file-preview" aria-label="File preview">
    <header class="fp-head">
      <button class="fp-btn fp-close" aria-label="Close preview" title="Close preview" @click="emit('close')">×</button>
      <nav ref="pathNav" class="fp-path" aria-label="Preview path">
        <div class="fp-path-row">
          <template v-for="(dir, index) in previewDirs" :key="dir.path">
            <span v-if="index" class="fp-sep">/</span>
            <button class="fp-dir" :title="`Open ${dir.path} in file browser`" @click="openDirectory(dir.path)">{{ dir.name }}</button>
          </template>
          <span class="fp-sep">/</span>
          <span class="fp-name" :title="preview.path">{{ fileName }}</span>
        </div>
      </nav>
      <span class="fp-size mono">{{ fmtSize(preview.size) }}</span>
      <button
        class="fp-btn fp-icon fill-path fp-desk"
        :title="`Fill file path (${previewRelPath}) into terminal input`"
        aria-label="Fill file path into terminal"
        @click="fillPreviewPath"
      ><TermIcon name="fill" /></button>

      <button
        v-if="(!preview.isImage || isSvg) && !blame"
        class="fp-btn fp-icon copy-btn fp-desk"
        :class="{ copied: copyStatus === 'copied', error: copyStatus === 'error' }"
        :title="copyTitle"
        :aria-label="copyTitle"
        :disabled="!canCopy"
        @click="copyContent"
      ><TermIcon :name="copyIcon" /></button>

      <button
        v-if="searchable"
        class="fp-btn fp-icon fp-desk"
        :class="{ active: findOpen }"
        aria-label="Search file"
        :title="findTitle"
        :aria-pressed="findOpen"
        @click="findOpen ? closeFind() : openFind()"
      ><TermIcon name="search" /></button>

      <button
        v-if="canBlame || blame"
        type="button"
        class="fp-btn fp-icon fp-desk"
        :class="{ active: !!blame }"
        aria-label="Git Blame"
        title="Git Blame (HEAD)"
        :aria-pressed="!!blame"
        @click="toggleBlame"
      ><TermIcon name="history" /></button>

      <!-- Viewport controls for HTML preview. On a phone these move into the menu. -->
      <div v-if="isHtml && htmlRendered && !blame" class="fp-desk fp-toolset">
        <a
          v-if="newTabUrl"
          :href="newTabUrl"
          target="_blank"
          rel="noopener noreferrer"
          class="fp-btn fp-icon"
          :title="newTabTitle"
          aria-label="Open HTML in a new tab"
          @click="openInNewTab"
        ><TermIcon name="external" /></a>
        <button
          v-if="conn.hasFeature('tunnels')"
          class="fp-btn fp-icon"
          :class="{ active: fileTunnel?.status === 'active' }"
          :title="fileTunnel?.status === 'active' ? 'Show tunnel preview' : 'Publish a public tunnel preview'"
          aria-label="Publish a public tunnel preview"
          @click="startTunnelPreview"
        ><TermIcon name="bolt" /></button>
        <button
          v-if="showMobileWidth"
          class="fp-btn fp-icon vp-btn"
          :class="{ active: viewportWidth === '375px' }"
          title="Mobile Viewport (375px)"
          @click="viewportWidth = '375px'"
        ><TermIcon name="phone" /></button>
        <button
          v-if="showTabletWidth"
          class="fp-btn fp-icon vp-btn"
          :class="{ active: viewportWidth === '768px' }"
          title="Tablet Viewport (768px)"
          @click="viewportWidth = '768px'"
        ><TermIcon name="tablet" /></button>
        <button
          v-if="showMobileWidth"
          class="fp-btn fp-icon vp-btn"
          :class="{ active: viewportWidth === '100%' }"
          title="Full Viewport (100%)"
          @click="viewportWidth = '100%'"
        ><TermIcon name="display" /></button>
        <button
          v-if="needsAuthorization && canRun"
          class="fp-btn fp-icon"
          :class="{ active: runScripts }"
          :title="runTitle"
          :aria-label="runLabel"
          :aria-pressed="runScripts"
          @click="toggleRun"
        ><TermIcon name="play" /></button>
        <button
          class="fp-btn fp-icon"
          title="Reload Preview"
          aria-label="Reload Preview"
          @click="reloadIframe"
        ><TermIcon name="refresh" /></button>
      </div>

      <button
        v-if="hasModeToggle && !blame"
        class="fp-btn fp-icon mode fp-desk"
        :aria-label="modeLabel"
        :title="modeLabel"
        @click="toggleMode"
      ><span v-if="showingRich" class="fp-letter">T</span><TermIcon v-else name="render" /></button>

      <button
        class="fp-btn fp-icon directory-toggle fp-desk"
        :class="{ active: props.directoryOpen }"
        :aria-label="props.directoryOpen ? 'Hide file browser' : 'Show file browser'"
        :title="props.directoryOpen ? 'Hide directory' : 'Show directory'"
        :aria-pressed="props.directoryOpen"
        @click="toggleDirectory"
      ><TermIcon name="files" /></button>

      <div class="fp-more">
        <button
          type="button"
          class="fp-btn fp-icon"
          :class="{ active: showMenu }"
          aria-label="More actions"
          title="More"
          :aria-expanded="showMenu"
          aria-haspopup="menu"
          @click.stop="showMenu = !showMenu"
        ><TermIcon name="more" /></button>
        <div v-if="showMenu" class="fp-menu" role="menu" aria-label="Preview actions" @click.stop>
          <button
            type="button"
            role="menuitem"
            :title="`Fill file path (${previewRelPath}) into terminal input`"
            aria-label="Fill file path into terminal"
            @click="fillPreviewPath(); closeMenu()"
          ><TermIcon name="fill" />Fill path</button>
          <button
            v-if="(!preview.isImage || isSvg) && !blame"
            type="button"
            role="menuitem"
            class="copy-btn"
            :class="{ copied: copyStatus === 'copied', error: copyStatus === 'error' }"
            :title="copyTitle"
            :aria-label="copyTitle"
            :disabled="!canCopy"
            @click="copyContent()"
          ><TermIcon :name="copyIcon" />{{ copyStatus === 'copied' ? 'Copied' : copyStatus === 'error' ? 'Copy failed' : 'Copy' }}</button>
          <button
            v-if="searchable"
            type="button"
            role="menuitem"
            :class="{ active: findOpen }"
            aria-label="Search file"
            :title="findTitle"
            :aria-pressed="findOpen"
            @click="(findOpen ? closeFind() : openFind()); closeMenu()"
          ><TermIcon name="search" />Search</button>
          <button
            v-if="canBlame || blame"
            type="button"
            role="menuitemcheckbox"
            :class="{ active: !!blame }"
            aria-label="Git Blame"
            title="Git Blame (HEAD)"
            :aria-checked="!!blame"
            @click="toggleBlame(); closeMenu()"
          ><TermIcon name="history" />Git Blame</button>
          <template v-if="isHtml && htmlRendered && !blame">
            <a
              v-if="newTabUrl"
              role="menuitem"
              :href="newTabUrl"
              target="_blank"
              rel="noopener noreferrer"
              :title="newTabTitle"
              aria-label="Open HTML in a new tab"
              @click="openInNewTab($event); closeMenu()"
            ><TermIcon name="external" />{{ newTabLabel }}</a>
            <button
              v-if="conn.hasFeature('tunnels')"
              type="button"
              role="menuitem"
              :class="{ active: fileTunnel?.status === 'active' }"
              :title="fileTunnel?.status === 'active' ? 'Show tunnel preview' : 'Publish a public tunnel preview'"
              aria-label="Publish a public tunnel preview"
              @click="startTunnelPreview(); closeMenu()"
            ><TermIcon name="bolt" />Tunnel</button>
            <button v-if="showMobileWidth" type="button" role="menuitem" :class="{ active: viewportWidth === '375px' }" title="Mobile Viewport (375px)" @click="viewportWidth = '375px'; closeMenu()"><TermIcon name="phone" />Mobile</button>
            <button v-if="showTabletWidth" type="button" role="menuitem" :class="{ active: viewportWidth === '768px' }" title="Tablet Viewport (768px)" @click="viewportWidth = '768px'; closeMenu()"><TermIcon name="tablet" />Tablet</button>
            <button v-if="showMobileWidth" type="button" role="menuitem" :class="{ active: viewportWidth === '100%' }" title="Full Viewport (100%)" @click="viewportWidth = '100%'; closeMenu()"><TermIcon name="display" />Full width</button>
            <button
              v-if="needsAuthorization && canRun"
              type="button"
              role="menuitem"
              :class="{ active: runScripts }"
              :title="runTitle"
              :aria-label="runLabel"
              :aria-pressed="runScripts"
              @click="toggleRun(); closeMenu()"
            ><TermIcon name="play" />{{ runLabel }}</button>
            <button type="button" role="menuitem" title="Reload Preview" aria-label="Reload Preview" @click="reloadIframe(); closeMenu()"><TermIcon name="refresh" />Reload</button>
          </template>
          <button
            v-if="hasModeToggle && !blame"
            type="button"
            role="menuitem"
            :aria-label="modeLabel"
            :title="modeLabel"
            @click="toggleMode(); closeMenu()"
          ><span v-if="showingRich" class="fp-letter">T</span><TermIcon v-else name="render" />{{ modeMenuLabel }}</button>
          <button
            type="button"
            role="menuitem"
            class="directory-toggle"
            :class="{ active: props.directoryOpen }"
            :aria-label="props.directoryOpen ? 'Hide file browser' : 'Show file browser'"
            :title="props.directoryOpen ? 'Hide directory' : 'Show directory'"
            :aria-pressed="props.directoryOpen"
            @click="toggleDirectory(); closeMenu()"
          ><TermIcon name="files" />{{ props.directoryOpen ? 'Hide directory' : 'Directory' }}</button>
        </div>
      </div>

    </header>

    <div class="fp-main">
    <div v-if="blame" class="fp-scroll fp-blame" role="region" aria-label="Git Blame result" tabindex="0">
      <p class="fp-blame-note">Git Blame · HEAD (committed version)</p>
      <p v-if="blame.loading" class="fp-blame-note" role="status">Loading Git Blame…</p>
      <p v-else-if="blame.error" class="fp-blame-note" role="alert">Git Blame unavailable: {{ blame.error }}</p>
      <template v-else>
        <p v-if="blame.truncated" class="fp-blame-note" role="status">Git Blame output truncated.</p>
        <pre v-if="blame.content" class="fp-blame-content">{{ blame.content }}</pre>
        <p v-else class="fp-blame-note">No committed lines.</p>
      </template>
    </div>
    <div v-show="!blame" ref="scroller" class="fp-scroll" :class="{ 'fp-html-wrap': isHtml && htmlRendered }">
      <div v-if="preview.error" class="fp-error">
        <span class="fp-error-icon">⚠</span>
        <span class="fp-error-text">{{ preview.error }}</span>
        <span class="fp-error-path mono">{{ preview.path }}</span>
      </div>

      <div v-else-if="!preview.content && !preview.isImage && !isHtml" class="fp-loading">reading…</div>

      <!-- Rendered preview unavailable — explain and offer the fallback
           rather than loading an iframe that is guaranteed to 401. -->
      <div v-else-if="isHtml && htmlRendered && authError" class="fp-auth-error">
        <div class="fp-auth-error-text">{{ authError }}</div>
        <button class="fp-btn mode" @click="htmlRendered = false">Show source</button>
      </div>

      <!-- HTML Sandboxed Iframe Preview -->
      <div v-else-if="isHtml && htmlRendered" class="fp-iframe-container">
        <!-- Sandbox tip & Tunnel banner -->
        <div v-if="showSandboxBar" class="fp-sandbox-tip" :class="{ 'has-scripts': needsAuthorization && !tipDismissed }">
          <div v-if="needsAuthorization && !tipDismissed" class="fp-tip-msg">
            <span class="fp-tip-icon">ℹ</span>
            <span class="fp-tip-text">
              <template v-if="runScripts">
                <template v-if="hasScripts">Scripts are enabled on an isolated origin — "Open in new tab" will also run scripts.</template>
                <template v-else>Remote resources are enabled on an isolated origin — "Open in new tab" will also load them.</template>
              </template>
              <template v-else>
                <template v-if="hasScripts">Preview is sandboxed — JavaScript is disabled by default (including "Open in new tab").</template>
                <template v-else>Preview is sandboxed — remote styles and images are blocked by default (including "Open in new tab").</template>
                <template v-if="canRun">
                  <template v-if="hasScripts">
                    Click "▶ {{ runLabel }}" to authorize<template v-if="openUrl"> scripts here, and scripts + remote resources in a new tab</template><template v-else> execution here or in a new tab</template> — on an isolated origin.
                    <template v-if="previewTabUrl"> You can also enable scripts inside the new tab.</template>
                  </template>
                  <template v-else>Click "▶ {{ runLabel }}" to load remote styles and images on an isolated origin.</template>
                  The top-right corner has the same actions.
                </template>
                <template v-else>
                  <template v-if="hasRemoteResources && !hasScripts && !isLocalFile">Remote styles and images can only be enabled for local preview files. </template>
                  Use the button below to open it in a new tab (still sandboxed). The top-right corner has the same action.
                </template>
              </template>
            </span>
            <button type="button" class="fp-tip-close" aria-label="Dismiss preview notice" title="Dismiss" @click="tipDismissed = true">×</button>
          </div>
          <div v-if="!tipDismissed || !needsAuthorization || tunnelLive" class="fp-tip-actions">
            <a v-if="newTabUrl && (!tipDismissed || !needsAuthorization)" :href="newTabUrl" target="_blank" rel="noopener noreferrer" class="fp-tip-btn" :title="newTabTitle" @click="openInNewTab">{{ newTabLabel }} ↗</a>
            <button
              v-if="needsAuthorization && canRun && !tipDismissed"
              type="button"
              class="fp-tip-btn"
              :class="{ active: runScripts }"
              :aria-label="runLabel"
              :title="runTitle"
              :aria-pressed="runScripts"
              @click="toggleRun"
            >▶ {{ runLabel }}</button>
            <template v-if="conn.hasFeature('tunnels')">
              <div v-if="tunnelCreateError" class="fp-tunnel-status">
                <span class="fp-tunnel-badge error" :title="tunnelCreateError">Failed to start: {{ tunnelCreateError }}</span>
                <button class="fp-tip-btn" @click="startTunnelPreview">Retry</button>
                <button class="fp-tip-btn danger" @click="dismissTunnelError">Dismiss</button>
              </div>
              <button
                v-else-if="!fileTunnel || fileTunnel.status === 'closed'"
                class="fp-tip-btn primary"
                :disabled="tunnelStarting"
                @click="startTunnelPreview"
              >
                {{ tunnelStarting ? 'Starting…' : '⚡ Public tunnel preview' }}
              </button>
              <div v-else class="fp-tunnel-status">
                <span v-if="fileTunnel.status === 'starting'" class="fp-tunnel-badge starting">Starting tunnel…</span>
                <template v-else-if="fileTunnel.status === 'error'">
                  <span class="fp-tunnel-badge error" :title="fileTunnel.error">Failed to start: {{ fileTunnel.error }}</span>
                  <button class="fp-tip-btn" @click="startTunnelPreview">Retry</button>
                  <button class="fp-tip-btn danger" @click="dismissTunnelError">Dismiss</button>
                </template>
                <template v-else-if="fileTunnel.status === 'active'">
                  <span class="fp-tunnel-badge active">Public URL ready</span>
                  <a :href="fullTunnelUrl" target="_blank" rel="noopener noreferrer" class="fp-tip-btn primary">Open public URL ↗</a>
                  <button class="fp-tip-btn" title="Copy public URL" @click="copyTunnelUrl">{{ copiedTunnelUrl ? 'Copied' : 'Copy link' }}</button>
                  <button class="fp-tip-btn danger" title="Close tunnel" @click="tunnels.closeTunnel(fileTunnel.id)">Close</button>
                </template>
              </div>
            </template>
          </div>
        </div>

        <iframe
          v-if="authReady"
          :key="runScripts ? 'run' : 'safe'"
          ref="iframeRef"
          class="fp-iframe"
          :style="{ width: frameWidth }"
          :src="iframeUrl"
          :sandbox="runScripts ? 'allow-scripts' : ''"
          title="HTML Preview"
        ></iframe>
        <div v-else class="fp-loading">preparing preview…</div>
      </div>

      <img v-else-if="preview.isImage && !isHtml" class="fp-image" :src="imageUrl" :alt="fileName" />

      <div v-else-if="isMd && mdRendered" class="fp-markdown" v-html="renderedMd"></div>

      <table v-else class="fp-code" :class="codeWidthClass">
        <tbody>
          <tr
            v-for="(line, i) in lines"
            :key="i"
            :id="`L${i + 1}`"
            :class="{ target: preview.targetLine === i + 1, sel: inSel(i + 1) }"
          >
            <td class="ln">
              <button
                type="button"
                class="lnb"
                :tabindex="lnFocus === i + 1 ? 0 : -1"
                :title="`Select line ${i + 1}`"
                :aria-label="`Select line ${i + 1}`"
                @click="onLineClick(i + 1, $event)"
                @keydown.enter.prevent="onLineClick(i + 1, $event)"
                @keydown.space.prevent="onLineClick(i + 1, $event)"
                @keydown.up.prevent="moveLnFocus(-1, $event)"
                @keydown.down.prevent="moveLnFocus(1, $event)"
              >{{ i + 1 }}</button>
            </td>
            <td class="lc"><div class="lcw" :style="codeCellStyle" v-html="line || '&nbsp;'"></div></td>
          </tr>
        </tbody>
      </table>
    </div>
    <LineCommentBar
      v-if="selAnchor && preview && !blame"
      :path="preview.path"
      :start="selAnchor"
      :end="selEnd || selAnchor"
      :pane-id="preview.paneId"
      @close="clearSel"
    />
    <FindBar
      v-if="findOpen"
      ref="findRef"
      v-model="findQuery"
      label="file"
      :current="findHits ? findIndex + 1 : 0"
      :total="findHits"
      :capped="findHits >= MAX_HITS"
      :note="preview.truncated ? 'File truncated: only the loaded part is searched' : ''"
      @next="stepFind(1)"
      @prev="stepFind(-1)"
      @close="closeFind()"
    />
    </div>
  </section>
</template>

<style scoped>
.mono { font-family: var(--font-mono); }
.file-preview { display: flex; flex-direction: column; flex: 1; min-width: 0; min-height: 0; }
.fp-head {
  display: flex; align-items: center; gap: 8px;
  padding: 10px 12px; border-bottom: 1px solid var(--border); background: var(--surface); flex-shrink: 0;
  position: relative; z-index: 3;
}
.fp-path { flex: 1; min-width: 0; overflow-x: auto; overflow-y: hidden; overscroll-behavior-x: contain; scrollbar-width: none; }
.fp-path::-webkit-scrollbar { display: none; }
.fp-path-row {
  display: flex; align-items: center; width: max-content; min-width: 100%;
  padding-right: 8px;
  font-family: var(--font-mono); font-size: var(--text-xs); white-space: nowrap;
}
.fp-name { flex-shrink: 0; font-size: var(--text-sm); font-weight: 600; color: var(--text); }
.fp-dir { flex-shrink: 0; color: var(--blue); background: none; border: 0; padding: 3px 4px; border-radius: 3px; }
.fp-dir:hover { background: var(--blue-soft); }
.fp-sep { flex-shrink: 0; color: var(--faint); }
.fp-size { font-size: var(--text-2xs); color: var(--faint); flex-shrink: 0; }
.fp-btn {
  font-family: var(--font-mono); font-size: var(--text-2xs); color: var(--muted);
  background: var(--surface-2); border: 1px solid var(--border); border-radius: var(--radius);
  padding: 4px 9px; flex-shrink: 0;
}
.fp-btn:hover { color: var(--text); }
.fp-btn:disabled { opacity: var(--disabled-opacity, 0.45); border-style: var(--disabled-bs, solid); cursor: not-allowed; }
.fp-btn.fp-icon {
  width: 30px; height: 30px; padding: 0;
  display: grid; place-items: center;
}
.fp-letter { font-family: var(--font-mono); font-size: 15px; font-weight: 700; line-height: 1; }
.fp-menu .fp-letter {
  width: 16px; height: 16px; display: grid; place-items: center; flex-shrink: 0;
  font-size: 13px;
}
a.fp-btn { text-decoration: none; }
.fp-toolset { display: flex; align-items: center; gap: 8px; flex-shrink: 0; }
.fp-more { display: none; position: relative; flex-shrink: 0; }
.fp-menu {
  position: absolute; top: calc(100% + 4px); right: 0; z-index: 20;
  display: flex; flex-direction: column; gap: 2px; padding: 4px;
  background: var(--surface); border: 1px solid var(--border); border-radius: var(--radius);
  box-shadow: var(--shadow-2); min-width: 168px;
}
.fp-menu button, .fp-menu a {
  display: flex; align-items: center; gap: 8px;
  padding: 8px 12px; font-family: var(--font-mono); font-size: var(--text-sm);
  color: var(--text-dim); background: transparent; border: none; border-radius: var(--radius);
  text-align: left; white-space: nowrap; text-decoration: none;
}
.fp-menu button:hover, .fp-menu a:hover { background: var(--surface-2); color: var(--text); }
.fp-menu button.active, .fp-menu a.active { color: var(--blue); }
.fp-menu button:disabled { opacity: var(--disabled-opacity, 0.45); }
.fp-menu .copy-btn.copied { color: var(--green); }
.fp-menu .copy-btn.error { color: var(--orange); }
/* Highlight only a control that is actually on (search, directory, viewport,
   scripts, tunnel, open menu). Everything else stays the normal muted color. */
.fp-btn.directory-toggle.active { color: var(--blue); border-color: var(--blue); background: var(--blue-soft); }
.fp-close { width: 30px; height: 30px; padding: 0; font-size: var(--text-md); }
@media (max-width: 639px) {
  /* .fp-btn.fp-icon is display:grid (two classes). A bare .fp-desk
     cannot override it, so the inline buttons stayed next to the menu. */
  .fp-head .fp-desk { display: none; }
  .fp-more { display: flex; }
}
.fp-btn.vp-btn.active { color: var(--blue); border-color: var(--blue); background: var(--surface-3, var(--surface)); }
.fp-btn.copy-btn.copied {
  color: var(--green);
  border-color: var(--green);
  background: var(--green-soft);
}
.fp-btn.copy-btn.error {
  color: var(--orange);
  border-color: var(--orange);
  background: var(--orange-soft);
}

.fp-main { position: relative; flex: 1; min-height: 0; display: flex; flex-direction: column; }
.fp-btn.active { color: var(--blue); border-color: var(--blue); background: var(--blue-soft); }
.fp-scroll { flex: 1; min-height: 0; overflow: auto; background: var(--term-bg); }
.fp-scroll.fp-html-wrap { display: flex; flex-direction: column; overflow: hidden; background: #1e1e1e; }
.fp-blame-note { margin: 0; padding: 8px 12px; color: var(--text-dim); font-size: var(--text-xs); }
.fp-blame-content { margin: 0; padding: 8px 12px; color: var(--term-fg); font-family: var(--font-mono); font-size: var(--text-sm); white-space: pre; }
.fp-iframe-container { flex: 1; min-height: 0; width: 100%; display: flex; flex-direction: column; background: #121212; }
.fp-sandbox-tip {
  padding: 8px 12px;
  background: var(--surface-2, #1c1d22);
  border-bottom: 1px solid var(--border, #2d3139);
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: 8px;
  font-size: var(--text-xs, 12px);
  color: var(--text, #e2e8f0);
}
.fp-sandbox-tip:not(.has-scripts) {
  justify-content: flex-end;
  padding: 4px 12px;
}
.fp-tip-msg {
  display: flex;
  align-items: center;
  gap: 6px;
  flex: 1;
  min-width: 240px;
}
.fp-tip-icon {
  color: var(--amber, #f59e0b);
  font-weight: 700;
  flex-shrink: 0;
}
.fp-tip-text {
  color: var(--muted, #94a3b8);
  line-height: 1.4;
}
.fp-tip-close {
  flex-shrink: 0;
  width: 22px;
  height: 22px;
  margin-left: 4px;
  padding: 0;
  border: 0;
  border-radius: var(--radius);
  background: transparent;
  color: var(--muted, #94a3b8);
  font-size: 16px;
  line-height: 1;
}
.fp-tip-close:hover { color: var(--text); background: var(--surface); }
.fp-tip-actions {
  display: flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}
.fp-tip-btn {
  display: inline-flex;
  align-items: center;
  gap: 4px;
  padding: 3px 8px;
  border-radius: var(--radius, 4px);
  border: 1px solid var(--border-strong, #3b4252);
  background: var(--surface, #242933);
  color: var(--text, #e2e8f0);
  font-size: var(--text-xs, 11px);
  cursor: pointer;
  text-decoration: none;
  white-space: nowrap;
  transition: background-color 0.15s, border-color 0.15s, color 0.15s;
}
.fp-tip-btn.active { color: var(--blue); border-color: var(--blue); }
.fp-tip-btn:hover:not(:disabled) {
  background: var(--surface-2, #2e3440);
  border-color: var(--border-strong, #3b4252);
  color: var(--text, #e2e8f0);
}
.fp-tip-btn.primary {
  background: var(--blue-soft);
  border-color: color-mix(in srgb, var(--blue) 40%, transparent);
  color: var(--blue);
  font-weight: 600;
}
.fp-tip-btn.primary:hover:not(:disabled) {
  background: color-mix(in srgb, var(--blue) 22%, transparent);
  border-color: var(--blue);
  color: var(--blue);
}
.fp-tip-btn.danger {
  color: var(--red);
  background: var(--red-soft, rgba(239, 68, 68, 0.12));
  border-color: color-mix(in srgb, var(--red) 35%, transparent);
}
.fp-tip-btn.danger:hover:not(:disabled) {
  background: color-mix(in srgb, var(--red) 22%, transparent);
  border-color: var(--red);
  color: var(--red);
}
.fp-tunnel-status {
  display: inline-flex;
  align-items: center;
  gap: 6px;
  flex-wrap: wrap;
}
.fp-tunnel-badge {
  font-size: 10px;
  padding: 2px 6px;
  border-radius: 9999px;
  font-weight: 600;
  text-transform: uppercase;
}
.fp-tunnel-badge.active {
  background: var(--eink-green-bg, rgba(34, 197, 94, 0.15));
  color: var(--green, #22c55e);
  border: 1px solid var(--green-border, rgba(34, 197, 94, 0.3));
}
.fp-tunnel-badge.starting {
  background: var(--eink-amber-bg, rgba(234, 179, 8, 0.15));
  color: var(--amber, #eab308);
  border: 1px solid var(--amber-border, rgba(234, 179, 8, 0.3));
}
.fp-tunnel-badge.error {
  background: var(--eink-red-bg, rgba(239, 68, 68, 0.15));
  color: var(--red, #ef4444);
  border: 1px solid var(--red-border, rgba(239, 68, 68, 0.3));
}
.fp-iframe {
  flex: 1;
  min-height: 0;
  margin: 0 auto;
  border: none;
  background: #ffffff;
  transition: width 0.2s ease;
  box-shadow: var(--shadow-2);
}
.fp-auth-error {
  padding: 16px; color: #e88; font-family: var(--font-mono); font-size: var(--text-xs);
  background: #2a1810; border-bottom: 1px solid #4a2820; line-height: 1.6;
  display: flex; flex-direction: column; align-items: flex-start; gap: 12px;
}
.fp-auth-error-text { max-width: 70ch; }
.fp-loading { padding: 30px; text-align: center; color: var(--faint); font-family: var(--font-mono); font-size: var(--text-xs); }
.fp-error { padding: 40px 24px; text-align: center; display: flex; flex-direction: column; align-items: center; gap: 8px; }
.fp-error-icon { font-size: 28px; color: var(--orange); }
.fp-error-text { color: var(--muted); font-family: var(--font-mono); font-size: var(--text-sm); }
.fp-error-path { color: var(--faint); font-size: var(--text-2xs); word-break: break-all; max-width: 100%; }
.fp-image { display: block; max-width: 100%; margin: 16px auto; border-radius: var(--radius); }

/* code with line numbers */
.fp-code { width: 100%; border-collapse: collapse; font-family: var(--font-mono); font-size: 11.5px; line-height: 1.6; }
.fp-code td { padding: 0; vertical-align: top; }
.fp-code .ln {
  width: 1%; min-width: 42px; padding: 0 10px 0 14px; text-align: right;
  color: var(--faint); user-select: none; background: var(--term-bg);
  position: sticky; left: 0;
}
.fp-code .lc { padding: 0 14px 0 12px; white-space: pre-wrap; word-break: break-word; color: var(--term-fg); }
.fp-code tr.target .lc { background: var(--code-target-bg, rgba(251, 191, 36, 0.12)); }
.fp-code tr.target .ln { color: var(--amber); }
/* line selection for comment-to-agent: a real <button> inside the number
   cell; negative margins let it cover the td's padding so the whole gutter
   stays clickable without making the td itself a button. */
.fp-code .lnb {
  all: unset;
  display: block;
  box-sizing: border-box;
  width: auto;
  margin: 0 -10px 0 -14px;
  padding: 0 10px 0 14px;
  color: inherit;
  font: inherit;
  text-align: right;
  cursor: pointer;
}
.fp-code .lnb:focus-visible { outline: 1px solid var(--blue); outline-offset: -1px; }
.fp-code tr.sel .ln { color: var(--blue); font-weight: 700; }
.fp-code tr.sel .lc { background: var(--blue-soft); }

/* Preview width setting: the fixed char column lives on .lcw, an inner block
   inside the cell — a td's own width is only a floor in auto table layout.
   The constrained block overflows the panel → .fp-scroll scrolls sideways.
   w-none keeps every real line on one visual line. */
.fp-code.w-none .lc { white-space: pre; overflow-wrap: normal; word-break: normal; }

/* syntax tokens — highlight.js theme (driven by design tokens) */
:deep(.hljs) { color: var(--term-fg); }
:deep(.hljs-comment), :deep(.hljs-quote) { color: var(--syn-comment); font-style: italic; }
:deep(.hljs-keyword), :deep(.hljs-selector-tag), :deep(.hljs-literal), :deep(.hljs-section), :deep(.hljs-link) { color: var(--syn-keyword); font-weight: var(--syn-weight, inherit); }
:deep(.hljs-built_in), :deep(.hljs-type), :deep(.hljs-class .hljs-title) { color: var(--syn-type); font-weight: var(--syn-weight, inherit); }
:deep(.hljs-string), :deep(.hljs-attr), :deep(.hljs-symbol), :deep(.hljs-bullet), :deep(.hljs-addition) { color: var(--syn-string); font-weight: var(--syn-weight, inherit); }
:deep(.hljs-number), :deep(.hljs-meta), :deep(.hljs-link) { color: var(--syn-number); font-weight: var(--syn-weight, inherit); }
:deep(.hljs-title), :deep(.hljs-name) { color: var(--syn-title); font-weight: var(--syn-weight, inherit); }
:deep(.hljs-attribute), :deep(.hljs-attr), :deep(.hljs-variable), :deep(.hljs-template-variable) { color: var(--syn-var); font-weight: var(--syn-weight, inherit); }
:deep(.hljs-regexp), :deep(.hljs-deletion) { color: var(--syn-regexp); font-weight: var(--syn-weight, inherit); }
:deep(.hljs-emphasis) { font-style: italic; }
:deep(.hljs-strong) { font-weight: bold; }
:deep(.hljs-tag) { color: var(--syn-title); font-weight: var(--syn-weight, inherit); }
:deep(.hljs-params) { color: var(--term-fg); }

/* markdown */
.fp-markdown { padding: 18px 20px; color: var(--text); line-height: 1.7; font-size: var(--text-sm); }
.fp-markdown :deep(h1), .fp-markdown :deep(h2), .fp-markdown :deep(h3) { margin: 0.9em 0 0.4em; line-height: 1.3; }
.fp-markdown :deep(h1) { font-size: 1.5em; }
.fp-markdown :deep(h2) { font-size: 1.25em; }
.fp-markdown :deep(h3) { font-size: 1.1em; }
.fp-markdown :deep(p) { margin: 0.5em 0; }
.fp-markdown :deep(code) { font-family: var(--font-mono); font-size: 0.88em; background: var(--surface-2); border: 1px solid var(--border); border-radius: 4px; padding: 1px 5px; }
.fp-markdown :deep(.md-code) { background: var(--bg-deep); border: 1px solid var(--border); border-radius: var(--radius); padding: 12px 14px; overflow-x: auto; margin: 0.7em 0; }
.fp-markdown :deep(.md-code code) { background: none; border: none; padding: 0; }
.fp-markdown :deep(a) { color: var(--blue); }
.fp-markdown :deep(.md-table), .fp-markdown :deep(.md-frontmatter) { border-collapse: collapse; margin: 0.7em 0; width: 100%; }
.fp-markdown :deep(th), .fp-markdown :deep(td) { border: 1px solid var(--border); padding: 6px 10px; text-align: left; }
.fp-markdown :deep(th) { background: var(--surface-2); }
.fp-markdown :deep(.md-frontmatter .fm-k) { font-family: var(--font-mono); color: var(--muted); width: 30%; }
.fp-markdown :deep(.md-hr) { border: none; border-top: 1px solid var(--border); margin: 1em 0; }
.fp-markdown :deep(.md-quote) { border-inline-start: 3px solid var(--border-strong, var(--border)); padding-inline-start: 12px; margin: 0.6em 0; color: var(--muted); }
.fp-markdown :deep(.md-mark) { background: var(--amber-soft, rgba(251, 191, 36, 0.22)); color: var(--text); padding: 0 3px; border-radius: 3px; }
.fp-markdown :deep(.md-task) { list-style: none; padding-left: 4px; }
.fp-markdown :deep(.md-task-item.done) { color: var(--muted); text-decoration: line-through; }
.fp-markdown :deep(.md-img) { max-width: 100%; border-radius: var(--radius); }
.fp-markdown :deep(ul), .fp-markdown :deep(ol) { padding-left: 1.4em; margin: 0.4em 0; }

/* Desktop: larger preview text */
@media (min-width: 900px) {
  .fp-code { font-size: 13px; }
  .fp-markdown { font-size: 14px; }
}
/* Wide screens: bump preview font +2px for readability */
@media (min-width: 1800px) {
  .fp-code { font-size: 15px; }
  .fp-markdown { font-size: 16px; }
}
</style>
