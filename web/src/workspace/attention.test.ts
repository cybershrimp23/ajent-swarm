import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import type { AttentionRow } from '../api/types'
import {
  ackBodyFor,
  anchorChained,
  attendBadgePath,
  chainNoticeOf,
  clusterGrouped,
  compareAttention,
  deriveItem,
  describeStop,
  failedChainOf,
  groupPositions,
  headerBadgeOf,
  noticeDwellMs,
  noticeEligible,
  rankAttention,
  resetQueueEntries,
  sessionBadgeOf,
  submitTurnEnd,
  urgencyRank,
} from './attention'
import type { AttentionItem, AttentionSort } from './attention'

// row builds one digest row the way the server derives it: kind, reason and
// wait arrive ready-made, ack facts ride beside them.
function row(overrides: Partial<AttentionRow> & { sessionId: string }): AttentionRow {
  return {
    openInteractions: 0,
    running: false,
    idle: true,
    kind: 'awaiting',
    reason: 'waiting for a prompt',
    ...overrides,
  }
}

// bare builds one row the clustering helpers read: a session id, an optional
// instance and an optional group.
function bare(sessionId: string, over: { pid?: number; groupId?: string } = {}) {
  return { sessionId, ...over }
}

beforeEach(() => {
  resetQueueEntries()
})

afterEach(() => {
  vi.useRealTimers()
})

describe('attention derivation', () => {
  it('maps digest rows verbatim onto items', () => {
    const open = deriveItem(
      row({
        sessionId: 's1',
        pid: 11,
        openInteractions: 1,
        running: false,
        idle: true,
        dialogId: 3,
        dialogPrompt: 'allow write?',
        dialogAt: 1_000,
        kind: 'needs-input',
        reason: 'allow write?',
        since: 1_000,
      }),
    )
    expect(open).toMatchObject({
      sessionId: 's1',
      pid: 11,
      kind: 'needs-input',
      reason: 'allow write?',
      since: 1_000,
      dialogId: 3,
      turnEnd: undefined,
      running: false,
    })

    // a settled dialog leaves the digest reading awaiting, and the item keeps
    // the review target the check-off needs
    const review = deriveItem(
      row({
        sessionId: 's1',
        pid: 11,
        lastTurnEnd: 900,
        lastStop: 'end_turn',
        kind: 'needs-review',
        reason: 'turn complete',
        since: 900,
      }),
    )
    expect(review).toMatchObject({ kind: 'needs-review', turnEnd: 900, since: 900 })

    const worker = deriveItem(
      row({
        sessionId: 's1',
        running: true,
        spinning: true,
        kind: 'working',
        reason: 'reading main.go',
      }),
    )
    expect(worker.kind).toBe('working')
    expect(worker.running).toBe(true) // spinning counts as busy for badges

    // the one-shot fact rides the digest verbatim, absent on every other shape
    expect(
      deriveItem(row({ sessionId: 's1', kind: 'working', reason: 'one-shot run', oneshot: true }))
        .oneshot,
    ).toBe(true)
    expect(worker.oneshot).toBeUndefined()
  })

  it('falls back for unknown stop codes', () => {
    expect(describeStop('weird_new_stop', undefined)).toBe('stopped: weird_new_stop')
    expect(describeStop(undefined, undefined)).toBe('turn finished')
  })
})

describe('attention ranking', () => {
  it('merges dialogs and reviews into needs by oldest wait', () => {
    const items = [
      deriveItem(row({ sessionId: 'old-dialog', kind: 'needs-input', since: 100 })),
      deriveItem(row({ sessionId: 'new-dialog', kind: 'needs-input', since: 300 })),
      deriveItem(row({ sessionId: 'old-turn', kind: 'needs-review', since: 200 })),
      deriveItem(row({ sessionId: 'new-turn', kind: 'needs-review', since: 400 })),
      deriveItem(
        row({ sessionId: 'worker', running: true, idle: false, kind: 'working', reason: 'busy' }),
      ),
      deriveItem(row({ sessionId: 'aaa-snoozing' })),
      deriveItem(row({ sessionId: 'zzz-snoozing', reason: 'tests green' })),
    ]
    const ranked = rankAttention(items)
    // dialogs and completions share one oldest-first order regardless of kind
    expect(ranked.needs.map((i) => i.sessionId)).toEqual([
      'old-dialog',
      'old-turn',
      'new-dialog',
      'new-turn',
    ])
    expect(ranked.working.map((i) => i.sessionId)).toEqual(['worker'])
    // idle agents wait in their own queue, name-stable within one batch
    expect(ranked.waiting.map((i) => i.sessionId)).toEqual(['aaa-snoozing', 'zzz-snoozing'])
    expect(ranked.waiting[1].reason).toBe('tests green')
    expect(ranked.needsInputCount).toBe(2)
  })

  it('moves a row to the end of its new queue on a kind change', () => {
    vi.useFakeTimers()
    const busy = (sessionId: string) =>
      deriveItem(row({ sessionId, running: true, idle: false, kind: 'working', reason: 'busy' }))
    const idle = (sessionId: string) => deriveItem(row({ sessionId }))

    vi.setSystemTime(1000)
    const first = rankAttention([busy('aaa-settled'), busy('zzz-mover')])
    expect(first.working.map((i) => i.sessionId)).toEqual(['aaa-settled', 'zzz-mover'])

    // the second worker goes idle later: it must land behind the settled row
    vi.setSystemTime(2000)
    const second = rankAttention([busy('aaa-settled'), idle('zzz-mover')])
    expect(second.working.map((i) => i.sessionId)).toEqual(['aaa-settled'])
    expect(second.waiting.map((i) => i.sessionId)).toEqual(['zzz-mover'])

    // a later waiting arrival still appends behind the earlier one
    vi.setSystemTime(3000)
    const third = rankAttention([idle('aaa-settled'), idle('zzz-mover')])
    expect(third.waiting.map((i) => i.sessionId)).toEqual(['zzz-mover', 'aaa-settled'])
  })

  it('ranks chained sessions into working below the session they wait behind', () => {
    vi.useFakeTimers()
    const chained = (sessionId: string, parent: string) =>
      deriveItem(row({ sessionId, chainedOn: parent, chainedOnId: 'chn_1' }))

    vi.setSystemTime(1000)
    const ranked = rankAttention([
      deriveItem(row({ sessionId: 'busy-parent', running: true, idle: false, kind: 'working' })),
      chained('queued-child', 'busy-parent'),
      chained('late-child', 'busy-parent'),
      deriveItem(row({ sessionId: 'other-worker', running: true, idle: false, kind: 'working' })),
      chained('orphan-child', 'gone-parent'),
    ])

    // the whole chain lands in Working, each link directly below the session
    // it waits behind, and a chain whose parent is absent keeps its ranked
    // spot (the tail keeps the session-id tiebreak of the ranked order)
    expect(ranked.working.map((i) => i.sessionId)).toEqual([
      'busy-parent',
      'late-child',
      'queued-child',
      'orphan-child',
      'other-worker',
    ])
    expect(ranked.waiting).toEqual([])
    vi.useRealTimers()
  })

  it('keeps twin instances of a resumed chained child', () => {
    // the parent runs while its chained child was resumed, so one digest
    // carries two live instances of the child: both wait behind the same
    // parent and both must survive the Working pass
    const working = (sessionId: string, pid: number) =>
      deriveItem(
        row({
          sessionId,
          pid,
          running: true,
          idle: false,
          kind: 'working',
          chainedOn: '00-parent',
          chainedOnId: 'chn_1',
        }),
      )
    const ranked = rankAttention([
      deriveItem(
        row({ sessionId: '00-parent', pid: 10, running: true, idle: false, kind: 'working' }),
      ),
      working('zz-child', 11),
      working('zz-child', 12),
    ])
    expect(ranked.working.map((i) => [i.sessionId, i.pid])).toEqual([
      ['00-parent', 10],
      ['zz-child', 11],
      ['zz-child', 12],
    ])
  })

  it('sinks parked sessions below live workers in park order', () => {
    const worker = (sessionId: string) =>
      deriveItem(row({ sessionId, running: true, idle: false, kind: 'working', reason: 'busy' }))
    const queued = (sessionId: string, parkedAt: number) =>
      deriveItem(
        row({
          sessionId,
          kind: 'working',
          reason: 'queued: follow-up',
          parked: 1,
          parkedAt,
          since: parkedAt,
        }),
      )
    const ranked = rankAttention([
      queued('late-queued', 200),
      worker('z-worker'),
      queued('early-queued', 100),
      worker('a-worker'),
    ])
    expect(ranked.working.map((i) => i.sessionId)).toEqual([
      'a-worker',
      'z-worker',
      'early-queued',
      'late-queued',
    ])
  })

  it('anchors deep chains below their parent through every hop', () => {
    const anchored = anchorChained([
      { sessionId: 'c', chainedOn: 'b' },
      { sessionId: 'a' },
      { sessionId: 'b', chainedOn: 'a' },
    ])
    expect(anchored.map((r) => r.sessionId)).toEqual(['a', 'b', 'c'])

    // a parent in another queue never drags the child across sections
    const mixed = anchorChained([
      { sessionId: 'child', chainedOn: 'needs-parent' },
      { sessionId: 'free' },
    ])
    expect(mixed.map((r) => r.sessionId)).toEqual(['child', 'free'])
  })

  it('keeps twin instances of chained and free rows', () => {
    // a chained child resumed while running yields two live instances; chain
    // facts fold onto both, so both anchor below the shared parent and both
    // survive. Free twins never collapse either.
    const anchored = anchorChained([
      { sessionId: 'parent' },
      { sessionId: 'child', pid: 11, chainedOn: 'parent' },
      { sessionId: 'child', pid: 12, chainedOn: 'parent' },
      { sessionId: 'twin' },
      { sessionId: 'twin', pid: 2 },
    ])
    expect(anchored.map((r) => [r.sessionId, r.pid])).toEqual([
      ['parent', undefined],
      ['child', 11],
      ['child', 12],
      ['twin', undefined],
      ['twin', 2],
    ])

    // a child anchors below the first instance of its parent, and every twin
    // of that parent still survives
    const twinParent = anchorChained([
      { sessionId: 'p', pid: 1 },
      { sessionId: 'c', chainedOn: 'p' },
      { sessionId: 'p', pid: 2 },
    ])
    expect(twinParent.map((r) => [r.sessionId, r.pid])).toEqual([
      ['p', 1],
      ['c', undefined],
      ['p', 2],
    ])
  })

  it('clusters group members after the chain anchoring in every queue', () => {
    const working = (sessionId: string, groupId?: string) =>
      deriveItem(
        row({
          sessionId,
          running: true,
          idle: false,
          kind: 'working',
          reason: 'busy',
          ...(groupId !== undefined ? { groupId } : {}),
        }),
      )

    // ranked name order splits the group around an ungrouped row, while the
    // chained child ranks last; the anchor pass runs first and keeps parent
    // and child adjacent, then the cluster pulls the mate up beside its peer
    const ranked = rankAttention([
      working('00-parent'),
      deriveItem(
        row({
          sessionId: 'zz-child',
          kind: 'working',
          reason: 'chained',
          chainedOn: '00-parent',
          chainedOnId: 'chn_1',
        }),
      ),
      working('a-lead'),
      working('b-second', 'g1'),
      working('c-blocker'),
      working('d-mate', 'g1'),
      // needs ranks by oldest wait, so the group's lead ranks first and its
      // mate lands behind the ungrouped blocker until clustering pulls it up
      deriveItem(row({ sessionId: 'n-lead', kind: 'needs-review', since: 1_000, groupId: 'g2' })),
      deriveItem(row({ sessionId: 'n-blocker', kind: 'needs-input', since: 2_000 })),
      deriveItem(row({ sessionId: 'n-mate', kind: 'needs-review', since: 3_000, groupId: 'g2' })),
    ])
    expect(ranked.working.map((i) => i.sessionId)).toEqual([
      '00-parent',
      'zz-child',
      'a-lead',
      'b-second',
      'd-mate',
      'c-blocker',
    ])
    expect(ranked.needs.map((i) => i.sessionId)).toEqual(['n-lead', 'n-mate', 'n-blocker'])
  })
})

describe('clusterGrouped', () => {
  it('anchors every group at its earliest ranked member', () => {
    const rows = [
      bare('a'),
      bare('x-mate', { groupId: 'g1' }),
      bare('b'),
      bare('g-anchor', { groupId: 'g1' }),
      bare('c'),
    ]
    // the group's later member pulls up beside its earliest-ranked peer
    expect(clusterGrouped(rows).map((r) => r.sessionId)).toEqual([
      'a',
      'x-mate',
      'g-anchor',
      'b',
      'c',
    ])
  })

  it('keeps ungrouped order and twin rows', () => {
    const rows = [
      bare('twin'),
      bare('z-late', { groupId: 'g1' }),
      bare('twin', { pid: 2 }),
      bare('a-mate', { groupId: 'g1', pid: 9 }),
    ]
    // twin instances share a group through their session id and both survive;
    // the group's earliest member anchors, its mate pulls up beside it
    expect(clusterGrouped(rows).map((r) => [r.sessionId, r.pid])).toEqual([
      ['twin', undefined],
      ['z-late', undefined],
      ['a-mate', 9],
      ['twin', 2],
    ])
  })

  it('leaves an empty list and ungrouped rows untouched', () => {
    expect(clusterGrouped([])).toEqual([])
    const rows = [bare('b'), bare('a')]
    expect(clusterGrouped(rows).map((r) => r.sessionId)).toEqual(['b', 'a'])
  })
})

describe('groupPositions', () => {
  it('names stack positions from adjacency within one section', () => {
    const rows = [
      bare('solo-run', { groupId: 'g3' }),
      bare('head', { groupId: 'g1' }),
      bare('mid', { groupId: 'g1' }),
      bare('tail', { groupId: 'g1' }),
      bare('loose'),
    ]
    expect(Object.fromEntries(groupPositions(rows))).toEqual({
      'solo-run:0': 'single',
      'head:0': 'first',
      'mid:0': 'middle',
      'tail:0': 'last',
    })
  })

  it('keys positions by instance and skips ungrouped rows', () => {
    const rows = [bare('twin', { groupId: 'g1' }), bare('twin', { pid: 2, groupId: 'g1' })]
    expect(Object.fromEntries(groupPositions(rows))).toEqual({
      'twin:0': 'first',
      'twin:2': 'last',
    })
    expect(groupPositions([bare('plain')]).size).toBe(0)
  })
})

describe('session badge states', () => {
  it('ranks a pending dialog over a turn still running', () => {
    const parked = deriveItem(
      row({
        sessionId: 'sb',
        openInteractions: 1,
        running: true,
        idle: false,
        kind: 'needs-input',
        reason: 'allow write?',
      }),
    )
    expect(parked.kind).toBe('needs-input')
    expect(sessionBadgeOf(true, parked)).toBe('input')
    expect(headerBadgeOf(true, parked)).toBe('input')
  })

  it('marks working from the busy fact or the digest', () => {
    expect(sessionBadgeOf(true, undefined)).toBe('running')

    // a digest that still names the turn running keeps the badge there even
    // before the local snapshot catches up
    const digestRunning = deriveItem(
      row({ sessionId: 'sb', running: true, idle: false, kind: 'working' }),
    )
    expect(sessionBadgeOf(false, digestRunning)).toBe('running')
    expect(headerBadgeOf(false, digestRunning)).toBe('running')
  })

  it('marks queued while a parked prompt waits out its idle window', () => {
    const queued = deriveItem(
      row({
        sessionId: 'sb',
        kind: 'working',
        reason: 'queued: run the tests',
        parked: 1,
        parkedAt: 20,
        since: 20,
      }),
    )
    expect(queued.parked).toBe(true)
    expect(queued.parkedAt).toBe(20)
    expect(sessionBadgeOf(false, queued)).toBe('queued')
    expect(headerBadgeOf(false, queued)).toBe('queued')

    // a live turn outranks its parked prompt: it reads as running while the
    // queue stays visible through the queued-count badges beside the status
    expect(sessionBadgeOf(true, queued)).toBe('running')
    expect(headerBadgeOf(true, queued)).toBe('running')
  })

  it('splits waiting from idle for the switcher and folds them for headers', () => {
    const awaiting = deriveItem(row({ sessionId: 'sb' }))
    expect(awaiting.kind).toBe('awaiting')
    expect(sessionBadgeOf(false, awaiting)).toBe('waiting')
    expect(headerBadgeOf(false, awaiting)).toBe('idle')

    // a completed unreviewed turn badges review on both surfaces, the rail's
    // kind badge; the header keeps it visible like queued
    const review = deriveItem(
      row({ sessionId: 'sb', kind: 'needs-review', since: 10, lastTurnEnd: 10 }),
    )
    expect(review.kind).toBe('needs-review')
    expect(sessionBadgeOf(false, review)).toBe('review')
    expect(headerBadgeOf(false, review)).toBe('review')

    // a locally busy snapshot leads a stale digest still naming review
    expect(sessionBadgeOf(true, review)).toBe('running')

    // no digest at all reads the same as a resting session
    expect(sessionBadgeOf(false, undefined)).toBe('idle')
    expect(headerBadgeOf(false, undefined)).toBe('idle')
  })

  it('marks chained ahead of waiting and maps the digest chain fields', () => {
    const child = deriveItem(
      row({
        sessionId: '01C',
        kind: 'awaiting',
        reason: 'waiting for a prompt',
        chainedOnId: 'chn_1',
        chainedOn: '01P',
      }),
    )
    expect(child.chainedOn).toBe('01P')
    expect(child.chainedOnId).toBe('chn_1')
    expect(child.reason).toBe('waiting for a prompt') // chain facts never touch it
    expect(sessionBadgeOf(false, child)).toBe('chained')
    expect(headerBadgeOf(false, child)).toBe('chained')

    // a chained session behind a live turn or a dialog keeps that badge: the
    // chain stays visible through the fields instead
    expect(sessionBadgeOf(true, child)).toBe('running')

    const parent = deriveItem(
      row({
        sessionId: '01P',
        kind: 'awaiting',
        deliveringId: 'chn_1',
        deliveringTo: '01C',
      }),
    )
    expect(parent.deliveringTo).toBe('01C')
    expect(parent.deliveringId).toBe('chn_1')
    expect(sessionBadgeOf(false, parent)).toBe('chained')
  })

  it('marks an inbound chain ahead of a parked queue', () => {
    const chained = deriveItem(
      row({
        sessionId: 'sb',
        kind: 'awaiting',
        parked: 1,
        parkedAt: 20,
        chainedOnId: 'chn_1',
        chainedOn: '01P',
      }),
    )
    // the handoff lands before anything queued here flushes
    expect(sessionBadgeOf(false, chained)).toBe('chained')
    expect(headerBadgeOf(false, chained)).toBe('chained')

    // an outbound link waits behind this session's own queue instead
    const feeding = deriveItem(
      row({ sessionId: 'sb', kind: 'awaiting', parked: 1, parkedAt: 20, deliveringTo: '01C' }),
    )
    expect(sessionBadgeOf(false, feeding)).toBe('queued')
    expect(headerBadgeOf(false, feeding)).toBe('queued')
  })

  it('names the chain role for the rail and switcher lines', () => {
    const namer = (id: string) => (id === '01P' ? 'parent' : 'child')
    const child = deriveItem(row({ sessionId: '01C', chainedOn: '01P', chainedOnId: 'chn_1' }))
    expect(chainNoticeOf(child, namer)).toBe('chained behind parent')

    const parent = deriveItem(row({ sessionId: '01P', deliveringTo: '01C', deliveringId: 'chn_1' }))
    expect(chainNoticeOf(parent, namer)).toBe('handing off to child')

    // a failed turn holds the handoff, the line names the wait it owes
    const held = deriveItem(
      row({
        sessionId: '01P',
        kind: 'needs-review',
        reason: 'turn failed',
        deliveringTo: '01C',
        deliveringId: 'chn_1',
        chainHold: true,
      }),
    )
    expect(held.chainHold).toBe(true)
    expect(chainNoticeOf(held, namer)).toBe(
      'turn failed, handing off to child after your next turn',
    )
    // the failed turn still reads as review, the wait explains itself below
    expect(sessionBadgeOf(false, held)).toBe('review')
    expect(headerBadgeOf(false, held)).toBe('review')

    // the failure leads its own line: the live role never masks the loss
    const failed = deriveItem(
      row({
        sessionId: '01C',
        chainedOn: '01P',
        chainedOnId: 'chn_1',
        chainFailure: 'child exited',
      }),
    )
    expect(chainNoticeOf(failed, namer)).toBe('chain failed: child exited')
    expect(sessionBadgeOf(false, failed)).toBe('failed')
    expect(headerBadgeOf(false, failed)).toBe('failed')

    expect(chainNoticeOf(deriveItem(row({ sessionId: '01X' })), namer)).toBeUndefined()
  })
})

describe('shared attention ordering', () => {
  it('sorts queues first, oldest wait inside needs, entries below', () => {
    const rows: AttentionSort[] = [
      { sessionId: 'zzz-busy', kind: 'working', queuedAt: 50 },
      { sessionId: 'new-dialog', kind: 'needs-input', since: 500 },
      { sessionId: 'b-idle', kind: 'awaiting', queuedAt: 300 },
      { sessionId: 'old-turn', kind: 'needs-review', since: 100 },
      { sessionId: 'aaa-plain' }, // digest-less ranks with working
      { sessionId: 'old-dialog', kind: 'needs-input', since: 100 },
      { sessionId: 'a-idle', kind: 'awaiting', queuedAt: 100 },
    ]
    expect([...rows].sort(compareAttention).map((r) => r.sessionId)).toEqual([
      'old-dialog', // needs merges kinds by oldest wait, names break ties
      'old-turn',
      'new-dialog',
      'a-idle', // waiting and working queue by entry, movers append
      'b-idle',
      'aaa-plain', // digest-less reads as oldest within working
      'zzz-busy',
    ])
  })

  it('sinks queued rows below live rows in park order', () => {
    const rows: AttentionSort[] = [
      { sessionId: 'late-queued', kind: 'working', parked: true, parkedAt: 500, queuedAt: 10 },
      { sessionId: 'z-live', kind: 'working', queuedAt: 100 },
      { sessionId: 'early-queued', kind: 'working', parked: true, parkedAt: 300, queuedAt: 200 },
      { sessionId: 'a-live', kind: 'working', queuedAt: 400 },
    ]
    expect([...rows].sort(compareAttention).map((r) => r.sessionId)).toEqual([
      'z-live', // live rows keep queue-entry order
      'a-live',
      'early-queued', // the queued tail orders by park time, not entry
      'late-queued',
    ])
  })
})

describe('urgencyRank', () => {
  it('orders dialogs, reviews, working and waiting ahead of ended rows', () => {
    const rows: [string, number][] = [
      ['ended', urgencyRank(true, { kind: 'needs-input' })],
      ['waiting', urgencyRank(false, { kind: 'awaiting' })],
      ['digestless', urgencyRank(false)],
      ['working', urgencyRank(false, { kind: 'working' })],
      ['review', urgencyRank(false, { kind: 'needs-review' })],
      ['dialog', urgencyRank(false, { kind: 'needs-input' })],
    ]
    expect(rows.sort((a, b) => a[1] - b[1]).map(([name]) => name)).toEqual([
      'dialog',
      'review',
      'working',
      'waiting',
      'digestless', // a row the digest has not reached waits too
      'ended',
    ])
  })
})

describe('attendBadgePath', () => {
  it('opens the first dialog of the caller ranked order', () => {
    const needs = [
      deriveItem(
        row({ sessionId: 'old-review', kind: 'needs-review', since: 10, lastTurnEnd: 10 }),
      ),
      deriveItem(
        row({
          sessionId: 'a-dialog',
          openInteractions: 1,
          kind: 'needs-input',
          dialogId: 1,
          since: 20,
        }),
      ),
      deriveItem(
        row({
          sessionId: 'b-dialog',
          openInteractions: 1,
          kind: 'needs-input',
          dialogId: 2,
          since: 30,
        }),
      ),
    ]

    // an older review ranks first but never wins the badge destination
    expect(attendBadgePath(needs)).toBe('/s/a-dialog')
  })

  it('encodes the session id for the route', () => {
    const needs = [
      deriveItem(row({ sessionId: 'one two', openInteractions: 1, kind: 'needs-input' })),
    ]
    expect(attendBadgePath(needs)).toBe('/s/one%20two')
  })

  it('stays undefined without dialogs so callers keep their destination', () => {
    const needs = [deriveItem(row({ sessionId: 'sr', kind: 'needs-review', lastTurnEnd: 10 }))]
    expect(attendBadgePath(needs)).toBeUndefined()
    expect(attendBadgePath([])).toBeUndefined()
  })
})

describe('explicit check-off', () => {
  it('names the dialog or turn target the ack settles', () => {
    const dialog = deriveItem(
      row({
        sessionId: 'sc',
        pid: 3,
        openInteractions: 1,
        kind: 'needs-input',
        reason: 'allow write?',
        dialogId: 9,
      }),
    )
    expect(ackBodyFor(dialog)).toEqual({ sessionId: 'sc', pid: 3, dialogId: 9 })

    const review = deriveItem(
      row({ sessionId: 'sr', kind: 'needs-review', since: 77, lastTurnEnd: 77 }),
    )
    expect(ackBodyFor(review)).toEqual({ sessionId: 'sr', turnEnd: 77 })

    // nothing else is actionable, so nothing else acks
    expect(ackBodyFor(deriveItem(row({ sessionId: 'sw' })))).toBeUndefined()
    expect(
      ackBodyFor(deriveItem(row({ sessionId: 'sw2', running: true, kind: 'working' }))),
    ).toBeUndefined()
  })
})

describe('notice dwell', () => {
  it('gates needs-input raises by age', () => {
    vi.useFakeTimers()
    vi.setSystemTime(60_000)

    const young = deriveItem(row({ sessionId: 'nd', kind: 'needs-input', since: 59_000 }))
    expect(noticeEligible(young)).toBe(false)

    const old = deriveItem(
      row({ sessionId: 'nd', kind: 'needs-input', since: 60_000 - noticeDwellMs }),
    )
    expect(noticeEligible(old)).toBe(true)
  })

  it('passes other kinds and unstamped rows', () => {
    vi.useFakeTimers()
    vi.setSystemTime(60_000)

    // review rows never raise the title or tray, so the gate ignores them
    expect(noticeEligible(deriveItem(row({ sessionId: 'nr', kind: 'needs-review' })))).toBe(true)
    // an unstamped dialog reads as aged in, the server always stamps one
    expect(noticeEligible(deriveItem(row({ sessionId: 'nu', kind: 'needs-input' })))).toBe(true)
  })
})

describe('submit-path turn acks', () => {
  it('stamps the digest row server turn end over the local clock', () => {
    vi.useFakeTimers()
    vi.setSystemTime(9_000) // a client clock far past the server's turn end

    const review = deriveItem(
      row({ sessionId: 'st', kind: 'needs-review', since: 500, lastTurnEnd: 500 }),
    )
    expect(submitTurnEnd(review)).toBe(500)

    // no digest row, or one without a review target, keeps the local clock
    expect(submitTurnEnd(undefined)).toBe(9_000)
    expect(submitTurnEnd(deriveItem(row({ sessionId: 'st' })))).toBe(9_000)
    expect(
      submitTurnEnd(deriveItem(row({ sessionId: 'st', running: true, kind: 'working' }))),
    ).toBe(9_000)
  })
})

describe('failedChainOf', () => {
  const item = (over: Partial<AttentionItem>): AttentionItem => ({
    sessionId: '01C',
    kind: 'awaiting',
    reason: '',
    since: 0,
    pid: 1,
    running: false,
    parked: false,
    ...over,
  })

  it('reads the child row failure into both endpoint ids', () => {
    const failed = failedChainOf(
      item({
        chainedOnId: 'chn_1',
        chainedOn: '01P',
        chainFailure: 'parent exited',
      }),
    )
    expect(failed).toEqual({
      chainId: 'chn_1',
      childId: '01C',
      parentId: '01P',
      reason: 'parent exited',
    })
  })

  it('reads the parent row failure, an exited child still announces', () => {
    const failed = failedChainOf(
      item({
        sessionId: '01P',
        deliveringId: 'chn_1',
        deliveringTo: '01C',
        chainFailure: 'child exited',
      }),
    )
    expect(failed).toEqual({
      chainId: 'chn_1',
      childId: '01C',
      parentId: '01P',
      reason: 'child exited',
    })
  })

  it('ignores live waits and id-less rows', () => {
    expect(failedChainOf(item({ chainedOnId: 'chn_1', chainedOn: '01P' }))).toBeUndefined()
    expect(failedChainOf(item({ chainFailure: 'parent exited' }))).toBeUndefined()
  })
})
