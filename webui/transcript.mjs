// Reads a conversation from the file Claude Code keeps, ~/.claude/projects/*/<id>.jsonl.
// The SDK's getSessionMessages stops at the last compaction and cannot follow a file.
import { open, readdir, stat } from 'node:fs/promises'
import { homedir } from 'node:os'
import path from 'node:path'

// Only the end of a long conversation is read; some files are over 100 MB.
const TAIL = 8_000_000

const projects = () => path.join(process.env.CLAUDE_CONFIG_DIR ?? path.join(homedir(), '.claude'), 'projects')

async function findFile(sessionId) {
  if (!/^[\w-]+$/.test(sessionId ?? '')) return null
  const found = []
  for (const dir of await readdir(projects()).catch(() => [])) {
    const file = path.join(projects(), dir, `${sessionId}.jsonl`)
    const s = await stat(file).catch(() => null)
    if (s) found.push({ file, at: s.mtimeMs })
  }
  return found.sort((a, b) => b.at - a.at)[0]?.file ?? null
}

// A line as the message the SDK would send, or null when it is not part of the talk.
function toMessage(o) {
  if (o.isSidechain || o.isMeta || o.isCompactSummary) return null
  // Filler Claude Code writes when it resumes after an interrupted turn.
  if (o.message?.model === '<synthetic>' && JSON.stringify(o.message.content).includes('No response requested.')) return null
  if (o.type === 'user' || o.type === 'assistant') return o.message && { type: o.type, uuid: o.uuid, message: o.message }
  if (o.type === 'system' && o.subtype === 'compact_boundary') return { type: 'system', subtype: o.subtype, uuid: o.uuid }
  // Typed while Claude was working.
  if (o.type === 'attachment' && o.attachment?.type === 'queued_command' && o.attachment.commandMode === 'prompt') {
    return { type: 'user', uuid: o.uuid, message: { content: o.attachment.prompt } }
  }
  return null
}

const isPrompt = (o) => o.type === 'user' && !(Array.isArray(o.message?.content) && o.message.content.some((b) => b.type === 'tool_result'))

// Rewinding leaves the abandoned messages in the file. They hang off the line of
// messages that ends at the last one, from a prompt of their own.
function withoutRewound(lines) {
  const byId = new Map(lines.filter((o) => o.uuid).map((o) => [o.uuid, o]))
  const chain = new Set()
  let at = lines.findLast((o) => (o.type === 'user' || o.type === 'assistant') && !o.isSidechain)
  while (at && !chain.has(at.uuid)) {
    chain.add(at.uuid)
    at = byId.get(at.parentUuid ?? at.logicalParentUuid)
  }
  // Where the line cannot be followed further back, everything earlier is kept.
  const start = lines.findIndex((o) => chain.has(o.uuid))
  const dropped = new Set()
  return lines.filter((o, i) => {
    if (i < start || !o.uuid || chain.has(o.uuid)) return true
    if (!dropped.has(o.parentUuid) && !(isPrompt(o) && !o.isMeta)) return true
    dropped.add(o.uuid)
    return false
  })
}

// When someone last said something in each conversation. The file's own time is no use:
// resuming a session writes to it.
export class Activity {
  known = new Map()

  async read(sessionId) {
    const now = Date.now()
    let k = this.known.get(sessionId)
    if (!k?.file) {
      if (k && now - k.looked < 30_000) return null
      this.known.set(sessionId, k = { looked: now, file: await findFile(sessionId) })
      if (!k.file) return null
    }
    const s = await stat(k.file).catch(() => null)
    if (!s) { this.known.delete(sessionId); return null }
    if (s.mtimeMs !== k.mtime) {
      k.at = await lastSaid(k.file, s.size) ?? k.at ?? s.mtimeMs
      k.mtime = s.mtimeMs
    }
    return k.at
  }
}

async function lastSaid(file, size) {
  const f = await open(file)
  try {
    const length = Math.min(size, 256_000)
    const { buffer, bytesRead } = await f.read(Buffer.alloc(length), 0, length, size - length)
    for (const l of buffer.toString('utf8', 0, bytesRead).split('\n').reverse()) {
      if (!l.includes('"timestamp"')) continue
      try {
        const o = JSON.parse(l)
        if (toMessage(o)) return Date.parse(o.timestamp) || null
      } catch { /* cut off */ }
    }
    return null
  } finally { await f.close() }
}

export class Transcript {
  offset = 0
  rest = Buffer.alloc(0)
  constructor(sessionId, tail = TAIL) { Object.assign(this, { sessionId, tail }) }

  // The messages added since the last call; the first call returns the conversation so
  // far, and sets cut when that is only its end.
  async read() {
    const first = !this.file
    this.file ??= await findFile(this.sessionId)
    if (!this.file) return []
    const { size } = await stat(this.file)
    if (first && size > this.tail) { this.offset = size - this.tail; this.cut = true }
    if (size <= this.offset) return []
    const f = await open(this.file)
    let data
    try {
      const { buffer, bytesRead } = await f.read(Buffer.alloc(size - this.offset), 0, size - this.offset, this.offset)
      data = Buffer.concat([this.rest, buffer.subarray(0, bytesRead)])
      this.offset += bytesRead
    } finally { await f.close() }
    const end = data.lastIndexOf(10) + 1
    this.rest = Buffer.from(data.subarray(end))
    const text = data.toString('utf8', first && this.cut ? data.indexOf(10) + 1 : 0, end)
    let lines = []
    for (const line of text.split('\n')) {
      try { if (line) lines.push(JSON.parse(line)) } catch { /* not a whole line */ }
    }
    if (first) lines = withoutRewound(lines)
    return lines.map(toMessage).filter(Boolean)
  }
}
