// Runs the user's `!` commands. Claude is not involved, so there is no approval step.
import { spawn } from 'node:child_process'

const KEEP = 1_000_000 // characters of output kept per command
const FLUSH_MS = 40

export function runShell(command, { cwd, env = process.env, onOutput, onEnd }) {
  const started = Date.now()
  let output = ''
  let pending = ''
  let truncated = false
  let timer = null
  let ended = false
  // Own process group, so Stop also ends whatever the command started.
  const child = spawn('bash', ['-c', command], { cwd, env, detached: true, stdio: ['ignore', 'pipe', 'pipe'] })

  const flush = () => {
    clearTimeout(timer)
    timer = null
    if (pending) onOutput(pending)
    pending = ''
  }
  const take = (text) => {
    const room = KEEP - output.length
    if (text.length > room) {
      text = text.slice(0, Math.max(0, room))
      if (!truncated) text += '\n[output cut at 1 MB]\n'
      truncated = true
    }
    if (!text) return
    output += text
    pending += text
    timer ??= setTimeout(flush, FLUSH_MS)
  }
  const end = (code, signal) => {
    if (ended) return
    ended = true
    flush()
    onEnd({ code, signal, ms: Date.now() - started, output })
  }
  for (const stream of [child.stdout, child.stderr]) {
    stream.setEncoding('utf8')
    stream.on('data', take)
  }
  child.on('error', (err) => { take(String(err.message)); end(127, null) })
  child.on('close', end)

  const signalGroup = (sig) => { try { process.kill(-child.pid, sig) } catch { /* already gone */ } }
  return {
    stop() {
      if (ended) return
      signalGroup('SIGINT')
      setTimeout(() => { if (!ended) signalGroup('SIGKILL') }, 2000).unref()
    },
    killNow() { if (!ended) signalGroup('SIGKILL') },
  }
}

const FOR_CLAUDE = 30_000
const clip = (s) => s.length <= FOR_CLAUDE ? s
  : `${s.slice(0, FOR_CLAUDE / 2)}\n[... ${s.length - FOR_CLAUDE} characters omitted ...]\n${s.slice(-FOR_CLAUDE / 2)}`

// The same tags Claude Code uses for its own `!` commands.
export function shellNote(command, { code, signal, output }) {
  const exit = signal ? `killed by ${signal}` : `exit code ${code}`
  return `<bash-input>${command}</bash-input>\n<bash-stdout>${clip(output)}</bash-stdout><bash-stderr></bash-stderr>\n(${exit})`
}
