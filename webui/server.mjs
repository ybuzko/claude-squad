import { randomBytes, timingSafeEqual } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { readFile, writeFile } from 'node:fs/promises'
import { realpathSync, statSync } from 'node:fs'
import http from 'node:http'
import { homedir } from 'node:os'
import path from 'node:path'
import { parseArgs } from 'node:util'
import { Session, UserError } from './session.mjs'

const HERE = import.meta.dirname
const FILES = {
  '/': ['src/index.html', 'text/html; charset=utf-8'],
  '/app.js': ['dist/app.js', 'text/javascript; charset=utf-8'],
  '/style.css': ['src/style.css', 'text/css; charset=utf-8'],
}
const HEADERS = {
  'content-security-policy': "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
  'x-content-type-options': 'nosniff',
  'referrer-policy': 'no-referrer',
  'cross-origin-resource-policy': 'same-origin',
  'cache-control': 'no-store',
}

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

const actions = {
  send: (s, b) => s.send(String(b.text ?? '')),
  shell: (s, b) => s.shell(String(b.command ?? ''), b.shared !== false),
  stop_shell: (s, b) => s.stopShell(b.id),
  decide: (s, b) => s.decide(b.id, b),
  interrupt: (s) => s.interrupt(),
  mode: (s, b) => s.setMode(b.mode),
  release: (s) => s.release(),
  take_back: (s) => {
    if (s.state.status !== 'released') throw new UserError('This session is already running here.')
    return s.open()
  },
}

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
// write needs our own Origin (cross-site requests).
export function createServer(session, token) {
  const runOnce = once()
  const server = http.createServer(async (req, res) => {
    const reply = (code, body = '', headers = {}) => res.writeHead(code, { ...HEADERS, ...headers }).end(body)
    const json = (code, body) => reply(code, JSON.stringify(body), { 'content-type': 'application/json' })
    try {
      const { port } = server.address()
      const hosts = [`127.0.0.1:${port}`, `localhost:${port}`]
      if (!hosts.includes(req.headers.host)) return reply(403, 'Wrong host')
      const url = new URL(req.url, `http://${req.headers.host}`)
      const cookieName = `cs_webui_${port}`

      if (req.method === 'GET' && url.pathname === '/' && url.searchParams.has('token')) {
        if (!same(url.searchParams.get('token'), token)) return reply(403, 'Wrong token')
        return reply(303, '', { location: '/', 'set-cookie': `${cookieName}=${token}; HttpOnly; SameSite=Strict; Path=/` })
      }
      const cookie = req.headers.cookie?.split(/;\s*/).find((c) => c.startsWith(`${cookieName}=`))?.slice(cookieName.length + 1)
      if (!same(cookie, token)) return reply(403, 'Open the link printed by the server.')

      if (req.method === 'POST') {
        if (req.headers.origin !== `http://${req.headers.host}`) return reply(403, 'Wrong origin')
        const name = url.pathname.replace('/api/', '')
        if (!Object.hasOwn(actions, name)) return reply(404)
        const body = await readJSON(req)
        await runOnce(req.headers['x-request-id'], async () => actions[name](session, body))
        return json(200, { ok: true })
      }
      if (req.method !== 'GET') return reply(405)
      if (url.pathname === '/api/events') return stream(session, req, res)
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

// Always replays from the start; the page swaps its list in one go.
function stream(session, req, res) {
  res.writeHead(200, { ...HEADERS, 'content-type': 'text/event-stream' })
  const write = (e) => res.write(`data: ${JSON.stringify(e)}\n\n`)
  write({ type: 'snapshot', events: session.events, state: session.state, partial: session.partial })
  session.listeners.add(write)
  const ping = setInterval(() => write({ type: 'ping' }), 10_000)
  req.on('close', () => { clearInterval(ping); session.listeners.delete(write) })
}

// Kept across restarts so an open tab reconnects. Delete the file to get a new one.
async function savedToken(file = path.join(homedir(), '.claude-squad', 'webui-token')) {
  const old = (await readFile(file, 'utf8').catch(() => '')).trim()
  if (old.length >= 32) return old
  const token = randomBytes(24).toString('base64url')
  await writeFile(file, token, { mode: 0o600 })
  return token
}

async function main() {
  const { values: o } = parseArgs({ options: {
    cwd: { type: 'string', default: process.cwd() },
    port: { type: 'string', default: '7433' },
    model: { type: 'string' },
    resume: { type: 'string' },
  } })
  const cwd = realpathSync(o.cwd)
  if (!statSync(cwd).isDirectory()) throw new Error(`${cwd} is not a directory`)
  const claudePath = realpathSync(execFileSync('bash', ['-c', 'command -v claude'], { encoding: 'utf8' }).trim())
  const session = new Session({ cwd, claudePath, model: o.model, resume: o.resume })
  const token = await savedToken()
  const server = createServer(session, token)
  await new Promise((ok, fail) => server.once('error', fail).listen(Number(o.port), '127.0.0.1', ok))
  console.log(`Working in ${cwd}\nOpen http://localhost:${server.address().port}/?token=${token}`)
  const quit = () => { session.shutdown(); process.exit(0) }
  process.on('SIGINT', quit).on('SIGTERM', quit)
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
