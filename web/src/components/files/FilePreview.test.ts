import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { nextTick } from 'vue'
import FilePreview from './FilePreview.vue'
import { useFilesStore } from '../../stores/files'
import { useConnectionStore } from '../../stores/connection'
import { useCoreSessionsStore } from '../../stores/coreSessions'
import { useTerminalStore } from '../../stores/terminal'
import { usePreviewWidth } from '../../composables/usePreviewWidth'
import type { CoreSession } from '../../api/types'

vi.mock('../../api/ws', () => ({ ws: { send: vi.fn(() => true) } }))

describe('FilePreview copy button', () => {
  const originalClipboard = navigator.clipboard

  beforeEach(() => {
    vi.useFakeTimers()
    setActivePinia(createPinia())
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
    Object.defineProperty(navigator, 'clipboard', {
      value: originalClipboard,
      configurable: true,
      writable: true,
    })
  })

  it('renders copy button for text files and copies content via clipboard API', async () => {
    const files = useFilesStore()
    files.openPath('/workspace/hello.ts', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/hello.ts',
      content: 'console.log("hello world");',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 27,
    })

    const writeTextMock = vi.fn().mockResolvedValue(undefined)
    Object.defineProperty(navigator, 'clipboard', {
      value: { writeText: writeTextMock },
      configurable: true,
      writable: true,
    })

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })

    const copyBtn = wrapper.find('.copy-btn')
    expect(copyBtn.exists()).toBe(true)
    expect(copyBtn.text().trim()).toBe('')
    expect(copyBtn.find('svg').exists()).toBe(true)
    expect(copyBtn.attributes('title')).toBe('Copy file content')

    await copyBtn.trigger('click')
    await nextTick()

    expect(writeTextMock).toHaveBeenCalledWith('console.log("hello world");')
    expect(wrapper.find('.copy-btn').text().trim()).toBe('')
    expect(wrapper.find('.copy-btn').classes()).toContain('copied')
    expect(wrapper.find('.copy-btn').attributes('title')).toBe('Copied to clipboard')

    // After 2s timeout, it reverts to idle
    vi.advanceTimersByTime(2000)
    await nextTick()
    expect(wrapper.find('.copy-btn').text().trim()).toBe('')
    expect(wrapper.find('.copy-btn').attributes('title')).toBe('Copy file content')
    expect(wrapper.find('.copy-btn').classes()).not.toContain('copied')

    wrapper.unmount()
  })

  it('does not render copy button for binary image files', async () => {
    const files = useFilesStore()
    files.openPath('/workspace/photo.png', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/photo.png',
      content: 'base64data...',
      encoding: 'base64',
      mime_type: 'image/png',
      is_text: false,
      is_image: true,
      size: 100,
    })

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })

    expect(wrapper.find('.copy-btn').exists()).toBe(false)
    wrapper.unmount()
  })

  it('renders copy button for SVG files', async () => {
    const files = useFilesStore()
    files.openPath('/workspace/icon.svg', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/icon.svg',
      content: '<svg><circle r="10"/></svg>',
      encoding: 'utf-8',
      mime_type: 'image/svg+xml',
      is_text: true,
      is_image: true,
      size: 30,
    })

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })

    expect(wrapper.find('.copy-btn').exists()).toBe(true)
    wrapper.unmount()
  })

  it('disables copy button when preview has an error', async () => {
    const files = useFilesStore()
    files.openPath('/workspace/missing.txt', '/workspace', 'local', null)
    files.setPreviewError()

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })

    const copyBtn = wrapper.find('.copy-btn')
    expect(copyBtn.exists()).toBe(true)
    expect(copyBtn.attributes('disabled')).toBeDefined()
    expect(copyBtn.attributes('title')).toBe('File content unavailable')

    wrapper.unmount()
  })

  it('disables copy button while content is loading', () => {
    const files = useFilesStore()
    files.openPath('/workspace/loading.txt', '/workspace', 'local', null)

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })

    const copyBtn = wrapper.find('.copy-btn')
    expect(copyBtn.attributes('disabled')).toBeDefined()
    expect(copyBtn.attributes('title')).toBe('Reading file content')
    wrapper.unmount()
  })

  it('disables copy button for truncated content', () => {
    const files = useFilesStore()
    files.openPath('/workspace/large.log', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/large.log',
      content: 'partial',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      truncated: true,
      size: 1024 * 1024,
    })

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })

    const copyBtn = wrapper.find('.copy-btn')
    expect(copyBtn.attributes('disabled')).toBeDefined()
    expect(copyBtn.attributes('title')).toBe('File content truncated')
    wrapper.unmount()
  })

  it('falls back to document.execCommand when clipboard API is unavailable', async () => {
    const files = useFilesStore()
    files.openPath('/workspace/doc.md', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/doc.md',
      content: '# Title',
      encoding: 'utf-8',
      mime_type: 'text/markdown',
      is_text: true,
      is_image: false,
      size: 7,
    })

    // Simulate context where navigator.clipboard is undefined
    Object.defineProperty(navigator, 'clipboard', {
      value: undefined,
      configurable: true,
      writable: true,
    })

    const execCommandMock = vi.fn().mockReturnValue(true)
    document.execCommand = execCommandMock

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })

    const copyBtn = wrapper.find('.copy-btn')
    await copyBtn.trigger('click')
    await nextTick()

    expect(execCommandMock).toHaveBeenCalledWith('copy')
    expect(wrapper.find('.copy-btn').text().trim()).toBe('')
    expect(wrapper.find('.copy-btn').classes()).toContain('copied')

    wrapper.unmount()
  })

  it('shows error state when copy fails', async () => {
    const files = useFilesStore()
    files.openPath('/workspace/doc.txt', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/doc.txt',
      content: 'hello',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 5,
    })

    Object.defineProperty(navigator, 'clipboard', {
      value: {
        writeText: vi.fn().mockRejectedValue(new Error('Permission denied')),
      },
      configurable: true,
      writable: true,
    })
    document.execCommand = vi.fn().mockReturnValue(false)

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })

    const copyBtn = wrapper.find('.copy-btn')
    await copyBtn.trigger('click')
    await nextTick()

    expect(wrapper.find('.copy-btn').text().trim()).toBe('')
    expect(wrapper.find('.copy-btn').classes()).toContain('error')
    expect(wrapper.find('.copy-btn').attributes('title')).toBe('Failed to copy')

    vi.advanceTimersByTime(2000)
    await nextTick()
    expect(wrapper.find('.copy-btn').text().trim()).toBe('')
    expect(wrapper.find('.copy-btn').attributes('title')).toBe('Copy file content')

    wrapper.unmount()
  })
})

describe('FilePreview line width setting', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  afterEach(() => {
    usePreviewWidth().setPreviewWidth('screen')
  })

  function mountWithCode() {
    const files = useFilesStore()
    files.openPath('/workspace/code.ts', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/code.ts',
      // the long line is the contract: at a fixed width it must wrap at Nch,
      // not stretch the column to the unwrapped line length
      content: 'const x = 1\nconst long = "' + 'a'.repeat(300) + '"\n',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 320,
    })
    return mount(FilePreview, { props: { directoryOpen: false } })
  }

  it('wraps at the screen edge by default, switches to a fixed char column, and can disable wrapping', async () => {
    const { previewWidth, setPreviewWidth } = usePreviewWidth()
    const wrapper = mountWithCode()
    const table = wrapper.find('.fp-code')

    expect(previewWidth.value).toBe('screen')
    expect(table.classes()).not.toContain('w-num')
    expect(table.classes()).not.toContain('w-none')

    // A numeric width pins the wrap boundary on an inner block inside each
    // code cell — in auto table layout a td's own width is only a floor, so
    // the constraint has to live on .lcw for a 300-char line to wrap at 120ch.
    setPreviewWidth('120')
    await nextTick()
    expect(table.classes()).toContain('w-num')
    const inners = wrapper.findAll('.fp-code .lc .lcw')
    expect(inners.length).toBe(3) // trailing newline → third (empty) line
    for (const inner of inners) {
      expect(inner.attributes('style')).toContain('width: 120ch')
    }

    // 'none' keeps one real line on one visual line — no width constraint
    setPreviewWidth('none')
    await nextTick()
    expect(table.classes()).toContain('w-none')
    expect(table.classes()).not.toContain('w-num')
    expect(wrapper.find('.fp-code .lc .lcw').attributes('style') ?? '').not.toContain('width')

    // back to the default screen-edge wrapping
    setPreviewWidth('screen')
    await nextTick()
    expect(table.classes()).not.toContain('w-num')
    expect(table.classes()).not.toContain('w-none')

    wrapper.unmount()
  })
})

describe('FilePreview HTML sandbox notice and tunnel preview', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    vi.spyOn(globalThis, 'fetch').mockImplementation(() =>
      Promise.resolve(new Response(null, { status: 204 }))
    )
  })

  it('displays sandbox tip, open-in-new-tab link, and tunnel preview button for HTML', async () => {
    const files = useFilesStore()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['tunnels', 'preview-run']
    const { ws } = await import('../../api/ws')
    files.openPath('/workspace/test.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/test.html',
      content: '<h1>Hello</h1><script>console.log("script");</script>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 53,
    })

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })
    await nextTick()

    // Sandbox tip should be visible in HTML preview mode
    const tip = wrapper.find('.fp-sandbox-tip')
    expect(tip.exists()).toBe(true)
    expect(tip.text()).toContain('sandboxed')
    expect(tip.text()).toContain('top-right corner')
    expect(tip.classes()).toContain('has-scripts')

    // Open in new tab — defaults to static sandbox (no scripts) until authorized.
    const newTabLink = tip.find('a[target="_blank"]')
    expect(newTabLink.exists()).toBe(true)
    expect(newTabLink.text()).toContain('Open in new tab')
    expect(newTabLink.attributes('href')).not.toContain('run=1')
    expect(newTabLink.attributes('title')).toContain('still sandboxed')
    expect(tip.get('button[aria-label="Run scripts"]').text()).toContain('Run scripts')

    // ▶ switches the iframe sandbox to allow-scripts and authorizes script execution,
    // which also updates the new tab link to the authorized run URL.
    const runBtn = wrapper.find('button[aria-label="Run scripts"]')
    expect(runBtn.exists()).toBe(true)
    expect(wrapper.find('iframe').attributes('sandbox')).toBe('')
    await runBtn.trigger('click')
    const runFrame = wrapper.find('iframe')
    expect(runFrame.attributes('sandbox')).toBe('allow-scripts')
    expect(runFrame.attributes('src')).toContain('/preview/')
    expect(runFrame.attributes('src')).toContain('run=1') // server relaxes CSP for any load carrying run=1, iframe or new tab
    expect(newTabLink.attributes('href')).toContain('run=1')
    expect(newTabLink.attributes('title')).toContain('isolated origin')
    await runBtn.trigger('click')
    expect(wrapper.find('iframe').attributes('sandbox')).toBe('')
    expect(newTabLink.attributes('href')).not.toContain('run=1')

    // Tunnel preview button
    const tunnelBtn = tip.find('.fp-tip-tunnel-btn, .fp-tip-btn.primary')
    expect(tunnelBtn.exists()).toBe(true)
    expect(tunnelBtn.text()).toContain('Public tunnel preview')

    // Trigger tunnel creation
    await tunnelBtn.trigger('click')
    expect(ws.send).toHaveBeenCalledWith(
      expect.objectContaining({
        type: 'tunnel_create',
        file_path: '/workspace/test.html',
        auth_mode: 'token_gate',
      })
    )

    await wrapper.get('[aria-label="Dismiss preview notice"]').trigger('click')
    expect(wrapper.find('.fp-sandbox-tip').exists()).toBe(false)

    wrapper.unmount()
  })

  it('resets run mode when switching to another file', async () => {
    const files = useFilesStore()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run']
    files.openPath('/workspace/one.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/one.html',
      content: '<script>console.log("a");</script>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 30,
    })
    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })
    await nextTick()
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    expect(wrapper.find('iframe').attributes('sandbox')).toBe('allow-scripts')

    // Switching files must not inherit run mode — script execution is a
    // per-document choice, so the next HTML loads fully sandboxed again.
    files.openPath('/workspace/two.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/two.html',
      content: '<script>console.log("b");</script>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 30,
    })
    await nextTick()
    await nextTick() // watch is async (capability mint)
    const frame = wrapper.find('iframe')
    expect(frame.attributes('sandbox')).toBe('')
    expect(frame.attributes('src')).not.toContain('run=1')
    wrapper.unmount()
  })

  it('ignores a preview capability that arrives after switching files', async () => {
    const files = useFilesStore()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run']
    // Hold each /preview-auth response so the test decides the arrival order.
    const pending: Array<(cap: string) => void> = []
    vi.mocked(globalThis.fetch).mockImplementation(
      () =>
        new Promise<Response>((resolve) => {
          pending.push((cap) =>
            resolve(new Response(JSON.stringify({ capability: cap, run_capability: `run-${cap}` }), { status: 200 })),
          )
        }),
    )
    const html = (path: string) => ({
      type: 'file_content' as const,
      path,
      content: '<script>1</script>',
      encoding: 'utf-8' as const,
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 18,
    })
    files.openPath('/proj/index.html', '/proj', 'local', null)
    files.setContent(html('/proj/index.html'))
    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })
    await nextTick()
    files.openPath('/proj/admin/page.html', '/proj/admin', 'local', null)
    files.setContent(html('/proj/admin/page.html'))
    await nextTick()
    expect(pending).toHaveLength(2)

    // The newer file's mint answers first, then the stale wider-dir mint.
    pending[1]('cap-admin')
    await flushPromises()
    pending[0]('cap-proj')
    await flushPromises()

    const src = wrapper.find('iframe').attributes('src')
    expect(src).toContain('/preview/cap-admin/')
    expect(src).not.toContain('cap-proj')
    expect(wrapper.find('a[target="_blank"]').attributes('href')).toContain('/preview/cap-admin/')
    expect(wrapper.find('a[target="_blank"]').attributes('href')).not.toContain('cap-proj')
    // After authorization, newTabUrl reflects the current file's run capability
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    expect(wrapper.find('a[target="_blank"]').attributes('href')).toContain('/preview/run-cap-admin/')
    wrapper.unmount()
  })

  it('hides run affordances when the relay lacks the preview-run feature', async () => {
    const files = useFilesStore()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['tunnels'] // no preview-run (old relay)
    files.openPath('/workspace/legacy.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/legacy.html',
      content: '<script>console.log("x");</script>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 30,
    })
    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })
    await nextTick()
    await nextTick()

    // ▶ stays hidden — clicking it on an old relay would look enabled but
    // the response CSP would still block scripts.
    expect(wrapper.find('button[aria-label="Run scripts"]').exists()).toBe(false)
    // The new-tab link falls back to the sandboxed static URL.
    const link = wrapper.find('a[target="_blank"]')
    expect(link.exists()).toBe(true)
    expect(link.attributes('href')).not.toContain('run=1')
    expect(link.attributes('title')).toContain('sandboxed')
    wrapper.unmount()
  })

  it('does not render sandboxed/js warning when HTML contains no scripts', async () => {
    const files = useFilesStore()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['tunnels', 'preview-run']

    files.openPath('/workspace/static.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/static.html',
      content: '<h1>Pure HTML</h1><p>No scripts here.</p>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 41,
    })

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })
    await nextTick()

    const tip = wrapper.find('.fp-sandbox-tip')
    expect(tip.exists()).toBe(true)
    expect(tip.classes()).not.toContain('has-scripts')
    expect(wrapper.find('.fp-tip-msg').exists()).toBe(false)
    expect(tip.text()).not.toContain('sandboxed')
    expect(tip.text()).not.toContain('JavaScript')

    // Actions are still accessible
    expect(tip.find('a[target="_blank"]').exists()).toBe(true)
    expect(tip.find('.fp-tip-btn.primary').exists()).toBe(true)

    wrapper.unmount()
  })

  it('renders active tunnel actions when tunnel is established', async () => {
    const files = useFilesStore()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    const { useTunnelsStore } = await import('../../stores/tunnels')
    const tunnels = useTunnelsStore()
    conn.features = ['tunnels', 'preview-run']

    files.openPath('/workspace/flow.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/flow.html',
      content: '<h1>Flow</h1>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 13,
    })

    tunnels.setTunnels([
      {
        id: 'tun-file-flow',
        file_path: '/workspace/flow.html',
        host: 'local',
        public_url: 'https://test-flow.trycloudflare.com',
        status: 'active',
        auth_mode: 'token_gate',
        token: 'secret123',
        created_at: Date.now(),
      },
    ])

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })
    await nextTick()

    const tip = wrapper.find('.fp-sandbox-tip')
    expect(tip.exists()).toBe(true)
    expect(tip.text()).toContain('Public URL ready')

    const publicLink = tip.find('a[href*="test-flow.trycloudflare.com"]')
    expect(publicLink.exists()).toBe(true)
    expect(publicLink.attributes('href')).toBe('https://test-flow.trycloudflare.com?token=secret123')

    wrapper.unmount()
  })

  it('handles tunnel create error and allows dismiss / retry', async () => {
    const files = useFilesStore()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    const { useTunnelsStore } = await import('../../stores/tunnels')
    const tunnels = useTunnelsStore()
    conn.features = ['tunnels', 'preview-run']

    files.openPath('/workspace/error.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/error.html',
      content: '<h1>Error</h1><script>console.log(1)</script>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 44,
    })

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })
    await nextTick()

    const startBtn = wrapper.find('.fp-tip-btn.primary')
    await startBtn.trigger('click')
    await nextTick()
    expect(wrapper.text()).toContain('Starting…')

    // Simulate backend rejection
    tunnels.handleCreateError('file not found or outside sandbox roots')
    await nextTick()

    expect(wrapper.text()).not.toContain('Starting…')
    expect(wrapper.text()).toContain('Failed to start: file not found or outside sandbox roots')
    expect(wrapper.find('button.danger').text()).toBe('Dismiss')

    // Dismiss the error
    await wrapper.find('button.danger').trigger('click')
    await nextTick()

    expect(wrapper.text()).not.toContain('Failed to start')
    expect(wrapper.find('.fp-tip-btn.primary').text()).toContain('Public tunnel preview')

    wrapper.unmount()
  })

  it('reports an unsent create immediately instead of waiting out the spinner', async () => {
    const { ws } = await import('../../api/ws')
    vi.mocked(ws.send).mockReturnValue(false)
    const files = useFilesStore()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['tunnels', 'preview-run']

    files.openPath('/workspace/offline.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/offline.html',
      content: '<h1>Offline</h1>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 15,
    })

    const wrapper = mount(FilePreview, {
      props: { directoryOpen: false },
    })
    await nextTick()

    await wrapper.find('.fp-tip-btn.primary').trigger('click')
    await nextTick()

    expect(wrapper.text()).not.toContain('Starting…')
    expect(wrapper.text()).toContain('not connected')
    wrapper.unmount()
    vi.mocked(ws.send).mockReturnValue(true)
  })
})

describe('FilePreview header on a phone', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('uses a T for markdown source and keeps search as a stroke icon', () => {
    const files = useFilesStore()
    files.openPath('/workspace/readme.md', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/readme.md',
      content: '# hi',
      encoding: 'utf-8',
      mime_type: 'text/markdown',
      is_text: true,
      is_image: false,
      size: 4,
    })
    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })

    const mode = wrapper.get('.fp-btn.mode')
    expect(mode.text()).toBe('T')
    expect(mode.attributes('aria-label')).toBe('Show source')

    const search = wrapper.get('button[aria-label="Search file"]')
    expect(search.text()).not.toContain('⌕')
    expect(search.find('svg').exists()).toBe(true)

    wrapper.unmount()
  })

  it('tucks fill and directory into the more menu', async () => {
    const files = useFilesStore()
    files.openPath('/workspace/a.ts', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/a.ts',
      content: 'const a = 1\n',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 12,
    })
    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })

    expect(wrapper.find('.fp-menu').exists()).toBe(false)
    await wrapper.get('[aria-label="More actions"]').trigger('click')
    const menu = wrapper.get('.fp-menu')
    expect(menu.text()).toContain('Fill path')
    expect(menu.text()).toContain('Copy')
    expect(menu.text()).toContain('Search')
    expect(menu.text()).toContain('Directory')

    await menu.get('[aria-label="Show file browser"]').trigger('click')
    expect(wrapper.emitted('toggleDirectory')?.[0]).toEqual([{ path: '/workspace', root: '/workspace', host: 'local' }])
    expect(wrapper.find('.fp-menu').exists()).toBe(false)

    wrapper.unmount()
  })
})

describe('HTML viewport widths', () => {
  const originalWidth = window.innerWidth
  function setWidth(width: number) {
    Object.defineProperty(window, 'innerWidth', { configurable: true, value: width })
  }
  function mountHtml() {
    setActivePinia(createPinia())
    const files = useFilesStore()
    files.openPath('/workspace/test.html', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/test.html',
      content: '<h1>Hello</h1>',
      encoding: 'utf-8',
      mime_type: 'text/html',
      is_text: true,
      is_image: false,
      size: 14,
    })
    return mount(FilePreview, { props: { directoryOpen: false } })
  }
  afterEach(() => setWidth(originalWidth))

  it('hides the width switch on a phone and keeps the preview full', async () => {
    setWidth(390)
    const w = mountHtml()
    await nextTick()
    expect(w.find('[title="Mobile Viewport (375px)"]').exists()).toBe(false)
    expect(w.find('[title="Tablet Viewport (768px)"]').exists()).toBe(false)
    expect(w.find('[title="Full Viewport (100%)"]').exists()).toBe(false)
    expect(w.get('iframe').attributes('style')).toContain('100%')
    w.unmount()
  })

  it('offers mobile and full on a tablet', async () => {
    setWidth(800)
    const w = mountHtml()
    await nextTick()
    expect(w.find('[title="Mobile Viewport (375px)"]').exists()).toBe(true)
    expect(w.find('[title="Tablet Viewport (768px)"]').exists()).toBe(false)
    expect(w.find('[title="Full Viewport (100%)"]').exists()).toBe(true)
    w.unmount()
  })

  it('offers mobile, tablet, and full on a desktop', async () => {
    setWidth(1200)
    const w = mountHtml()
    await nextTick()
    expect(w.find('[title="Mobile Viewport (375px)"]').exists()).toBe(true)
    expect(w.find('[title="Tablet Viewport (768px)"]').exists()).toBe(true)
    expect(w.find('[title="Full Viewport (100%)"]').exists()).toBe(true)
    w.unmount()
  })
})

describe('FilePreview open-in-new-tab mode', () => {
  const htmlContent = (path: string) => ({
    type: 'file_content' as const,
    path,
    content: '<script>console.log("x");</script>',
    encoding: 'utf-8' as const,
    mime_type: 'text/html',
    is_text: true,
    is_image: false,
    size: 30,
  })

  const openFile = async (host = 'local', path = '/workspace/site/index.html') => {
    const files = useFilesStore()
    files.openPath(path, '/workspace/site', host, null)
    files.setContent(htmlContent(path))
    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })
    await flushPromises() // watch is async: fetch + resp.json() + reactive assignment
    return wrapper
  }

  beforeEach(() => {
    setActivePinia(createPinia())
    vi.spyOn(globalThis, 'fetch').mockImplementation(() =>
      Promise.resolve(new Response(null, { status: 204 }))
    )
  })

  it('links /preview-open/ for a local file with a dir-scoped capability after authorization', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['tunnels', 'preview-run', 'preview-open']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: 'cap-x', run_capability: 'run-x' }), { status: 200 }),
      ),
    )
    const wrapper = await openFile()
    const link = wrapper.find('a[target="_blank"]')
    expect(link.exists()).toBe(true)
    // Default: static sandbox without scripts
    expect(link.attributes('href')).not.toContain('/preview-open/')
    expect(link.attributes('href')).not.toContain('run=1')
    expect(link.attributes('title')).toContain('sandboxed')

    // Authorize script execution via Run scripts
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    expect(link.attributes('href')).toContain('/preview-open/run-x/')
    expect(link.attributes('href')).not.toContain('run=1')
    expect(link.attributes('title')).toContain('isolated origin')
    wrapper.unmount()
  })

  it('links /preview-open/ on a tokenless relay (no capability segment) after authorization', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    const wrapper = await openFile()
    const link = wrapper.find('a[target="_blank"]')
    // Authorize script execution
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    expect(link.attributes('href')).toContain('/preview-open/')
    expect(link.attributes('href')).not.toContain('run=1')
    wrapper.unmount()
  })

  it('falls back to run=1 when the relay lacks preview-open after authorization', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run']
    const wrapper = await openFile()
    const link = wrapper.find('a[target="_blank"]')
    // Authorize script execution
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    expect(link.attributes('href')).toContain('run=1')
    expect(link.attributes('href')).not.toContain('/preview-open/')
    wrapper.unmount()
  })

  it('falls back to run=1 for a remote host even with preview-open after authorization', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: 'cap-r', run_capability: 'run-r' }), { status: 200 }),
      ),
    )
    const wrapper = await openFile('otherhost')
    const link = wrapper.find('a[target="_blank"]')
    // Authorize script execution
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    expect(link.attributes('href')).toContain('run=1')
    expect(link.attributes('href')).not.toContain('/preview-open/')
    wrapper.unmount()
  })

  it('falls back to run=1 with only a host-scoped legacy capability after authorization', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(new Response(JSON.stringify({ capability: 'cap-x' }), { status: 200 })),
    )
    const wrapper = await openFile()
    const link = wrapper.find('a[target="_blank"]')
    // Authorize script execution
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    expect(link.attributes('href')).toContain('run=1')
    expect(link.attributes('href')).not.toContain('/preview-open/')
    wrapper.unmount()
  })
})

describe('FilePreview capability freshness and authorization lifecycle', () => {
  const htmlContent = (path: string, content = '<script>console.log("x");</script>') => ({
    type: 'file_content' as const,
    path,
    content,
    encoding: 'utf-8' as const,
    mime_type: 'text/html',
    is_text: true,
    is_image: false,
    size: 30,
  })

  const openFile = async (content?: string, path = '/workspace/site/index.html', host = 'local') => {
    const files = useFilesStore()
    files.openPath(path, '/workspace/site', host, null)
    files.setContent(htmlContent(path, content))
    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })
    await flushPromises()
    return wrapper
  }

  const authCalls = () =>
    vi.mocked(globalThis.fetch).mock.calls.filter(([u]) => String(u).includes('/preview-auth')).length

  beforeEach(() => {
    setActivePinia(createPinia())
    vi.spyOn(globalThis, 'fetch').mockImplementation(() =>
      Promise.resolve(new Response(null, { status: 204 }))
    )
  })

  afterEach(() => {
    vi.useRealTimers()
  })

  it('re-mints the capability at use time once it nears expiry', async () => {
    vi.useFakeTimers()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    let n = 0
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: `cap-${++n}`, run_capability: `run-${n}` }), { status: 200 }),
      ),
    )
    const wrapper = await openFile()
    expect(authCalls()).toBe(1)

    // 9 minutes later the open-time capability is near its 10-minute TTL:
    // authorizing re-mints instead of linking a dead URL.
    vi.setSystemTime(Date.now() + 9 * 60_000)
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    await flushPromises()
    expect(authCalls()).toBe(2)
    expect(wrapper.find('a[target="_blank"]').attributes('href')).toContain('/preview-open/run-2/')
    wrapper.unmount()
  })

  it('steers a placeholder tab to a freshly minted URL when the capability is near expiry', async () => {
    vi.useFakeTimers()
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: 'cap-x', run_capability: 'run-x' }), { status: 200 }),
      ),
    )
    const fakeWin = { location: { href: '' }, close: vi.fn(), opener: null as unknown }
    const openSpy = vi.spyOn(window, 'open').mockReturnValue(fakeWin as unknown as Window)
    const wrapper = await openFile()

    vi.setSystemTime(Date.now() + 9 * 60_000)
    await wrapper.find('a[target="_blank"]').trigger('click')
    // The placeholder opens inside the gesture; the await-ed mint then steers it.
    expect(openSpy).toHaveBeenCalledWith('about:blank', '_blank')
    await flushPromises()
    // Without ▶ authorization the destination stays the static sandbox —
    // but carrying a freshly minted capability, not the expired open-time one.
    expect(authCalls()).toBe(2)
    expect(fakeWin.location.href).toContain('/preview/cap-x/')
    expect(fakeWin.location.href).not.toContain('run=1')
    wrapper.unmount()
  })

  it('lets the anchor navigate natively while the capability is fresh', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    const openSpy = vi.spyOn(window, 'open').mockImplementation(() => null)
    const wrapper = await openFile()
    await wrapper.find('a[target="_blank"]').trigger('click')
    await flushPromises()
    expect(openSpy).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('drops authorization when the file content changes and on Reload', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: 'cap-x', run_capability: 'run-x' }), { status: 200 }),
      ),
    )
    const path = '/workspace/site/index.html'
    const wrapper = await openFile(undefined, path)
    const files = useFilesStore()
    const link = wrapper.find('a[target="_blank"]')

    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    await flushPromises()
    expect(link.attributes('href')).toContain('/preview-open/')

    // An agent rewriting the file pushes new file_content — the user has not
    // seen this content, so the authorization must not carry over.
    files.setContent(htmlContent(path, '<script>fetch("https://evil.example/x")</script>'))
    await flushPromises()
    expect(link.attributes('href')).not.toContain('/preview-open/')

    // Re-authorize, then Reload: disk content may differ from what was seen.
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    await flushPromises()
    expect(link.attributes('href')).toContain('/preview-open/')
    await wrapper.find('button[aria-label="Reload Preview"]').trigger('click')
    await flushPromises()
    expect(link.attributes('href')).not.toContain('/preview-open/')
    wrapper.unmount()
  })

  it('offers "Load remote resources" for script-less pages with CDN references', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: 'cap-x', run_capability: 'run-x' }), { status: 200 }),
      ),
    )
    const wrapper = await openFile(
      '<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/bootstrap@5/x.css"><h1>report</h1><img src="https://example.com/chart.png">',
    )
    // No scripts → no "Run scripts"; remote resources get their own affordance.
    expect(wrapper.find('button[aria-label="Run scripts"]').exists()).toBe(false)
    const runBtn = wrapper.find('button[aria-label="Load remote resources"]')
    expect(runBtn.exists()).toBe(true)
    // The remote-resources tier is disclosed before authorizing, not after.
    expect(runBtn.attributes('title')).toContain('remote resources')
    await runBtn.trigger('click')
    await flushPromises()
    expect(wrapper.find('a[target="_blank"]').attributes('href')).toContain('/preview-open/run-x/')
    // In-app iframe gets the open tier too — run mode's CSP could never
    // render this page's remote CSS/images anyway.
    expect(wrapper.find('iframe').attributes('src')).toContain('/preview-open/run-x/')
    wrapper.unmount()
  })

  it('keeps script-only pages on the run tier inside the authorized iframe', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: 'cap-x', run_capability: 'run-x' }), { status: 200 }),
      ),
    )
    const wrapper = await openFile()
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    await flushPromises()
    const iframe = wrapper.find('iframe')
    expect(iframe.attributes('src')).toContain('run=1')
    expect(iframe.attributes('src')).not.toContain('/preview-open/')
    expect(new URL(iframe.attributes('src')!).pathname).not.toContain('//')
    const newTabHref = wrapper.find('a[target="_blank"]').attributes('href')!
    expect(newTabHref).toContain('/preview-open/run-x/')
    expect(new URL(newTabHref).pathname).not.toContain('//')
    wrapper.unmount()
  })

  it('routes unauthorized new tabs to /preview-tab when supported and updates hints after Run scripts', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open', 'preview-tab']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: 'cap-x', run_capability: 'run-x' }), { status: 200 }),
      ),
    )

    // 1. Scripted HTML before Run scripts → /preview-tab with clear "(no JS)" label & banner hint
    const wrapper = await openFile()
    const tip = wrapper.find('.fp-sandbox-tip')
    expect(tip.text()).toContain('including "Open in new tab"')
    expect(tip.text()).toContain('enable scripts inside the new tab')
    const link = tip.find('a[target="_blank"]')
    expect(link.text()).toContain('Open in new tab (no JS)')
    const tabUrl = new URL(link.attributes('href')!)
    expect(tabUrl.pathname).toBe('/preview-tab')
    expect(tabUrl.searchParams.get('host')).toBe('local')
    expect(tabUrl.searchParams.get('path')).toBe('/workspace/site/index.html')
    expect(tabUrl.searchParams.get('mode')).toBeNull()

    // After clicking Run scripts → live enabled notice + direct /preview-open/ link
    await wrapper.find('button[aria-label="Run scripts"]').trigger('click')
    await flushPromises()
    expect(tip.text()).toContain('Scripts are enabled on an isolated origin')
    expect(link.text()).toContain('Open in new tab')
    expect(link.text()).not.toContain('no JS')
    expect(link.attributes('href')).toContain('/preview-open/run-x/')
    wrapper.unmount()

    // 2. Script-less HTML with remote resources → /preview-tab?mode=remote & "(sandboxed)" label
    const remoteWrap = await openFile('<link rel="stylesheet" href="https://cdn.example/a.css"><h1>hi</h1>')
    const remoteLink = remoteWrap.find('.fp-sandbox-tip a[target="_blank"]')
    expect(remoteLink.text()).toContain('Open in new tab (sandboxed)')
    const remoteUrl = new URL(remoteLink.attributes('href')!)
    expect(remoteUrl.pathname).toBe('/preview-tab')
    expect(remoteUrl.searchParams.get('mode')).toBe('remote')
    remoteWrap.unmount()

    // 3. Plain static HTML (no scripts, no remote resources) → direct /preview/ URL
    const plainWrap = await openFile('<h1>plain static</h1>')
    const plainLink = plainWrap.find('.fp-sandbox-tip a[target="_blank"]')
    expect(plainLink.text()).toContain('Open in new tab')
    expect(plainLink.text()).not.toContain('no JS')
    expect(plainLink.attributes('href')).toContain('/preview/cap-x/')
    expect(plainLink.attributes('href')).not.toContain('/preview-tab')
    plainWrap.unmount()
  })

  it('keeps a remote host scriptless page fully sandboxed with no authorize path', async () => {
    const conn = (await import('../../stores/connection')).useConnectionStore()
    conn.features = ['preview-run', 'preview-open', 'preview-tab']
    vi.mocked(globalThis.fetch).mockImplementation(() =>
      Promise.resolve(
        new Response(JSON.stringify({ capability: 'cap-r', run_capability: 'run-r' }), { status: 200 }),
      ),
    )

    // Script-less remote page with remote styles on a NON-local host: openUrl is
    // empty, so there is nothing to authorize — no Run/Load button, no
    // /preview-tab, and every URL stays on the static /preview/ sandbox.
    const wrapper = await openFile(
      '<link rel="stylesheet" href="https://cdn.example/a.css"><h1>hi</h1>',
      '/workspace/site/index.html',
      'otherhost',
    )
    expect(wrapper.find('button[aria-label="Load remote resources"]').exists()).toBe(false)
    const tip = wrapper.find('.fp-sandbox-tip')
    expect(tip.text()).toContain('Remote styles and images can only be enabled for local preview files.')
    const link = tip.find('a[target="_blank"]')
    expect(link.attributes('href')).toContain('/preview/')
    expect(link.attributes('href')).not.toContain('/preview-tab')
    expect(link.attributes('href')).not.toContain('preview-open')
    expect(link.attributes('href')).not.toContain('run=1')
    const frame = wrapper.find('iframe')
    expect(frame.attributes('src')).toContain('/preview/')
    expect(frame.attributes('src')).not.toContain('run=1')
    wrapper.unmount()
  })

  it('selects lines on click, extends with Shift+click, and clears when file changes', async () => {
    const files = useFilesStore()
    files.openPath('/workspace/sample.txt', '/workspace', 'local', null, 'pane-1')
    files.setContent({
      type: 'file_content',
      path: '/workspace/sample.txt',
      content: 'line1\nline2\nline3\nline4\nline5',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 30,
    })

    const wrapper = mount(FilePreview, { props: { directoryOpen: false }, attachTo: document.body })
    await flushPromises()

    const lineRows = wrapper.findAll('.fp-code tr')
    expect(lineRows).toHaveLength(5)

    // one roving tab stop; the td itself is not a keyboard target
    expect(wrapper.findAll('.lnb[tabindex="0"]')).toHaveLength(1)
    expect(lineRows[0].find('.ln').attributes('tabindex')).toBeUndefined()
    expect(lineRows[0].find('.ln').attributes('role')).toBeUndefined()

    await lineRows[1].find('.lnb').trigger('click')
    expect(lineRows[1].classes()).toContain('sel')
    expect(wrapper.findComponent({ name: 'LineCommentBar' }).exists()).toBe(true)
    // clicking a line also moves the roving tab stop to it
    expect(wrapper.findAll('.lnb[tabindex="0"]')).toHaveLength(1)
    expect(lineRows[1].find('.lnb').attributes('tabindex')).toBe('0')

    await lineRows[3].find('.lnb').trigger('click', { shiftKey: true })
    expect(lineRows[0].classes()).not.toContain('sel')
    expect(lineRows[1].classes()).toContain('sel')
    expect(lineRows[2].classes()).toContain('sel')
    expect(lineRows[3].classes()).toContain('sel')
    expect(lineRows[4].classes()).not.toContain('sel')

    // same-path re-read also resets: the content may differ, so the old
    // selection and roving tab stop must not survive it
    files.openPath('/workspace/sample.txt', '/workspace', 'local', null, 'pane-1')
    files.setContent({
      type: 'file_content',
      path: '/workspace/sample.txt',
      content: 'only\nthree\nlines',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 15,
    })
    await flushPromises()
    expect(wrapper.findComponent({ name: 'LineCommentBar' }).exists()).toBe(false)
    expect(wrapper.findAll('.lnb[tabindex="0"]')).toHaveLength(1)

    files.openPath('/workspace/other.txt', '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path: '/workspace/other.txt',
      content: 'other',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 5,
    })
    await flushPromises()
    expect(wrapper.findComponent({ name: 'LineCommentBar' }).exists()).toBe(false)
    wrapper.unmount()
  })
})

describe('FilePreview git blame', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    setActivePinia(createPinia())
  })

  afterEach(() => {
    vi.useRealTimers()
    vi.restoreAllMocks()
  })

  function loadTextFile(path = '/workspace/a.txt') {
    const files = useFilesStore()
    files.openPath(path, '/workspace', 'local', null)
    files.setContent({
      type: 'file_content',
      path,
      content: 'line one\nline two\n',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 17,
    })
  }

  it('is gated by the git-blame feature and sends no eager request', async () => {
    const { ws } = await import('../../api/ws')
    const send = vi.mocked(ws.send)
    loadTextFile()
    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })
    await flushPromises()

    // Without the feature there is no toggle and no request.
    expect(wrapper.find('button[aria-label="Git Blame"]').exists()).toBe(false)
    send.mockClear()
    useConnectionStore().setHello('t', ['git-blame'])
    await nextTick()
    expect(send.mock.calls.filter(c => c[0].type === 'git_blame')).toHaveLength(0)
    wrapper.unmount()
  })

  it('requests blame on toggle, renders HEAD text escaped, and drops stale results', async () => {
    const { ws } = await import('../../api/ws')
    const send = vi.mocked(ws.send)
    useConnectionStore().setHello('t', ['git-blame'])
    const files = useFilesStore()
    loadTextFile()
    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })
    await flushPromises()

    send.mockClear()
    const btn = wrapper.find('button.fp-icon[aria-label="Git Blame"]')
    expect(btn.exists()).toBe(true)
    await btn.trigger('click')

    const blameCalls = send.mock.calls.map(c => c[0]).filter(m => m.type === 'git_blame')
    expect(blameCalls).toHaveLength(1)
    expect(blameCalls[0].path).toBe('/workspace/a.txt')
    expect(blameCalls[0].host).toBe('local')
    const reqId = blameCalls[0].req_id
    expect(reqId).toBeTruthy()
    expect(files.blame?.loading).toBe(true)

    files.setBlameResult({
      type: 'git_blame_result',
      path: '/workspace/a.txt',
      content: 'abc1234 (Test 2024-01-01 1) <b>code</b>\n',
      req_id: reqId,
    })
    await nextTick()
    const pre = wrapper.find('.fp-blame-content')
    expect(pre.exists()).toBe(true)
    expect(pre.text()).toContain('<b>code</b>')
    expect(pre.find('b').exists()).toBe(false)
    // The file view stays mounted but hidden while blame is shown.
    expect(wrapper.find('.fp-blame').exists()).toBe(true)

    // Reopening the same file clears blame; a stale response is ignored and
    // no new request goes out until the user toggles again.
    loadTextFile()
    await nextTick()
    expect(files.blame).toBeNull()
    files.setBlameResult({
      type: 'git_blame_result',
      path: '/workspace/a.txt',
      content: 'stale\n',
      req_id: reqId,
    })
    await nextTick()
    expect(files.blame).toBeNull()
    send.mockClear()
    await nextTick()
    expect(send.mock.calls.filter(c => c[0].type === 'git_blame')).toHaveLength(0)

    // A request-level error surfaces in the blame view.
    const btn2 = wrapper.find('button.fp-icon[aria-label="Git Blame"]')
    await btn2.trigger('click')
    const reqId2 = send.mock.calls.map(c => c[0]).filter(m => m.type === 'git_blame')[0].req_id
    files.setBlameResult({ type: 'git_blame_result', path: '/workspace/a.txt', content: 'stale', req_id: reqId })
    expect(files.blame?.loading).toBe(true)
    files.setBlameError(reqId2, 'not a git repository')
    await nextTick()
    expect(wrapper.find('[role="alert"]').text()).toContain('not a git repository')
    await btn2.trigger('click')
    expect(wrapper.find('.fp-blame').exists()).toBe(false)
    wrapper.unmount()
  })

  it('exposes the mobile blame toggle as a checked menu item', async () => {
    useConnectionStore().setHello('t', ['git-blame'])
    loadTextFile()
    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })
    const more = wrapper.get('button[aria-label="More actions"]')
    await more.trigger('click')
    const selector = '[role="menuitemcheckbox"][aria-label="Git Blame"]'
    expect(wrapper.get(selector).attributes('aria-checked')).toBe('false')
    await wrapper.get(selector).trigger('click')
    await more.trigger('click')
    expect(wrapper.get(selector).attributes('aria-checked')).toBe('true')
    await wrapper.get(selector).trigger('click')
    wrapper.unmount()
  })
})

describe('FilePreview Core draft fill', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('fills the file path into the Core session draft for a core:* target', async () => {
    const files = useFilesStore()
    const core = useCoreSessionsStore()
    const session: CoreSession = {
      session_id: 'core:local:local:t1',
      source: 'core',
      instance_id: 'local',
      machine_id: 'local',
      native_address: 't1',
      cwd: '/srv/demo',
      terminal_state: 'live',
      agent_state: 'idle',
      turn: 1,
      created_ms: 1000,
      capabilities: { read: true, send: true, keys: true, files: true, git: false },
    }
    core.applySnapshot({
      type: 'core_sessions',
      sessions: [session],
      sources: [{ instance_id: 'local', health: 'ready' }],
    })
    files.openPath('/srv/demo/app.ts', '/srv/demo', 'local', null, 'core:local:local:t1')
    files.setContent({
      type: 'file_content',
      path: '/srv/demo/app.ts',
      content: 'x',
      encoding: 'utf-8',
      mime_type: 'text/plain',
      is_text: true,
      is_image: false,
      size: 1,
    })
    const fillSpy = vi.spyOn(useTerminalStore(), 'fillPath')

    const wrapper = mount(FilePreview, { props: { directoryOpen: false } })
    const fillBtn = wrapper.get('button[aria-label="Fill file path into terminal"]')
    await fillBtn.trigger('click')

    expect(core.getDraft('core:local:local:t1')).toBe('app.ts')
    expect(fillSpy).not.toHaveBeenCalled()
    wrapper.unmount()
  })
})
