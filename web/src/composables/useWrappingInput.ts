import { computed, nextTick, onMounted, onUnmounted, watch, type Ref } from 'vue'
import { hasSoftKeyboard } from '../utils/softKeyboard'

// A wrapping <textarea> for sending to a pane or task:
// - Desktop (hardware keyboard): Enter submits, Shift+Enter inserts a newline
//   (when multiline is enabled), long text wraps and grows (CSS max-height caps
//   it; past that it scrolls).
// - Mobile / touch (soft keyboard): bare Return inserts a newline when
//   multiline is enabled (enterkeyhint="enter") and the submit button sends,
//   because soft keyboards have no Shift+Enter.
//
// Enter is caught as `beforeinput` insertLineBreak / insertParagraph rather
// than keydown, so confirming an IME candidate with Enter (a composition
// event, not a line break) never submits, and mobile keyboards that report
// keyCode 229 still behave cleanly. Ctrl/⌘+Enter handlers that preventDefault
// on keydown stop the line break before it gets here.
export function useWrappingInput(
  el: Ref<HTMLTextAreaElement | null>,
  text: Ref<string>,
  submit: () => void,
  /** whether line breaks may stay in the text (the relay pastes them) */
  multiline: () => boolean,
) {
  // Hidden mirror for measurement: the autosize height must be measured
  // WITHOUT mutating the visible textarea. The old collapse-measure-restore
  // cycle committed real layout work per keystroke — the auto-collapsed box
  // (fractional rows height) differed from the restored integer height, and
  // scroll clamping in the stream above did not round-trip, drifting the
  // conversation by ±1px on every keystroke (visible as vertical jitter).
  let mirror: HTMLTextAreaElement | null = null
  function fit() {
    const t = el.value
    if (!t) return
    if (!mirror) {
      mirror = document.createElement('textarea')
      mirror.setAttribute('aria-hidden', 'true')
      mirror.tabIndex = -1
      mirror.style.cssText =
        'position:absolute;top:-9999px;left:-9999px;height:0;overflow:hidden;visibility:hidden;pointer-events:none;'
      document.body.appendChild(mirror)
    }
    const cs = getComputedStyle(t)
    const m = mirror
    m.style.boxSizing = cs.boxSizing
    m.style.width = cs.width
    m.style.padding = cs.padding
    m.style.border = cs.border
    m.style.font = cs.font
    m.style.letterSpacing = cs.letterSpacing
    m.style.lineHeight = cs.lineHeight
    m.style.whiteSpace = cs.whiteSpace
    m.style.overflowWrap = cs.overflowWrap
    m.style.wordBreak = cs.wordBreak
    m.style.height = '0px'
    m.value = t.value
    const next = m.scrollHeight > 0 ? `${m.scrollHeight}px` : ''
    // Apply only on real change — even a same-value write restyles the box,
    // and the composer sits in the grid row sizing the stream viewport.
    if (t.style.height !== next) t.style.height = next
  }
  onUnmounted(() => {
    mirror?.remove()
    mirror = null
  })
  watch(text, () => nextTick(fit))
  onMounted(fit)

  const enterInsertsNewline = () => multiline() && hasSoftKeyboard()
  const enterKeyHint = computed<'enter' | 'send'>(() => (enterInsertsNewline() ? 'enter' : 'send'))

  // Set by the keydown that precedes a line break; any other key clears it.
  let newLineWanted = false
  // True while a non-newline Enter key is held down (auto-repeat), blocking
  // repeat submits and post-submit empty-Enter fallout. Reset on Enter keyup,
  // blur, or any non-repeat keydown; soft keyboards firing beforeinput alone
  // leave it false.
  let enterRepeating = false

  function onKeyup(e: KeyboardEvent) {
    if (e.key === 'Enter') enterRepeating = false
  }

  function onBlur() {
    newLineWanted = false
    enterRepeating = false
  }

  watch(
    el,
    (cur, prev) => {
      prev?.removeEventListener('keyup', onKeyup)
      prev?.removeEventListener('blur', onBlur)
      cur?.addEventListener('keyup', onKeyup)
      cur?.addEventListener('blur', onBlur)
      newLineWanted = false
      enterRepeating = false
    },
    { immediate: true },
  )
  onUnmounted(() => {
    el.value?.removeEventListener('keyup', onKeyup)
    el.value?.removeEventListener('blur', onBlur)
  })

  function onKeydown(e: KeyboardEvent) {
    newLineWanted =
      e.key === 'Enter' &&
      !e.ctrlKey &&
      !e.metaKey &&
      !e.altKey &&
      !e.isComposing &&
      multiline() &&
      (e.shiftKey || hasSoftKeyboard())
    if (e.key === 'Enter' && e.repeat && !newLineWanted && !e.isComposing) {
      enterRepeating = true
      e.preventDefault()
      return
    }
    if (!e.repeat) enterRepeating = false
  }

  function onBeforeInput(e: Event) {
    const type = (e as InputEvent).inputType
    if (type !== 'insertLineBreak' && type !== 'insertParagraph') return
    if (newLineWanted || enterInsertsNewline()) {
      newLineWanted = false
      return // Shift+Enter on desktop or Return on mobile: let the textarea insert it
    }
    e.preventDefault()
    if (enterRepeating) return
    submit()
  }

  // Without multi-line support, drop line breaks from a paste like
  // <input type="text"> does, so it never reaches the pane as several Enters.
  function onInput() {
    const t = el.value
    if (!t || multiline() || !/[\r\n]/.test(t.value)) return
    const caret = t.selectionStart ?? t.value.length
    const removedBefore = (t.value.slice(0, caret).match(/[\r\n]/g) || []).length
    const clean = t.value.replace(/[\r\n]/g, '')
    t.value = clean
    text.value = clean
    const at = caret - removedBefore
    t.setSelectionRange(at, at)
  }

  return { onKeydown, onBeforeInput, onInput, fit, enterKeyHint }
}

/** Whether the caret sits on the first (up) or last (down) line of the text,
 *  so ↑ / ↓ there may recall history instead of moving between lines. */
export function caretOnEdgeLine(el: EventTarget | null, dir: 'up' | 'down'): boolean {
  if (!(el instanceof HTMLTextAreaElement)) return true
  const pos = el.selectionStart ?? 0
  return dir === 'up' ? !el.value.slice(0, pos).includes('\n') : !el.value.slice(el.selectionEnd ?? pos).includes('\n')
}
