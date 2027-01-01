// One conversation: turns engine messages, approvals and shell commands into a list of
// small events that the page replays. The page holds no state the server does not have.
import { Transcript } from './transcript.mjs'
import { randomUUID } from 'node:crypto'
import { readdir, readFile } from 'node:fs/promises'
import { homedir } from 'node:os'
import path from 'node:path'
import * as sdkEngine from './engine.mjs'
import { runShell, shellNote } from './shell.mjs'

export const MODES = ['default', 'acceptEdits', 'plan', 'auto']
const EFFORTS = ['low', 'medium', 'high', 'xhigh', 'max']

export class UserError extends Error {}

const textOf = (content) => typeof content === 'string' ? content
  : Array.isArray(content) ? content.map((b) => b.type === 'text' ? b.text : `[${b.type}]`).join('\n')
  : ''

const tag = (s, name) => s.match(new RegExp(`<${name}>([\\s\\S]*?)</${name}>`))?.[1]

// Finds a running Claude that already has this conversation open: two writers lose
// messages. Claude Code keeps sessions/<pid>.json for each of its processes. The command
// line is a fallback; on its own it misses conversations started without --resume.
export async function openElsewhere(sessionId, dir = path.join(process.env.CLAUDE_CONFIG_DIR ?? path.join(homedir(), '.claude'), 'sessions')) {
  for (const file of await readdir(dir).catch(() => [])) {
    if (!/^\d+\.json$/.test(file)) continue
    try {
      const s = JSON.parse(await readFile(path.join(dir, file), 'utf8'))
      if (s.sessionId === sessionId && await isRunning(s)) return s.pid
    } catch { /* gone or half written */ }
  }
  for (const pid of await readdir('/proc').catch(() => [])) {
    if (!/^\d+$/.test(pid) || Number(pid) === process.pid) continue
    const args = (await readFile(`/proc/${pid}/cmdline`, 'utf8').catch(() => '')).split('\0')
    if (/(^|\/)(claude|node)$/.test(args[0]) && args.includes(sessionId)) return Number(pid)
  }
  return null
}

// The start time tells a live process from a new one that reuses its pid.
async function isRunning({ pid, procStart }) {
  const stat = await readFile(`/proc/${pid}/stat`, 'utf8').catch(() => null)
  return !!stat && (!procStart || stat.slice(stat.lastIndexOf(')') + 2).split(' ')[19] === procStart)
}

export class Session {
  events = []
  listeners = new Set()
  partial = ''
  state = { busy: false, status: 'starting', mode: 'auto', sessionId: null, model: null, effort: null, models: [], plan: null, commands: [], cwd: '' }
  asks = new Map()
  shells = new Map()
  notes = []
  seen = new Set()
  // Turns that ran to their end, and the last thing Claude said: for notifications.
  turns = 0
  said = ''

  // spec is what it takes to open the session again after a server restart.
  constructor({ claudePath, engine = sdkEngine, elsewhere = openElsewhere, transcript = (id) => new Transcript(id), ...spec }) {
    Object.assign(this, { claudePath, engine, elsewhere, transcript, spec })
    const { name, title, cwd, mode = 'auto', resume = null, fromCS = false } = spec
    Object.assign(this.state, { name, title, cwd, mode, sessionId: resume, fromCS })
  }

  emit(type, data = {}) {
    const event = { seq: this.events.length + 1, type, ...data }
    this.events.push(event)
    for (const l of this.listeners) l(event)
  }
  live(type, data) { for (const l of this.listeners) l({ type, ...data }) }
  patch(changes) {
    Object.assign(this.state, changes)
    this.live('state', { state: this.state })
  }

  open() {
    if (this.state.status === 'open') return Promise.resolve()
    this.opening = this.start()
    return this.opening
  }

  async start() {
    this.patch({ status: 'starting' })
    try {
      if (this.state.sessionId) {
        const pid = await this.elsewhere(this.state.sessionId)
        if (pid) throw new UserError(`This conversation is still open in another Claude (pid ${pid}). Close that one first.`)
        await this.loadHistory()
      }
      this.handle = await this.engine.start({
        cwd: this.state.cwd, claudePath: this.claudePath, model: this.spec.model, effort: this.spec.effort, append: this.spec.append, env: this.spec.env,
        mode: this.state.mode, resume: this.state.sessionId ?? undefined,
        onMessage: (m) => this.onMessage(m),
        onPermission: (tool, input, opts) => this.onPermission(tool, input, opts),
        onClosed: (r) => this.onClosed(r),
      })
    } catch (err) {
      this.patch({ status: this.state.sessionId ? 'released' : 'failed' })
      throw err
    }
    this.patch({
      status: 'open', plan: this.handle.plan, models: this.handle.models ?? [],
      commands: this.handle.commands.map(({ name, description }) => ({ name, description: (description ?? '').slice(0, 160) })),
    })
    this.readModel()
  }

  // The model and effort can also change by /model or a fallback, so Claude is asked.
  async readModel() {
    try {
      const now = await this.handle.current?.()
      if (now && (now.model !== this.state.model || now.effort !== this.state.effort)) this.patch(now)
    } catch (err) { console.error('reading the model:', err.message) }
  }

  async loadHistory() {
    this.file = this.transcript(this.state.sessionId)
    const past = await this.file.read()
    this.events = []
    this.seen.clear()
    this.live('restart')
    if (this.file.cut) this.emit('info', { text: 'This conversation is long. Only its last part is shown.' })
    for (const m of past) this.onMessage(m, true)
  }

  // Shows a conversation that runs in the terminal, read-only, and follows it.
  async watch() {
    this.patch({ status: 'loading' })
    await this.loadHistory()
    this.patch({ status: 'terminal' })
    const again = async () => {
      if (this.unwatched) return
      try { for (const m of await this.file.read()) this.onMessage(m, true) } catch (err) { console.error(err.message) }
      this.timer = setTimeout(again, 700)
    }
    again()
  }
  unwatch() { this.unwatched = true; clearTimeout(this.timer) }

  onMessage(m, past = false) {
    if (m.uuid && ['assistant', 'user', 'system'].includes(m.type)) {
      if (this.seen.has(m.uuid)) return // compaction replays earlier messages
      this.seen.add(m.uuid)
    }
    const sub = !!m.parent_tool_use_id
    switch (m.type) {
      case 'stream_event':
        if (!sub && m.event.type === 'content_block_delta' && m.event.delta.type === 'text_delta') {
          this.partial += m.event.delta.text
          this.live('delta', { text: m.event.delta.text })
        }
        return
      case 'assistant':
        if (!past) this.busy(true)
        for (const b of m.message.content) {
          if (b.type === 'text' && b.text.trim()) {
            if (!sub) { this.partial = ''; this.said = b.text }
            this.emit('text', { text: b.text, sub })
          }
          if (b.type === 'tool_use') this.emit('tool', { id: b.id, name: b.name, input: b.input, sub })
        }
        return
      case 'user': return this.onUserMessage(m, past)
      case 'system':
        if (m.subtype === 'init') this.patch({ sessionId: m.session_id, model: m.model })
        if (m.subtype === 'status' && m.status) this.busy(true, m.status)
        if (m.subtype === 'compact_boundary') this.emit('info', { text: 'Conversation compacted' })
        return
      case 'conversation_reset':
        this.emit('info', { text: 'Conversation cleared. Claude no longer sees anything above.' })
        return
      case 'result':
        this.partial = ''
        if (this.interrupted) this.emit('info', { text: 'Interrupted' })
        else if (m.is_error || m.subtype !== 'success') this.emit('error', { text: m.errors?.join('\n') || m.result || m.subtype })
        if (!this.interrupted) this.turns++
        this.interrupted = false
        this.busy(false)
        this.readModel()
        for (const done of this.onIdle?.splice(0) ?? []) done()
    }
  }

  onUserMessage(m, past) {
    const { content } = m.message
    for (const b of Array.isArray(content) ? content : []) {
      if (b.type === 'tool_result') this.emit('tool_result', { id: b.tool_use_id, text: textOf(b.content).slice(0, 100_000), isError: !!b.is_error })
    }
    const text = typeof content === 'string' ? content : textOf(content.filter((b) => b.type === 'text'))
    const local = tag(text, 'local-command-stdout')
    if (local?.trim()) return this.emit('info', { text: local.trim() })
    if (!past || m.parent_tool_use_id || !text.trim()) return // live messages were shown when sent
    const command = tag(text, 'bash-input')
    if (command !== undefined) {
      const id = randomUUID()
      this.emit('shell', { id, command, shared: true })
      this.emit('shell_out', { id, text: (tag(text, 'bash-stdout') ?? '') + (tag(text, 'bash-stderr') ?? '') })
      const code = text.match(/\(exit code (\d+)\)/)?.[1]
      this.emit('shell_end', { id, code: code === undefined ? null : Number(code) })
      const rest = text.replace(/^[\s\S]*<\/bash-stderr>\n?(\((exit code|killed by)[^)]*\))?/, '').trim()
      if (rest) this.emit('user', { text: rest })
      return
    }
    const slash = tag(text, 'command-name')
    if (slash) return this.emit('user', { text: `${slash} ${tag(text, 'command-args') ?? ''}`.trim() })
    if (!/^\s*<(system-reminder|local-command|bash-|task-)|^This session is being continued/.test(text)) this.emit('user', { text })
  }

  busy(busy, activity = null) {
    if (this.state.busy !== busy || this.state.activity !== activity) this.patch({ busy, activity })
  }
  requireOpen() {
    if (this.state.status !== 'open') throw new UserError('This session is not running here.')
  }

  // by is who sent it, when it was not typed in the page.
  send(text, by) {
    this.requireOpen()
    if (!text.trim()) throw new UserError('Empty message.')
    this.emit('user', { text, by })
    // A slash command must be the whole message, so notes wait for the next plain one.
    if (this.notes.length && !text.startsWith('/')) text = `${this.notes.splice(0).join('\n')}\n\n${text}`
    this.busy(true)
    this.handle.send(text)
  }

  shell(command, shared) {
    if (!command.trim()) throw new UserError('Empty command.')
    const id = randomUUID()
    this.emit('shell', { id, command, shared })
    this.shells.set(id, runShell(command, {
      env: { ...process.env, ...this.spec.env },
      cwd: this.state.cwd,
      onOutput: (text) => this.emit('shell_out', { id, text }),
      onEnd: (r) => {
        this.shells.delete(id)
        if (shared) this.notes.push(shellNote(command, r))
        this.emit('shell_end', { id, code: r.code, signal: r.signal, ms: r.ms })
      },
    }))
    return id
  }
  // A message from cs, only when Claude would start on it at once.
  deliver(text) {
    if (this.state.status !== 'open' || this.state.busy || this.asks.size) return false
    this.send(text, 'cs')
    return true
  }
  stopShell(id) { this.shells.get(id)?.stop() }

  onPermission(tool, input, opts) {
    const id = randomUUID()
    const rules = opts.suppressAlwaysAllowRule || opts.defaultToNo || opts.autoModeUnchecked ? []
      : (opts.suggestions ?? []).filter((s) => s.type === 'addRules' && s.behavior === 'allow').flatMap((s) => s.rules)
    return new Promise((resolve) => {
      const finish = (result, outcome, detail) => {
        if (!this.asks.delete(id)) return
        opts.signal.removeEventListener('abort', cancel)
        this.emit('ask_done', { id, outcome, detail })
        resolve(result)
      }
      const cancel = () => finish({ behavior: 'deny', message: 'Cancelled' }, 'cancelled')
      this.asks.set(id, { tool, input, rules, finish })
      this.emit('ask', {
        id, toolUseId: opts.toolUseID, tool, input,
        reason: opts.decisionReason, title: opts.title, blockedPath: opts.blockedPath,
        rules: rules.map((r) => r.ruleContent ? `${r.toolName}(${r.ruleContent})` : r.toolName),
        careful: !!(opts.defaultToNo || opts.autoModeUnchecked),
      })
      if (opts.signal.aborted) cancel()
      else opts.signal.addEventListener('abort', cancel, { once: true })
    })
  }

  decide(id, { decision, message, answers }) {
    const ask = this.asks.get(id)
    if (!ask) throw new UserError('This request was already answered or cancelled.')
    if (decision === 'deny') {
      const why = message?.trim()
      // The reason goes as a real user message: Claude does not take instructions from a
      // tool result, which is where the text of a denial ends up.
      ask.finish({ behavior: 'deny', message: why ? 'The user declined this action. Their message says what to do instead.' : 'The user declined this action.' }, 'denied')
      if (why) this.send(why)
      return
    }
    if (decision === 'answer' && ask.tool === 'AskUserQuestion') {
      const complete = ask.input.questions.every((q) => typeof answers?.[q.question] === 'string' && answers[q.question])
      if (!complete) throw new UserError('Answer every question first.')
      return ask.finish({ behavior: 'allow', updatedInput: { ...ask.input, answers } }, 'answered', Object.values(answers).join(' · '))
    }
    if (ask.tool === 'AskUserQuestion') throw new UserError('This is a question, not an approval.')
    if (decision === 'allow') return ask.finish({ behavior: 'allow', updatedInput: ask.input }, 'allowed')
    if (decision === 'allow_session' && ask.rules.length) {
      // For this session only: nothing is written to a settings file.
      const updatedPermissions = [{ type: 'addRules', behavior: 'allow', destination: 'session', rules: ask.rules }]
      return ask.finish({ behavior: 'allow', updatedInput: ask.input, updatedPermissions }, 'allowed for this session')
    }
    throw new UserError('Unknown decision.')
  }

  async interrupt() {
    this.requireOpen()
    if (!this.state.busy) return
    this.interrupted = true
    await this.handle.interrupt()
  }

  async setMode(mode) {
    this.requireOpen()
    if (!MODES.includes(mode)) throw new UserError('Unknown mode.')
    await this.handle.setMode(mode)
    this.patch({ mode })
  }

  async setModel(model) {
    this.requireOpen()
    if (!this.state.models.some((m) => m.value === model)) throw new UserError('Unknown model.')
    await this.handle.setModel(model)
    this.spec.model = model
    await this.readModel()
  }

  async setEffort(effort) {
    this.requireOpen()
    if (!EFFORTS.includes(effort)) throw new UserError('Unknown effort level.')
    await this.handle.setEffort(effort)
    this.spec.effort = effort
    await this.readModel()
  }

  // Ends the web side so the conversation can continue in a terminal. force does so
  // even while something is running.
  async release({ force = false } = {}) {
    this.requireOpen()
    if (!this.state.sessionId) throw new UserError('Send a message first: there is no conversation yet.')
    if (!force && this.state.busy) throw new UserError('Claude is working. Stop it or wait first.')
    if (!force && this.shells.size) throw new UserError('A shell command is still running. Stop it or wait first.')
    for (const s of this.shells.values()) s.killNow()
    if (this.notes.length && !this.state.busy) {
      const saved = new Promise((r) => { (this.onIdle ??= []).push(r) })
      this.handle.note(this.notes.splice(0).join('\n'))
      await Promise.race([saved, new Promise((r) => setTimeout(r, 5000))])
    }
    const closed = new Promise((r) => { this.closedNow = r })
    this.handle.close()
    await closed
    this.patch({ status: 'released' })
  }

  onClosed({ expected, error }) {
    for (const ask of [...this.asks.values()]) ask.finish({ behavior: 'deny', message: 'Session closed' }, 'cancelled')
    this.partial = ''
    this.busy(false)
    if (!expected) {
      this.emit('error', { text: `Claude stopped: ${error?.message ?? 'the process ended'}` })
      this.patch({ status: this.state.sessionId ? 'released' : 'failed' })
    }
    this.closedNow?.()
  }

  shutdown() {
    for (const s of this.shells.values()) s.killNow()
    this.handle?.close()
  }
}
