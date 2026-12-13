// Android Chrome (browser and installed PWA) throws on `new Notification()`;
// notifications must go through the service worker registration there.

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { pushOpenPaneId, useNotify } from './useNotify'
import type { CoreSession, Pane } from '../api/types'

const showNotification = vi.fn((_title: string, _opts?: NotificationOptions) => Promise.resolve())
const ctor = vi.fn()
const requestPermission = vi.fn(() => Promise.resolve('granted'))
let permission: NotificationPermission = 'granted'
let reg: { showNotification: typeof showNotification } | undefined
let hidden = false

beforeEach(() => {
  showNotification.mockClear()
  ctor.mockClear()
  requestPermission.mockClear()
  permission = 'granted'
  reg = { showNotification }
  hidden = false
  class FakeNotification {
    static get permission() { return permission }
    static requestPermission = requestPermission
    onclick: (() => void) | null = null
    constructor(title: string, opts: NotificationOptions) { ctor(title, opts) }
  }
  vi.stubGlobal('Notification', FakeNotification)
  Object.defineProperty(navigator, 'serviceWorker', {
    configurable: true,
    value: { getRegistration: () => Promise.resolve(reg) },
  })
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden })
})
afterEach(() => {
  vi.unstubAllGlobals()
  delete (navigator as unknown as { serviceWorker?: unknown }).serviceWorker
  delete (document as unknown as { hidden?: unknown }).hidden
})

const pane = (status: string): Pane =>
  ({ pane_id: 'p1', project: 'demo', status, kind: 'agent', last_active: 1 }) as unknown as Pane

const flush = () => new Promise((r) => setTimeout(r, 0))

describe('useNotify system notifications', () => {
  it('shows blocked through the service worker, not the constructor', async () => {
    const n = useNotify()
    n.processSnapshot([pane('working')])
    n.processSnapshot([pane('blocked')])
    await flush()
    expect(showNotification).toHaveBeenCalledTimes(1)
    expect(showNotification.mock.calls[0]).toEqual([
      '🔒 demo',
      expect.objectContaining({ tag: 'p1', data: { paneId: 'p1' } }),
    ])
    expect(ctor).not.toHaveBeenCalled()
  })

  it('falls back to the constructor without a service worker', async () => {
    reg = undefined
    const n = useNotify()
    n.processSnapshot([pane('working')])
    n.processSnapshot([pane('blocked')])
    await flush()
    expect(ctor).toHaveBeenCalledTimes(1)
  })

  it('notifies done only while the app is in the background', async () => {
    const n = useNotify()
    n.processSnapshot([pane('working')])
    n.processSnapshot([pane('done')])
    await flush()
    expect(showNotification).not.toHaveBeenCalled()

    hidden = true
    n.processSnapshot([pane('working')])
    n.processSnapshot([pane('done')])
    await flush()
    expect(showNotification).toHaveBeenCalledTimes(1)
    expect(showNotification.mock.calls[0][0]).toBe('✅ demo')
  })

  it('stays silent without permission', async () => {
    permission = 'denied'
    const n = useNotify()
    n.processSnapshot([pane('working')])
    n.processSnapshot([pane('blocked')])
    await flush()
    expect(showNotification).not.toHaveBeenCalled()
    expect(ctor).not.toHaveBeenCalled()
  })

  it('asks for permission on the first tap, not on load', () => {
    permission = 'default'
    useNotify().ensurePermission()
    expect(requestPermission).not.toHaveBeenCalled()
    document.dispatchEvent(new Event('pointerdown'))
    expect(requestPermission).toHaveBeenCalledTimes(1)
    document.dispatchEvent(new Event('pointerdown'))
    expect(requestPermission).toHaveBeenCalledTimes(1)
  })
})

describe('pushOpenPaneId', () => {
  it('reads only a webpush message', () => {
    expect(pushOpenPaneId({ type: 'webpush', paneId: 'p1' })).toBe('p1')
    expect(pushOpenPaneId({ type: 'other', paneId: 'p1' })).toBe('')
    expect(pushOpenPaneId(null)).toBe('')
    expect(pushOpenPaneId({ type: 'webpush' })).toBe('')
  })
})

describe('useNotify Core session transitions', () => {
  const coreAgent = (agent_state: CoreSession['agent_state'], msg?: string): CoreSession => ({
    session_id: 'core:local:local:t9',
    source: 'core',
    instance_id: 'local',
    machine_id: 'local',
    native_address: 't9',
    title: 'agy',
    cwd: '/srv/demo',
    terminal_state: 'live',
    agent_state,
    reported: true,
    raw_status: { state: agent_state, app: 'antigravity', msg },
    turn: 1,
    created_ms: 1000,
    capabilities: { read: true, send: true, keys: true, files: false, git: false },
  })

  it('fires blocked notification, done toast + justDone flash, and ignores plain shells', async () => {
    const n = useNotify()
    // Initial snapshot does not burst notifications.
    n.processCoreSnapshot([coreAgent('working')])
    await flush()
    expect(showNotification).not.toHaveBeenCalled()

    // working -> blocked triggers system notification and toast.
    n.processCoreSnapshot([coreAgent('blocked', 'Approve rm?')])
    await flush()
    expect(showNotification).toHaveBeenCalledTimes(1)
    expect(showNotification.mock.calls[0]).toEqual([
      '🔒 agy',
      expect.objectContaining({ body: 'Approve rm?', tag: 'core:local:local:t9', data: { paneId: 'core:local:local:t9' } }),
    ])

    // blocked -> done marks justDonePanes and notifies in background.
    hidden = true
    n.processCoreSnapshot([coreAgent('done')])
    await flush()
    expect(n.justDonePanes.value.has('core:local:local:t9')).toBe(true)
    expect(showNotification).toHaveBeenCalledTimes(2)
    expect(showNotification.mock.calls[1][0]).toBe('✅ agy')

    // Plain shell sessions never trigger agent done/blocked notifications.
    showNotification.mockClear()
    const shellSess: CoreSession = {
      ...coreAgent('no_agent'),
      session_id: 'core:local:local:sh1',
      reported: false,
      raw_status: undefined,
      foreground_name: 'fish',
      argv: ['/usr/bin/fish'],
    }
    n.processCoreSnapshot([shellSess])
    n.processCoreSnapshot([{ ...shellSess, agent_state: 'idle' }])
    await flush()
    expect(showNotification).not.toHaveBeenCalled()
  })
})
