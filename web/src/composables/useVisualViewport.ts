// useVisualViewport.ts — keeps the app shell and fullscreen terminals pinned
// inside the visible viewport when a mobile virtual keyboard opens on browsers
// that ignore `interactive-widget=resizes-content` (iOS Safari, iOS PWA,
// Firefox Android, older WebViews).
//
// When the browser natively resizes the layout viewport (Android Chrome/Edge
// with `interactive-widget=resizes-content`), `visualViewport.height` matches
// `window.innerHeight` and `offsetTop === 0`, so this fallback stays dormant
// and never double-subtracts keyboard height.
import { onMounted, onUnmounted } from 'vue'
import { hasSoftKeyboard } from '../utils/softKeyboard'

const VV_ACTIVE_CLASS = 'vv-active'
const SHRINK_THRESHOLD_PX = 2
const OFFSET_THRESHOLD_PX = 1
const MAX_UNZOOMED_SCALE = 1.02

let stableBgWidth = 0
let stableBgHeight = 0

function clearVisualViewport(root: HTMLElement) {
  root.classList.remove(VV_ACTIVE_CLASS)
  root.style.removeProperty('--vvh')
  root.style.removeProperty('--vv-top')
}

function clearBackgroundHeight(root: HTMLElement) {
  stableBgWidth = 0
  stableBgHeight = 0
  root.style.removeProperty('--bg-h')
}

function syncStableBackgroundHeight(root: HTMLElement, vv: VisualViewport | null, touch: boolean) {
  if (!touch) {
    clearBackgroundHeight(root)
    return
  }
  const width = Math.round(window.innerWidth || 0)
  const candidateHeight = Math.round(Math.max(window.innerHeight || 0, vv?.height || 0))
  if (width <= 0 || candidateHeight <= 0) return

  // Re-anchor on first measurement or orientation/width change; for the same
  // width, keep the tallest observed height so virtual keyboard shrink never
  // rescales or recenters fixed background layers (e.g. modern theme nebula).
  if (stableBgWidth === 0 || Math.abs(width - stableBgWidth) > 2) {
    stableBgWidth = width
    stableBgHeight = candidateHeight
  } else if (candidateHeight > stableBgHeight) {
    stableBgHeight = candidateHeight
  }
  root.style.setProperty('--bg-h', `${stableBgHeight}px`)
}

export function syncVisualViewport(): boolean {
  if (typeof window === 'undefined' || typeof document === 'undefined') return false
  const root = document.documentElement
  const vv = window.visualViewport ?? null
  const touch = hasSoftKeyboard()
  syncStableBackgroundHeight(root, vv, touch)

  if (!vv) {
    clearVisualViewport(root)
    return false
  }
  const scale = typeof vv.scale === 'number' && vv.scale > 0 ? vv.scale : 1
  const heightDiff = window.innerHeight - vv.height
  const offsetTop = Math.max(0, vv.offsetTop || 0)
  const constrained =
    touch &&
    scale <= MAX_UNZOOMED_SCALE &&
    vv.height > 0 &&
    (heightDiff > SHRINK_THRESHOLD_PX || offsetTop > OFFSET_THRESHOLD_PX)

  if (!constrained) {
    const wasActive = root.classList.contains(VV_ACTIVE_CLASS)
    clearVisualViewport(root)
    // Some iOS Safari builds leave a residual document scroll offset after
    // keyboard dismissal even with `body { overflow: hidden }`.
    if (wasActive && window.scrollY !== 0) {
      window.scrollTo(0, 0)
    }
    return false
  }

  root.style.setProperty('--vvh', `${Math.round(vv.height)}px`)
  root.style.setProperty('--vv-top', `${Math.round(offsetTop)}px`)
  root.classList.add(VV_ACTIVE_CLASS)
  return true
}

export function useVisualViewport() {
  let rafId: number | null = null

  function scheduleSync() {
    if (typeof window === 'undefined') return
    if (typeof window.requestAnimationFrame !== 'function') {
      syncVisualViewport()
      return
    }
    if (rafId !== null) return
    let ran = false
    const id = window.requestAnimationFrame(() => {
      ran = true
      rafId = null
      syncVisualViewport()
    })
    if (!ran) rafId = id
  }

  onMounted(() => {
    const vv = window.visualViewport
    syncVisualViewport()
    vv?.addEventListener('resize', scheduleSync)
    vv?.addEventListener('scroll', scheduleSync)
    window.addEventListener('resize', scheduleSync)
    window.addEventListener('orientationchange', scheduleSync)
  })

  onUnmounted(() => {
    if (rafId !== null) {
      window.cancelAnimationFrame(rafId)
      rafId = null
    }
    const vv = window.visualViewport
    vv?.removeEventListener('resize', scheduleSync)
    vv?.removeEventListener('scroll', scheduleSync)
    window.removeEventListener('resize', scheduleSync)
    window.removeEventListener('orientationchange', scheduleSync)
    if (typeof document !== 'undefined') {
      clearVisualViewport(document.documentElement)
      clearBackgroundHeight(document.documentElement)
    }
  })
}
