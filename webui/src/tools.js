// Folds the tool calls between two responses into one row, and words its summary.

// A question and a plan are part of the conversation, so they stay on their own.
const talks = (tool) => tool === 'AskUserQuestion' || tool === 'ExitPlanMode'
const folds = (i) => i.kind === 'tool' ? !talks(i.name)
  : i.kind === 'ask' ? !!i.outcome && !talks(i.ask.tool) // a waiting one must be seen
  : !!i.sub // what a subagent says

export function fold(items) {
  const out = []
  let group
  for (const item of items) {
    if (!folds(item)) { group = null; out.push(item); continue }
    if (!group) out.push(group = { key: `g-${item.key}`, kind: 'tools', items: [] })
    group.items.push(item)
  }
  return out
}

const plural = (n, one, many = `${one}s`) => `${n} ${n === 1 ? one : many}`
const calls = (what) => (n) => `called ${what}${n === 1 ? '' : ` ${n} times`}`
const KINDS = {
  bash: (n) => `ran ${plural(n, 'shell command')}`,
  read: (n) => `read ${plural(n, 'file')}`,
  edit: (n) => `edited ${plural(n, 'file')}`,
  write: (n) => `wrote ${plural(n, 'file')}`,
  search: (n) => `ran ${plural(n, 'search', 'searches')}`,
  web: (n) => `ran ${plural(n, 'web search', 'web searches')}`,
  fetch: (n) => `read ${plural(n, 'web page')}`,
  agent: (n) => `ran ${plural(n, 'agent')}`,
  skill: (n) => `used ${plural(n, 'skill')}`,
  load: () => 'looked up tools',
}
const TOOLS = {
  Bash: 'bash', Read: 'read', Edit: 'edit', MultiEdit: 'edit', NotebookEdit: 'edit', Write: 'write',
  Grep: 'search', Glob: 'search', WebSearch: 'web', WebFetch: 'fetch', Agent: 'agent', Task: 'agent', Skill: 'skill', ToolSearch: 'load',
}
const server = (name) => name.match(/^mcp__(.+?)__/)?.[1].replace(/^(claude_ai|plugin)_/, '').replaceAll('_', ' ')

// "Read 2 files, ran 1 shell command"
export function describe(items) {
  let tools = items.filter((i) => i.kind === 'tool')
  if (tools.some((i) => !i.sub)) tools = tools.filter((i) => !i.sub) // an agent's own calls are behind "1 agent"
  const kinds = new Map()
  for (const t of tools) {
    const kind = TOOLS[t.name] ?? server(t.name) ?? t.name
    if (!kinds.has(kind)) kinds.set(kind, new Set())
    // The same file twice is one file.
    kinds.get(kind).add(['read', 'edit', 'write'].includes(kind) ? t.input.file_path ?? t.input.notebook_path ?? t.key : t.key)
  }
  if (kinds.size > 1) kinds.delete('load')
  const text = [...kinds].map(([k, seen]) => (Object.hasOwn(KINDS, k) ? KINDS[k] : calls(k))(seen.size)).join(', ')
    || (items.some((i) => i.kind === 'ask') ? plural(items.length, 'approval') : 'subagent output')
  return text[0].toUpperCase() + text.slice(1)
}
