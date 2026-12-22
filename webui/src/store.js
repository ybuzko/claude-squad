// Folds server events into the list the page renders. An item object is replaced when
// it changes and kept otherwise, so memoised rows skip re-rendering.
export function emptyView() {
  return { items: [], index: new Map() }
}

export function apply(view, e) {
  const { items, index } = view
  const add = (key, item) => { index.set(key, items.length); items.push({ key, ...item }) }
  const update = (key, fn) => {
    const i = index.get(key)
    if (i !== undefined) items[i] = { ...items[i], ...fn(items[i]) }
  }
  switch (e.type) {
    case 'user': case 'text': case 'info': case 'error':
      return add(`e${e.seq}`, { kind: e.type, text: e.text, sub: e.sub })
    case 'tool':
      if (e.name === 'AskUserQuestion' || index.has(e.id)) return
      return add(e.id, { kind: 'tool', name: e.name, input: e.input, sub: e.sub })
    case 'tool_result':
      return update(e.id, () => ({ result: e.text, isError: e.isError }))
    case 'ask':
      return add(e.id, { kind: 'ask', ask: e })
    case 'ask_done':
      return update(e.id, () => ({ outcome: e.outcome, detail: e.detail }))
    case 'shell':
      return add(e.id, { kind: 'shell', command: e.command, shared: e.shared, output: '' })
    case 'shell_out':
      return update(e.id, (s) => ({ output: s.output + e.text }))
    case 'shell_end':
      return update(e.id, () => ({ done: true, code: e.code, signal: e.signal, ms: e.ms }))
  }
}
