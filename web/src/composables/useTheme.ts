import { computed, ref, watch } from 'vue'
import type { AnsiPaletteMode } from '../utils/ansi'
import { safeStorage } from '../utils/storage'

export interface ThemeEntry {
  id: string
  label: string
  preview?: string
}

export const THEMES: readonly ThemeEntry[] = [
  { id: 'default', label: 'default', preview: 'dark' },
  { id: 'modern', label: 'modern', preview: 'modern-dark' },
  { id: 'herdr', label: 'herdr' },
  { id: 'e-ink', label: 'e-ink' },
  { id: 'e-ink-color', label: 'e-ink color' },
  { id: 'sand', label: 'sand' },
  { id: 'clay', label: 'clay' },
  { id: 'dune', label: 'dune' },
  { id: 'nord', label: 'nord' },
  { id: 'rose', label: 'rose' },
  { id: 'dracula', label: 'dracula' },
  { id: 'kanagawa', label: 'kanagawa' },
  { id: 'midnight', label: 'midnight' },
  { id: 'dark', label: 'dark' },
  { id: 'light', label: 'light' },
  { id: 'modern-dark', label: 'modern dark' },
  { id: 'modern-light', label: 'modern light' },
]

const KEY = 'herdrem_theme'
const urlTheme = typeof window !== 'undefined' ? new URLSearchParams(window.location.search).get('theme') : null
const isValidTheme = urlTheme && THEMES.some((t) => t.id === urlTheme)
const stored = safeStorage.getItem(KEY)
let initial = isValidTheme ? urlTheme! : stored || 'dark'
if (isValidTheme) {
  safeStorage.setItem(KEY, initial)
}
const theme = ref<string>(initial)

/** Meta-themes ('default', 'modern') resolve to a concrete theme based on the
 *  system prefers-color-scheme media query. */
const prefersDark = typeof window !== 'undefined'
  ? window.matchMedia('(prefers-color-scheme: dark)')
  : null
const systemDark = ref(Boolean(prefersDark?.matches))

function resolveTheme(t: string): string {
  if (t === 'default') return systemDark.value ? 'dark' : 'light'
  if (t === 'modern') return systemDark.value ? 'modern-dark' : 'modern-light'
  return t
}

/** The concrete theme currently applied to <html> (meta-theme resolved). */
const resolvedTheme = computed(() => resolveTheme(theme.value))

/** Carta-style B/W (`e-ink`) and Kaleido/Gallery color (`e-ink-color`). */
export function isEinkTheme(id: string): boolean {
  return id === 'e-ink' || id === 'e-ink-color'
}

export interface AnsiLayoutContext {
  fullscreen?: boolean
  underlayOverlap?: boolean
}

/** Terminal ANSI palette & contrast-clamping mode for a resolved theme + layout. */
export function ansiPaletteModeForTheme(resolved: string, layout?: AnsiLayoutContext): AnsiPaletteMode {
  if (resolved === 'e-ink') return 'e-ink'
  if (resolved === 'e-ink-color') return 'e-ink-color'
  if (resolved === 'light') return 'light'
  if (resolved === 'modern-light') {
    if (!layout?.fullscreen) return 'modern-light'
    return layout.underlayOverlap ? 'modern-light-fullscreen-underlay' : 'modern-light-fullscreen'
  }
  return 'dark'
}

const isEink = computed(() => isEinkTheme(resolvedTheme.value))

// Client-side floors used only while an e-ink theme is on. They do not
// write relay prefs (those are shared across devices). 15s stays under the
// poller's default 30s subscriber TTL so delta subscriptions keep living.
export const EINK_TERM_POLL_MS = 15_000
// Streaming observe appends still arrive; the term view coalesces paints
// to this interval so the e-paper panel is not rewritten every delta.
export const EINK_TERM_PAINT_MS = 1_500
// Window after a local sendText / sendKey / respond within which the first
// non-empty output chunk paints immediately (covers direct observe deltas and
// scheduleRefresh's 450ms fallback read) before resuming 1.5s coalescing.
export const EINK_INPUT_ECHO_MS = 800

/** Effective terminal poll interval for a resolved theme. */
export function termPollMsForTheme(baseMs: number, resolved: string): number {
  const base = baseMs || 6_000
  if (isEinkTheme(resolved)) return Math.max(base, EINK_TERM_POLL_MS)
  return base
}

function apply(t: string) {
  document.documentElement.dataset.theme = resolveTheme(t)
  const meta = document.getElementById('metaThemeColor')
  if (meta) {
    const bg = getComputedStyle(document.documentElement).getPropertyValue('--bg').trim()
    if (bg) meta.setAttribute('content', bg)
  }
}

// Re-apply when system color scheme changes (only affects meta-themes)
prefersDark?.addEventListener('change', (e) => {
  systemDark.value = e.matches
  apply(theme.value)
})

watch(theme, (t) => {
  safeStorage.setItem(KEY, t)
  apply(t)
})

export function useTheme() {
  function setTheme(t: string) {
    theme.value = t
  }
  function init() {
    apply(theme.value)
  }
  return { theme, resolvedTheme, isEink, themes: THEMES, setTheme, init }
}
