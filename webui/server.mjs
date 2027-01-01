import { randomBytes, timingSafeEqual } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { mkdir, readFile, rename, writeFile } from 'node:fs/promises'
import { realpathSync, statSync } from 'node:fs'
import http from 'node:http'
import { homedir } from 'node:os'
import path from 'node:path'
import { parseArgs } from 'node:util'
import { Session, UserError } from './session.mjs'
import { Activity } from './transcript.mjs'

const HERE = import.meta.dirname
const FILES = {
  '/app.js': ['dist/app.js', 'text/javascript; charset=utf-8'],
  '/style.css': ['src/style.css', 'text/css; charset=utf-8'],
  '/font.woff2': ['node_modules/@fontsource-variable/plus-jakarta-sans/files/plus-jakarta-sans-latin-wght-normal.woff2', 'font/woff2'],
}
const HEADERS = {
  'content-security-policy': "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
  'x-content-type-options': 'nosniff',
  'referrer-policy': 'no-referrer',
  'cross-origin-resource-policy': 'same-origin',
  'cache-control': 'no-store',
}
const LOGIN_MS = 60_000

const same = (a, b) => {
  const [x, y] = [Buffer.from(a ?? ''), Buffer.from(b)]
  return x.length === y.length && timingSafeEqual(x, y)
}

async function readJSON(req) {
  let body = ''
  for await (const chunk of req.setEncoding('utf8')) {
    body += chunk
    if (body.length > 2_000_000) throw new UserError('Message too large.')
  }
  try { return JSON.parse(body || '{}') } catch { throw new UserError('Bad JSON.') }
}

// The sessions this server holds, by cs session title. They are written to file, so a
// restarted server opens the same ones again.
export class Sessions {
  byName = new Map()
  watchers = new Set()
  previews = new Map()
  // What cs last sent: its session list, in its order.
  rows = []
  // Its archived sessions, null until it has sent them.
  archive = null
  syncedAt = 0
  wanted = new Map()
  saving = Promise.resolve()
  activity = new Activity()
  updated = new Map()
  constructor({ file, claudePath, engine, elsewhere }) { Object.assign(this, { file, claudePath, engine, elsewhere }) }

  add(spec) {
    const session = new Session({ ...spec, claudePath: this.claudePath, engine: this.engine, elsewhere: this.elsewhere })
    let last
    session.listeners.add((e) => {
      if (['state', 'ask', 'ask_done', 'gone'].includes(e.type)) this.changed()
      if (e.type !== 'state') return
      const now = JSON.stringify([e.state.sessionId, e.state.mode, e.state.status === 'returned', session.spec.model, session.spec.effort])
      if (now !== last) this.save()
      last = now
    })
    this.byName.set(spec.name, session)
    this.moved(spec.name)
    return session
  }

  async load() {
    const specs = JSON.parse(await readFile(this.file, 'utf8').catch(() => '[]'))
    for (const spec of specs) {
      const session = this.add(spec)
      if (!spec.returned) session.open().catch((err) => session.emit('error', { text: err.message }))
    }
  }

  save() {
    if (!this.file) return
    this.saving = this.saving.then(async () => {
      const specs = [...this.byName.values()].map((s) => ({
        ...s.spec, resume: s.state.sessionId, mode: s.state.mode, returned: s.state.status === 'returned',
      }))
      await writeFile(`${this.file}.tmp`, JSON.stringify(specs, null, 1), { mode: 0o600 })
      await rename(`${this.file}.tmp`, this.file)
    }).catch((err) => console.error('saving sessions:', err.message))
    return this.saving
  }

  // cs hands a session over, or asks for one it handed over before.
  async open({ name, title, cwd, session_id: resume, append_system_prompt: append, env }) {
    if (!name || !cwd || !resume) throw new UserError('name, cwd and session_id are required.')
    let session = this.byName.get(name)
    if (session?.state.status === 'open') return
    if (session?.state.status === 'starting') return session.opening
    session = this.add({ name, title, cwd: realpathSync(cwd), resume, append, fromCS: true, mode: session?.state.mode, model: session?.spec.model, effort: session?.spec.effort,
      env: Object.fromEntries(Object.entries(env ?? {}).filter(([k]) => k.startsWith('CS_'))) })
    try { await session.open() } catch (err) {
      this.byName.delete(name)
      this.moved(name)
      await this.save()
      throw err
    }
    await this.save()
  }

  // cs takes a session back. Returns the conversation to resume: /clear changes it.
  async release(name, force) {
    const session = this.byName.get(name)
    if (!session) return null
    if (session.state.status === 'starting') await session.opening.catch(() => {})
    if (session.state.status === 'open') await session.release({ force })
    this.byName.delete(name)
    this.moved(name)
    await this.save()
    return session.state.sessionId
  }

  tell(event) { for (const w of this.watchers) w.write(event) }
  moved(name) {
    for (const w of this.watchers) if (w.name === name) w.follow()
    this.changed()
  }
  csRuns() { return Date.now() - this.syncedAt < 5000 }

  // cs calls this every second with its list; it gets back what the server holds and
  // what the user asked for in a page.
  sync({ sessions = [], archive, notices = [] }) {
    this.rows = sessions
    if (archive) { this.archive = archive; this.tell(this.archiveView()) }
    this.syncedAt = Date.now()
    clearTimeout(this.csGone)
    this.csGone = setTimeout(() => this.changed(), 5100)
    this.csGone.unref()
    for (const n of notices) this.tell({ type: 'notice', name: n.name, text: n.text })
    for (const [name, { session }] of this.previews) {
      // Paused and resumed, or cleared: a preview follows the conversation cs has now.
      const row = this.row(name)
      if (row && row.session_id !== session.state.sessionId) { this.dropPreview(name); this.moved(name) }
    }
    for (const w of this.watchers) if (w.name) w.follow()
    this.changed()
    this.readActivity()
    const wanted = [...this.wanted].map(([name, w]) => ({ name, ...w }))
    this.wanted.clear()
    return { sessions: this.list(), wanted, need_archive: !this.archive }
  }
  row(name) { return this.rows.find((r) => r.name === name) ?? this.archived(name) }
  archived(name) { return this.archive?.find((r) => r.name === name) }
  archiveView() { return { type: 'archive', rows: this.archive.map(({ session_id, cwd, ...row }) => row) } }
  async readActivity() {
    if (this.reading) return
    this.reading = true
    try {
      for (const r of this.rows) {
        const at = await this.activity.read(this.byName.get(r.name)?.state.sessionId ?? r.session_id)
        if (at) this.updated.set(r.name, at)
      }
      this.changed()
    } catch (err) { console.error('reading activity:', err.message) } finally { this.reading = false }
  }
  want(name, request) { this.wanted.set(name, { ...this.wanted.get(name), ...request }) }

  // The list as pages show it. For sessions held here the server knows best.
  view() {
    const rows = this.rows.map(({ session_id, cwd, ...rest }) => {
      const row = { ...rest, updated: this.updated.get(rest.name) }
      return this.byName.has(row.name) ? { ...row, ...this.here(row.name) } : { ...row, web: false }
    })
    for (const [name, s] of this.byName) {
      if (!rows.some((r) => r.name === name)) rows.push({ name, id: name, title: s.state.title ?? '', ...this.here(name) })
    }
    return { type: 'sessions', cs: this.csRuns(), rows }
  }
  here(name) {
    const { state: s, asks } = this.byName.get(name)
    return { web: s.status !== 'returned', state: s.status === 'starting' ? 'working' : s.status !== 'open' ? 'stopped' : asks.size ? 'needs_you' : s.busy ? 'working' : 'idle' }
  }
  changed() {
    if (this.telling) return
    this.telling = setTimeout(() => {
      this.telling = null
      const view = this.view()
      const json = JSON.stringify(view)
      if (json !== this.told) this.tell(view)
      this.told = json
    }, 30)
  }

  // The session a page shows: the one held here, else a read-only look at the terminal's.
  target(name) {
    const held = this.byName.get(name)
    if (held) { this.dropPreview(name); return held }
    const row = this.row(name)
    if (!row) return null
    let p = this.previews.get(name)
    if (!p) {
      const session = new Session({ name, title: row.title, cwd: row.cwd, resume: row.session_id })
      p = { session }
      this.previews.set(name, p)
      session.watch().catch((err) => session.emit('error', { text: `Could not read the conversation: ${err.message}` }))
    }
    return p.session
  }
  dropPreview(name) {
    this.previews.get(name)?.session.unwatch()
    this.previews.delete(name)
  }
  dropUnseen() {
    for (const [name, { session }] of this.previews) if (!session.listeners.size) this.dropPreview(name)
  }

  list() {
    return [...this.byName.values()].map(({ spec, state, asks, turns, said }) => ({
      name: spec.name, status: state.status, busy: state.busy, waiting: asks.size > 0, session_id: state.sessionId,
      turns, ask: [...asks.keys()][0] ?? '', reason: asks.size ? askLine([...asks.values()][0]) : lastLine(said),
      viewed: [...this.watchers].some((w) => w.name === spec.name && w.visible),
    }))
  }
}

const lastLine = (s) => s.trim().split('\n').at(-1).trim().slice(0, 200)
const askLine = ({ tool, input }) => tool === 'AskUserQuestion' ? input.questions[0].question : `Claude needs your permission to use ${tool}`

const actions = {
  send: (s, b) => s.send(String(b.text ?? '')),
  shell: (s, b) => s.shell(String(b.command ?? ''), b.shared !== false),
  stop_shell: (s, b) => s.stopShell(b.id),
  decide: (s, b) => s.decide(b.id, b),
  interrupt: (s) => s.interrupt(),
  mode: (s, b) => s.setMode(b.mode),
  model: (s, b) => s.setModel(b.model),
  effort: (s, b) => s.setEffort(b.effort),
  start: (s) => s.open(),
  // cs polls for sessions marked returned and resumes them in the terminal.
  hand_back: async (s) => {
    if (!s.spec.fromCS) throw new UserError('This session did not come from cs.')
    if (s.state.status === 'open') await s.release()
    s.patch({ status: 'returned' })
  },
}

// What only cs can do; it asks for these on its next sync.
const forCS = { move: 'move sessions here', pause: 'pause sessions', archive: 'archive sessions', restore: 'restore sessions' }

// Runs each request id once: a retry whose first try did arrive gets the same outcome.
function once() {
  const seen = new Map()
  return (id, run) => {
    if (!id) return run()
    if (!seen.has(id)) {
      seen.set(id, run())
      if (seen.size > 500) seen.delete(seen.keys().next().value)
    }
    return seen.get(id)
  }
}

// This port can run shell commands, and any website can send requests to localhost.
// Every request therefore needs the right Host (DNS rebinding) and the token, and every
// write from a browser needs our own Origin (cross-site requests). cs sends the token as
// a header, which a browser cannot do for another site.
export function createServer(sessions, token) {
  const runOnce = once()
  const logins = new Map()
  const login = (name) => {
    const code = randomBytes(24).toString('base64url')
    logins.set(code, { name, until: Date.now() + LOGIN_MS })
    setTimeout(() => logins.delete(code), LOGIN_MS).unref()
    return `/login?code=${code}`
  }
  const control = {
    'GET sessions': () => ({ sessions: sessions.list() }),
    'POST sync': (b) => sessions.sync(b),
    'POST open': async (b) => { await sessions.open(b); return { path: login(b.name) } },
    'POST send': (b) => ({ sent: sessions.byName.get(b.name)?.deliver(String(b.text ?? '')) ?? false }),
    'POST release': async (b) => ({ session_id: await sessions.release(b.name, !!b.force) }),
  }

  const server = http.createServer(async (req, res) => {
    const reply = (code, body = '', headers = {}) => res.writeHead(code, { ...HEADERS, ...headers }).end(body)
    const json = (code, body) => reply(code, JSON.stringify(body), { 'content-type': 'application/json' })
    try {
      const { port } = server.address()
      const hosts = [`127.0.0.1:${port}`, `localhost:${port}`]
      if (!hosts.includes(req.headers.host)) return reply(403, 'Wrong host')
      const url = new URL(req.url, `http://${req.headers.host}`)
      const cookieName = `cs_webui_${port}`
      const signIn = `${cookieName}=${token}; HttpOnly; SameSite=Strict; Path=/; Max-Age=2592000`

      if (url.pathname.startsWith('/ctl/')) {
        if (!same(req.headers.authorization, `Bearer ${token}`)) return reply(403, 'Wrong token')
        const run = control[`${req.method} ${url.pathname.slice(5)}`]
        return run ? json(200, await run(req.method === 'POST' ? await readJSON(req) : {})) : reply(404)
      }

      // Logging in: a short-lived code from cs, or the link a standalone server prints.
      // A code can be used twice, as the relay may drop the first reply.
      const code = url.pathname === '/login' && logins.get(url.searchParams.get('code'))
      if (req.method === 'GET' && (code || url.searchParams.has('token'))) {
        if (!code && !same(url.searchParams.get('token'), token)) return reply(403, 'Wrong token')
        // A standalone server has one session.
        const only = code ? code.name : sessions.byName.size === 1 && !sessions.csRuns() ? [...sessions.byName.keys()][0] : ''
        return reply(303, '', {
          location: only ? `/s/${encodeURIComponent(only)}` : '/',
          'set-cookie': signIn,
        })
      }
      const cookie = req.headers.cookie?.split(/;\s*/).find((c) => c.startsWith(`${cookieName}=`))?.slice(cookieName.length + 1)
      if (!same(cookie, token)) return reply(403, 'Not signed in. Open the session from cs with w.')

      const [, area, name, action] = url.pathname.split('/').map(decodeURIComponent)
      const session = sessions.byName.get(name)
      if (req.method === 'POST') {
        if (req.headers.origin !== `http://${req.headers.host}`) return reply(403, 'Wrong origin')
        if (area === 'api' && action === 'visible') {
          const { tab, visible } = await readJSON(req)
          for (const w of sessions.watchers) if (w.tab === tab) w.visible = !!visible
          if (visible && name) sessions.want(name, { seen: true })
          return json(200, { ok: true })
        }
        if (area !== 'api' || !Object.hasOwn(forCS, action ?? '') && !Object.hasOwn(actions, action ?? '')) return reply(404)
        const body = await readJSON(req)
        if (Object.hasOwn(forCS, action)) {
          if (action === 'move' && session) return json(200, { ok: true })
          if (!sessions.csRuns()) throw new UserError(`cs is not running. Start it to ${forCS[action]}.`)
          if (!(action === 'restore' ? sessions.archived(name) : sessions.rows.some((r) => r.name === name))) throw new UserError('cs does not have this session.')
          sessions.want(name, { [action]: true, force: !!body.force })
          return json(200, { ok: true })
        }
        if (!session) throw new UserError('This session is back in cs.')
        await runOnce(req.headers['x-request-id'], async () => actions[action](session, body))
        return json(200, { ok: true })
      }
      if (req.method !== 'GET') return reply(405)
      if (area === 'api' && action === 'events') return stream(sessions, name, url.searchParams, req, res)
      if (url.pathname === '/' || area === 's' && name && !action) {
        return reply(200, await readFile(path.join(HERE, 'src/index.html')), { 'content-type': 'text/html; charset=utf-8', 'set-cookie': signIn })
      }
      if (!Object.hasOwn(FILES, url.pathname)) return reply(404)
      const [file, type] = FILES[url.pathname]
      return reply(200, await readFile(path.join(HERE, file)), { 'content-type': type })
    } catch (err) {
      if (!(err instanceof UserError)) console.error(err)
      if (!res.headersSent) json(err instanceof UserError ? 400 : 500, { error: err.message })
    }
  })
  // Fewer new connections through the WSL relay, and none closed just as one is reused.
  server.keepAliveTimeout = 10 * 60_000
  return server
}

// Follows the session of that name, also when it leaves and comes back. Always replays
// from the start; the page swaps its list in one go.
function stream(sessions, name, query, req, res) {
  res.writeHead(200, { ...HEADERS, 'content-type': 'text/event-stream' })
  const write = (e) => res.write(`data: ${JSON.stringify(e)}\n\n`)
  let session
  const watcher = {
    name, write,
    // cs does not archive a session by itself while a tab in view shows it.
    tab: query.get('tab'), visible: query.get('visible') !== '0',
    follow() {
      const next = sessions.target(name)
      if (next === session) return
      session?.listeners.delete(write)
      session = next
      if (!session) return write({ type: 'gone' })
      write({ type: 'snapshot', events: session.events, state: session.state, partial: session.partial })
      session.listeners.add(write)
    },
  }
  sessions.watchers.add(watcher)
  write(sessions.view())
  if (sessions.archive) write(sessions.archiveView())
  if (name) {
    watcher.follow()
    sessions.want(name, { seen: true })
  }
  const ping = setInterval(() => write({ type: 'ping' }), 10_000)
  req.on('close', () => {
    clearInterval(ping)
    sessions.watchers.delete(watcher)
    session?.listeners.delete(write)
    sessions.dropUnseen()
  })
}

// Kept across restarts so an open tab reconnects. Delete the file to get a new one.
async function savedToken(file) {
  const old = (await readFile(file, 'utf8').catch(() => '')).trim()
  if (old.length >= 32) return old
  const token = randomBytes(24).toString('base64url')
  await writeFile(file, token, { mode: 0o600 })
  return token
}

async function main() {
  const { values: o } = parseArgs({ options: {
    port: { type: 'string', default: '7433' },
    'state-dir': { type: 'string', default: path.join(homedir(), '.claude-squad') },
    // Standalone use, without cs:
    cwd: { type: 'string' },
    model: { type: 'string' },
    resume: { type: 'string' },
  } })
  await mkdir(o['state-dir'], { recursive: true })
  const claudePath = realpathSync(execFileSync('bash', ['-c', 'command -v claude'], { encoding: 'utf8' }).trim())
  const token = await savedToken(path.join(o['state-dir'], 'webui-token'))
  const sessions = new Sessions({ claudePath,
    // Standalone sessions are not remembered.
    file: o.cwd ? null : path.join(o['state-dir'], 'webui-sessions.json') })
  const server = createServer(sessions, token)
  // Listening first: a second server fails here, before it opens anything.
  await new Promise((ok, fail) => server.once('error', fail).listen(Number(o.port), '127.0.0.1', ok))
  const quit = () => { for (const s of sessions.byName.values()) s.shutdown(); process.exit(0) }
  process.on('SIGINT', quit).on('SIGTERM', quit)
  console.log(`${new Date().toISOString()} listening on port ${server.address().port}`)
  if (!o.cwd) return sessions.load()

  const cwd = realpathSync(o.cwd)
  if (!statSync(cwd).isDirectory()) throw new Error(`${cwd} is not a directory`)
  const session = sessions.add({ name: path.basename(cwd), cwd, model: o.model, resume: o.resume })
  console.log(`Open http://localhost:${server.address().port}/?token=${token}`)
  try {
    await session.open()
    console.log(`Claude is ready, billed to: ${session.state.plan}`)
  } catch (err) {
    console.error(err.message)
    session.emit('error', { text: err.message })
  }
}

if (process.argv[1] && realpathSync(process.argv[1]) === realpathSync(import.meta.filename)) {
  main().catch((err) => { console.error(err.message); process.exit(1) })
}
