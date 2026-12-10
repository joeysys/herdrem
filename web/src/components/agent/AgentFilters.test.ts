import { beforeEach, describe, expect, it, vi } from 'vitest'
import { mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import AgentFilters from './AgentFilters.vue'
import { useAgentsStore, useConnectionStore } from '../../stores/connection'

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
  localStorage.clear()
})

describe('AgentFilters uncommitted stat button', () => {
  it('renders uncommitted in the 4th stat slot with focusable aria-disabled when unavailable', async () => {
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    conn.setHello('v1', ['agents'])
    agents.applyAgentsSnapshot([])

    const wrapper = mount(AgentFilters)
    const stats = wrapper.findAll('.stat')
    expect(stats).toHaveLength(4)

    const uncommittedBtn = stats[3]
    expect(uncommittedBtn.find('.l').text()).toBe('uncommitted')
    expect(uncommittedBtn.find('.n').text()).toBe('—')
    expect(uncommittedBtn.attributes('disabled')).toBeUndefined()
    expect(uncommittedBtn.attributes('aria-disabled')).toBe('true')
    expect(uncommittedBtn.attributes('aria-pressed')).toBe('false')
    expect(uncommittedBtn.attributes('aria-describedby')).toBe('uncommitted-filter-desc')
    expect(wrapper.find('#uncommitted-filter-desc').exists()).toBe(true)

    await uncommittedBtn.trigger('click')
    expect(agents.statusFilter.has('uncommitted')).toBe(false)
    expect(wrapper.find('.uncommitted-hint').exists()).toBe(true)
  })

  it('toggles uncommitted when ready and stays clearable if it later degrades to —', async () => {
    const conn = useConnectionStore()
    const agents = useAgentsStore()
    conn.setHello('v1', ['agents', 'workspace-git-summary'])
    agents.applyAgentsSnapshot(
      [{ pane_id: 'p1', host: 'local', workspace_id: 'ws1', status: 'idle' }],
      {
        rev: 1,
        hosts: [
          { host: 'local', coverage: 'ready' },
          { host: 'build', coverage: 'unknown' },
        ],
        workspaces: [{ host: 'local', workspace_id: 'ws1', state: 'dirty' }],
      },
    )

    const wrapper = mount(AgentFilters)
    const btn = wrapper.findAll('.stat')[3]
    expect(btn.find('.n').text()).toBe('1+')
    expect(btn.attributes('aria-disabled')).toBeUndefined()

    await btn.trigger('click')
    expect(agents.statusFilter.has('uncommitted')).toBe(true)
    expect(btn.attributes('aria-pressed')).toBe('true')

    // Last dirty hit degrades to unknown => count shows —, but selected button stays clearable
    agents.applyAgentsSnapshot(
      [{ pane_id: 'p1', host: 'local', workspace_id: 'ws1', status: 'idle' }],
      {
        rev: 2,
        hosts: [
          { host: 'local', coverage: 'ready' },
          { host: 'build', coverage: 'unknown' },
        ],
        workspaces: [{ host: 'local', workspace_id: 'ws1', state: 'unknown' }],
      },
    )
    await wrapper.vm.$nextTick()

    expect(btn.find('.n').text()).toBe('—')
    expect(btn.attributes('aria-pressed')).toBe('true')
    expect(btn.attributes('aria-disabled')).toBeUndefined()

    await btn.trigger('click')
    expect(agents.statusFilter.has('uncommitted')).toBe(false)
    expect(btn.attributes('aria-pressed')).toBe('false')
    expect(btn.attributes('aria-disabled')).toBe('true')
  })
})
