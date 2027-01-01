// Folds server events into the list the page renders. An item object is replaced when
// it changes and kept otherwise, so memoised rows skip re-rendering.
export function emptyView() {
  return { items: [], index: new Map(), texts: 0 }
}

// The streaming message already has the key its finished item will get, so the page
// keeps the same nodes when it completes.
export const liveKey = (view) => `text${view.texts}`

export function apply(view, e) {
  const { items, index } = view
  const add = (key, item) => { index.set(key, items.length); items.push({ key, ...item }) }
  const update = (key, fn) => {
    const i = index.get(key)
    if (i !== undefined) items[i] = { ...items[i], ...fn(items[i]) }
  }
  switch (e.type) {
    case 'text':
      if (!e.sub) { add(liveKey(view), { kind: 'text', text: e.text }); view.texts++; return }
      // falls through
    case 'user': case 'info': case 'error':
      return add(`e${e.seq}`, { kind: e.type, text: e.text, sub: e.sub, by: e.by })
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
      return add(e.id, { kind: 'shell', command: e.command, shared: e.shared, output: [] })
    case 'shell_out':
      return update(e.id, (s) => ({ output: joinOld([...s.output, e.text]) }))
    case 'shell_end':
      return update(e.id, () => ({ done: true, code: e.code, signal: e.signal, ms: e.ms }))
  }
}

// Output is kept as chunks, one text node each, so appending leaves a selection alone.
const joinOld = (chunks) => chunks.length > 400 ? [chunks.slice(0, 200).join(''), ...chunks.slice(200)] : chunks
