import { afterEach, describe, expect, it, vi } from 'vitest'
import {
  enterBrowserFullscreen,
  exitBrowserFullscreen,
  fullscreenElement,
  onBrowserFullscreenChange,
} from './browserFullscreen'

type FsProto = {
  requestFullscreen?: (options?: FullscreenOptions) => Promise<void>
  webkitRequestFullscreen?: () => void | Promise<void>
}
const proto = HTMLElement.prototype as unknown as FsProto
const originalRequest = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'requestFullscreen')
const originalWebkit = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'webkitRequestFullscreen')
const originalExit = Object.getOwnPropertyDescriptor(Document.prototype, 'exitFullscreen')
  ?? Object.getOwnPropertyDescriptor(document, 'exitFullscreen')
const originalWebkitExit = Object.getOwnPropertyDescriptor(document, 'webkitExitFullscreen')
const originalFsEl = Object.getOwnPropertyDescriptor(Document.prototype, 'fullscreenElement')
  ?? Object.getOwnPropertyDescriptor(document, 'fullscreenElement')

function restore(obj: object, key: string, desc: PropertyDescriptor | undefined) {
  if (desc) Object.defineProperty(obj, key, desc)
  else Reflect.deleteProperty(obj, key)
}

afterEach(() => {
  restore(HTMLElement.prototype, 'requestFullscreen', originalRequest)
  restore(HTMLElement.prototype, 'webkitRequestFullscreen', originalWebkit)
  restore(document, 'exitFullscreen', originalExit)
  restore(document, 'webkitExitFullscreen', originalWebkitExit)
  restore(document, 'fullscreenElement', originalFsEl)
})

function host(): HTMLElement {
  return document.createElement('section')
}

describe('enterBrowserFullscreen', () => {
  it('requests fullscreen with navigationUI hide', async () => {
    const request = vi.fn(async () => {})
    proto.requestFullscreen = request
    const el = host()
    await expect(enterBrowserFullscreen(el)).resolves.toBe(true)
    expect(request).toHaveBeenCalledTimes(1)
    expect(request).toHaveBeenCalledWith({ navigationUI: 'hide' })
    expect(request.mock.contexts[0]).toBe(el)
  })

  it('retries without options when the options bag is rejected', async () => {
    const request = vi.fn()
      .mockRejectedValueOnce(new TypeError('options'))
      .mockResolvedValueOnce(undefined)
    proto.requestFullscreen = request
    await expect(enterBrowserFullscreen(host())).resolves.toBe(true)
    expect(request).toHaveBeenCalledTimes(2)
    expect(request).toHaveBeenNthCalledWith(1, { navigationUI: 'hide' })
    expect(request).toHaveBeenNthCalledWith(2)
  })

  it('uses webkitRequestFullscreen when the unprefixed API is missing', async () => {
    Object.defineProperty(HTMLElement.prototype, 'requestFullscreen', {
      configurable: true,
      value: undefined,
    })
    const webkit = vi.fn(() => {})
    proto.webkitRequestFullscreen = webkit
    await expect(enterBrowserFullscreen(host())).resolves.toBe(true)
    expect(webkit).toHaveBeenCalledTimes(1)
  })

  it('returns false when every request is denied', async () => {
    proto.requestFullscreen = vi.fn(async () => { throw new Error('denied') })
    proto.webkitRequestFullscreen = vi.fn(() => { throw new Error('denied') })
    await expect(enterBrowserFullscreen(host())).resolves.toBe(false)
  })
})

describe('exitBrowserFullscreen', () => {
  it('is a no-op when nothing is fullscreen', async () => {
    Object.defineProperty(document, 'fullscreenElement', { configurable: true, get: () => null })
    const exit = vi.fn(async () => {})
    document.exitFullscreen = exit
    await exitBrowserFullscreen()
    expect(exit).not.toHaveBeenCalled()
  })

  it('calls exitFullscreen while an element is fullscreen', async () => {
    const el = host()
    Object.defineProperty(document, 'fullscreenElement', { configurable: true, get: () => el })
    const exit = vi.fn(async () => {})
    document.exitFullscreen = exit
    await exitBrowserFullscreen()
    expect(exit).toHaveBeenCalledTimes(1)
  })
})

describe('fullscreenElement', () => {
  it('reads document.fullscreenElement', () => {
    const el = host()
    Object.defineProperty(document, 'fullscreenElement', { configurable: true, get: () => el })
    expect(fullscreenElement()).toBe(el)
  })
})

describe('onBrowserFullscreenChange', () => {
  it('fires on standard and prefixed events until unsubscribed', () => {
    const handler = vi.fn()
    const off = onBrowserFullscreenChange(handler)
    document.dispatchEvent(new Event('fullscreenchange'))
    document.dispatchEvent(new Event('webkitfullscreenchange'))
    expect(handler).toHaveBeenCalledTimes(2)
    off()
    document.dispatchEvent(new Event('fullscreenchange'))
    expect(handler).toHaveBeenCalledTimes(2)
  })
})
