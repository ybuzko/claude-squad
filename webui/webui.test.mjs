import { appendFileSync, mkdirSync as mkdirs, writeFileSync as writeFile } from 'node:fs'
import assert from 'node:assert/strict'
import http from 'node:http'
import { mkdtempSync, readFileSync, writeFileSync } from 'node:fs'
import { tmpdir } from 'node:os'
import path from 'node:path'
import { test } from 'node:test'
import { billingProblem, planEnv } from './engine.mjs'
import { Activity, Transcript } from './transcript.mjs'
import { createServer, Sessions } from './server.mjs'
import { openElsewhere, Session } from './session.mjs'

const until = async (fn) => {
  for (let i = 0; i < 300; i++) { const v = fn(); if (v) return v; await new Promise((r) => setTimeout(r, 10)) }
  throw new Error('timed out')
}

async function setup() {
  const sent = []
  let hooks
  const engine = {
    start: async (o) => {
      hooks = o
      return { plan: 'Team', commands: [], send: (t) => sent.push(t), note: (t) => { sent.push(`note:${t}`); o.onMessage({ type: 'result', subtype: 'success' }) },
        interrupt: async () => {}, setMode: async () => {}, close: () => o.onClosed({ expected: true }) }
    },
  }
  const session = new Session({ name: 'A 1', cwd: tmpdir(), engine, elsewhere: async () => null })
  await session.open()
  const ask = (tool, input, extra) => {
    const ac = new AbortController()
    const result = hooks.onPermission(tool, input, { signal: ac.signal, toolUseID: 't', ...extra })
    return { ac, result, id: session.events.at(-1).id }
  }
  return { session, sent, ask, hooks }
}

test('billing: only a Claude plan login is accepted', () => {
  const plan = { apiProvider: 'firstParty', subscriptionType: 'Claude Team' }
  assert.equal(billingProblem(plan), null)
  assert.match(billingProblem({ ...plan, apiKeySource: 'ANTHROPIC_API_KEY' }), /API key/)
  assert.match(billingProblem({ apiProvider: 'firstParty' }), /subscription/)
  assert.match(billingProblem({ ...plan, apiProvider: 'bedrock' }), /bedrock/)
  assert.match(billingProblem(undefined), /unknown/)
  assert.deepEqual(planEnv({ PATH: 'x', ANTHROPIC_API_KEY: 'k', CLAUDE_CODE_USE_BEDROCK: '1', CS_STATUS_KEY: 's', CLAUDECODE: '1' }), { PATH: 'x' })
})

test('approvals: allow, deny with a reason, and only one answer each', async () => {
  const { session, sent, ask } = await setup()
  const a = ask('Bash', { command: 'ls' })
  session.decide(a.id, { decision: 'allow' })
  assert.deepEqual(await a.result, { behavior: 'allow', updatedInput: { command: 'ls' } })
  assert.throws(() => session.decide(a.id, { decision: 'deny' }), /already answered/)
  const d = ask('Bash', { command: 'rm x' })
  assert.throws(() => session.decide(d.id, { decision: 'nonsense' }), /Unknown/)
  session.decide(d.id, { decision: 'deny', message: 'use trash' })
  const r = await d.result
  assert.equal(r.behavior, 'deny')
  assert.doesNotMatch(r.message, /use trash/)
  assert.deepEqual(sent, ['use trash'])
})

test('approvals: session rule stays out of settings files, and is refused when not offered', async () => {
  const { session, ask } = await setup()
  const suggestions = [{ type: 'addRules', behavior: 'allow', destination: 'localSettings', rules: [{ toolName: 'Bash', ruleContent: 'ls' }] }, { type: 'setMode', mode: 'acceptEdits', destination: 'session' }]
  const a = ask('Bash', { command: 'ls' }, { suggestions })
  session.decide(a.id, { decision: 'allow_session' })
  assert.deepEqual((await a.result).updatedPermissions, [{ type: 'addRules', behavior: 'allow', destination: 'session', rules: suggestions[0].rules }])
  const b = ask('Bash', { command: 'ls' }, { suggestions, suppressAlwaysAllowRule: true })
  assert.throws(() => session.decide(b.id, { decision: 'allow_session' }), /Unknown/)
})

test('approvals: cancelled by Claude or by the session closing', async () => {
  const { session, ask, hooks } = await setup()
  const a = ask('Bash', { command: 'ls' })
  a.ac.abort()
  assert.equal((await a.result).behavior, 'deny')
  const b = ask('Bash', { command: 'ls' })
  hooks.onClosed({ expected: false, error: new Error('crash') })
  assert.equal((await b.result).behavior, 'deny')
  assert.equal(session.events.at(-1).type, 'error')
})

test('questions need every answer and cannot be approved blindly', async () => {
  const { session, ask } = await setup()
  const q = ask('AskUserQuestion', { questions: [{ question: 'A?' }, { question: 'B?' }] })
  assert.throws(() => session.decide(q.id, { decision: 'allow' }), /question/)
  assert.throws(() => session.decide(q.id, { decision: 'answer', answers: { 'A?': 'x' } }), /every/)
  session.decide(q.id, { decision: 'answer', answers: { 'A?': 'x', 'B?': 'y' } })
  assert.deepEqual((await q.result).updatedInput.answers, { 'A?': 'x', 'B?': 'y' })
})

test('! output reaches Claude with the next message, !! never does', async () => {
  const { session, sent } = await setup()
  session.shell('echo shared-out; echo err >&2; exit 3', true)
  session.shell('echo private-out', false)
  await until(() => session.shells.size === 0)
  assert.equal(session.events.find((e) => e.type === 'shell_end' && e.code === 3).code, 3)
  session.send('/context')
  assert.equal(sent[0], '/context')
  session.send('hello')
  assert.match(sent[1], /shared-out[\s\S]*err[\s\S]*exit code 3[\s\S]*hello$/)
  assert.doesNotMatch(sent.join(), /private-out/)
  session.send('again')
  assert.equal(sent[2], 'again')
})

test('interrupting shows no error, a failed turn does', async () => {
  const { session, hooks } = await setup()
  const last = () => session.events.at(-1)
  session.send('x')
  await session.interrupt()
  hooks.onMessage({ type: 'result', subtype: 'error_during_execution', is_error: true })
  assert.deepEqual([last().type, last().text], ['info', 'Interrupted'])
  session.send('y')
  hooks.onMessage({ type: 'result', subtype: 'error_during_execution', is_error: true })
  assert.deepEqual([last().type, last().text], ['error', 'error_during_execution'])
})

test('! can be stopped, including what it started', async () => {
  const { session } = await setup()
  const id = session.shell('sleep 54321 & sleep 54321; echo no', true)
  await new Promise((r) => setTimeout(r, 100))
  session.stopShell(id)
  await until(() => session.shells.size === 0)
  assert.doesNotMatch(JSON.stringify(session.events.filter((e) => e.type === 'shell_out')), /no/)
})

test('a conversation open in a terminal cannot be taken back', async () => {
  const { session } = await setup()
  session.state.sessionId = 'abc'
  await session.release()
  assert.equal(session.state.status, 'released')
  session.elsewhere = async () => 42
  await assert.rejects(session.open(), /pid 42/)
  assert.throws(() => session.send('x'), /not running here/)
})

test('finds a running Claude by its session file, not a dead or reused pid', async () => {
  const dir = mkdtempSync(path.join(tmpdir(), 'cs-webui-'))
  const { pid } = process
  const procStart = readFileSync(`/proc/${pid}/stat`, 'utf8').split(') ').pop().split(' ')[19]
  const write = (s) => writeFileSync(path.join(dir, `${pid}.json`), JSON.stringify({ pid, sessionId: 'conv-1', ...s }))
  write({ procStart })
  assert.equal(await openElsewhere('conv-1', dir), pid)
  assert.equal(await openElsewhere('conv-2', dir), null)
  write({ procStart: '1' })
  assert.equal(await openElsewhere('conv-1', dir), null)
})

test('server rejects wrong host, origin and token', async (t) => {
  const { session } = await setup()
  const sessions = new Sessions({ file: path.join(mkdtempSync(path.join(tmpdir(), 'cs-webui-')), 's.json') })
  sessions.byName.set('A 1', session)
  const server = createServer(sessions, 'tok')
  await new Promise((r) => server.listen(0, '127.0.0.1', r))
  t.after(() => { server.closeAllConnections(); server.close() })
  const { port } = server.address()
  const call = (method, path, headers, body) => new Promise((resolve, reject) => {
    const req = http.request({ port, host: '127.0.0.1', method, path, headers }, (res) => { res.resume(); resolve(res) })
    req.on('error', reject).end(body)
  })
  const good = { host: `localhost:${port}`, origin: `http://localhost:${port}`, cookie: `cs_webui_${port}=tok` }
  const shell = async (headers) => (await call('POST', '/api/A%201/shell', headers, '{"command":"true"}')).statusCode
  assert.equal(await shell(good), 200)
  const shells = () => session.events.filter((e) => e.type === 'shell').length
  const before = shells()
  const retry = { ...good, 'x-request-id': 'r1' }
  assert.deepEqual(await Promise.all([shell(retry), shell(retry), shell(retry)]), [200, 200, 200])
  assert.equal(shells(), before + 1, 'a retried request runs once')
  assert.equal(await shell({ ...good, host: `evil.test:${port}` }), 403)
  assert.equal(await shell({ ...good, origin: 'https://evil.test' }), 403)
  assert.equal(await shell({ host: good.host, cookie: good.cookie }), 403)
  assert.equal(await shell({ ...good, cookie: `cs_webui_${port}=bad` }), 403)
  assert.equal((await call('GET', '/api/A%201/events', { host: good.host })).statusCode, 403)
  assert.equal((await call('GET', '/?token=bad', { host: good.host })).statusCode, 403)
  const login = await call('GET', '/?token=tok', { host: good.host })
  assert.equal(login.statusCode, 303)
  assert.match(login.headers['set-cookie'][0], /HttpOnly; SameSite=Strict/)
  assert.equal((await call('GET', '/../server.mjs', good)).statusCode, 404)
})

test('cs hands a session over and takes it back', async (t) => {
  const file = path.join(mkdtempSync(path.join(tmpdir(), 'cs-webui-')), 's.json')
  const started = []
  let current
  const engine = { start: async (o) => {
    current = o
    started.push(o)
    return { plan: 'Team', commands: [], send: () => {}, note: () => {}, interrupt: async () => {}, setMode: async () => {}, close: () => o.onClosed({ expected: true }) }
  } }
  const make = () => new Sessions({ file, engine, elsewhere: async () => null })
  const sessions = make()
  const server = createServer(sessions, 'tok')
  await new Promise((r) => server.listen(0, '127.0.0.1', r))
  t.after(() => { server.closeAllConnections(); server.close() })
  const base = `http://127.0.0.1:${server.address().port}`
  const ctl = async (method, action, body, token = 'tok') => {
    const res = await fetch(`${base}/ctl/${action}`, { method, headers: { authorization: `Bearer ${token}` }, body: body && JSON.stringify(body) })
    return { status: res.status, ...await res.json().catch(() => ({})) }
  }
  const spec = { name: 'TSA-1', title: 'T', cwd: tmpdir(), session_id: 'c1', append_system_prompt: 'recap', env: { CS_STATUS_KEY: 'TSA-1', PATH: 'evil' } }
  assert.equal((await ctl('POST', 'open', spec, 'bad')).status, 403)
  const { path: login } = await ctl('POST', 'open', spec)
  assert.deepEqual([current.resume, current.append, current.env], ['c1', 'recap', { CS_STATUS_KEY: 'TSA-1' }])
  await ctl('POST', 'open', spec)
  assert.equal(started.length, 1, 'opening again is harmless')

  const res = await fetch(base + login, { redirect: 'manual' })
  assert.deepEqual([res.status, res.headers.get('location')], [303, '/s/TSA-1'])
  assert.equal((await fetch(`${base}/login?code=nope`)).status, 403)

  current.onMessage({ type: 'system', subtype: 'init', session_id: 'c2' }) // as after /clear
  sessions.byName.get('TSA-1').send('hi')
  assert.match((await ctl('POST', 'release', { name: 'TSA-1' })).error, /working/)
  await sessions.saving
  const again = make()
  await again.load()
  await again.byName.get('TSA-1').opening
  assert.equal(started.length, 2, 'a restarted server opens it again')
  assert.equal(started[1].resume, 'c2')

  assert.equal((await ctl('POST', 'release', { name: 'TSA-1', force: true })).session_id, 'c2')
  assert.deepEqual((await ctl('GET', 'sessions')).sessions, [])
  assert.equal((await ctl('POST', 'release', { name: 'TSA-1' })).session_id, null)

  // A tab left open follows the session when it comes back.
  const tab = await fetch(`${base}/api/TSA-1/events`, { headers: { cookie: `cs_webui_${server.address().port}=tok` } })
  const reader = tab.body.pipeThrough(new TextDecoderStream()).getReader()
  let got = ''
  const see = async (what) => { while (!got.includes(what)) got += (await reader.read()).value }
  await see('"type":"gone"')
  setImmediate(() => ctl('POST', 'open', spec))
  await see('"status":"open"')
  await reader.cancel()

  // Back to cs from the page: listed as returned until cs collects it, never reopened.
  await ctl('POST', 'open', spec)
  await fetch(`${base}/api/TSA-1/hand_back`, { method: 'POST', headers: { origin: base, cookie: `cs_webui_${server.address().port}=tok` } })
  assert.equal((await ctl('GET', 'sessions')).sessions[0].status, 'returned')
  await sessions.saving
  const n = started.length
  await make().load()
  assert.equal(started.length, n)
  assert.equal((await ctl('POST', 'release', { name: 'TSA-1' })).session_id, 'c1')
})

// A fake ~/.claude with one conversation; returns its file.
function conversation(t, id, lines) {
  const dir = mkdtempSync(path.join(tmpdir(), 'cs-webui-'))
  const before = process.env.CLAUDE_CONFIG_DIR
  process.env.CLAUDE_CONFIG_DIR = dir
  t.after(() => { if (before === undefined) delete process.env.CLAUDE_CONFIG_DIR; else process.env.CLAUDE_CONFIG_DIR = before })
  mkdirs(path.join(dir, 'projects/p'), { recursive: true })
  const file = path.join(dir, 'projects/p', `${id}.jsonl`)
  writeFile(file, lines.map((l) => JSON.stringify(l) + '\n').join(''))
  return file
}
const line = (type, uuid, parentUuid, content, more) => ({ type, uuid, parentUuid, message: { content }, ...more })
const texts = (ms) => ms.map((m) => typeof m.message?.content === 'string' ? m.message.content : m.subtype ?? m.message.content[0].type)

test('a transcript goes back past compaction, without what was rewound', async (t) => {
  const file = conversation(t, 'c1', [
    line('user', 'a', null, 'first'),
    line('assistant', 'b', 'a', 'answer'),
    line('user', 'x', 'b', 'rewound'),
    line('assistant', 'y', 'x', 'rewound answer'),
    { type: 'system', subtype: 'compact_boundary', uuid: 'c', parentUuid: null, logicalParentUuid: 'b' },
    line('user', 'd', 'c', 'summary', { isCompactSummary: true }),
    line('user', 'm', 'd', 'meta', { isMeta: true }),
    { type: 'assistant', uuid: 'n', parentUuid: 'm', message: { model: '<synthetic>', content: [{ type: 'text', text: 'No response requested.' }] } },
    line('assistant', 'e', 'm', [{ type: 'tool_use', id: '1' }]),
    line('assistant', 'f', 'e', [{ type: 'tool_use', id: '2' }]),
    line('user', 'g', 'e', [{ type: 'tool_result', tool_use_id: '1' }]),
    line('user', 'h', 'f', [{ type: 'tool_result', tool_use_id: '2' }]),
    { type: 'attachment', uuid: 'q', parentUuid: 'h', attachment: { type: 'queued_command', commandMode: 'prompt', prompt: 'typed meanwhile' } },
    line('assistant', 'i', 'q', 'last é'),
  ])
  const tr = new Transcript('c1')
  assert.deepEqual(texts(await tr.read()), ['first', 'answer', 'compact_boundary', 'tool_use', 'tool_use', 'tool_result', 'tool_result', 'typed meanwhile', 'last é'])
  assert.deepEqual(await tr.read(), [])
  // Written in two halves, split inside a character.
  const more = Buffer.from(JSON.stringify(line('user', 'j', 'i', 'naïve')) + '\n')
  const cut = more.indexOf(0xc3) + 1
  appendFileSync(file, more.subarray(0, cut))
  assert.deepEqual(await tr.read(), [])
  appendFileSync(file, more.subarray(cut))
  assert.deepEqual(texts(await tr.read()), ['naïve'])

  const end = new Transcript('c1', 400)
  const last = texts(await end.read())
  assert.ok(end.cut && last.length < 5 && last.at(-1) === 'naïve')
  assert.deepEqual(await new Transcript('../c1').read(), [])
})

test('the page lists the sessions of cs, follows one in the terminal, and asks to move it', async (t) => {
  const file = conversation(t, 'c1', [line('user', 'a', null, 'hello there')])
  const engine = { start: async (o) => ({ plan: 'Team', commands: [], close: () => o.onClosed({ expected: true }) }) }
  const sessions = new Sessions({ file: null, engine, elsewhere: async () => null })
  const server = createServer(sessions, 'tok')
  await new Promise((r) => server.listen(0, '127.0.0.1', r))
  t.after(() => { server.closeAllConnections(); server.close() })
  const { port } = server.address()
  const base = `http://127.0.0.1:${port}`
  const headers = { origin: base, cookie: `cs_webui_${port}=tok` }
  const ctl = async (action, body) => (await fetch(`${base}/ctl/${action}`, { method: 'POST', headers: { authorization: 'Bearer tok' }, body: JSON.stringify(body) })).json()
  const row = { name: 'TSA-1', id: 'TSA-1', title: 'T', state: 'idle', session_id: 'c1', cwd: tmpdir() }

  assert.equal((await fetch(`${base}/api/TSA-1/move`, { method: 'POST', headers })).status, 400, 'cs is not running')
  const tab = await fetch(`${base}/api/TSA-1/events`, { headers })
  const reader = tab.body.pipeThrough(new TextDecoderStream()).getReader()
  let got = ''
  const see = async (what) => { while (!got.includes(what)) got += (await reader.read()).value; got = got.slice(got.indexOf(what) + what.length) }
  await see('"type":"gone"')

  assert.deepEqual((await ctl('sync', { sessions: [row, { ...row, name: 'other', session_id: 'c9' }] })).wanted, [{ name: 'TSA-1', seen: true }])
  await see('hello there')
  await see('"type":"sessions","cs":true')
  assert.doesNotMatch(JSON.stringify(sessions.view()), /session_id|cwd/)
  appendFileSync(file, JSON.stringify(line('assistant', 'b', 'a', [{ type: 'text', text: 'from the terminal' }])) + '\n')
  await see('from the terminal')

  assert.equal((await fetch(`${base}/api/TSA-1/send`, { method: 'POST', headers, body: '{"text":"x"}' })).status, 400, 'read-only')
  await fetch(`${base}/api/TSA-1/move`, { method: 'POST', headers, body: '{"force":true}' })
  assert.deepEqual((await ctl('sync', { sessions: [row], notices: [{ name: 'TSA-1', text: 'cannot now' }] })).wanted, [{ name: 'TSA-1', move: true, force: true }])
  await see('cannot now')
  assert.deepEqual((await ctl('sync', { sessions: [row] })).wanted, [], 'asked once')

  await fetch(`${base}/api/TSA-1/archive`, { method: 'POST', headers })
  assert.deepEqual((await ctl('sync', { sessions: [row] })).wanted, [{ name: 'TSA-1', archive: true, force: false }])
  assert.equal((await fetch(`${base}/api/nope/pause`, { method: 'POST', headers })).status, 400)

  await ctl('open', { name: 'TSA-1', cwd: tmpdir(), session_id: 'c1' })
  await see('"status":"open"')
  assert.equal(sessions.previews.size, 0)
  const viewed = async () => (await ctl('sync', { sessions: [row] })).sessions[0].viewed
  assert.equal(await viewed(), true)
  assert.deepEqual([sessions.view().rows[0].web, sessions.view().rows[0].state], [true, 'idle'])
  await ctl('release', { name: 'TSA-1' })
  await see('"status":"terminal"')
  await reader.cancel()
  await until(() => sessions.previews.size === 0)
})

test('the page shows archived sessions and restores them', async (t) => {
  conversation(t, 'c2', [line('user', 'a', null, 'old talk')])
  const sessions = new Sessions({ file: null, engine: {}, elsewhere: async () => null })
  const server = createServer(sessions, 'tok')
  await new Promise((r) => server.listen(0, '127.0.0.1', r))
  t.after(() => { server.closeAllConnections(); server.close() })
  const base = `http://127.0.0.1:${server.address().port}`
  const headers = { origin: base, cookie: `cs_webui_${server.address().port}=tok` }
  const old = { name: 'TSA-2', id: 'TSA-2', title: 'Old', state: 'archived', updated: 5, session_id: 'c2', cwd: '/gone' }
  assert.equal(sessions.sync({ sessions: [] }).need_archive, true)
  assert.equal(sessions.sync({ sessions: [], archive: [old] }).need_archive, false)
  assert.equal(sessions.sync({ sessions: [] }).need_archive, false)

  const tab = await fetch(`${base}/api/TSA-2/events?tab=x&visible=1`, { headers })
  const reader = tab.body.pipeThrough(new TextDecoderStream()).getReader()
  let got = ''
  while (!got.includes('old talk')) got += (await reader.read()).value
  assert.match(got, /"type":"archive","rows":\[\{"name":"TSA-2"/)
  assert.doesNotMatch(got, /\/gone.*"type":"archive"/)
  const post = (action, body) => fetch(`${base}/api/TSA-2/${action}`, { method: 'POST', headers, body: JSON.stringify(body ?? {}) })
  await post('visible', { tab: 'x', visible: false })
  assert.equal([...sessions.watchers][0].visible, false)
  assert.equal((await post('move')).status, 400, 'an archived one is restored, not moved')
  assert.equal((await post('restore')).status, 200)
  assert.deepEqual(sessions.sync({ sessions: [] }).wanted, [{ name: 'TSA-2', seen: true, restore: true, force: false }])
  await reader.cancel()
})

test('tool calls between responses fold into one described row', async () => {
  const { fold, describe } = await import('./src/tools.js')
  const t = (key, name, input = {}, more = {}) => ({ key, kind: 'tool', name, input, ...more })
  const ask = (key, tool, outcome) => ({ key, kind: 'ask', ask: { tool }, outcome })
  const rows = fold([
    { key: 'u', kind: 'user' },
    t('1', 'Read', { file_path: 'a' }), t('2', 'Read', { file_path: 'a' }), t('3', 'Read', { file_path: 'b' }), t('4', 'Bash'), ask('5', 'Bash', 'allowed'),
    { key: 'x', kind: 'text' },
    t('6', 'mcp__claude_ai_Linear__get_issue'), t('7', 'mcp__claude_ai_Linear__list_comments'), t('8', 'ToolSearch'),
    ask('9', 'Bash'),
    t('10', 'Agent'), { key: '11', kind: 'text', sub: true }, t('12', 'Bash', {}, { sub: true }),
    t('13', 'ExitPlanMode'),
  ])
  assert.deepEqual(rows.map((r) => r.kind === 'tools' ? describe(r.items) : r.key),
    ['u', 'Read 2 files, ran 1 shell command', 'x', 'Called Linear 2 times', '9', 'Ran 1 agent', '13'])
  assert.equal(rows[1].key, 'g-1')
})

test('a session starts in auto mode unless another was chosen', () => {
  assert.equal(new Session({ name: 'A' }).state.mode, 'auto')
  assert.equal(new Session({ name: 'A', mode: 'default' }).state.mode, 'default')
})

test('activity is when something was last said, not when the file changed', async (t) => {
  const said = { ...line('user', 'a', null, 'hi'), timestamp: '2026-01-02T03:04:05.000Z' }
  const file = conversation(t, 'c7', [said, { ...line('user', 'b', 'a', 'meta', { isMeta: true }), timestamp: '2026-05-05T00:00:00.000Z' }])
  const activity = new Activity()
  assert.equal(await activity.read('c7'), Date.parse(said.timestamp))
  appendFileSync(file, JSON.stringify({ ...line('assistant', 'c', 'a', []), timestamp: '2026-01-02T04:00:00.000Z' }) + '\n')
  assert.equal(await activity.read('c7'), Date.parse('2026-01-02T04:00:00.000Z'))
  assert.equal(await activity.read('none'), null)
})

test('model and effort switch and are remembered', async () => {
  let now = { model: 'claude-opus', effort: 'medium' }
  const engine = { start: async () => ({ commands: [], models: [{ value: 'opus', id: 'claude-opus' }, { value: 'sonnet', id: 'claude-sonnet' }],
    current: async () => now, setModel: async (m) => { now = { ...now, model: `claude-${m}` } }, setEffort: async (effort) => { now = { ...now, effort } } }) }
  const session = new Session({ name: 'A', cwd: tmpdir(), engine, elsewhere: async () => null })
  await session.open()
  await until(() => session.state.model === 'claude-opus')
  await session.setModel('sonnet')
  await session.setEffort('low')
  assert.deepEqual([session.state.model, session.state.effort, session.spec.model, session.spec.effort], ['claude-sonnet', 'low', 'sonnet', 'low'])
  await assert.rejects(session.setModel('gpt'), /Unknown model/)
  await assert.rejects(session.setEffort('huge'), /Unknown effort/)
})

test('cs hands over a message only while Claude waits for one', async () => {
  const sent = []
  const session = new Session({ name: 'A', cwd: tmpdir(), elsewhere: async () => null, engine: { start: async () => ({ commands: [], send: (x) => sent.push(x) }) } })
  assert.equal(session.deliver('early'), false)
  await session.open()
  assert.equal(session.deliver('hello'), true)
  assert.equal(session.events.at(-1).by, 'cs')
  assert.equal(session.deliver('again'), false, 'busy with the first')
  session.onMessage({ type: 'assistant', message: { content: [{ type: 'text', text: 'Did it.\n\nTL;DR: fine' }] } })
  session.onMessage({ type: 'result', subtype: 'success' })
  const sessions = new Sessions({ file: null })
  sessions.byName.set('A', session)
  assert.deepEqual([sessions.list()[0].turns, sessions.list()[0].reason], [1, 'TL;DR: fine'])
  const answer = session.onPermission('Bash', {}, { signal: new AbortController().signal })
  assert.equal(sessions.list()[0].reason, 'Claude needs your permission to use Bash')
  assert.ok(sessions.list()[0].ask)
  assert.equal(session.deliver('x'), false, 'waiting for an answer')
  session.decide(sessions.list()[0].ask, { decision: 'deny' })
  await answer
  assert.deepEqual(sent, ['hello'])
})
