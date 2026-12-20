import type { RecoveryChain, RecoveryEntry, RecoveryPeer, RecoveryReply } from '../api/types'

// The recovery tree: a pure builder over one RecoveryReply that lays every
// lost session and every chain endpoint it touches into a forest, parents
// above children, so the screen renders one component recursively and the
// selection rules (a chained child never resumes without its parent) run
// over the same shape the operator sees.

// RecoveryNode is one session in the forest: its lost entry when the session
// is lost, its peer facts otherwise, the chain delivering into it, any further
// chains reaching it (a child with several parents) and the sessions chained
// behind it.
export interface RecoveryNode {
  sessionId: string
  entry?: RecoveryEntry
  peer?: RecoveryPeer
  inbound?: RecoveryChain
  extraInbound: RecoveryChain[]
  children: RecoveryNode[]
}

export interface RecoveryTree {
  roots: RecoveryNode[]
  byId: Map<string, RecoveryNode>
}

// buildRecoveryTree lays the reply's sessions and chains into a forest.
// Unchained lost sessions root in listing order, a peer roots whatever it
// chains onto, and a recreated session's new id resolves to its entry.
export function buildRecoveryTree(reply: RecoveryReply): RecoveryTree {
  const byId = new Map<string, RecoveryNode>()
  const alias = new Map<string, RecoveryNode>()
  const node = (sessionId: string): RecoveryNode => {
    let n = byId.get(sessionId)
    if (n === undefined) {
      n = { sessionId, extraInbound: [], children: [] }
      byId.set(sessionId, n)
      alias.set(sessionId, n)
    }
    return n
  }
  for (const entry of reply.entries) {
    const n = node(entry.sessionId)
    n.entry = entry
    if (entry.newSessionId !== undefined && entry.newSessionId !== '') {
      alias.set(entry.newSessionId, n)
    }
  }
  for (const peer of reply.peers) {
    node(peer.sessionId).peer = peer
  }
  const resolve = (sessionId: string): RecoveryNode => alias.get(sessionId) ?? node(sessionId)

  const inbound = new Map<RecoveryNode, RecoveryChain>()
  // chainsAbove answers whether candidate sits above node through the links
  // placed so far, so a malformed cyclic reply breaks at its closing link
  const chainsAbove = (node: RecoveryNode, candidate: RecoveryNode): boolean => {
    let cur: RecoveryNode | undefined = node
    const walked = new Set<RecoveryNode>()
    while (cur !== undefined && cur.inbound !== undefined && !walked.has(cur)) {
      walked.add(cur)
      const up = treeById(cur.inbound.parentId)
      if (up === candidate) return true
      cur = up
    }
    return false
  }
  const treeById = (id: string): RecoveryNode | undefined => alias.get(id) ?? byId.get(id)
  for (const chain of reply.chains) {
    const parent = resolve(chain.parentId)
    const child = resolve(chain.childId)
    if (parent === child || chainsAbove(parent, child)) continue
    if (inbound.has(child)) {
      // a second live parent: the link still shows, the tree keeps its spine
      if (!child.extraInbound.some((c) => c.id === chain.id)) child.extraInbound.push(chain)
      continue
    }
    inbound.set(child, chain)
    child.inbound = chain
    parent.children.push(child)
  }
  const roots: RecoveryNode[] = []
  for (const entry of reply.entries) {
    const n = resolve(entry.sessionId)
    if (!inbound.has(n) && !roots.includes(n)) roots.push(n)
  }
  for (const peer of reply.peers) {
    const n = resolve(peer.sessionId)
    if (!inbound.has(n) && !roots.includes(n)) roots.push(n)
  }
  // a chain endpoint the reply never listed still roots, so nothing hides
  for (const chain of reply.chains) {
    for (const id of [chain.parentId, chain.childId]) {
      const n = resolve(id)
      if (!inbound.has(n) && !roots.includes(n)) roots.push(n)
    }
  }
  return { roots, byId }
}

// recoveryDescendants lists every session still awaiting a decision chained
// below id, directly or through intermediate links, in tree order.
export function recoveryDescendants(tree: RecoveryTree, id: string): string[] {
  const start = tree.byId.get(id)
  if (start === undefined) return []
  const out: string[] = []
  const walk = (n: RecoveryNode): void => {
    for (const child of n.children) {
      if (child.entry !== undefined && selectableEntry(child.entry)) {
        out.push(child.entry.sessionId)
      }
      walk(child)
    }
  }
  walk(start)
  return out
}

// selectableEntry reports whether a pending record may resume the entry.
export function selectableEntry(entry: RecoveryEntry): boolean {
  return (entry.status === 'lost' || entry.status === 'skipped') && entry.blocked !== true
}

// recoveryAncestors lists every lost session chained above id that still
// awaits a decision, nearest first. A parent that already came back imposes
// nothing, so checking a child never re-selects it.
export function recoveryAncestors(tree: RecoveryTree, id: string): string[] {
  const out: string[] = []
  const visited = new Set<string>()
  let cur = tree.byId.get(id)
  while (cur !== undefined && cur.inbound !== undefined && !visited.has(cur.sessionId)) {
    visited.add(cur.sessionId)
    const parent = tree.byId.get(cur.inbound.parentId)
    if (parent?.entry !== undefined && selectableEntry(parent.entry)) {
      out.push(parent.entry.sessionId)
    }
    cur = parent
  }
  return out
}

// defaultSelection checks every entry the prompt offers this time: the lost
// ones, never a session the operator already skipped in an earlier record.
export function defaultSelection(reply: RecoveryReply): Set<string> {
  const out = new Set<string>()
  for (const entry of reply.entries) {
    if (entry.status === 'lost') out.add(entry.sessionId)
  }
  return out
}

// toggleRecoverySelection applies one checkbox: unchecking a session drops
// every session still awaiting a decision chained below it, checking one lifts
// the lost ancestors it cannot resume without, since a chained child cannot
// resume without its parent.
export function toggleRecoverySelection(
  current: ReadonlySet<string>,
  tree: RecoveryTree,
  id: string,
  checked: boolean,
): Set<string> {
  const next = new Set(current)
  if (checked) {
    next.add(id)
    for (const ancestor of recoveryAncestors(tree, id)) next.add(ancestor)
    return next
  }
  next.delete(id)
  for (const descendant of recoveryDescendants(tree, id)) next.delete(descendant)
  return next
}

// selectionSummary counts the selected entries by what a resume will do with
// them, so the primary action can name its consequence.
export function selectionSummary(
  reply: RecoveryReply,
  selection: ReadonlySet<string>,
): { resumed: number; recreated: number } {
  let resumed = 0
  let recreated = 0
  for (const entry of reply.entries) {
    if (!selection.has(entry.sessionId)) continue
    if (entry.resumable) resumed++
    else recreated++
  }
  return { resumed, recreated }
}

// recoveryStatusCopy names one entry status for the progress rows.
export function recoveryStatusCopy(status: RecoveryEntry['status']): string {
  switch (status) {
    case 'lost':
      return 'Waiting'
    case 'starting':
      return 'Starting'
    case 'resumed':
      return 'Resumed'
    case 'recreated':
      return 'Recreated'
    case 'failed':
      return 'Failed'
    case 'skipped':
      return 'Skipped'
  }
}
