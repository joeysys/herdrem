import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import NewCoreSessionModal from './NewCoreSessionModal.vue'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import { ws } from '../../api/ws'
import type { CoreSessionRunReq } from '../../api/types'

vi.mock('../../api/ws', () => ({
  ws: {
    send: vi.fn(() => true),
    connect: vi.fn(),
    disconnect: vi.fn(),
    onMessage: vi.fn(() => () => {}),
    onStatus: vi.fn(() => () => {}),
    status: 'connected',
  },
}))

beforeEach(() => {
  setActivePinia(createPinia())
  vi.mocked(ws.send).mockClear()
})

describe('NewCoreSessionModal instance/machine/space linkage', () => {
  it('scopes spaces by (instance, machine) and sends target `on` for remote spaces', async () => {
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [],
      sources: [{ instance_id: 'local', health: 'ready' }],
      spaces: [
        {
          instance_id: 'local',
          machine_id: 'local',
          id: 'sp-shared',
          label: 'Local Work',
          tabs: [{ id: 'tb-l1', label: 'Local Tab' }],
        },
        {
          instance_id: 'local',
          machine_id: 'rohan',
          id: 'sp-shared',
          label: 'Rohan Work',
          tabs: [{ id: 'tb-r1', label: 'Rohan Tab' }],
        },
      ],
    })

    const wrapper = mount(NewCoreSessionModal)
    await nextTick()

    // Default machine is local -> only Local Work is listed, and submit omits `on`.
    const spaceSelect = wrapper.find('[data-testid="core-space-select"]')
    expect(spaceSelect.text()).toContain('Local Work')
    expect(spaceSelect.text()).not.toContain('Rohan Work')

    await spaceSelect.setValue('sp-shared')
    await nextTick()
    expect(wrapper.find('[data-testid="core-tab-select"]').text()).toContain('Local Tab')
    expect(wrapper.find('[data-testid="core-tab-select"]').text()).not.toContain('Rohan Tab')

    await wrapper.find('form').trigger('submit')
    const firstCall = vi.mocked(ws.send).mock.calls[0][0] as CoreSessionRunReq
    expect(firstCall.type).toBe('core_session_run')
    expect(firstCall.on).toBeUndefined()
    expect(firstCall.space_id).toBe('sp-shared')

    // Switch target machine to rohan -> clears previous space/tab, lists only Rohan Work,
    // and submits `on: "rohan"` with rohan's space_id and tab_id.
    vi.mocked(ws.send).mockClear()
    const machineSelect = wrapper.find('[data-testid="core-machine-select"]')
    expect(machineSelect.exists()).toBe(true)
    await machineSelect.setValue('rohan')
    await nextTick()

    expect(wrapper.find('[data-testid="core-space-select"]').text()).toContain('Rohan Work')
    expect(wrapper.find('[data-testid="core-space-select"]').text()).not.toContain('Local Work')
    expect((wrapper.find('[data-testid="core-space-select"]').element as HTMLSelectElement).value).toBe('')

    await wrapper.find('[data-testid="core-space-select"]').setValue('sp-shared')
    await nextTick()
    expect(wrapper.find('[data-testid="core-tab-select"]').text()).toContain('Rohan Tab')
    await wrapper.find('[data-testid="core-tab-select"]').setValue('tb-r1')
    await nextTick()

    await wrapper.find('form').trigger('submit')
    const secondCall = vi.mocked(ws.send).mock.calls[0][0] as CoreSessionRunReq
    expect(secondCall.type).toBe('core_session_run')
    expect(secondCall.instance_id).toBe('local')
    expect(secondCall.on).toBe('rohan')
    expect(secondCall.space_id).toBe('sp-shared')
    expect(secondCall.tab_id).toBe('tb-r1')
    wrapper.unmount()
  })

  it('lists connected remote machines from SourceStatus.machines even without Spaces or sessions', async () => {
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [],
      sources: [
        {
          instance_id: 'local',
          health: 'ready',
          machines: [
            { name: 'vps-east', state: 'connected', host: 'vps-east' },
            { name: 'offline-box', state: 'disconnected', host: 'offline-box' },
          ],
        },
      ],
      spaces: [],
    })

    const wrapper = mount(NewCoreSessionModal)
    await nextTick()
    const machineSelect = wrapper.find('[data-testid="core-machine-select"]')
    expect(machineSelect.exists()).toBe(true)
    expect(machineSelect.text()).toContain('vps-east')
    expect(machineSelect.text()).not.toContain('offline-box')

    await machineSelect.setValue('vps-east')
    await wrapper.find('form').trigger('submit')
    const call = vi.mocked(ws.send).mock.calls[0][0] as CoreSessionRunReq
    expect(call.type).toBe('core_session_run')
    expect(call.on).toBe('vps-east')
    wrapper.unmount()
  })

  it('blocks submit while no sources are known, then picks up a delayed non-local ready source', async () => {
    const wrapper = mount(NewCoreSessionModal)
    await nextTick()

    // Sources have not arrived yet: submit shows an alert instead of sending.
    await wrapper.find('form').trigger('submit')
    expect(wrapper.find('[role="alert"]').text()).toBe('Waiting for available Core instances.')
    expect(ws.send).not.toHaveBeenCalled()

    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [],
      sources: [{ instance_id: 'vps-east', health: 'ready' }],
      spaces: [],
    })
    await nextTick()

    await wrapper.find('form').trigger('submit')
    const call = vi.mocked(ws.send).mock.calls[0][0] as CoreSessionRunReq
    expect(call.type).toBe('core_session_run')
    expect(call.instance_id).toBe('vps-east')
    expect(wrapper.emitted('close')).toBeTruthy()
    wrapper.unmount()
  })

  it('rejects a whitespace-only custom command without sending', async () => {
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [],
      sources: [{ instance_id: 'local', health: 'ready' }],
      spaces: [],
    })
    const wrapper = mount(NewCoreSessionModal)
    await nextTick()

    // With one source and no remote machines only the Startup mode select renders.
    const modeSelect = wrapper.findAll('select')[0]
    await modeSelect.setValue('line')
    await nextTick()
    const commandInput = wrapper.find('input[placeholder="e.g. npm test or claude"]')
    await commandInput.setValue('   ')
    await wrapper.find('form').trigger('submit')

    expect(wrapper.find('[role="alert"]').text()).toBe('Enter a command.')
    expect(ws.send).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('restores focus to the previously focused element on unmount', async () => {
    const trigger = document.createElement('button')
    trigger.id = 'modal-test-trigger'
    document.body.appendChild(trigger)
    trigger.focus()
    expect(document.activeElement).toBe(trigger)

    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [],
      sources: [{ instance_id: 'local', health: 'ready' }],
      spaces: [],
    })
    const wrapper = mount(NewCoreSessionModal, { attachTo: document.body })
    await nextTick()
    expect(document.activeElement).not.toBe(trigger)

    wrapper.unmount()
    expect(document.activeElement).toBe(trigger)
    trigger.remove()
  })

  it('prefills initial Space and cwd when launched from a Core Space and auto-fills cwd on Space selection', async () => {
    const core = useCoreSessionsStore()
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [],
      sources: [{ instance_id: 'local', health: 'ready' }],
      spaces: [
        { instance_id: 'local', machine_id: 'local', id: 'sp-hr', label: 'Alpha', source: 'herdrem', cwd: '/srv/alpha' },
        { instance_id: 'local', machine_id: 'local', id: 'sp-beta', label: 'Beta', source: 'herdrem', cwd: '/srv/beta' },
      ],
    })

    const wrapper = mount(NewCoreSessionModal, {
      props: {
        initialInstanceId: 'local',
        initialMachineId: 'local',
        initialSpaceId: 'sp-hr',
        initialCwd: '/srv/alpha',
      },
    })
    await nextTick()

    expect((wrapper.get('[data-testid="core-space-select"]').element as HTMLSelectElement).value).toBe('sp-hr')
    await wrapper.find('form').trigger('submit')
    const call = vi.mocked(ws.send).mock.calls[0][0] as CoreSessionRunReq
    expect(call.space_id).toBe('sp-hr')
    expect(call.cwd).toBe('/srv/alpha')
    wrapper.unmount()

    // Selecting a Space with default cwd while cwd input is blank fills cwd automatically.
    vi.mocked(ws.send).mockClear()
    const wrapper2 = mount(NewCoreSessionModal)
    await nextTick()
    await wrapper2.get('[data-testid="core-space-select"]').setValue('sp-beta')
    await nextTick()
    await wrapper2.find('form').trigger('submit')
    const call2 = vi.mocked(ws.send).mock.calls[0][0] as CoreSessionRunReq
    expect(call2.space_id).toBe('sp-beta')
    expect(call2.cwd).toBe('/srv/beta')
    wrapper2.unmount()
  })
})
