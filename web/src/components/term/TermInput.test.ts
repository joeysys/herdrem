import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import TermInput from './TermInput.vue'
import { useTerminalStore } from '../../stores/terminal'
import { useConnectionStore } from '../../stores/connection'
import { useCmdHistoryStore } from '../../stores/cmdHistory'
import { safeStorage } from '../../utils/storage'
import { nextTick } from 'vue'
import { applyServerMessage, noteDisconnect, resetSendAck } from '../../stores/sendAck'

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

const pane = { pane_id: 'p1', status: 'idle', agent: 'codex' }
const blockedPane = {
  ...pane,
  status: 'blocked',
  options: ['y', 'n'],
  option_labels: ['approve', 'deny'],
}

import { resetKeyRowState } from '../../composables/useKeyRowConfig'

const setStandalone = (v: boolean) => (window as unknown as { __setStandalone: (v: boolean) => void }).__setStandalone(v)
const setCoarsePointer = (v: boolean) => (window as unknown as { __setCoarsePointer: (v: boolean) => void }).__setCoarsePointer(v)

beforeEach(() => {
  safeStorage.removeItem('herdrem_cmd_history')
  safeStorage.removeItem('herdrem_history_agents')
  safeStorage.removeItem('herdrem_key_row_agent')
  resetKeyRowState('agent')
  setActivePinia(createPinia())
})

afterEach(() => {
  setStandalone(false)
  setCoarsePointer(false)
  resetSendAck()
})

describe('TermInput', () => {
  it('disables fill when the input is empty', () => {
    const wrapper = mount(TermInput, { props: { pane } })
    const send = wrapper.get('button.send-btn')
    expect(send.attributes('disabled')).toBeDefined()
    expect(send.attributes('aria-label')).toBe('Fill command into terminal')
  })

  it('fills then sends on two-phase submit', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)

    const wrapper = mount(TermInput, { props: { pane } })
    await wrapper.get('textarea.cmd').setValue('echo hi')
    await wrapper.get('form.input-row').trigger('submit')
    expect(sendText).toHaveBeenCalledWith('echo hi', false)
    expect(wrapper.get('button.send-btn').attributes('aria-label')).toBe('Send command to pane')

    await wrapper.get('form.input-row').trigger('submit')
    expect(sendKey).toHaveBeenCalledWith('Enter')
  })

  it('wraps long text in a one-row textarea; Enter still fills, IME Enter does not', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    expect(box.attributes('rows')).toBe('1')

    await box.setValue('とてもながいヒント that must wrap instead of scrolling sideways')
    // confirming an IME candidate is a composition, not a line break
    const ime = new InputEvent('beforeinput', { inputType: 'insertCompositionText', data: 'ヒント', cancelable: true })
    box.element.dispatchEvent(ime)
    expect(ime.defaultPrevented).toBe(false)
    expect(sendText).not.toHaveBeenCalled()

    const enter = new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true })
    box.element.dispatchEvent(enter)
    expect(enter.defaultPrevented).toBe(true)
    expect(sendText).toHaveBeenCalledWith('とてもながいヒント that must wrap instead of scrolling sideways', false)
  })

  it('Shift+Enter adds a line when the relay can paste multi-line text; Enter still fills', async () => {
    useConnectionStore().setHello('t', ['send-text-paste'])
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    await box.setValue('line one')

    await box.trigger('keydown', { key: 'Enter', shiftKey: true })
    const newline = new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true })
    box.element.dispatchEvent(newline)
    expect(newline.defaultPrevented).toBe(false) // the textarea inserts it
    expect(sendText).not.toHaveBeenCalled()

    // a pasted line break stays too
    await box.setValue('line one\nline two')
    expect((box.element as HTMLTextAreaElement).value).toBe('line one\nline two')

    await box.trigger('keydown', { key: 'Enter' })
    const enter = new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true })
    box.element.dispatchEvent(enter)
    expect(enter.defaultPrevented).toBe(true)
    expect(sendText).toHaveBeenCalledWith('line one\nline two', false)
  })

  it('on mobile touch keyboards Return inserts a newline when multiline is supported and submit button sends', async () => {
    setCoarsePointer(true)
    useConnectionStore().setHello('t', ['send-text-paste'])
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    expect(box.attributes('enterkeyhint')).toBe('enter')

    await box.setValue('first line')
    const softReturn = new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true })
    box.element.dispatchEvent(softReturn)
    expect(softReturn.defaultPrevented).toBe(false)
    expect(sendText).not.toHaveBeenCalled()

    await box.setValue('first line\nsecond line')
    await wrapper.get('form.input-row').trigger('submit')
    expect(sendText).toHaveBeenCalledWith('first line\nsecond line', false)
  })

  it('without relay support Shift+Enter sends, as before', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    await box.setValue('only line')
    await box.trigger('keydown', { key: 'Enter', shiftKey: true })
    const ev = new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true })
    box.element.dispatchEvent(ev)
    expect(ev.defaultPrevented).toBe(true)
    expect(sendText).toHaveBeenCalledWith('only line', false)
  })

  it('drops line breaks from a paste, like the old single-line input', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    await box.setValue('first line\nsecond\r\nthird')
    expect((box.element as HTMLTextAreaElement).value).toBe('first linesecondthird')
    await wrapper.get('form.input-row').trigger('submit')
    expect(sendText).toHaveBeenCalledWith('first linesecondthird', false)
  })

  it('quick-sends on Ctrl+Enter', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)

    const wrapper = mount(TermInput, { props: { pane } })
    await wrapper.get('textarea.cmd').setValue('pwd')
    await wrapper.get('textarea.cmd').trigger('keydown', { key: 'Enter', ctrlKey: true })
    expect(sendText).toHaveBeenCalledWith('pwd', true)
  })

  it('does not submit a filled command after approving an already-blocked pane', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)
    const respond = vi.spyOn(term, 'respond').mockReturnValue(true)

    const wrapper = mount(TermInput, { props: { pane: blockedPane } })
    await wrapper.get('textarea.cmd').setValue('echo hi')
    await wrapper.get('form.input-row').trigger('submit')
    await wrapper.get('button.appr-btn').trigger('click')
    await wrapper.get('form.input-row').trigger('submit')

    expect(respond).toHaveBeenCalledWith('y', 0)
    expect(sendKey).not.toHaveBeenCalled()
    expect(sendText).toHaveBeenCalledTimes(1)
  })

  it('sends Enter key when pressing Enter in an empty disarmed input', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)
    const history = useCmdHistoryStore()

    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    expect(wrapper.get('button.send-btn').attributes('disabled')).toBeDefined()

    const enter = new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true })
    box.element.dispatchEvent(enter)
    expect(enter.defaultPrevented).toBe(true)
    expect(sendText).not.toHaveBeenCalled()
    expect(sendKey).toHaveBeenCalledTimes(1)
    expect(sendKey).toHaveBeenCalledWith('Enter')
    expect(history.entries).toEqual([])
  })

  it('fills, confirms, then sends bare Enter on subsequent Enter presses without duplicating history', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)
    const history = useCmdHistoryStore()

    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    await box.setValue('echo hi')

    // 1st Enter: fills text into terminal
    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    await nextTick()
    expect(sendText).toHaveBeenCalledTimes(1)
    expect(sendText).toHaveBeenCalledWith('echo hi', false)
    expect(sendKey).not.toHaveBeenCalled()

    // 2nd Enter: triggers armed send button action
    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    await nextTick()
    expect(sendKey).toHaveBeenCalledTimes(1)
    expect(sendKey).toHaveBeenLastCalledWith('Enter')
    expect(history.entries).toHaveLength(1)
    expect(history.entries[0].n).toBe(1)

    // 3rd Enter: input is empty and disarmed -> sends bare Enter without recording history again
    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    await nextTick()
    expect(sendKey).toHaveBeenCalledTimes(2)
    expect(sendKey).toHaveBeenLastCalledWith('Enter')
    expect(history.entries[0].n).toBe(1)
  })

  it('does not send Enter while a send receipt is in flight', async () => {
    useConnectionStore().setHello('t', ['send-ack'])
    const term = useTerminalStore()
    term.activePane = 'p1'
    vi.spyOn(term, 'sendText').mockReturnValue(true)
    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)

    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    await box.setValue('echo hi')
    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    await nextTick()

    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    expect(sendKey).not.toHaveBeenCalled()
  })

  it('sends Enter on empty password prompt when pressing Enter, ignoring key repeat after submit', async () => {
    useConnectionStore().setHello('t', ['secret-input', 'send-ack'])
    const term = useTerminalStore()
    term.activePane = 'p1'
    term.setContent('p1', 'Enter passphrase:\n')
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)

    const wrapper = mount(TermInput, { props: { pane } })
    const input = wrapper.get('input[type="password"]')
    await input.setValue('s3cret')
    await input.trigger('keydown', { key: 'Enter', repeat: false })
    const reqId = (sendText.mock.calls[0][2] as { requestId: string }).requestId
    applyServerMessage({ type: 'sent', request_id: reqId })
    await flushPromises()
    expect(sendKey).not.toHaveBeenCalled()

    // Held Enter repeat after submit completes must not send empty Enter
    const rep = new KeyboardEvent('keydown', { key: 'Enter', repeat: true, cancelable: true, bubbles: true })
    input.element.dispatchEvent(rep)
    expect(rep.defaultPrevented).toBe(true)
    expect(sendKey).not.toHaveBeenCalled()

    // Fresh press after release sends a single empty Enter
    await input.trigger('keydown', { key: 'Enter', repeat: false })
    expect(sendText).toHaveBeenCalledTimes(1)
    expect(sendKey).toHaveBeenCalledTimes(1)
    expect(sendKey).toHaveBeenCalledWith('Enter')
  })

  it('ignores held Enter auto-repeat across fill/confirm/empty while keeping Shift+Enter and soft-keyboard beforeinput', async () => {
    useConnectionStore().setHello('t', ['send-ack', 'send-text-paste'])
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)

    const wrapper = mount(TermInput, { props: { pane } })
    const box = wrapper.get('textarea.cmd')
    await box.setValue('echo hi')

    // 1st press fills; ack completes while Enter is still held
    await box.trigger('keydown', { key: 'Enter', repeat: false })
    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    const fillReq = (sendText.mock.calls[0][2] as { requestId: string }).requestId
    applyServerMessage({ type: 'sent', request_id: fillReq })
    await flushPromises()
    expect(sendKey).not.toHaveBeenCalled()

    // Auto-repeat while armed must not auto-confirm
    const rep1 = new KeyboardEvent('keydown', { key: 'Enter', repeat: true, cancelable: true, bubbles: true })
    box.element.dispatchEvent(rep1)
    expect(rep1.defaultPrevented).toBe(true)
    const repBi1 = new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true })
    box.element.dispatchEvent(repBi1)
    expect(repBi1.defaultPrevented).toBe(true)
    expect(sendKey).not.toHaveBeenCalled()

    // Release and press again to confirm armed send; ack clears armed state
    await box.trigger('keyup', { key: 'Enter' })
    await box.trigger('keydown', { key: 'Enter', repeat: false })
    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    const confirmReq = sendKey.mock.calls[0][1] as string
    applyServerMessage({ type: 'sent', request_id: confirmReq })
    await flushPromises()
    expect(sendKey).toHaveBeenCalledTimes(1)

    // Auto-repeat after confirm completes must not send empty Enter
    const rep2 = new KeyboardEvent('keydown', { key: 'Enter', repeat: true, cancelable: true, bubbles: true })
    box.element.dispatchEvent(rep2)
    expect(rep2.defaultPrevented).toBe(true)
    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    expect(sendKey).toHaveBeenCalledTimes(1)

    // After keyup, a soft-keyboard beforeinput-only Enter still sends once
    await box.trigger('keyup', { key: 'Enter' })
    box.element.dispatchEvent(new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true }))
    expect(sendKey).toHaveBeenCalledTimes(2)
    expect(sendKey).toHaveBeenLastCalledWith('Enter')

    // Held Shift+Enter still inserts newlines when multiline paste is supported
    const shiftRep = new KeyboardEvent('keydown', { key: 'Enter', shiftKey: true, repeat: true, cancelable: true, bubbles: true })
    box.element.dispatchEvent(shiftRep)
    expect(shiftRep.defaultPrevented).toBe(false)
    const shiftBi = new InputEvent('beforeinput', { inputType: 'insertLineBreak', cancelable: true })
    box.element.dispatchEvent(shiftBi)
    expect(shiftBi.defaultPrevented).toBe(false)
    expect(sendKey).toHaveBeenCalledTimes(2)
  })

  it('exposes keyboard-accessible special keys', () => {
    const wrapper = mount(TermInput, { props: { pane } })
    expect(wrapper.get('textarea.cmd').attributes('aria-label')).toBe('Command to send to pane')
    expect(wrapper.find('[aria-label="Enter"]').exists()).toBe(true)
    expect(wrapper.find('[aria-label="Ctrl modifier"]').exists()).toBe(true)
  })
})

describe('TermInput prompt history', () => {
  const hpane = { pane_id: 'p1', status: 'idle', agent: 'codex', project: 'demo' }

  function setup() {
    const term = useTerminalStore()
    term.activePane = 'p1'
    vi.spyOn(term, 'sendText').mockReturnValue(true)
    vi.spyOn(term, 'sendKey').mockReturnValue(true)
    return { term, history: useCmdHistoryStore() }
  }

  it('records a prompt when it is submitted, not when it is merely filled', async () => {
    const { history } = setup()
    const w = mount(TermInput, { props: { pane: hpane } })
    await w.get('textarea.cmd').setValue('write a test for the parser')
    await w.get('form.input-row').trigger('submit') // fill only
    expect(history.entries).toEqual([])
    await w.get('form.input-row').trigger('submit') // Enter
    expect(history.entries).toHaveLength(1)
    expect(history.entries[0]).toMatchObject({ c: 'write a test for the parser', k: 'ag', p: 'p1', a: 'codex' })
    expect(history.entries[0].w).toBeTruthy()
  })

  it('also records when the Enter key button submits a filled prompt', async () => {
    const { history } = setup()
    const w = mount(TermInput, { props: { pane: hpane } })
    await w.get('textarea.cmd').setValue('explain this stack trace')
    await w.get('form.input-row').trigger('submit')
    await w.get('[aria-label="Enter"]').trigger('pointerdown')
    expect(history.entries.map((e) => e.c)).toEqual(['explain this stack trace'])
    // a second Enter has nothing filled in: no duplicate
    await w.get('[aria-label="Enter"]').trigger('pointerdown')
    expect(history.entries[0].n).toBe(1)
  })

  it('records a Ctrl+Enter quick send', async () => {
    const { history } = setup()
    const w = mount(TermInput, { props: { pane: hpane } })
    await w.get('textarea.cmd').setValue('run the linter')
    await w.get('textarea.cmd').trigger('keydown', { key: 'Enter', ctrlKey: true })
    expect(history.entries.map((e) => e.c)).toEqual(['run the linter'])
  })

  it('counts a repeated prompt instead of duplicating it', async () => {
    const { history } = setup()
    const w = mount(TermInput, { props: { pane: hpane } })
    for (let i = 0; i < 2; i++) {
      await w.get('textarea.cmd').setValue('run the linter')
      await w.get('textarea.cmd').trigger('keydown', { key: 'Enter', ctrlKey: true })
    }
    expect(history.entries).toHaveLength(1)
    expect(history.entries[0].n).toBe(2)
  })

  it('does not record approvals, !tunnel, secrets, or when recording is off', async () => {
    const { history } = setup()
    const w = mount(TermInput, { props: { pane: blockedPane } })
    await w.get('textarea.cmd').setValue('echo hi')
    await w.get('form.input-row').trigger('submit')
    await w.get('button.appr-btn').trigger('click') // approval disarms; nothing was submitted
    await w.get('textarea.cmd').setValue('!tunnel 3000')
    await w.get('form.input-row').trigger('submit')
    await w.get('textarea.cmd').setValue('use password: hunter2 for the db')
    await w.get('textarea.cmd').trigger('keydown', { key: 'Enter', ctrlKey: true })
    expect(history.entries).toEqual([])

    history.setRecordAgents(false)
    await w.get('textarea.cmd').setValue('a normal prompt')
    await w.get('textarea.cmd').trigger('keydown', { key: 'Enter', ctrlKey: true })
    expect(history.entries).toEqual([])
  })

  it('suggests earlier prompts while the input is focused and accepts one with Tab', async () => {
    const { history } = setup()
    history.record('write a test for the parser', { kind: 'ag', paneId: 'p1', agent: 'codex' })
    history.record('write docs for the parser', { kind: 'ag', paneId: 'p1', agent: 'codex' })
    history.record('write a shell script', { kind: 'sh' }) // other kind: never offered
    const w = mount(TermInput, { props: { pane: hpane } })
    const input = w.get('textarea.cmd')
    await input.setValue('write')
    expect(w.find('[role="listbox"]').exists()).toBe(false) // not focused
    await input.trigger('focus')
    expect(w.findAll('[role="option"]').map((o) => o.text())).toEqual([
      'write docs for the parser',
      'write a test for the parser',
    ])
    await input.trigger('keydown', { key: 'ArrowDown' })
    await input.trigger('keydown', { key: 'Tab' })
    await nextTick()
    expect((input.element as HTMLInputElement).value).toBe('write a test for the parser')
  })

  it('tapping a suggestion fills the box without sending, and Escape dismisses', async () => {
    const { history, term } = setup()
    history.record('refactor the cache layer', { kind: 'ag', paneId: 'p1' })
    const w = mount(TermInput, { props: { pane: hpane } })
    const input = w.get('textarea.cmd')
    await input.trigger('focus')
    await input.setValue('refac')
    await input.trigger('keydown', { key: 'Escape' })
    expect(w.find('[role="listbox"]').exists()).toBe(false)
    await input.setValue('refact')
    await w.get('[role="option"]').trigger('click')
    await nextTick()
    expect((input.element as HTMLInputElement).value).toBe('refactor the cache layer')
    expect(term.sendText).not.toHaveBeenCalled()
  })

  it('accepting a suggestion after a fill disarms the pending Enter', async () => {
    const { history } = setup()
    history.record('second prompt', { kind: 'ag', paneId: 'p1' })
    const w = mount(TermInput, { props: { pane: hpane } })
    const input = w.get('textarea.cmd')
    await input.setValue('first prompt')
    await w.get('form.input-row').trigger('submit') // armed
    expect(w.get('button.send-btn').attributes('aria-label')).toBe('Send command to pane')
    await input.trigger('focus')
    await input.setValue('second')
    await w.get('[role="option"]').trigger('click')
    await nextTick()
    expect(w.get('button.send-btn').attributes('aria-label')).toBe('Fill command into terminal')
  })

  it('emits history from Ctrl+R in the installed window, with no key-row button', async () => {
    setStandalone(true)
    setup()
    const w = mount(TermInput, { props: { pane: hpane } })
    expect(w.find('[aria-label="Input history"]').exists()).toBe(false)
    const ev = new KeyboardEvent('keydown', { key: 'r', ctrlKey: true, cancelable: true, bubbles: true })
    w.get('textarea.cmd').element.dispatchEvent(ev)
    expect(ev.defaultPrevented).toBe(true)
    expect(w.emitted('history')).toHaveLength(1)
  })

  it('leaves Ctrl+R to the browser reload in a normal tab', async () => {
    setup()
    const w = mount(TermInput, { props: { pane: hpane } })
    const ev = new KeyboardEvent('keydown', { key: 'r', ctrlKey: true, cancelable: true, bubbles: true })
    w.get('textarea.cmd').element.dispatchEvent(ev)
    expect(ev.defaultPrevented).toBe(false)
    expect(w.emitted('history')).toBeUndefined()
    expect(w.find('[aria-label="Input history"]').exists()).toBe(false)
  })

  it('a replace fill swaps the whole input (history pick)', async () => {
    const { term } = setup()
    const w = mount(TermInput, { props: { pane: hpane } })
    await w.get('textarea.cmd').setValue('typed so far')
    term.requestFill('from history', 'replace')
    await nextTick()
    expect((w.get('textarea.cmd').element as HTMLInputElement).value).toBe('from history')
  })

  it('renders Tab key after Esc and sends Tab to term on click', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)
    const wrapper = mount(TermInput, { props: { pane } })

    const buttons = wrapper.findAll('.key-row .key')
    const labels = buttons.map((b) => b.text())
    const escIndex = labels.indexOf('Esc')
    const tabIndex = labels.indexOf('Tab')
    expect(escIndex).toBeGreaterThan(-1)
    expect(tabIndex).toBe(escIndex + 1)

    const tabBtn = wrapper.find('button[aria-label="Tab"]')
    expect(tabBtn.exists()).toBe(true)
    await tabBtn.trigger('pointerdown')
    expect(sendKey).toHaveBeenCalledWith('Tab')
  })

  it('opens KeyRowConfigModal when customize button is clicked', async () => {
    const wrapper = mount(TermInput, { props: { pane } })
    const configBtn = wrapper.find('button.config-btn')
    expect(configBtn.exists()).toBe(true)
    expect(wrapper.findComponent({ name: 'KeyRowConfigModal' }).exists()).toBe(false)

    await configBtn.trigger('click')
    expect(wrapper.findComponent({ name: 'KeyRowConfigModal' }).exists()).toBe(true)
  })

  it('closes arrows when customize button is clicked', async () => {
    const wrapper = mount(TermInput, { props: { pane } })
    const arrowBtn = wrapper.find('button[aria-label="Arrow pad"]')
    expect(arrowBtn.exists()).toBe(true)
    await arrowBtn.trigger('click')
    expect(document.body.querySelector('.arrow-pop')).not.toBeNull()

    const configBtn = wrapper.find('button.config-btn')
    await configBtn.trigger('click')
    expect(document.body.querySelector('.arrow-pop')).toBeNull()
    expect(wrapper.findComponent({ name: 'KeyRowConfigModal' }).exists()).toBe(true)
  })

  it('respects customized key row order and hidden keys', async () => {
    const customConfig = [
      { id: 'Tab', visible: true },
      { id: 'Enter', visible: true },
      { id: 'Escape', visible: false },
    ]
    safeStorage.setItem('herdrem_key_row_agent', JSON.stringify(customConfig))
    resetKeyRowState('agent')

    const wrapper = mount(TermInput, { props: { pane } })
    const buttons = wrapper.findAll('.key-row .key')
    const labels = buttons.map((b) => b.text())

    // Tab is first
    expect(labels[0]).toBe('Tab')
    expect(labels[1]).toBe('Enter')
    // Esc is hidden
    expect(labels.includes('Esc')).toBe(false)
  })

  it('keeps a fill until send-ack and shows an error without clearing it', async () => {
    useConnectionStore().setHello('t', ['send-ack'])
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const wrapper = mount(TermInput, { props: { pane } })
    await wrapper.get('textarea.cmd').setValue('echo hi')
    await wrapper.get('form.input-row').trigger('submit')
    const extra = sendText.mock.calls[0][2] as { requestId: string }
    expect(extra.requestId).toEqual(expect.any(String))
    expect((wrapper.get('textarea.cmd').element as HTMLTextAreaElement).value).toBe('echo hi')
    expect(wrapper.get('.send-note').text()).toBe('Sending')
    expect(wrapper.get('textarea.cmd').attributes('readonly')).toBeDefined()
    expect(wrapper.get('textarea.cmd').attributes('disabled')).toBeUndefined()

    applyServerMessage({ type: 'error', request_id: extra.requestId, message: 'Prompt changed, not sent' })
    await flushPromises()
    expect((wrapper.get('textarea.cmd').element as HTMLTextAreaElement).value).toBe('echo hi')
    expect(wrapper.get('.send-note').text()).toBe('Prompt changed, not sent')

    await wrapper.get('form.input-row').trigger('submit')
    const again = sendText.mock.calls[1][2] as { requestId: string }
    applyServerMessage({ type: 'sent', request_id: again.requestId })
    await flushPromises()
    expect(wrapper.get('button.send-btn').attributes('aria-label')).toBe('Send command to pane')
    expect(wrapper.find('.send-note').exists()).toBe(false)
  })

  it('marks a fill unconfirmed on disconnect and does not send it again', async () => {
    useConnectionStore().setHello('t', ['send-ack'])
    const term = useTerminalStore()
    term.activePane = 'p1'
    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    const wrapper = mount(TermInput, { props: { pane } })
    await wrapper.get('textarea.cmd').setValue('echo hi')
    await wrapper.get('form.input-row').trigger('submit')
    expect(wrapper.get('textarea.cmd').attributes('readonly')).toBeDefined()
    expect(wrapper.get('textarea.cmd').attributes('disabled')).toBeUndefined()
    noteDisconnect()
    await flushPromises()
    expect(wrapper.get('.send-note').text()).toBe('Unconfirmed')
    expect(sendText).toHaveBeenCalledTimes(1)
    expect((wrapper.get('textarea.cmd').element as HTMLTextAreaElement).value).toBe('echo hi')
  })

  it('sends a cursor approval as one checked sequence', async () => {
    useConnectionStore().setHello('t', ['prompt-guard', 'send-ack'])
    const term = useTerminalStore()
    term.activePane = 'p1'
    const seq = vi.spyOn(term, 'sendKeySequence').mockReturnValue(true)
    const pane = {
      ...blockedPane,
      agent: 'cursor',
      prompt_id: 'abc',
      options: ['y', 'n'],
      option_labels: ['allow once', 'reject'],
    }
    const wrapper = mount(TermInput, { props: { pane } })
    expect(wrapper.text()).toContain('Verified')
    const buttons = wrapper.findAll('.appr-btn')
    await buttons[1].trigger('click')
    expect(seq).toHaveBeenCalledWith(['Down', 'Enter'], {
      promptId: 'abc',
      requestId: expect.any(String),
    })
    seq.mockRestore()
  })

  it('keeps a cursor approval on the per-key path when the relay cannot check it', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const seq = vi.spyOn(term, 'sendKeySequence').mockReturnValue(true)
    const wrapper = mount(TermInput, {
      props: { pane: { ...blockedPane, agent: 'cursor', options: ['y', 'n'], option_labels: ['allow once', 'reject'] } },
    })
    expect(wrapper.text()).not.toContain('Verified')
    await wrapper.findAll('.appr-btn')[1].trigger('click')
    expect(seq).toHaveBeenCalledWith(['Down', 'Enter'])
    seq.mockRestore()
  })

  it('shows Verified only when the relay sent a prompt id', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    const plain = mount(TermInput, { props: { pane: { ...blockedPane, prompt_id: 'abc' } } })
    expect(plain.text()).not.toContain('Verified')
    plain.unmount()
    useConnectionStore().setHello('t', ['prompt-guard'])
    const wrapper = mount(TermInput, { props: { pane: blockedPane } })
    expect(wrapper.text()).not.toContain('Verified')
    await wrapper.setProps({ pane: { ...blockedPane, prompt_id: 'abc' } })
    expect(wrapper.text()).toContain('Verified')
  })

  it('hides a password prompt, skips history and drafts, and checks the tail', async () => {
    const term = useTerminalStore()
    term.activePane = 'p1'
    term.setContent('p1', 'hello\n[sudo] password for testuser:\n')
    const plain = mount(TermInput, { props: { pane } })
    expect(plain.find('textarea.cmd').exists()).toBe(true)
    plain.unmount()

    useConnectionStore().setHello('t', ['secret-input', 'send-ack'])
    term.setInputDraft('p1', 'keep me')
    const history = useCmdHistoryStore()
    const wrapper = mount(TermInput, { props: { pane } })
    expect(wrapper.find('textarea.cmd').exists()).toBe(false)
    const input = wrapper.get('input[type="password"]')
    expect((input.element as HTMLInputElement).value).toBe('')
    expect(term.getInputDraft('p1')).toBe('keep me')

    const sendText = vi.spyOn(term, 'sendText').mockReturnValue(true)
    await input.setValue('s3cret')
    await wrapper.get('form.input-row').trigger('submit')
    expect(sendText).toHaveBeenCalledWith('s3cret', true, {
      requestId: expect.any(String),
      expectTail: '[sudo] password for testuser:',
    })
    expect((input.element as HTMLInputElement).value).toBe('')
    expect(history.entries.map((e) => e.c)).not.toContain('s3cret')
    expect(term.getInputDraft('p1')).toBe('keep me')

    const sendKey = vi.spyOn(term, 'sendKey').mockReturnValue(true)
    await input.setValue('again')
    await wrapper.get('button[aria-label="Cancel"]').trigger('click')
    expect(sendKey).toHaveBeenCalledWith('Ctrl+c')
    expect((wrapper.get('input[type="password"]').element as HTMLInputElement).value).toBe('')

    term.setContent('p1', '$ ')
    await nextTick()
    expect((wrapper.get('textarea.cmd').element as HTMLTextAreaElement).value).toBe('keep me')
  })
})
