import { describe, expect, it } from 'vitest'

import type { RecoveryEntry, RecoveryReply } from '../api/types'
import {
  buildRecoveryTree,
  defaultSelection,
  recoveryAncestors,
  recoveryDescendants,
  selectableEntry,
  selectionSummary,
  toggleRecoverySelection,
} from './recoveryTree'

// entry builds one lost session with sensible defaults.
function entry(sessionId: string, overrides: Partial<RecoveryEntry> = {}): RecoveryEntry {
  return {
    sessionId,
    childId: 1,
    workspace: '/repo',
    resumable: true,
    status: 'lost',
    ...overrides,
  }
}

// chain builds one live link.
function chain(parentId: string, childId: string, id = `chn_${parentId}_${childId}`) {
  return { id, parentId, childId, childPrompt: 'continue', state: 'waiting' as const }
}

describe('recoveryTree', () => {
  it('roots unchained sessions in listing order and nests chained ones', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('A'), entry('B'), entry('C')],
      chains: [chain('A', 'B'), chain('B', 'C')],
      peers: [],
    }

    const tree = buildRecoveryTree(reply)

    expect(tree.roots.map((n) => n.sessionId)).toEqual(['A'])
    expect(tree.roots[0].children.map((n) => n.sessionId)).toEqual(['B'])
    expect(tree.roots[0].children[0].children.map((n) => n.sessionId)).toEqual(['C'])
    expect(tree.roots[0].children[0].inbound?.id).toBe('chn_A_B')
    expect(tree.byId.size).toBe(3)
  })

  it('a live peer roots the lost sessions it chains onto', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('L')],
      chains: [chain('P', 'L')],
      peers: [{ sessionId: 'P', state: 'live' }],
    }

    const tree = buildRecoveryTree(reply)

    expect(tree.roots.map((n) => n.sessionId)).toEqual(['P'])
    expect(tree.roots[0].peer?.state).toBe('live')
    expect(tree.roots[0].children[0].entry?.sessionId).toBe('L')
  })

  it('a recreated session resolves under its new id', () => {
    const reply: RecoveryReply = {
      state: 'resumed',
      entries: [entry('OLD', { newSessionId: 'NEW', status: 'recreated' })],
      chains: [chain('NEW', 'KID')],
      peers: [{ sessionId: 'KID', state: 'live' }],
    }

    const tree = buildRecoveryTree(reply)

    expect(tree.roots.map((n) => n.sessionId)).toEqual(['OLD'])
    expect(tree.roots[0].children.map((n) => n.sessionId)).toEqual(['KID'])
  })

  it('siblings branch under one parent', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('P'), entry('C1'), entry('C2')],
      chains: [chain('P', 'C1'), chain('P', 'C2')],
      peers: [],
    }

    const tree = buildRecoveryTree(reply)

    expect(tree.roots.map((n) => n.sessionId)).toEqual(['P'])
    expect(tree.roots[0].children.map((n) => n.sessionId)).toEqual(['C1', 'C2'])
  })

  it('a malformed cycle never loops the build', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('X'), entry('Y')],
      chains: [chain('X', 'Y'), chain('Y', 'X')],
      peers: [],
    }

    const tree = buildRecoveryTree(reply)

    expect(tree.byId.size).toBe(2)
    expect(tree.roots.map((n) => n.sessionId)).toEqual(['X'])
  })

  it('descendants and ancestors walk the chain direction', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('P'), entry('M'), entry('C')],
      chains: [chain('P', 'M'), chain('M', 'C')],
      peers: [],
    }
    const tree = buildRecoveryTree(reply)

    expect(recoveryDescendants(tree, 'P')).toEqual(['M', 'C'])
    expect(recoveryDescendants(tree, 'C')).toEqual([])
    expect(recoveryAncestors(tree, 'C')).toEqual(['M', 'P'])
    expect(recoveryAncestors(tree, 'P')).toEqual([])
  })

  it('a parent that already came back constrains nothing', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [
        entry('P', { status: 'resumed' }),
        entry('C'),
        entry('B', { status: 'skipped', blocked: true }),
      ],
      chains: [chain('P', 'C'), chain('C', 'B')],
      peers: [],
    }
    const tree = buildRecoveryTree(reply)

    expect(recoveryAncestors(tree, 'C')).toEqual([])
    expect(recoveryDescendants(tree, 'P')).toEqual(['C'])
    expect([...toggleRecoverySelection(new Set(), tree, 'C', true)]).toEqual(['C'])
  })

  it('a child with two live parents keeps its spine and shows the second link', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('P1'), entry('P2'), entry('C')],
      chains: [chain('P1', 'C'), chain('P2', 'C')],
      peers: [],
    }

    const tree = buildRecoveryTree(reply)
    const child = tree.byId.get('C')

    expect(child?.inbound?.id).toBe('chn_P1_C')
    expect(child?.extraInbound.map((c) => c.id)).toEqual(['chn_P2_C'])
    expect(tree.roots.map((n) => n.sessionId)).toEqual(['P1', 'P2'])
  })

  it('only undecided, unblocked entries are selectable', () => {
    expect(selectableEntry(entry('L'))).toBe(true)
    expect(selectableEntry(entry('S', { status: 'skipped' }))).toBe(true)
    expect(selectableEntry(entry('R', { status: 'resumed' }))).toBe(false)
    expect(selectableEntry(entry('B', { blocked: true }))).toBe(false)
  })

  it('the default selection takes the lost entries alone', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('L'), entry('S', { status: 'skipped' }), entry('R', { status: 'resumed' })],
      chains: [],
      peers: [],
    }

    expect([...defaultSelection(reply)]).toEqual(['L'])
  })

  it('unchecking a parent drops its descendants, checking a child lifts its ancestors', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('P'), entry('M'), entry('C'), entry('FREE')],
      chains: [chain('P', 'M'), chain('M', 'C')],
      peers: [],
    }
    const tree = buildRecoveryTree(reply)
    const all = new Set(['P', 'M', 'C', 'FREE'])

    const afterUncheck = toggleRecoverySelection(all, tree, 'M', false)
    expect([...afterUncheck].sort()).toEqual(['FREE', 'P'])

    const afterCheck = toggleRecoverySelection(afterUncheck, tree, 'C', true)
    expect([...afterCheck].sort()).toEqual(['C', 'FREE', 'M', 'P'])
  })

  it('the summary counts what a resume will do with the selection', () => {
    const reply: RecoveryReply = {
      state: 'pending',
      entries: [entry('A'), entry('B', { resumable: false }), entry('C', { resumable: false })],
      chains: [],
      peers: [],
    }

    expect(selectionSummary(reply, new Set(['A', 'B']))).toEqual({ resumed: 1, recreated: 1 })
    expect(selectionSummary(reply, new Set())).toEqual({ resumed: 0, recreated: 0 })
  })
})
