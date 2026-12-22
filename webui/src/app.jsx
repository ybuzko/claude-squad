import { render } from 'preact'
import { memo } from 'preact/compat'
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'preact/hooks'
import { marked } from 'marked'
import DOMPurify from 'dompurify'
import { apply, emptyView, liveKey } from './store.js'
import { describe, fold } from './tools.js'

DOMPurify.addHook('afterSanitizeAttributes', (n) => {
  if (n.tagName === 'A') { n.setAttribute('target', '_blank'); n.setAttribute('rel', 'noopener noreferrer') }
})
const toHTML = (tokens) => DOMPurify.sanitize(marked.parser(tokens), { FORBID_TAGS: ['style', 'form', 'input', 'button'] })

// The session on screen, from the address.
const nameInURL = () => decodeURIComponent(location.pathname.split('/')[2] ?? '')
let name = nameInURL()
const apiPath = (action) => `/api/${encodeURIComponent(name)}/${action}`

let showError = () => {}
// The Windows-to-WSL localhost relay sometimes drops or hangs a connection, so a request
// is retried. The server runs each request id once, however many times it arrives.
async function post(action, body = {}) {
  const id = crypto.randomUUID()
  const url = apiPath(action)
  for (let attempt = 0; attempt < 6; attempt++) {
    if (attempt) await new Promise((r) => setTimeout(r, 150 * attempt))
    let res, text
    try {
      res = await fetch(url, { method: 'POST', body: JSON.stringify(body), headers: { 'x-request-id': id }, signal: AbortSignal.timeout(2500) })
      text = await res.text()
    } catch { continue }
    if (res.ok) return true
    try { text = JSON.parse(text).error } catch { /* plain text */ }
    showError(text || `Error ${res.status}`)
    return false
  }
  showError('The server is not reachable. Nothing was lost: your text is still in the box.')
  return false
}

// ---- connection: events are applied at once, drawn at most once per frame

let view = emptyView(), state = {}, partial = '', online = false
let list = { cs: false, rows: [] }
let source, timer
let redraw = () => {}, queued = false
const draw = () => {
  if (queued) return
  queued = true
  const run = () => { if (queued) { queued = false; redraw() } }
  document.hidden ? setTimeout(run, 200) : requestAnimationFrame(run)
}
function disconnect() { clearTimeout(timer); source?.close() }
function connect() {
  disconnect()
  const es = source = new EventSource(apiPath('events'))
  const again = (ms) => { clearTimeout(timer); timer = setTimeout(() => { online = false; draw(); connect() }, ms) }
  again(5000)
  es.onmessage = ({ data }) => {
    again(25_000) // the server pings every 10s, so silence means a dead connection
    const e = JSON.parse(data)
    if (e.type === 'ping') return
    if (e.type === 'sessions') { list = e; if (!name) online = true; return draw() }
    if (e.type === 'notice') { if (e.name === name) { moving = 0; showError(e.text) } return draw() }
    if (e.type === 'snapshot') {
      view = emptyView(); state = e.state; partial = e.partial; online = true
      for (const x of e.events) apply(view, x)
    } else if (e.type === 'gone') { view = emptyView(); state = { status: 'gone' }; online = true; partial = '' }
    else if (e.type === 'restart') { view = emptyView(); partial = '' }
    else if (e.type === 'state') { state = e.state; if (!state.busy) partial = '' }
    else if (e.type === 'delta') partial += e.text
    else { if (e.type === 'text' && !e.sub) partial = ''; apply(view, e) }
    draw()
  }
  es.onerror = () => {
    online = false; draw(); again(500)
  }
}

// Switches the page to another session without a reload.
const shown = new Set() // told about each switch
function go(next, push = true) {
  if (next === name) return
  name = next
  if (push) history.pushState(null, '', next ? `/s/${encodeURIComponent(next)}` : '/')
  view = emptyView(); state = {}; partial = ''; moving = 0
  showError('')
  for (const f of shown) f()
  connect()
  draw()
}
addEventListener('popstate', () => go(nameInURL(), false))

// A browser allows six connections to one host, and every tab keeps one open. So a tab
// in the background lets go of its own when another one opens or comes forward.
const tabs = new BroadcastChannel('cs-webui')
let asleep = false
tabs.onmessage = () => { if (document.hidden && !asleep) { asleep = true; disconnect() } }
document.addEventListener('visibilitychange', () => {
  if (document.hidden) return
  tabs.postMessage('here')
  if (asleep) { asleep = false; connect() }
})
tabs.postMessage('here')

// When the user asked cs to move this session here; cleared once it has or has failed.
let moving = 0

// ---- rows

// Replacing a node drops any selection in it. So a message is drawn one block at a time,
// where finished blocks never change, and a growing block waits while it is being selected.
const pointer = { down: false }
const beingSelected = (el) => {
  const sel = getSelection()
  return pointer.down || !sel.isCollapsed && sel.getRangeAt(0).intersectsNode(el)
}
const Block = memo(({ raw, token, links }) => {
  const el = useRef()
  const shown = useRef()
  const [, retry] = useState(0)
  const held = !!shown.current && shown.current.raw !== raw && beingSelected(el.current)
  if (!held && shown.current?.raw !== raw) shown.current = { raw, html: { __html: toHTML(Object.assign([token], { links })) } }
  useEffect(() => {
    if (!held) return
    const check = () => setTimeout(() => { if (el.current && !beingSelected(el.current)) retry((n) => n + 1) })
    document.addEventListener('selectionchange', check)
    addEventListener('pointerup', check)
    return () => { document.removeEventListener('selectionchange', check); removeEventListener('pointerup', check) }
  }, [held])
  return <div ref={el} dangerouslySetInnerHTML={shown.current.html} />
}, (a, b) => a.raw === b.raw)

const Markdown = memo(({ text }) => {
  const tokens = marked.lexer(text, { gfm: true })
  return <div class="md">{tokens.filter((t) => t.type !== 'space').map((t, i) => <Block key={i} raw={t.raw} token={t} links={tokens.links} />)}</div>
})

const lines = (s, sign) => String(s ?? '').split('\n').map((l, i) => <div key={i} class={sign === '+' ? 'ins' : 'del'}><span class="sign">{sign}</span>{l || ' '}</div>)

function ToolInput({ name, input }) {
  if (name === 'Bash') return <pre class="cmd">{input.command}</pre>
  if (name === 'Edit') return <><div class="path">{input.file_path}</div><pre class="diff">{lines(input.old_string, '−')}{lines(input.new_string, '+')}</pre></>
  if (name === 'Write') return <><div class="path">{input.file_path}</div><pre class="diff">{lines(input.content, '+')}</pre></>
  if (name === 'ExitPlanMode' && input.plan) return <Markdown text={input.plan} />
  return <pre>{JSON.stringify(input, null, 2)}</pre>
}

const summary = (name, i) => i.description ?? i.file_path ?? i.pattern ?? i.command ?? i.skill ?? i.query ?? i.url ?? i.prompt ?? ''
const toolName = (n) => n.replace(/^mcp__/, '').replace('__', ' · ')

function Tool({ item, expanded = false }) {
  const [open, setOpen] = useState(expanded)
  const status = item.result === undefined ? 'running' : item.isError ? 'failed' : 'ok'
  return <details class={`tool ${status}`} open={open} onToggle={(e) => setOpen(e.currentTarget.open)}>
    <summary><i class="dot" /><b>{toolName(item.name)}</b> <span class="dim clip">{String(summary(item.name, item.input))}</span>{status === 'failed' && <em>failed</em>}</summary>
    {open && <><ToolInput name={item.name} input={item.input} />{item.result && <pre class="out">{item.result}</pre>}</>}
  </details>
}

// The tool calls between two responses. While one runs, the line says which.
const Tools = memo(({ items, busy }) => {
  const [open, setOpen] = useState(false)
  const tools = items.filter((i) => i.kind === 'tool')
  const running = busy && tools.findLast((i) => i.result === undefined)
  const said = running || tools.length === 1 && tools[0]
  const failed = tools.filter((i) => i.isError).length
  const denied = items.filter((i) => i.kind === 'ask' && i.outcome === 'denied').length
  return <details class={`tools ${running ? 'running' : ''}`} open={open} onToggle={(e) => { if (e.target === e.currentTarget) setOpen(e.currentTarget.open) }}>
    <summary><i class="twist" /><span class="what">{describe(items)}</span>
      {said && <span class="dim clip">{String(summary(said.name, said.input))}</span>}
      {failed > 0 && <span class="dim">{failed} failed</span>}{denied > 0 && <em>{denied} denied</em>}</summary>
    {open && <div class="inside">{items.map((i) => i.kind === 'tool' && tools.length === 1 ? <Tool key={i.key} item={i} expanded /> : <Row key={i.key} item={i} />)}</div>}
  </details>
}, (a, b) => a.busy === b.busy && a.items.length === b.items.length && a.items.every((x, i) => x === b.items[i]))

function Shell({ item }) {
  const box = useRef()
  useLayoutEffect(() => { if (!item.done && box.current && !beingSelected(box.current)) box.current.scrollTop = box.current.scrollHeight }, [item.output])
  const status = !item.done ? 'running' : item.code === 0 ? 'ok' : 'failed'
  const end = item.signal ? `stopped (${item.signal})` : item.code == null ? '' : `exit ${item.code}`
  return <div class={`shell ${status}`}>
    <header><code>! {item.command}</code>
      <span class="dim">{!item.shared && 'private · '}{item.done ? `${end}${item.ms === undefined ? '' : ` · ${(item.ms / 1000).toFixed(1)}s`}` : 'running'}</span>
      {!item.done && <button onClick={() => post('stop_shell', { id: item.key })}>Stop</button>}
    </header>
    {item.output.length > 0 && <pre class="out" ref={box}>{item.output}</pre>}
  </div>
}

function Question({ item }) {
  const { ask } = item
  const [picked, setPicked] = useState({})
  const [other, setOther] = useState({})
  const answerFor = (q) => [...(picked[q.question] ?? []), other[q.question]?.trim()].filter(Boolean).join(', ')
  const pick = (q, label) => setPicked((p) => {
    const now = p[q.question] ?? []
    const next = !q.multiSelect ? [label] : now.includes(label) ? now.filter((x) => x !== label) : [...now, label]
    return { ...p, [q.question]: next }
  })
  const answers = Object.fromEntries(ask.input.questions.map((q) => [q.question, answerFor(q)]))
  return <div class="ask">
    {ask.input.questions.map((q) => <fieldset key={q.question}>
      <legend>{q.question}</legend>
      {q.options.map((o) => <button key={o.label} class={`option ${picked[q.question]?.includes(o.label) ? 'on' : ''}`}
        aria-pressed={!!picked[q.question]?.includes(o.label)} onClick={() => pick(q, o.label)}><b>{o.label}</b><span class="dim">{o.description}</span></button>)}
      <input placeholder="Something else…" value={other[q.question] ?? ''} onInput={(e) => {
        const { value } = e.currentTarget
        setOther((x) => ({ ...x, [q.question]: value }))
        if (value && !q.multiSelect) setPicked((p) => ({ ...p, [q.question]: [] }))
      }} />
    </fieldset>)}
    <div class="row"><button class="primary" disabled={!Object.values(answers).every(Boolean)} onClick={() => post('decide', { id: item.key, decision: 'answer', answers })}>Send answer</button>
      <button onClick={() => post('decide', { id: item.key, decision: 'deny' })}>Skip</button></div>
  </div>
}

function Ask({ item }) {
  const { ask } = item
  const [why, setWhy] = useState('')
  const [sent, setSent] = useState(false)
  if (item.outcome) return <div class={`asked ${item.outcome}`}>
    {ask.tool === 'AskUserQuestion' ? ask.input.questions.map((q) => q.question).join(' ') : <>{toolName(ask.tool)} <span class="dim clip">{String(summary(ask.tool, ask.input))}</span></>}
    <b>{item.outcome}{item.detail ? `: ${item.detail}` : ''}</b></div>
  if (ask.tool === 'AskUserQuestion') return <Question item={item} />
  const decide = async (decision) => {
    setSent(true)
    if (!await post('decide', { id: item.key, decision, message: why })) setSent(false)
  }
  return <div class="ask" data-ask={item.key} data-careful={ask.careful || undefined}>
    <strong>{ask.title ?? `Allow ${toolName(ask.tool)}?`}</strong>
    {ask.input.description && <div class="dim">{ask.input.description}</div>}
    <ToolInput name={ask.tool} input={ask.input} />
    {(ask.reason || ask.blockedPath) && <div class="dim">{ask.reason} {ask.blockedPath}</div>}
    <div class="row">
      <button class="primary" disabled={sent} onClick={() => decide('allow')}>Allow once{!ask.careful && <kbd>Alt+Y</kbd>}</button>
      {ask.rules.length > 0 && <button disabled={sent} title={ask.rules.join('\n')} onClick={() => decide('allow_session')}>Allow for this session: <code class="clip">{ask.rules.join(', ')}</code></button>}
      <button class="danger" disabled={sent} onClick={() => decide('deny')}>Deny<kbd>Alt+N</kbd></button>
      <input placeholder="Tell Claude what to do instead" value={why} onInput={(e) => setWhy(e.currentTarget.value)} onKeyDown={(e) => { if (e.key === 'Enter' && why.trim()) decide('deny') }} />
    </div>
  </div>
}

const Row = memo(({ item }) => {
  const body = item.kind === 'text' ? <Markdown text={item.text} />
    : item.kind === 'tool' ? <Tool item={item} />
    : item.kind === 'shell' ? <Shell item={item} />
    : item.kind === 'ask' ? <Ask item={item} />
    : item.kind === 'info' ? <Markdown text={item.text} />
    : item.text
  return <div class={`item is-${item.kind} ${item.sub ? 'sub' : ''}`}>{body}</div>
})

// ---- composer

const drafts = new Map()
function Composer({ name, busy, open, commands }) {
  const [text, setText] = useState(drafts.get(name) ?? '')
  useEffect(() => { drafts.set(name, text) }, [text])
  const [sel, setSel] = useState(0)
  const box = useRef()
  const shell = text.startsWith('!')
  const secret = text.startsWith('!!')
  const matches = useMemo(() => {
    const m = text.match(/^\/([\w:-]*)$/)
    if (!m) return []
    const q = m[1].toLowerCase()
    return commands.filter((c) => c.name.toLowerCase().includes(q))
      .sort((a, b) => b.name.toLowerCase().startsWith(q) - a.name.toLowerCase().startsWith(q)).slice(0, 8)
  }, [text, commands])
  useLayoutEffect(() => { box.current.style.height = 'auto'; box.current.style.height = `${Math.min(box.current.scrollHeight + 2, innerHeight * 0.4)}px` }, [text])
  const complete = (c) => { setText(`/${c.name} `); setSel(0); box.current.focus() }
  const submit = async () => {
    const value = text
    if (!value.trim()) return
    setText('')
    const ok = shell ? await post('shell', { command: value.replace(/^!!?\s*/, ''), shared: !secret }) : await post('send', { text: value })
    if (!ok) setText((now) => now || value)
  }
  const onKeyDown = (e) => {
    if (e.isComposing) return
    if (matches.length && ['ArrowDown', 'ArrowUp'].includes(e.key)) {
      e.preventDefault()
      return setSel((s) => (s + (e.key === 'ArrowDown' ? 1 : matches.length - 1)) % matches.length)
    }
    const chosen = matches[Math.min(sel, matches.length - 1)]
    if (chosen && (e.key === 'Tab' || e.key === 'Enter' && text !== `/${chosen.name}`)) { e.preventDefault(); return complete(chosen) }
    if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); submit() }
  }
  return <div class={`composer ${shell ? 'is-shell' : ''}`}>
    {matches.length > 0 && <ul class="menu">{matches.map((c, i) => <li key={c.name} class={i === Math.min(sel, matches.length - 1) ? 'on' : ''} onMouseDown={(e) => { e.preventDefault(); complete(c) }}><b>/{c.name}</b> <span class="dim clip">{c.description}</span></li>)}</ul>}
    <textarea ref={box} rows={1} autofocus value={text} disabled={!open} aria-label="Message"
      placeholder="Message Claude, / for commands, ! to run a shell command"
      onInput={(e) => { setText(e.currentTarget.value); setSel(0) }} onKeyDown={onKeyDown} />
    <div class="row">
      <span class="dim">{secret ? 'Runs in the worktree. Claude will not see it.' : shell ? 'Runs in the worktree now. Claude sees the output with your next message. Use !! to keep it private.' : 'Enter to send, Shift+Enter for a new line'}</span>
      {busy && <button onClick={() => post('interrupt')}>Stop <kbd>Esc</kbd></button>}
      <button class="primary" disabled={!open || !text.trim()} onClick={submit}>{shell ? 'Run' : 'Send'}</button>
    </div>
  </div>
}

// ---- session list

const STATES = { working: 'Working', needs_you: 'Needs you', idle: 'Idle', paused: 'Paused', done: 'Done', stopped: 'Not running' }
const due = (d) => {
  const [y, m, day] = d.split('-').map(Number)
  return `due ${m}/${day}${y === new Date().getFullYear() ? '' : `/${y % 100}`}`
}

const SessionRow = memo(({ row, on }) => <a class={`sess ${row.state} ${on ? 'on' : ''}`} href={`/s/${encodeURIComponent(row.name)}`} aria-current={on ? 'page' : undefined} title={row.title}
  onClick={(e) => { if (e.ctrlKey || e.metaKey || e.shiftKey) return; e.preventDefault(); go(row.name) }}>
  <i class="state" title={STATES[row.state]} aria-label={STATES[row.state]} />
  <span class="line"><b class="clip">{row.id}</b>
    <span class={`dim clip ${/blocked/i.test(row.ticket_state) ? 'blocked' : ''}`}>{row.ticket_state}{row.due && ` (${due(row.due)})`}</span>
    <span class="grow" />{row.news && <span class="news" title="News since you last opened it">new</span>}{row.web && <span class="tag">web</span>}</span>
  <span class="line dim"><span class="clip">{row.review_pr ? `review #${row.review_pr}: ` : ''}{row.title}</span></span>
</a>, (a, b) => a.on === b.on && JSON.stringify(a.row) === JSON.stringify(b.row))

// In the order cs has them, held still while the mouse is on the list so that a row does
// not move away from under a click.
let order = [], hovering = false
function ordered() {
  if (!hovering) order = list.rows.map((r) => r.name)
  const at = new Map(order.map((n, i) => [n, i]))
  return [...list.rows].sort((a, b) => (at.get(a.name) ?? 1e9) - (at.get(b.name) ?? 1e9))
}

function Sidebar({ visible, onPick }) {
  const [filter, setFilter] = useState('')
  const nav = useRef()
  const words = filter.toLowerCase().split(/\s+/).filter(Boolean)
  const rows = ordered().filter((r) => { const text = `${r.id} ${r.title} ${r.ticket_state ?? ''} ${STATES[r.state]}`.toLowerCase(); return words.every((w) => text.includes(w)) })
  const count = (s) => list.rows.filter((r) => r.state === s).length
  useEffect(() => {
    const onKey = (e) => {
      if (!e.altKey || !['ArrowDown', 'ArrowUp'].includes(e.key)) return
      e.preventDefault()
      const links = [...nav.current.querySelectorAll('.sess')]
      const i = links.findIndex((l) => l.classList.contains('on'))
      links[i < 0 ? 0 : i + (e.key === 'ArrowDown' ? 1 : -1)]?.click()
    }
    const onShown = () => { onPick(); requestAnimationFrame(() => nav.current.querySelector('.on')?.scrollIntoView({ block: 'nearest' })) }
    addEventListener('keydown', onKey)
    shown.add(onShown)
    return () => { removeEventListener('keydown', onKey); shown.delete(onShown) }
  }, [])
  return <aside class={visible ? 'visible' : ''}>
    <div class="side-top">
      <div class="counts"><b>Sessions</b> <span class="grow" />{count('needs_you') > 0 && <span class="badge wait">{count('needs_you')} need{count('needs_you') === 1 ? 's' : ''} you</span>}{count('working') > 0 && <span class="badge busy">{count('working')} working</span>}</div>
      <input type="search" placeholder="Filter" aria-label="Filter sessions" value={filter} onInput={(e) => setFilter(e.currentTarget.value)}
        onKeyDown={(e) => { if (e.key === 'Enter' && rows[0]) { go(rows[0].name); setFilter('') } if (e.key === 'Escape') { e.stopPropagation(); setFilter('') } }} />
      {online && !list.cs && <div class="dim">cs is not running, so this list may be out of date.</div>}
    </div>
    <nav ref={nav} aria-label="Sessions" onMouseEnter={() => { hovering = true }} onMouseLeave={() => { hovering = false; draw() }}>
      {rows.map((r) => <SessionRow key={r.name} row={r} on={r.name === name} />)}
      {!rows.length && <p class="dim">{list.rows.length ? 'No session matches.' : online ? 'No sessions.' : 'Connecting…'}</p>}
    </nav>
  </aside>
}

// ---- page

const STATUS = { starting: 'Starting', released: 'Stopped', failed: 'Stopped', returned: 'In cs' }
const MODES = { default: 'Ask before acting', acceptEdits: 'Accept file edits', plan: 'Plan only', auto: 'Auto' }

function App() {
  const [, tick] = useState(0)
  const [error, setError] = useState('')
  const [side, setSide] = useState(false)
  const scroller = useRef()
  const follow = useRef(true)
  useEffect(() => {
    redraw = () => tick((n) => n + 1)
    showError = setError
    const onShown = () => { follow.current = true }
    shown.add(onShown)
    connect()
    const onKey = (e) => {
      if (e.key === 'Escape' && state.busy) return post('interrupt')
      if (!e.altKey || e.repeat || !['KeyY', 'KeyN'].includes(e.code)) return
      const waiting = view.items.filter((i) => i.kind === 'ask' && !i.outcome)
      const item = waiting[0]
      if (!item || item.ask.tool === 'AskUserQuestion' || e.code === 'KeyY' && item.ask.careful) return
      e.preventDefault()
      post('decide', { id: item.key, decision: e.code === 'KeyY' ? 'allow' : 'deny' })
    }
    const release = () => { pointer.down = false }
    addEventListener('keydown', onKey)
    addEventListener('pointerup', release)
    addEventListener('pointercancel', release)
    return () => {
      shown.delete(onShown)
      removeEventListener('keydown', onKey)
      removeEventListener('pointerup', release)
      removeEventListener('pointercancel', release)
    }
  }, [])
  const waiting = view.items.filter((i) => i.kind === 'ask' && !i.outcome).length
  const row = list.rows.find((r) => r.name === name)
  const label = row?.id ?? name
  const needYou = Math.max(waiting, list.rows.filter((r) => r.state === 'needs_you').length)
  useEffect(() => { document.title = `${needYou ? `(${needYou}) ` : ''}${label || 'Claude Squad'}` }, [needYou, label])
  // Follow new output only from the bottom, and never while text is selected.
  // Rows get their real height only once drawn, so this also runs when the log resizes.
  const toBottom = () => {
    const s = scroller.current
    if (follow.current && !pointer.down && getSelection().isCollapsed) s.scrollTop = s.scrollHeight
  }
  useLayoutEffect(toBottom)
  useEffect(() => {
    const o = new ResizeObserver(toBottom)
    o.observe(scroller.current)
    o.observe(scroller.current.firstElementChild)
    return () => o.disconnect()
  }, [])
  const lastTop = useRef(0)
  const onScroll = () => {
    const s = scroller.current
    if (s.scrollHeight - s.scrollTop - s.clientHeight < 40) follow.current = true
    else if (s.scrollTop < lastTop.current) follow.current = false // scrolled up, not just grown
    lastTop.current = s.scrollTop
  }
  // Opening a row at the bottom must not scroll its first line away.
  const onClick = (e) => {
    const row = e.target.closest('summary')?.parentElement
    if (!row) return
    if (!row.open) follow.current = false
    else requestAnimationFrame(() => requestAnimationFrame(onScroll))
  }
  const open = online && state.status === 'open'
  // Running in the terminal: the page only shows it, and cs knows what it is doing.
  const watching = ['loading', 'terminal', 'returned'].includes(state.status)
  const midTurn = ['working', 'needs_you'].includes(row?.state)
  const busy = watching ? row?.state === 'working' : state.busy
  if (moving && (open || Date.now() - moving > 60_000)) moving = 0
  const badge = !online ? ['Connecting', ''] : watching && row ? [row.moving || moving ? 'Moving' : STATES[row.state], row.state === 'needs_you' ? 'wait' : busy ? 'busy' : '']
    : waiting ? ['Needs you', 'wait'] : state.status !== 'open' ? [STATUS[state.status] ?? '', ''] : busy ? [state.activity === 'compacting' ? 'Compacting' : 'Working', 'busy'] : ['Idle', '']
  const moveHere = async () => {
    setError(''); moving = Date.now(); draw()
    if (!await post('move', { force: midTurn })) { moving = 0; draw() }
  }
  // The link cs registers for its notifications: it brings the cs window forward with
  // this session selected. It must be opened straight from the click.
  const backToCS = () => {
    location.href = `cs-focus:${encodeURIComponent(name)}`
    if (open) post('hand_back')
  }
  return <>
    <Sidebar visible={side} onPick={() => setSide(false)} />
    <div class="page">
    <header class="top">
      <button class="side-toggle" aria-expanded={side} onClick={() => setSide(!side)}>Sessions</button>
      {row?.ticket_url ? <a class="id" href={row.ticket_url} target="_blank" rel="noopener noreferrer" title="Open in Linear">{label}</a> : <b title={state.cwd}>{label}</b>}
      {(row?.title || state.title) && <span class="clip">{row?.title || state.title}</span>}
      {name && badge[0] && <span class={`badge ${badge[1]}`}>{badge[0]}</span>}
      <span class="dim plan">{state.model} {state.plan && `· ${state.plan}`}</span>
      <span class="grow" />
      {open && <select aria-label="Permission mode" value={state.mode} onChange={(e) => post('mode', { mode: e.currentTarget.value })}>
        {Object.entries(MODES).map(([k, v]) => <option key={k} value={k}>{v}</option>)}
      </select>}
      {state.fromCS && open && <button disabled={state.busy} title={state.busy ? 'Claude is working. Stop it or wait first.' : 'Continue this session in the cs terminal'} onClick={backToCS}>Back to cs</button>}
    </header>
    <main ref={scroller} onScroll={onScroll} onClick={onClick} onPointerDown={(e) => { pointer.down = e.button === 0 }}>
      <div class="log">
        {fold(partial ? [...view.items, { key: liveKey(view), kind: 'text', text: partial }] : view.items).map((item) => item.kind === 'tools'
          ? <div key={item.key} class="item"><Tools items={item.items} busy={!!busy && item.items.some((i) => i.kind === 'tool' && i.result === undefined)} /></div>
          : <Row key={item.key} item={item} />)}
        {!name && <p class="dim">Pick a session on the left.</p>}
        {name && state.status === 'gone' && <p class="dim">{list.cs ? 'There is no such session in cs. It may be archived.' : 'Waiting for cs.'}</p>}
        {name && (!state.status || state.status === 'loading') && <p class="dim">Loading the conversation…</p>}
        {busy && state.status !== 'loading' && !partial && !waiting && <div class="thinking" aria-label="Claude is working"><i /><i /><i /></div>}
      </div>
    </main>
    <footer>
      {error && <div class="banner error" role="alert">{error}<button onClick={() => setError('')}>Dismiss</button></div>}
      {['released', 'failed'].includes(state.status) && <div class="banner"><div>Claude is not running for this session.</div>
        <button class="primary" onClick={() => { setError(''); post('start') }}>Start it again</button></div>}
      {watching && row && <div class="banner"><div>{moving || row.moving ? 'Moving…' : row.state === 'needs_you' ? 'Claude is waiting for you in the cs terminal. Continuing here drops that prompt, and Claude has to ask again.' : row.state === 'working' ? 'Claude is working in the cs terminal. Continuing here stops this turn.' : row.state === 'paused' ? 'This session is paused.' : 'This session runs in the cs terminal.'}</div>
        <button onClick={backToCS}>Show in cs</button>
        <button class={midTurn ? 'danger' : 'primary'} disabled={!!moving || row.moving || !list.cs} onClick={moveHere}>{midTurn ? 'Stop and continue here' : 'Continue here'}</button></div>}
      {name && !watching && state.status !== 'gone' && <Composer key={name} name={name} busy={open && state.busy} open={open} commands={state.commands ?? []} />}
    </footer>
    </div>
  </>
}

render(<App />, document.getElementById('app'))
