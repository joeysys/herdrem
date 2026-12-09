import { describe, it, expect } from 'vitest'
import { renderMarkdown } from './markdown'

describe('renderMarkdown', () => {
  it('renders headings', () => {
    expect(renderMarkdown('# Title')).toContain('<h1')
    expect(renderMarkdown('## Sub')).toContain('<h2')
  })
  it('escapes html', () => {
    expect(renderMarkdown('a <b> c')).toContain('&lt;b&gt;')
  })
  it('renders bold/italic/code', () => {
    const html = renderMarkdown('**b** *i* `c`')
    expect(html).toContain('<strong>b</strong>')
    expect(html).toContain('<em>i</em>')
    expect(html).toContain('<code>c</code>')
  })
  it('renders links', () => {
    expect(renderMarkdown('[x](https://a.b)')).toContain('href="https://a.b"')
  })
  it('escapes quotes so link/image URLs cannot break out of attributes', () => {
    const html = renderMarkdown('![a](x"onerror="alert(1))')
    expect(html).toContain('src="x&quot;onerror=&quot;alert(1"')
    expect(html).not.toContain('onerror="')
  })
  it('drops javascript: link URLs', () => {
    const html = renderMarkdown('[x](javascript:alert(1))')
    expect(html).not.toContain('<a')
    expect(html).not.toContain('javascript:')
  })
  it('drops control-char-obfuscated javascript: URLs', () => {
    // WHATWG URL parsing strips leading C0 controls and removes tab/LF/CR
    // anywhere, so "\u0001javascript:" re-parses as javascript: in the browser.
    for (const u of [
      '\u0001javascript:alert(1)',
      '\u0000javascript:alert(1)',
      'java\u0001script:alert(1)',
      '\u007fjavascript:alert(1)',
      'data:text/html,<b>',
    ]) {
      const out = renderMarkdown(`[x](${u})`)
      expect(out, JSON.stringify(u)).not.toContain('<a')
      const img = renderMarkdown(`![x](${u})`)
      expect(img, JSON.stringify(u)).not.toContain('<img')
    }
  })
  it('emits the control-stripped URL, not the raw text', () => {
    expect(renderMarkdown('[x](a\u0001b)')).toContain('href="ab"')
  })
  it('drops non-image data: and javascript: image URLs', () => {
    expect(renderMarkdown('![a](javascript:alert(1))')).not.toContain('<img')
    expect(renderMarkdown('![a](data:text/html;base64,PGI+)')).not.toContain('<img')
    expect(renderMarkdown('![a](data:image/png;base64,iVBOR)')).toContain('src="data:image/png;base64,iVBOR"')
  })
  it('keeps scheme-less and whitelisted URLs', () => {
    expect(renderMarkdown('[r](./docs/a.md)')).toContain('href="./docs/a.md"')
    expect(renderMarkdown('[m](mailto:a@b.c)')).toContain('href="mailto:a@b.c"')
    expect(renderMarkdown('![i](//cdn.example/x.png)')).toContain('src="//cdn.example/x.png"')
  })
  it('renders task report file links without loading images or exposing unsafe URLs', () => {
    const html = renderMarkdown(
      'task-report-20261130-1458.md (file:///home/user/report.md)\n' +
      '[notes](file:///repo/Notes%20v2.md#L9) [web](https://example.com) [bad](javascript:alert)\n' +
      '`file:///repo/code.md` ![diagram](https://example.com/image.png) <b>raw</b>',
      { taskReport: true },
    )
    expect(html).toContain('<a href="#" data-file-path="/home/user/report.md">task-report-20261130-1458.md</a>')
    expect(html).toContain('<a href="#" data-file-path="/repo/Notes v2.md" data-file-line="9">notes</a>')
    expect(html).toContain('href="https://example.com"')
    expect(html).toContain('<code>file:///repo/code.md</code>')
    expect(html).toContain('diagram')
    expect(html).toContain('&lt;b&gt;raw&lt;/b&gt;')
    expect(html).not.toContain('<img')
    expect(html).not.toContain('href="file:')
    expect(html).not.toContain('href="javascript:')
  })
  it('repairs only confirmed wrapped task report file references', () => {
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown(
      'Input files: input-report-and-summary.md (file:///repo/input-report-and-\n' +
      'summary.md)\n' +
      'Output files: output-notes.md (file:///repo/output-notes.md); output-final-layout.md (file:///home/user/\n' +
      '  proj/output-final-layout.md)\n' +
      'Completed at: now',
      { taskReport: true },
    )
    const links = Array.from(root.querySelectorAll('a[data-file-path]'))
    expect(links.map((a) => a.textContent)).toEqual([
      'input-report-and-summary.md',
      'output-notes.md',
      'output-final-layout.md',
    ])
    expect(links.map((a) => a.getAttribute('data-file-path'))).toEqual([
      '/repo/input-report-and-summary.md',
      '/repo/output-notes.md',
      '/home/user/proj/output-final-layout.md',
    ])
    expect(links.every((a) => a.getAttribute('href') === '#')).toBe(true)
    expect(root.textContent).not.toContain('file://')
    expect(root.textContent).not.toContain('summary.md)')
    expect(root.textContent).not.toContain('proj/output-final-layout.md)')
    expect(root.querySelectorAll('br')).toHaveLength(2)
  })

  it('does not resolve ambiguous or malformed wrapped task file references', () => {
    for (const text of [
      'name.md (file:///repo/\nother.md)',
      'name.md (file:///repo/\nother.md',
      'name.md (file:///repo/\n\nother.md)',
      'name.md (file://example.com/repo/\nname.md)',
      'name.md (file:///repo/\nhello world/name.md)',
    ]) {
      const root = document.createElement('div')
      root.innerHTML = renderMarkdown(text, { taskReport: true })
      expect(root.querySelector('a[data-file-path]'), JSON.stringify(text)).toBeNull()
    }
  })

  it('keeps wrapped task file text literal in code and outside task reports', () => {
    const text = '`name.md (file:///repo/`\n`name.md)`\n\n```\nname.md (file:///repo/\nname.md)\n```'
    const taskRoot = document.createElement('div')
    taskRoot.innerHTML = renderMarkdown(text, { taskReport: true })
    expect(taskRoot.querySelector('a[data-file-path]')).toBeNull()
    expect(taskRoot.querySelectorAll('code')).not.toHaveLength(0)
    expect(renderMarkdown('name.md (file:///repo/\nname.md)')).not.toContain('data-file-path')
  })

  it('reflows soft task report wraps with East Asian joining and a single English space', () => {
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown('本文を保\n  持する。\nレイアウトを調整する。', { taskReport: true })
    expect(root.querySelectorAll('p')).toHaveLength(1)
    expect(root.querySelector('p')!.textContent).toBe('本文を保持する。レイアウトを調整する。')
    expect(root.querySelector('p br')).toBeNull()

    for (const text of ['The next\n  English word', 'The next\r\n  English word']) {
      root.innerHTML = renderMarkdown(text, { taskReport: true })
      expect(root.querySelector('p')!.textContent).toBe('The next English word')
    }
  })

  it('does not treat URLs, handles, or ordinary colon continuations as report fields', () => {
    const root = document.createElement('div')
    for (const [text, first] of [
      ['- Open preview at\n  https://example.com/foo\n- Next item', 'Open preview at https://example.com/foo'],
      ['- Inspect\n  file:///repo/foo.md\n- Next item', 'Inspect file:///repo/foo.md'],
      ['- Dispatched to\n  w1:pP for verification\n- Next item', 'Dispatched to w1:pP for verification'],
      ['- Relay listens on\n  localhost:8766 by default\n- Next item', 'Relay listens on localhost:8766 by default'],
      ['- Found the\n  root cause: stale session cookie.\n- Next item', 'Found the root cause: stale session cookie.'],
    ] as const) {
      root.innerHTML = renderMarkdown(text, { taskReport: true })
      expect(root.querySelectorAll('ul'), JSON.stringify(text)).toHaveLength(1)
      const lis = root.querySelectorAll('li')
      expect(lis).toHaveLength(2)
      expect(lis[0]!.textContent).toBe(first)
      expect(lis[1]!.textContent).toBe('Next item')
    }

    for (const [text, first] of [
      [
        '1. Verified the auth flow and found the\n   root cause: stale session cookie.\n2. Added regression test',
        'Verified the auth flow and found the root cause: stale session cookie.',
      ],
      [
        '1. ログインタイムアウトを調査し、最終的に原因を特定した\nキャッシュが失効しキューが満杯の場合：直ちにタイムアウトを返す。\n2. 回帰テストを追加',
        'ログインタイムアウトを調査し、最終的に原因を特定したキャッシュが失効しキューが満杯の場合：直ちにタイムアウトを返す。',
      ],
    ] as const) {
      root.innerHTML = renderMarkdown(text, { taskReport: true })
      expect(root.querySelectorAll('ol'), JSON.stringify(text)).toHaveLength(1)
      const orderedItems = root.querySelectorAll('li')
      expect(orderedItems).toHaveLength(2)
      expect(orderedItems[0]!.textContent).toBe(first)
    }

    for (const [text, joined] of [
      ['Visit the preview at\nhttps://example.com/foo', 'Visit the preview at https://example.com/foo'],
      ['The migration failed for one\nreason: the table was locked.', 'The migration failed for one reason: the table was locked.'],
      [
        '分岐をすべて確認し、唯一の条件が見つかった\nこの境界条件：入力が空なら失敗する。',
        '分岐をすべて確認し、唯一の条件が見つかったこの境界条件：入力が空なら失敗する。',
      ],
    ] as const) {
      root.innerHTML = renderMarkdown(text, { taskReport: true })
      expect(root.querySelector('p')!.textContent, JSON.stringify(text)).toBe(joined)
      expect(root.querySelector('p br')).toBeNull()
    }
  })

  it('does not split box table cell continuations at ordinary colon lines', () => {
    const md = [
      ' Check        │ Note       │ Extra',
      '──────────────┼────────────┼──────',
      ' Checked      │ retry loop │ x',
      '              │            │ Note: backoff capped',
    ].join('\n')
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown(md, { taskReport: true })
    expect(root.querySelector('tbody td:last-child')!.textContent).toBe('x Note: backoff capped')
  })

  it('keeps explicit task report breaks but not soft wraps or trailing backslashes', () => {
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown('first\n\nsecond', { taskReport: true })
    expect(root.querySelectorAll('p')).toHaveLength(2)

    root.innerHTML = renderMarkdown('break here  \nnext line', { taskReport: true })
    expect(root.querySelector('p')!.innerHTML).toContain('<br>')
    expect(root.querySelector('p')!.textContent).toBe('break herenext line')

    root.innerHTML = renderMarkdown('break\\\nnext line', { taskReport: true })
    expect(root.querySelector('p')!.innerHTML).toContain('<br>')

    root.innerHTML = renderMarkdown('a\\\\\nb', { taskReport: true })
    expect(root.querySelector('p br')).toBeNull()
    expect(root.querySelector('p')!.textContent).toBe('a\\\\ b')

    // A hard-break marker at paragraph EOF is between lines, so it stays literal.
    root.innerHTML = renderMarkdown('first\nlast\\', { taskReport: true })
    expect(root.querySelector('p br')).toBeNull()
    expect(root.querySelector('p')!.textContent).toBe('first last\\')
  })

  it('preserves task report code, indents, footer fields, tables, and headings', () => {
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown('```\n  code line\n```\n\n    indented\n    snippet', { taskReport: true })
    expect(root.querySelector('pre code')!.textContent).toBe('  code line')
    expect(root.querySelector('p')!.innerHTML).toBe('    indented<br>    snippet')

    root.innerHTML = renderMarkdown('intro text\nCompleted at: 2026-12-01\n# Head\n| a |\n|---|\n| 1 |', { taskReport: true })
    const p = root.querySelector('p')!
    expect(p.textContent).toBe('intro textCompleted at: 2026-12-01')
    expect(p.querySelectorAll('br')).toHaveLength(1)
    expect(root.querySelector('h1')!.textContent).toBe('Head')
    expect(root.querySelector('td')!.textContent).toBe('1')
  })

  it('still closes task report lists before English and Japanese report fields', () => {
    const root = document.createElement('div')
    for (const text of [
      '- Done\nOutput files: result.md\nCompleted at: now',
      '- Done\n出力文書：result.md\n完了時刻：now',
    ]) {
      root.innerHTML = renderMarkdown(text, { taskReport: true })
      expect(root.querySelectorAll('ul'), JSON.stringify(text)).toHaveLength(1)
      expect(root.querySelector('li')!.textContent).toBe('Done')
      const p = root.querySelector('ul + p')!
      expect(p.querySelectorAll('br')).toHaveLength(1)
      expect(p.textContent).toBe(text.split('\n').slice(1).join(''))
    }
  })

  it('keeps task report list item continuations inside their li', () => {
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown(
      '1. First part\n   hanging line\nlazy tail\n2. Second item\n• bullet item\n  bullet tail',
      { taskReport: true },
    )
    const lis = root.querySelectorAll('li')
    expect(lis).toHaveLength(3)
    expect(lis[0]!.textContent).toBe('First part hanging line lazy tail')
    expect(lis[1]!.textContent).toBe('Second item')
    expect(lis[2]!.textContent).toBe('bullet item bullet tail')

    root.innerHTML = renderMarkdown('- [x] done\n  and its tail', { taskReport: true })
    const item = root.querySelector('.md-task-item')!
    expect(item.querySelector('input:checked')).toBeTruthy()
    expect(item.textContent).toBe(' done and its tail')
  })

  it('still closes task report lists at nested, sibling, and fence boundaries', () => {
    const html = renderMarkdown('1. outer\n   - nested\n2. next\n\n```\ncode\n```', { taskReport: true })
    expect(html).toContain('<li>outer\n<ul>\n<li>nested</li>\n</ul>\n</li>\n<li>next</li>\n</ol>')
    expect(html).toContain('<pre class="md-code"><code>code</code></pre>')
    expect(renderMarkdown('• literal bullet only in reports')).not.toContain('<li>')
  })

  it('keeps generic soft line breaks untouched', () => {
    expect(renderMarkdown('first\nsecond')).toContain('first<br>second')
  })

  it('renders unordered list', () => {
    const html = renderMarkdown('- one\n- two')
    expect(html).toContain('<ul>')
    expect(html).toContain('<li>one</li>')
  })
  it('nests indented lists instead of flattening them', () => {
    const html = renderMarkdown('- ERP\n  - Base data\n    - [Enterprise](./a.md)\n- next')
    expect(html.match(/<ul>/g)).toHaveLength(3)
    expect(html).toContain('<li>ERP\n<ul>\n<li>Base data\n<ul>\n<li><a href="./a.md"')
    expect(html).toContain('Enterprise</a></li>\n</ul>\n</li>\n</ul>\n</li>\n<li>next</li>')
  })
  it('renders task list', () => {
    const html = renderMarkdown('- [x] done\n- [ ] todo')
    expect(html).toContain('checked')
    expect(html).toContain('md-task')
  })
  it('renders fenced code', () => {
    const html = renderMarkdown('```go\npackage main\n```')
    expect(html).toContain('md-code')
    expect(html).toContain('data-lang="go"')
    expect(html).toContain('package main')
  })
  it('renders a table', () => {
    const html = renderMarkdown('| a | b |\n|---|---|\n| 1 | 2 |')
    expect(html).toContain('md-table')
    expect(html).toContain('<th>a</th>')
    expect(html).toContain('<td>1</td>')
  })
  it('renders GFM pipe tables with escaped pipes and ragged rows', () => {
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown('| Col A | Col B |\n| --- | --- |\n| x \\| y | z |\n| only-one |')
    expect(Array.from(root.querySelectorAll('th'), (el) => el.textContent)).toEqual(['Col A', 'Col B'])
    const cells = Array.from(root.querySelectorAll('tbody tr'), (tr) => Array.from(tr.querySelectorAll('td'), (td) => td.textContent))
    expect(cells).toEqual([
      ['x | y', 'z'],
      ['only-one', ''],
    ])
  })
  it('renders framed Unicode box-drawing tables with multi-line wrapped cells', () => {
    const md = [
      '┌────────────┬────────────┬────────────────────────────┐',
      'レイヤー    │ コンテンツ │ 継承性',
      '├────────────┼────────────┼────────────────────────────┤',
      'タスク経過  │ユーザー指示│ 常に継承され――履歴フレーム',
      '            │            │ からも復元できる',
      '├────────────┼────────────┼────────────────────────────┤',
      'agentメモリ │ モデル文脈 │ 真の継承',
      '└────────────┴────────────┴────────────────────────────┘',
    ].join('\n')
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown(md, { taskReport: true })
    expect(root.querySelectorAll('table.md-table')).toHaveLength(1)
    expect(Array.from(root.querySelectorAll('th'), (el) => el.textContent)).toEqual(['レイヤー', 'コンテンツ', '継承性'])
    const rows = Array.from(root.querySelectorAll('tbody tr'), (tr) =>
      Array.from(tr.querySelectorAll('td'), (td) => td.textContent),
    )
    expect(rows).toEqual([
      ['タスク経過', 'ユーザー指示', '常に継承され――履歴フレームからも復元できる'],
      ['agentメモリ', 'モデル文脈', '真の継承'],
    ])
  })
  it('renders borderless Unicode box-drawing tables with wrapped continuation lines', () => {
    const md = [
      ' トラック     │ ワークツリー          │ ハンドル   │ ゴール',
      '──────────────┼───────────────────────┼────────────┼──────────────────',
      ' Track 1（第  │ w1 /repo/web-         │ w1:pP      │ 設計案：',
      ' １期契約）   │ frontend              │            │ 凍結 DDL',
      '                                      │            │ とAPI一覧',
      ' Track 2（第  │ w2 /repo/api-         │ w2:p3      │ 競合状態を修正し',
      ' ２期監査）   │ backend               │            │ 回帰検証を実施',
    ].join('\n')
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown(md, { taskReport: true })
    expect(root.querySelectorAll('table.md-table')).toHaveLength(1)
    expect(Array.from(root.querySelectorAll('th'), (el) => el.textContent)).toEqual(['トラック', 'ワークツリー', 'ハンドル', 'ゴール'])
    const rows = Array.from(root.querySelectorAll('tbody tr'), (tr) =>
      Array.from(tr.querySelectorAll('td'), (td) => td.textContent),
    )
    expect(rows).toEqual([
      ['Track 1（第１期契約）', 'w1 /repo/web- frontend', 'w1:pP', '設計案：凍結 DDL とAPI一覧'],
      ['Track 2（第２期監査）', 'w2 /repo/api- backend', 'w2:p3', '競合状態を修正し回帰検証を実施'],
    ])
  })
  it('keeps empty edge cells on borderless rows and parses fully framed tables', () => {
    // A 3-column borderless row whose only content is the middle cell must not
    // be collapsed by clipped-edge inference.
    const md = [
      ' a1  │ b1 │ c1',
      '─────┼────┼────',
      '    │ b2 │    ',
      '─────┼────┼────',
      ' a3  │ b3 │ c3',
    ].join('\n')
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown(md, { taskReport: true })
    expect(root.querySelectorAll('table.md-table')).toHaveLength(1)
    expect(Array.from(root.querySelectorAll('tbody tr'), (tr) =>
      Array.from(tr.querySelectorAll('td'), (td) => td.textContent),
    )).toEqual([
      ['', 'b2', ''],
      ['a3', 'b3', 'c3'],
    ])

    // A fully framed table (edge │ on every row) still parses.
    const framed = [
      '┌───┬───┬───┐',
      '│ A │ B │ C │',
      '├───┼───┼───┤',
      '│ 1 │ 2 │ 3 │',
      '└───┴───┴───┘',
    ].join('\n')
    root.innerHTML = renderMarkdown(framed, { taskReport: true })
    expect(root.querySelectorAll('table.md-table')).toHaveLength(1)
    expect(Array.from(root.querySelectorAll('th'), (el) => el.textContent)).toEqual(['A', 'B', 'C'])
    expect(Array.from(root.querySelectorAll('tbody tr'), (tr) =>
      Array.from(tr.querySelectorAll('td'), (td) => td.textContent),
    )).toEqual([['1', '2', '3']])
  })
  it.each([[true, ''], [false, ''], [true, '  '], [false, '  ']] as const)('keeps clipped cells aligned in framed box tables (top border: %s, indent: %j)', (hasTop, indent) => {
    // Framed header separator makes the frame known even without a top
    // border. Clipped rows lose edge glyphs but must not shift cells left;
    // whole-table indentation is aligned to the frame's column.
    const md = [
      ...(hasTop ? ['┌───┬───┬───┐'] : []),
      '│ A │ B │ C │',
      '├───┼───┼───┤',
      '    │ b2 │ c2 │',
      '├───┼───┼───┤',
      '│    │ b3',
      '└───┴───┴───┘',
    ].map(line => indent + line).join('\n')
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown(md, { taskReport: true })
    expect(root.querySelectorAll('table.md-table')).toHaveLength(1)
    expect(Array.from(root.querySelectorAll('th'), (el) => el.textContent)).toEqual(['A', 'B', 'C'])
    expect(Array.from(root.querySelectorAll('tbody tr'), (tr) =>
      Array.from(tr.querySelectorAll('td'), (td) => td.textContent),
    )).toEqual([
      ['', 'b2', 'c2'],
      ['', 'b3', ''],
    ])
  })
  it('preserves ordered list numbers across blank lines, intervening bullets, and skipped indices', () => {
    const interrupted = [
      '1. T-01',
      '',
      '• bullet a',
      '',
      '2. T-03',
      '',
      '• bullet b',
      '',
      '3. T-04',
    ].join('\n')
    const root = document.createElement('div')
    root.innerHTML = renderMarkdown(interrupted, { taskReport: true })
    const ols = Array.from(root.querySelectorAll('ol'))
    expect(ols).toHaveLength(3)
    expect(ols[0]!.getAttribute('start')).toBeNull()
    expect(ols[1]!.getAttribute('start')).toBe('2')
    expect(ols[2]!.getAttribute('start')).toBe('3')

    root.innerHTML = renderMarkdown('1. first\n2. second\n9. ninth', { taskReport: true })
    const lis = Array.from(root.querySelectorAll('ol > li'))
    expect(lis).toHaveLength(3)
    expect(lis[0]!.getAttribute('value')).toBeNull()
    expect(lis[1]!.getAttribute('value')).toBeNull()
    expect(lis[2]!.getAttribute('value')).toBe('9')
  })
  it('renders frontmatter', () => {
    const html = renderMarkdown('---\ntitle: Hello\nseverity: P1\n---\n\nbody')
    expect(html).toContain('md-frontmatter')
    expect(html).toContain('Hello')
  })
  it('renders hr', () => {
    expect(renderMarkdown('---')).toContain('md-hr')
    expect(renderMarkdown('- - -')).toContain('md-hr')
    expect(renderMarkdown('* * *')).toContain('md-hr')
    expect(renderMarkdown('──────────', { taskReport: true })).toContain('md-hr')
    expect(renderMarkdown('══════════', { taskReport: true })).toContain('md-hr')
  })

  it('renders extended bold, italic, bold-italic, and nested emphasis without breaking snake_case', () => {
    const html = renderMarkdown(
      '***both*** ___also___ **bold *nested* end** __under__ _ital_ foo_bar_baz a * b * c ~~gone~~',
      { taskReport: true },
    )
    expect(html).toContain('<strong><em>both</em></strong>')
    expect(html).toContain('<strong><em>also</em></strong>')
    expect(html).toContain('<strong>bold <em>nested</em> end</strong>')
    expect(html).toContain('<strong>under</strong>')
    expect(html).toContain('<em>ital</em>')
    expect(html).toContain('foo_bar_baz')
    expect(html).toContain('a * b * c')
    expect(html).toContain('<del>gone</del>')

    const cjk = renderMarkdown('日本語**太字：**および*斜体*と**複数\n行**', { taskReport: true })
    expect(cjk).toContain('<strong>太字：</strong>')
    expect(cjk).toContain('<em>斜体</em>')
    expect(cjk).toContain('<strong>複数行</strong>')
  })

  it('renders safe inline text colors and rejects unsafe style or attribute injection', () => {
    const safe = renderMarkdown(
      '<span style="color: #e11d48">**red**</span> ' +
      '<span style=\'color: rgb(37, 99, 235); background-color: #eff6ff\'>blue</span> ' +
      '<font color="crimson">warn</font> <mark>hi</mark> ' +
      '\x1b[32mgreen\x1b[0m `<span style="color:red">code</span>`',
      { taskReport: true },
    )
    expect(safe).toContain('<span style="color: #e11d48"><strong>red</strong></span>')
    expect(safe).toContain('<span style="color: rgb(37, 99, 235); background-color: #eff6ff">blue</span>')
    expect(safe).toContain('<span style="color: crimson">warn</span>')
    expect(safe).toContain('<mark class="md-mark">hi</mark>')
    expect(safe).toContain('<span style="color: var(--ansi-2, #0dbc79)">green</span>')
    expect(safe).toContain('<code>&lt;span style=&quot;color:red&quot;&gt;code&lt;/span&gt;</code>')

    for (const evil of [
      '<span style="color: red" onclick="alert(1)">x</span>',
      '<span style="color: red; background: url(javascript:alert(1))">x</span>',
      '<span style="color: expression(alert(1))">x</span>',
      '<span style="position: fixed; color: red">x</span>',
      '<font color="red&quot; onmouseover=&quot;alert(1)">x</font>',
    ]) {
      const out = renderMarkdown(evil, { taskReport: true })
      const root = document.createElement('div')
      root.innerHTML = out
      expect(out, evil).not.toContain('<span')
      expect(out, evil).not.toContain('<font')
      expect(root.querySelector('span, font, [onclick], [onmouseover]'), evil).toBeNull()
    }
  })

  it('renders file preview links with fragments/spaces and autolinks http(s) URLs cleanly', () => {
    const html = renderMarkdown(
      '[guide](README.md#installation) [notes](<file:///repo/My Notes.md#L12-20>) ' +
      '[wiki](https://en.wikipedia.org/wiki/Foo_(bar)) <https://example.com/?a=1&b=2> ' +
      'See "https://example.com/path?x=1&y=2."',
      { taskReport: true },
    )
    expect(html).toContain('<a href="#" data-file-path="README.md">guide</a>')
    expect(html).toContain('<a href="#" data-file-path="/repo/My Notes.md" data-file-line="12">notes</a>')
    expect(html).toContain('href="https://en.wikipedia.org/wiki/Foo_(bar)"')
    expect(html).toContain('href="https://example.com/?a=1&amp;b=2"')
    expect(html).toContain('&quot;<a href="https://example.com/path?x=1&amp;y=2" target="_blank" rel="noopener noreferrer">https://example.com/path?x=1&amp;y=2</a>.&quot;')
  })

  it('linkifies bare relative and absolute file paths in task reports without false positives', () => {
    const html = renderMarkdown(
      '桜が全て咲き，docs/reviews/web-review-20261209.md），' +
      '詳細は src/net/retry.rs:170 と **/repo/README.md#L12**，' +
      '`docs/notes/skip.md`、Shard 1/2、A1/A2/A3/A4 と 58/58。',
      { taskReport: true },
    )
    expect(html).toContain('<a href="#" data-file-path="docs/reviews/web-review-20261209.md">docs/reviews/web-review-20261209.md</a>')
    expect(html).toContain('<a href="#" data-file-path="src/net/retry.rs" data-file-line="170">src/net/retry.rs:170</a>')
    expect(html).toContain('<strong><a href="#" data-file-path="/repo/README.md" data-file-line="12">/repo/README.md#L12</a></strong>')
    expect(html).toContain('<code>docs/notes/skip.md</code>')
    expect(html).not.toContain('data-file-path="Shard')
    expect(html).not.toContain('data-file-path="A1')
    expect(html).not.toContain('data-file-path="58')
  })

  it('renders blockquotes and extended code fences without misparsing blockquote hr as frontmatter', () => {
    const html = renderMarkdown(
      '> **Note**\n>\n> ---\n> key: val\n> ---\n\n~~~c++\nint x = 1;\n~~~',
      { taskReport: true },
    )
    expect(html).toContain('<blockquote class="md-quote">')
    expect(html).toContain('<strong>Note</strong>')
    expect(html).toContain('<hr class="md-hr" />')
    expect(html).not.toContain('md-frontmatter')
    expect(html).toContain('<pre class="md-code" data-lang="c++"><code>int x = 1;</code></pre>')
  })
})
