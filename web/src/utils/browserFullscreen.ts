// browserFullscreen.ts — hide browser chrome via the Fullscreen API.
// App overlay fullscreen (`.term-view.fullscreen`) is separate; callers
// combine the two. Failures are ignored so the overlay still applies.

type FsHost = {
  requestFullscreen?: (options?: FullscreenOptions) => Promise<void>
  webkitRequestFullscreen?: () => void | Promise<void>
}

type FsDoc = Document & {
  webkitExitFullscreen?: () => void | Promise<void>
  webkitFullscreenElement?: Element | null
}

export function fullscreenElement(): Element | null {
  if (typeof document === 'undefined') return null
  const doc = document as FsDoc
  return doc.fullscreenElement ?? doc.webkitFullscreenElement ?? null
}

export async function enterBrowserFullscreen(el?: Element | null): Promise<boolean> {
  if (typeof document === 'undefined') return false
  const target = (el ?? document.documentElement) as FsHost
  if (typeof target.requestFullscreen === 'function') {
    try {
      await target.requestFullscreen({ navigationUI: 'hide' })
      return true
    } catch {
      try {
        await target.requestFullscreen()
        return true
      } catch {
        // fall through to the prefixed API
      }
    }
  }
  if (typeof target.webkitRequestFullscreen === 'function') {
    try {
      await Promise.resolve(target.webkitRequestFullscreen())
      return true
    } catch {
      // denied or unsupported in this context
    }
  }
  return false
}

export async function exitBrowserFullscreen(): Promise<void> {
  if (typeof document === 'undefined') return
  if (!fullscreenElement()) return
  const doc = document as FsDoc
  try {
    if (typeof doc.exitFullscreen === 'function') {
      await doc.exitFullscreen()
      return
    }
    if (typeof doc.webkitExitFullscreen === 'function') {
      await Promise.resolve(doc.webkitExitFullscreen())
    }
  } catch {
    // already exited, or this document is not the fullscreen owner
  }
}

// Subscribe to browser fullscreen transitions (prefixed + standard events).
// The handler runs on both enter and exit; callers inspect fullscreenElement().
export function onBrowserFullscreenChange(handler: () => void): () => void {
  if (typeof document === 'undefined') return () => {}
  document.addEventListener('fullscreenchange', handler)
  document.addEventListener('webkitfullscreenchange', handler)
  return () => {
    document.removeEventListener('fullscreenchange', handler)
    document.removeEventListener('webkitfullscreenchange', handler)
  }
}
