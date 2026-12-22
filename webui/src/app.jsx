import { render } from 'preact'
import { memo } from 'preact/compat'
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'preact/hooks'
import { marked } from 'marked'
import DOMPurify from 'dompurify'
import { apply, emptyView, liveKey } from './store.js'

DOMPurify.addHook('afterSanitizeAttributes', (n) => {
  if (n.tagName === 'A') { n.setAttribute('target', '_blank'); n.setAttribute('rel', 'noopener noreferrer') }
})
const toHTML = (tokens) => DOMPurify.sanitize(marked.parser(tokens), { FORBID_TAGS: ['style', 'form', 'input', 'button'] })

const NAME = location.pathname.split('/')[2] ?? ''

let showError = () => {}
// The Windows-to-WSL localhost relay sometimes drops or hangs a connection, so a request
// is retried. The server runs each request id once, however many times it arrives.
async function post(action, body = {}) {
  const id = crypto.randomUUID()
  for (let attempt = 0; attempt < 6; attempt++) {
    if (attempt) await new Promise((r) => setTimeout(r, 150 * attempt))
    let res, text
    try {
      res = await fetch(`/api/${NAME}/${action}`, { method: 'POST', body: JSON.stringify(body), headers: { 'x-request-id': id }, signal: AbortSignal.timeout(2500) })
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
let redraw = () => {}, queued = false
const draw = () => {
  if (queued) return
  queued = true
  const run = () => { if (queued) { queued = false; redraw() } }
  document.hidden ? setTimeout(run, 200) : requestAnimationFrame(run)
}
function connect() {
  const es = new EventSource(`/api/${NAME}/events`)
  let timer
  const again = (ms) => { clearTimeout(timer); timer = setTimeout(() => { es.close(); online = false; draw(); connect() }, ms) }
  again(5000)
  es.onmessage = ({ data }) => {
    again(25_000) // the server pings every 10s, so silence means a dead connection
    const e = JSON.parse(data)
    if (e.type === 'ping') return
    if (e.type === 'snapshot') {
      view = emptyView(); state = e.state; partial = e.partial; online = true
      for (const x of e.events) apply(view, x)
    } else if (e.type === 'gone') { state = { ...state, name: state.name ?? decodeURIComponent(NAME), status: 'gone', busy: false }; online = true; partial = '' }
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

function Tool({ item }) {
  const [open, setOpen] = useState(false)
  const status = item.result === undefined ? 'running' : item.isError ? 'failed' : 'ok'
  return <details class={`tool ${status}`} open={open} onToggle={(e) => setOpen(e.currentTarget.open)}>
    <summary><i class="dot" /><b>{toolName(item.name)}</b> <span class="dim clip">{String(summary(item.name, item.input))}</span>{status === 'failed' && <em>failed</em>}</summary>
    {open && <><ToolInput name={item.name} input={item.input} />{item.result && <pre class="out">{item.result}</pre>}</>}
  </details>
}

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

function Composer({ busy, open, commands }) {
  const [text, setText] = useState('')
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

// ---- page

const STATUS = { starting: 'Starting', released: 'Stopped', failed: 'Stopped', returned: 'In cs', gone: 'In cs' }
const MODES = { default: 'Ask before acting', acceptEdits: 'Accept file edits', plan: 'Plan only', auto: 'Auto' }

function App() {
  const [, tick] = useState(0)
  const [error, setError] = useState('')
  const scroller = useRef()
  const follow = useRef(true)
  useEffect(() => {
    redraw = () => tick((n) => n + 1)
    showError = setError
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
      removeEventListener('keydown', onKey)
      removeEventListener('pointerup', release)
      removeEventListener('pointercancel', release)
    }
  }, [])
  const waiting = view.items.filter((i) => i.kind === 'ask' && !i.outcome).length
  const label = state.name ?? ''
  useEffect(() => { document.title = `${waiting ? `(${waiting}) ` : ''}${label || 'Claude Squad'}` }, [waiting, label])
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
  const open = online && state.status === 'open'
  // The link cs registers for its notifications: it brings the cs window forward with
  // this session selected. It must be opened straight from the click.
  const backToCS = () => {
    location.href = `cs-focus:${encodeURIComponent(label)}`
    if (open) post('hand_back')
  }
  return <>
    <header class="top">
      <b title={state.cwd}>{label}</b>{state.title && <span class="clip">{state.title}</span>}
      <span class={`badge ${waiting ? 'wait' : state.busy ? 'busy' : ''}`}>{!online ? 'Disconnected' : waiting ? 'Needs you' : state.status !== 'open' ? STATUS[state.status] ?? state.status : state.busy ? state.activity === 'compacting' ? 'Compacting' : 'Working' : 'Idle'}</span>
      <span class="dim">{state.model} {state.plan && `· ${state.plan}`}</span>
      <span class="grow" />
      <select aria-label="Permission mode" value={state.mode} disabled={!open} onChange={(e) => post('mode', { mode: e.currentTarget.value })}>
        {Object.entries(MODES).map(([k, v]) => <option key={k} value={k}>{v}</option>)}
      </select>
      {state.fromCS && open && <button disabled={state.busy} title={state.busy ? 'Claude is working. Stop it or wait first.' : 'Continue this session in the cs terminal'} onClick={backToCS}>Back to cs</button>}
    </header>
    <main ref={scroller} onScroll={onScroll} onPointerDown={(e) => { pointer.down = e.button === 0 }}>
      <div class="log">
        {(partial ? [...view.items, { key: liveKey(view), kind: 'text', text: partial }] : view.items).map((item) => <Row key={item.key} item={item} />)}
        {state.busy && !partial && !waiting && <div class="thinking" aria-label="Claude is working"><i /><i /><i /></div>}
      </div>
    </main>
    <footer>
      {error && <div class="banner error" role="alert">{error}<button onClick={() => setError('')}>Dismiss</button></div>}
      {['released', 'failed'].includes(state.status) && <div class="banner"><div>Claude is not running for this session.</div>
        <button class="primary" onClick={() => { setError(''); post('start') }}>Start it again</button></div>}
      {['returned', 'gone'].includes(state.status) && <div class="banner"><div>This session continues in cs. Press <kbd>w</kbd> there to bring it back here.</div>
        <button onClick={backToCS}>Show it in cs</button></div>}
      <Composer busy={open && state.busy} open={open} commands={state.commands ?? []} />
    </footer>
  </>
}

render(<App />, document.getElementById('app'))
