// The only file that knows about the Agent SDK. session.mjs uses start(), and what it
// returns: send, note, interrupt, setMode, setModel, setEffort, current, close. A tmux-backed engine could replace it.
import { query } from '@anthropic-ai/claude-agent-sdk'

// An API key in the environment would move billing from the plan to API rates. The rest
// is state of a parent Claude Code or cs session that must not leak into this one.
export function planEnv(env = process.env) {
  return Object.fromEntries(Object.entries(env).filter(([k]) =>
    !/^(ANTHROPIC_|CLAUDE_CODE_|CS_)/.test(k) && k !== 'CLAUDECODE'))
}

// Returns why this login must not be used, or null when it is a Claude plan.
export function billingProblem(account) {
  const { apiProvider, subscriptionType, apiKeySource } = account ?? {}
  if (apiProvider !== 'firstParty') return `API provider is ${apiProvider ?? 'unknown'}, not a Claude plan`
  if (apiKeySource && apiKeySource !== 'none') return `an API key is in use (${apiKeySource})`
  if (!subscriptionType) return 'no Claude subscription login found'
  return null
}

// "Default" stands for one of the others, so it is left out.
const modelChoices = (models) => models.filter((m) => m.value !== 'default').map((m) => ({
  value: m.value, id: m.resolvedModel ?? m.value, name: m.displayName, older: !!m.overflow, efforts: m.supportedEffortLevels ?? [],
}))

export async function start({ cwd, claudePath, model, effort, mode, resume, append, env, onMessage, onPermission, onClosed }) {
  const queue = []
  let wake = null
  let closed = false
  const push = (content, extra) => {
    if (closed) throw new Error('session is closed')
    queue.push({ type: 'user', message: { role: 'user', content }, parent_tool_use_id: null, ...extra })
    wake?.()
  }
  async function* input() {
    while (!closed) {
      while (queue.length) yield queue.shift()
      if (!closed) await new Promise((r) => { wake = r })
    }
  }
  const q = query({
    prompt: input(),
    options: {
      cwd, model, effort, resume,
      env: { ...planEnv(), ...env },
      pathToClaudeCodeExecutable: claudePath,
      permissionMode: mode,
      settingSources: ['user', 'project', 'local'],
      systemPrompt: { type: 'preset', preset: 'claude_code', append },
      includePartialMessages: true,
      canUseTool: onPermission,
    },
  })
  const close = () => { closed = true; wake?.(); q.close() }

  // Nothing is sent to the model before this check passes.
  let account, commands, models
  try {
    account = await q.accountInfo()
    const problem = billingProblem(account)
    if (problem) throw new Error(`Refusing to start: ${problem}.`)
    commands = await q.supportedCommands()
    models = await q.supportedModels()
  } catch (err) {
    close()
    throw err
  }

  ;(async () => {
    let error = null
    try {
      for await (const m of q) {
        if (m.type === 'system' && m.subtype === 'init' && m.apiKeySource && m.apiKeySource !== 'none') {
          throw new Error(`Stopped: an API key came into use (${m.apiKeySource}).`)
        }
        onMessage(m)
      }
    } catch (err) {
      if (!closed) error = err
    }
    const expected = closed
    if (!closed) close()
    onClosed({ expected, error })
  })()

  return {
    plan: account.subscriptionType,
    commands,
    models: modelChoices(models),
    send: (text) => push(text),
    // Adds context without starting a turn.
    note: (text) => push(text, { shouldQuery: false }),
    interrupt: () => q.interrupt(),
    setMode: (m) => q.setPermissionMode(m),
    // Both last for this session only; no settings file is written.
    setModel: (m) => q.setModel(m),
    setEffort: (effortLevel) => q.applyFlagSettings({ effortLevel }),
    // What the next message will use.
    current: async () => {
      const { model, effort } = (await q.getSettings()).applied
      return { model, effort }
    },
    close,
  }
}
