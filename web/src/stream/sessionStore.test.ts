import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { SessionStore } from './sessionStore'
import { SwarmStream } from './swarmStream'
import { MockWebSocket } from '../test/mockWebSocket'
import { ctlSnapshot } from '../test/ctlSnapshot'
import { sessions } from '../api/endpoints'
import type { ServerFrame } from '../api/types'

// The store rides the real stream client over a mock socket and fetch mocks
// shaped like the Go handlers: warm entries keep their subscription with no
// view mounted, tracked roster sessions do too, and two views of one session
// share one state object.

function eventFrame(sessionId: string, name: string, seq: number, data?: unknown): ServerFrame {
  return { type: 'event', sessionId, event: { event: name, seq, data } }
}

// An init whose head's parent is missing locally: the unrooted shape that
// leaves a load-older control visible.
function unrootedInit(sessionId: string) {
  return {
    type: 'init' as const,
    sessionId,
    state: { ...ctlSnapshot(sessionId), head: 'e2' },
    entries: [{ id: 'e2', parentId: 'e1', type: 'message', ts: 2 }],
  }
}

describe('SessionStore', () => {
  let stream: SwarmStream
  let store: SessionStore

  beforeEach(() => {
    vi.useFakeTimers()
    MockWebSocket.instances = []
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL) => {
        const path = String(url)
        const id = /\/api\/sessions\/([^/]+)\/snapshot/.exec(path)?.[1]
        return Promise.resolve(Response.json(id ? ctlSnapshot(id) : {}))
      }),
    )
    stream = new SwarmStream({
      url: 'ws://swarm/api/stream',
      socketFactory: (u) => new MockWebSocket(u),
      jitter: false,
    })
    store = new SessionStore(stream)
  })

  // a fresh stream per test still leaves the old one listening on document
  // visibility, and its fake timers pending: tear both down like swarmStream.test
  afterEach(() => {
    stream.disconnect()
    vi.useRealTimers()
    vi.restoreAllMocks() // a leaked entries spy must not shadow later fetch mocks
  })

  function openSocket(): MockWebSocket {
    const ws = MockWebSocket.instances.at(-1)
    if (!ws) throw new Error('no socket created')
    ws.open()
    return ws
  }

  function sentFrames(ws: MockWebSocket): unknown[] {
    return ws.sent.map((raw) => JSON.parse(raw))
  }

  // Holds every fetch reply for manual release, in call order, so tests land
  // overlapping responses in an order of their choosing.
  function holdFetches(): Array<(res: Response) => void> {
    const resolvers: Array<(res: Response) => void> = []
    vi.mocked(fetch).mockImplementation(
      () => new Promise<Response>((resolve) => resolvers.push(resolve)),
    )
    return resolvers
  }

  it('shares one state object and one subscription between two views', async () => {
    const release1 = store.acquire('s1')
    const release2 = store.acquire('s1')
    openSocket()

    expect(sentFrames(MockWebSocket.instances[0])).toEqual([{ type: 'subscribe', sessionId: 's1' }])

    const seen: string[] = []
    const stop = store.subscribeState('s1', () => seen.push('changed'))
    MockWebSocket.instances[0].message({
      type: 'init',
      sessionId: 's1',
      state: ctlSnapshot('s1'),
      entries: [],
    })
    expect(seen).toEqual(['changed'])
    expect(store.peek('s1').snapshot.session.id).toBe('s1')

    // one release keeps the session subscribed for the other view
    release1()
    expect(sentFrames(MockWebSocket.instances[0])).toHaveLength(1)
    release2()
    // last release keeps it warm: still no unsubscribe
    expect(sentFrames(MockWebSocket.instances[0])).toHaveLength(1)
    stop()
  })

  it('keeps recently viewed sessions warm and evicts beyond the cap', async () => {
    // four released sessions stay subscribed, a fifth evicts the coldest
    for (const id of ['a', 'b', 'c', 'd']) store.acquire(id)()
    store.acquire('e')()
    const ws = openSocket()
    await vi.advanceTimersByTimeAsync(0)

    const subscribes = () =>
      sentFrames(ws).filter((f) => (f as { type: string }).type === 'subscribe')
    expect(subscribes().map((f) => (f as { sessionId: string }).sessionId)).toEqual([
      'b',
      'c',
      'd',
      'e',
    ])

    // a warm session re-acquires with no resubscribe: switching is instant
    const warm = store.acquire('b')
    expect(subscribes()).toHaveLength(4)
    warm()

    // one more cold session evicts the next coldest with a real unsubscribe
    store.acquire('f')()
    const unsubs = sentFrames(ws).filter((f) => (f as { type: string }).type === 'unsubscribe')
    expect(unsubs.map((f) => (f as { sessionId: string }).sessionId)).toEqual(['c'])
  })

  it('keeps a long-held view warm over stale sessions', async () => {
    // one view stays mounted while other sessions cycle through the pool
    const hold = store.acquire('held')
    for (const id of ['a', 'b', 'c', 'd']) store.acquire(id)()
    const ws = openSocket()
    await vi.advanceTimersByTimeAsync(0)

    // releasing counts as a use, so the stalest warm session ('a') evicts
    // rather than the view that was just held open and closed
    hold()
    const unsubs = sentFrames(ws).filter((f) => (f as { type: string }).type === 'unsubscribe')
    expect(unsubs.map((f) => (f as { sessionId: string }).sessionId)).toEqual(['a'])

    // later navigation keeps evicting coldest-first, the held view survives
    store.acquire('e')()
    const rest = sentFrames(ws).filter((f) => (f as { type: string }).type === 'unsubscribe')
    expect(rest.map((f) => (f as { sessionId: string }).sessionId)).toEqual(['a', 'b'])
  })

  it('applies events to warm sessions and resnapshots after a turn ends', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })

    ws.message(eventFrame('s1', 'turn.start', 1, { model: 'm' }))
    expect(store.peek('s1').snapshot.running).toBe(true)

    const fetchMock = vi.mocked(fetch)
    fetchMock.mockClear()
    ws.message(eventFrame('s1', 'turn.end', 2, { stop: 'end_turn' }))
    expect(store.peek('s1').snapshot.running).toBe(false)

    // the poll-only totals refresh shortly after the turn end
    await vi.advanceTimersByTimeAsync(300)
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/s1/snapshot'))).toBe(true)
  })

  it('recovers a frozen view after the child restarts', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })
    ws.message(eventFrame('s1', 'turn.start', 40, { model: 'old' }))
    expect(store.peek('s1').snapshot.running).toBe(true)

    // the process died and a replacement came up: reconnecting then online
    // arrive with no second init, and the replacement renumbers seq from one
    ws.message({ type: 'child', sessionId: 's1', state: 'reconnecting', detail: 'connection lost' })
    expect(stream.sessionPhase('s1')).toBe('resyncing')
    ws.message({ type: 'child', sessionId: 's1', state: 'online' })
    const syncs = sentFrames(ws).filter((f) => (f as { type: string }).type === 'sync')
    expect(syncs).toEqual([{ type: 'sync', sessionId: 's1' }])

    // the sync answer rebuilds state, so the renumbered stream applies again
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })
    expect(stream.sessionPhase('s1')).toBe('live')
    ws.message(eventFrame('s1', 'turn.start', 1, { model: 'new' }))
    expect(store.peek('s1').snapshot.running).toBe(true)
  })

  it('keeps stream state newer than a stale snapshot read', async () => {
    // The poll's response was read upstream before the dialog opened and lands
    // after its event, the stamp says so, so only poll-only facts merge.
    const snap = { ...ctlSnapshot('s1'), seq: 3, cwd: '/elsewhere', interactions: [] }
    vi.mocked(fetch).mockImplementation(() => Promise.resolve(Response.json(snap)))
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })
    ws.message(
      eventFrame('s1', 'interaction.pending', 5, {
        id: 7,
        kind: 'confirm',
        prompt: 'Allow write access?',
      }),
    )
    expect(store.peek('s1').snapshot.interactions).toHaveLength(1)

    await vi.advanceTimersByTimeAsync(21_000) // the resnapshot cadence runs at least once
    expect(store.peek('s1').snapshot.cwd).toBe('/elsewhere')
    expect(store.peek('s1').snapshot.interactions).toHaveLength(1)
  })

  it('drops snapshot reads that raced a stream rebuild', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })

    // Hold the poll's response until a reconnect-style init has rebuilt state.
    let respond!: (res: Response) => void
    vi.mocked(fetch).mockImplementation(
      () => new Promise<Response>((resolve) => (respond = resolve)),
    )
    await vi.advanceTimersByTimeAsync(21_000)
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })

    const stale = Response.json({ ...ctlSnapshot('s1'), cwd: '/before-the-rebuild' })
    respond(stale)
    await vi.advanceTimersByTimeAsync(0)
    expect(store.peek('s1').snapshot.cwd).toBe('') // the pre-init read never lands
  })

  it('drops a superseded poll after a turn refresh', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })

    const replies = holdFetches()
    await vi.advanceTimersByTimeAsync(20_000) // the interval poll starts first
    ws.message(eventFrame('s1', 'turn.start', 1, { model: 'm' }))
    ws.message(eventFrame('s1', 'turn.end', 2, { stop: 'end_turn' }))
    await vi.advanceTimersByTimeAsync(200) // the post-turn refresh starts second
    expect(replies).toHaveLength(2)

    const afterTurn = {
      ...ctlSnapshot('s1'),
      cwd: '/after-turn',
      seat: { held: true, holder: 'swarm', yours: true },
    }
    const beforeTurn = {
      ...ctlSnapshot('s1'),
      seq: 99,
      cwd: '/before-turn',
      seat: { held: false, yours: false },
    }

    // the newer reply lands first with the post-turn facts
    replies[1](Response.json(afterTurn))
    await vi.advanceTimersByTimeAsync(0)
    expect(store.peek('s1').snapshot.cwd).toBe('/after-turn')

    // the older reply lands last, its stamp passes the reducer's freshness
    // gate, so only the ordering guard keeps it from regressing fresher state
    replies[0](Response.json(beforeTurn))
    await vi.advanceTimersByTimeAsync(0)
    expect(store.peek('s1').snapshot.cwd).toBe('/after-turn')
    expect(store.peek('s1').snapshot.seat).toEqual({ held: true, holder: 'swarm', yours: true })
  })

  it('drops a superseded turn refresh after a poll', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })
    ws.message(eventFrame('s1', 'turn.start', 1, { model: 'm' }))
    ws.message(eventFrame('s1', 'turn.end', 2, { stop: 'end_turn' }))

    const replies = holdFetches()
    await vi.advanceTimersByTimeAsync(100) // the post-turn refresh starts first
    await vi.advanceTimersByTimeAsync(20_000) // the interval poll supersedes it
    expect(replies).toHaveLength(2)

    const fromPoll = { ...ctlSnapshot('s1'), seq: 99, cwd: '/from-poll' }
    const fromTurn = { ...ctlSnapshot('s1'), seq: 99, cwd: '/from-turn' }

    replies[1](Response.json(fromPoll))
    await vi.advanceTimersByTimeAsync(0)
    expect(store.peek('s1').snapshot.cwd).toBe('/from-poll')

    // the superseded turn refresh resolves last with an equally fresh stamp
    replies[0](Response.json(fromTurn))
    await vi.advanceTimersByTimeAsync(0)
    expect(store.peek('s1').snapshot.cwd).toBe('/from-poll')
  })

  it('applies sequential snapshot replies in order', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })

    const replies = holdFetches()
    await vi.advanceTimersByTimeAsync(20_000) // the interval poll starts and lands
    expect(replies).toHaveLength(1)
    replies[0](Response.json({ ...ctlSnapshot('s1'), seq: 5, cwd: '/first' }))
    await vi.advanceTimersByTimeAsync(0)
    expect(store.peek('s1').snapshot.cwd).toBe('/first')

    // a later request that starts after the last one settled still applies:
    // the guard drops only superseded reads, never every overlapping one
    ws.message(eventFrame('s1', 'turn.start', 1, { model: 'm' }))
    ws.message(eventFrame('s1', 'turn.end', 2, { stop: 'end_turn' }))
    await vi.advanceTimersByTimeAsync(200)
    expect(replies).toHaveLength(2)
    replies[1](Response.json({ ...ctlSnapshot('s1'), seq: 6, cwd: '/second' }))
    await vi.advanceTimersByTimeAsync(0)
    expect(store.peek('s1').snapshot.cwd).toBe('/second')
  })

  it('signals digest changes only on queue-moving transitions', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })

    const changes: string[] = []
    store.onDigestChange(() => changes.push('digest'))

    // transcript and activity churn never touches the digest facts
    ws.message(eventFrame('s1', 'entry.append', 1, { type: 'text', ts: 1, data: '' }))
    ws.message(eventFrame('s1', 'activity', 2, { rows: [{ label: 'reading main.go' }] }))
    expect(changes).toEqual([])

    // a dialog opening moves the session into the needs queue
    ws.message(
      eventFrame('s1', 'interaction.pending', 3, {
        id: 7,
        kind: 'confirm',
        prompt: 'Allow write access?',
      }),
    )
    expect(changes).toEqual(['digest'])

    // answering it settles the dialog and starts the turn
    ws.message(eventFrame('s1', 'turn.start', 4, { model: 'm' }))
    ws.message(eventFrame('s1', 'interaction.settled', 5, { id: 7, answered: true }))
    expect(changes).toEqual(['digest', 'digest', 'digest'])

    // the turn ending drops the session back out of working
    ws.message(eventFrame('s1', 'turn.end', 6, { stop: 'end_turn' }))
    expect(changes).toHaveLength(4)
  })

  it('drops snapshot reads that raced a session exit', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })
    ws.message(eventFrame('s1', 'turn.start', 1, { model: 'm' }))
    ws.message(eventFrame('s1', 'status', 2, { spinning: true }))

    // Hold the poll's response until the session has exited mid-turn.
    let respond!: (res: Response) => void
    vi.mocked(fetch).mockImplementation(
      () => new Promise<Response>((resolve) => (respond = resolve)),
    )
    await vi.advanceTimersByTimeAsync(21_000)
    ws.message(eventFrame('s1', 'session.exit', 3, { reason: 'sigterm' }))
    // the exit closed the turn itself: no turn.end ever arrives
    expect(store.peek('s1').snapshot.running).toBe(false)
    expect(store.peek('s1').snapshot.spinning).toBe(false)

    // the fleet's final view still carries the busy facts at a fresh stamp
    // landing it must not resurrect them
    respond(Response.json({ ...ctlSnapshot('s1'), seq: 3, running: true, spinning: true }))
    await vi.advanceTimersByTimeAsync(0)
    expect(store.peek('s1').snapshot.running).toBe(false)
    expect(store.peek('s1').snapshot.spinning).toBe(false)

    // the turn-end resnapshot the exit scheduled stays settled too
    vi.mocked(fetch).mockImplementation(() => Promise.resolve(Response.json(ctlSnapshot('s1'))))
    await vi.advanceTimersByTimeAsync(300)
    expect(store.peek('s1').snapshot.spinning).toBe(false)
    expect(store.peek('s1').exitReason).toBe('sigterm')
  })

  it('tracks roster sessions and feeds the digest without views', async () => {
    store.trackAll(['a', 'b'])
    const ws = openSocket()
    await vi.advanceTimersByTimeAsync(0)

    const subscribes = () =>
      sentFrames(ws).filter((f) => (f as { type: string }).type === 'subscribe')
    expect(subscribes().map((f) => (f as { sessionId: string }).sessionId)).toEqual(['a', 'b'])

    const changes: string[] = []
    store.onDigestChange(() => changes.push('digest'))
    ws.message(eventFrame('b', 'interaction.pending', 1, { id: 7, kind: 'confirm', prompt: '?' }))
    expect(changes).toEqual(['digest'])
    expect(store.peek('b').snapshot.interactions).toHaveLength(1)
  })

  it('pins tracked sessions and drops them when the roster moves on', async () => {
    store.trackAll(['a', 'b'])
    store.acquire('c')()
    const ws = openSocket()
    await vi.advanceTimersByTimeAsync(0)
    expect(sentFrames(ws)).toHaveLength(3) // tracked and viewed all subscribed

    // roster drops 'a': unreferenced tracked entries unsubscribe entirely
    store.trackAll(['b', 'c'])
    const firstOut = sentFrames(ws)
      .filter((f) => (f as { type: string }).type === 'unsubscribe')
      .map((f) => (f as { sessionId: string }).sessionId)
    expect(firstOut).toEqual(['a'])

    // dropping 'c' too releases it despite warm-cap room
    store.trackAll(['b'])
    const rest = sentFrames(ws)
      .filter((f) => (f as { type: string }).type === 'unsubscribe')
      .map((f) => (f as { sessionId: string }).sessionId)
    expect(rest).toEqual(['a', 'c'])
  })

  it('skips snapshot polls for tracked sessions without views', async () => {
    store.trackAll(['s1'])
    const ws = openSocket()
    await vi.advanceTimersByTimeAsync(0)
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })

    const fetchMock = vi.mocked(fetch)
    fetchMock.mockClear()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/s1/snapshot'))).toBe(false)

    // frames still apply for the digest even with no poll running
    ws.message(eventFrame('s1', 'interaction.pending', 1, { id: 7, kind: 'confirm' }))
    expect(store.peek('s1').snapshot.interactions).toHaveLength(1)
  })

  it('resnapshots a tracked session when a view returns', async () => {
    store.trackAll(['s1'])
    const ws = openSocket()
    await vi.advanceTimersByTimeAsync(0)
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })

    const fetchMock = vi.mocked(fetch)
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/s1/snapshot'))).toBe(false)

    const release = store.acquire('s1')
    await vi.advanceTimersByTimeAsync(0)
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/s1/snapshot'))).toBe(true)
    release()
  })

  it('skips the first-view fetch before any init lands', async () => {
    store.trackAll(['s1'])
    openSocket()
    await vi.advanceTimersByTimeAsync(0)

    const fetchMock = vi.mocked(fetch)
    fetchMock.mockClear()
    const release = store.acquire('s1')
    await vi.advanceTimersByTimeAsync(0)
    // the init carries everything, no snapshot poll races it
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/s1/snapshot'))).toBe(false)
    release()
  })

  it('unsubscribes everything on dispose', async () => {
    for (const id of ['a', 'b', 'c', 'd']) store.acquire(id)()
    const ws = openSocket()
    await vi.advanceTimersByTimeAsync(0)
    expect(sentFrames(ws)).toHaveLength(4)

    store.dispose()
    const unsubs = sentFrames(ws).filter((f) => (f as { type: string }).type === 'unsubscribe')
    expect(unsubs).toHaveLength(4)
  })

  it('stops polling sessions that ended for good', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })
    ws.message({ type: 'child', sessionId: 's1', state: 'exited' })

    const fetchMock = vi.mocked(fetch)
    fetchMock.mockClear()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/s1/snapshot'))).toBe(false)
  })

  it('stops polling sessions that went lost', async () => {
    store.acquire('s1')
    const ws = openSocket()
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })
    ws.message({ type: 'child', sessionId: 's1', state: 'gone' })

    const fetchMock = vi.mocked(fetch)
    fetchMock.mockClear()
    await vi.advanceTimersByTimeAsync(60_000)
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/s1/snapshot'))).toBe(false)

    // the child's return lands an init and polling resumes on its own
    ws.message({ type: 'child', sessionId: 's1', state: 'online' })
    ws.message({ type: 'init', sessionId: 's1', state: ctlSnapshot('s1'), entries: [] })
    expect(stream.sessionPhase('s1')).toBe('live')
    await vi.advanceTimersByTimeAsync(20_000)
    expect(fetchMock.mock.calls.some(([url]) => String(url).endsWith('/s1/snapshot'))).toBe(true)
  })

  it('answers dry for an untracked session', async () => {
    expect(await store.loadOlder('ghost')).toEqual({ kind: 'dry' })
  })

  it('pages older history and re-roots the chain', async () => {
    store.acquire('s1')
    openSocket().message(unrootedInit('s1'))
    expect(store.peek('s1').chain.rooted).toBe(false)

    vi.mocked(fetch).mockImplementation(() =>
      Promise.resolve(Response.json({ entries: [{ id: 'e1', type: 'message', ts: 1 }] })),
    )
    expect(await store.loadOlder('s1')).toEqual({ kind: 'loaded' })

    const url = String(
      vi
        .mocked(fetch)
        .mock.calls.map((c) => String(c[0]))
        .find((u) => u.includes('/entries')),
    )
    expect(url).toBe('/api/sessions/s1/entries?before=e2&limit=200')
    expect(store.peek('s1').chain.rooted).toBe(true)
    expect(store.peek('s1').chain.oldestId).toBe('e1')
  })

  it('reports a dry page without touching state', async () => {
    store.acquire('s1')
    openSocket().message(unrootedInit('s1'))
    const before = store.peek('s1')

    vi.mocked(fetch).mockImplementation(() => Promise.resolve(Response.json({ entries: [] })))
    expect(await store.loadOlder('s1')).toEqual({ kind: 'dry' })
    expect(store.peek('s1')).toBe(before)
  })

  it('reports a failed page without touching state', async () => {
    store.acquire('s1')
    openSocket().message(unrootedInit('s1'))
    const before = store.peek('s1')

    vi.mocked(fetch).mockImplementation(() =>
      Promise.resolve(
        Response.json({ error: 'unavailable', message: 'child is gone' }, { status: 503 }),
      ),
    )
    expect(await store.loadOlder('s1')).toEqual({
      kind: 'failed',
      message: 'child is gone',
    })
    expect(store.peek('s1')).toBe(before)
  })

  it('maps a non-API rejection to plain copy', async () => {
    store.acquire('s1')
    openSocket().message(unrootedInit('s1'))

    vi.spyOn(sessions, 'entries').mockRejectedValueOnce(new TypeError('boom'))
    expect(await store.loadOlder('s1')).toEqual({
      kind: 'failed',
      message: 'Loading older history failed.',
    })
  })
})
