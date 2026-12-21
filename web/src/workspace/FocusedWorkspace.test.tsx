import { act, fireEvent, render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import FocusedWorkspace from './FocusedWorkspace'
import { ChainDialog } from './ChainDialog'
import { GroupDialog } from './GroupDialog'
import { QueueDialog } from './QueueDialog'
import { AuthProvider } from '../providers/auth'
import { SwarmProvider } from '../providers/swarm'
import { WorkspaceProvider } from '../providers/workspace'
import { resetSettingsForTest } from '../state/settingsStore'
import { MockWebSocket } from '../test/mockWebSocket'
import { ctlSnapshot } from '../test/ctlSnapshot'
import { resetQueueEntries } from './attention'
import type { AttentionRow } from '../api/types'

// The rail renders over the real provider stack with fetch and WebSocket
// mocks: mixed attention rows fill the three queues, acting on a row posts
// one acknowledgment and re-reads the digest, and the keyboard drives the
// queue.
const DIALOG = '01AAAAAAAAAAAAAA'
const REVIEW = '01BBBBBBBBBBBBBB'
const WORKER = '01CCCCCCCCCCCCCC'

function attentionRows(): AttentionRow[] {
  return [
    {
      sessionId: REVIEW,
      pid: 2,
      openInteractions: 0,
      running: false,
      idle: true,
      lastTurnEnd: Date.now() - 60_000,
      lastStop: 'end_turn',
      kind: 'needs-review',
      reason: 'turn complete',
      since: Date.now() - 60_000,
    },
    {
      sessionId: DIALOG,
      pid: 1,
      openInteractions: 1,
      running: false,
      idle: false,
      dialogId: 7,
      dialogPrompt: 'allow write access?',
      dialogAt: Date.now() - 30_000,
      kind: 'needs-input',
      reason: 'allow write access?',
      since: Date.now() - 30_000,
    },
    {
      sessionId: WORKER,
      pid: 3,
      openInteractions: 0,
      running: true,
      idle: false,
      activity: 'reading main.go',
      kind: 'working',
      reason: 'reading main.go',
    },
  ]
}

function waitingRow(): AttentionRow {
  return {
    sessionId: '01WAITING00000000',
    pid: 4,
    openInteractions: 0,
    running: false,
    idle: true,
    kind: 'awaiting',
    reason: 'waiting for a prompt',
  }
}

function sessionsList() {
  return [
    { sessionId: DIALOG, name: 'dialog session', state: 'online', spawnedBy: 'external' },
    { sessionId: REVIEW, name: 'review session', state: 'online', spawnedBy: 'external' },
    { sessionId: WORKER, name: 'worker session', state: 'online', spawnedBy: 'external' },
  ]
}

describe('FocusedWorkspace', () => {
  let sockets: MockWebSocket[]
  let routes: Map<string, (init?: RequestInit) => Response>
  let attention: AttentionRow[]

  beforeEach(() => {
    localStorage.clear()
    resetSettingsForTest()
    resetQueueEntries()
    vi.stubGlobal(
      'WebSocket',
      class extends MockWebSocket {
        constructor(url: string) {
          super(url)
          sockets.push(this)
        }
      },
    )
    sockets = []
    attention = attentionRows()
    routes = new Map([
      ['/api/me', () => Response.json({ username: 'you', via: 'cookie' })],
      ['/api/sessions', () => Response.json(sessionsList())],
      ['/api/attention', () => Response.json(attention)],
      ['/api/settings', () => Response.json({ titleModel: '', autoGroup: true })],
      ['/api/saved-sessions', () => Response.json([])],
      ['/api/models/options', () => Response.json([])],
      // the server settles the ack, then this device's digest re-reads settled
      [
        '/api/attention/ack',
        (init?: RequestInit) => {
          const body = JSON.parse(String(init?.body ?? '{}')) as {
            sessionId: string
            dialogId?: number
            turnEnd?: number
          }
          attention = attention.map((row) => {
            if (row.sessionId !== body.sessionId) return row
            const settled = {
              ...row,
              kind: 'awaiting' as const,
              reason: 'waiting for a prompt',
              since: 0,
            }
            if (body.dialogId !== undefined && row.dialogId === body.dialogId) {
              return { ...settled, ackedDialog: true }
            }
            if (body.turnEnd !== undefined && row.lastTurnEnd === body.turnEnd) {
              return { ...settled, ackedTurn: body.turnEnd }
            }
            return row
          })
          return new Response(null, { status: 204 })
        },
      ],
    ])
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = String(url)
          .replace(/^https?:\/\/[^/]+/, '')
          .split('?')[0]
        const snap = /\/api\/sessions\/([^/]+)\/snapshot/.exec(path)
        if (snap) return Promise.resolve(Response.json(ctlSnapshot(snap[1])))
        if (/\/api\/sessions\/[^/]+\/entries$/.test(path))
          return Promise.resolve(Response.json({ entries: [] }))
        const respond = routes.get(path)
        if (!respond) throw new Error(`unexpected fetch ${path}`)
        return Promise.resolve(respond(init))
      }),
    )
  })

  afterEach(() => {
    sockets = []
    vi.unstubAllGlobals()
  })

  function renderFocused(initialEntry = '/focused') {
    return render(
      <MemoryRouter initialEntries={[initialEntry]}>
        <AuthProvider>
          <SwarmProvider>
            <WorkspaceProvider>
              <Routes>
                <Route path="/focused" element={<FocusedWorkspace />} />
                <Route path="/tile" element={<div>tile</div>} />
              </Routes>
              <ChainDialog />
              <GroupDialog />
              <QueueDialog />
            </WorkspaceProvider>
          </SwarmProvider>
        </AuthProvider>
      </MemoryRouter>,
    )
  }

  function rail() {
    return screen.getByLabelText('Focus queue')
  }

  // Rows are role=button divs, not native buttons, so queries go through the
  // data attribute to stay ordered and unambiguous.
  function railRows(): HTMLElement[] {
    return [...rail().querySelectorAll<HTMLElement>('[data-session-id]')]
  }

  // The hosted session's header label, what "opened in the main pane" means:
  // every live session keeps a stream subscription now, so frames say nothing
  // about selection.
  function mainHeading(): HTMLElement {
    return document.querySelector('.workspace-main .session-header h1')!
  }

  // The stream connects eagerly, opening the socket lets subscriptions fly.
  async function openSocket() {
    await waitFor(() => expect(sockets.length).toBeGreaterThan(0))
    act(() => sockets[0].open())
    await screen.findByText('dialog session') // attention rows have landed
  }

  it('renders three queues with needs merged oldest-first', async () => {
    attention = [...attentionRows(), waitingRow()]
    renderFocused()
    await openSocket()

    // the review's turn ended before the dialog opened, so it leads the
    // merged Needs input queue ahead of the dialog, the waiting agent and the
    // busy row
    const rows = railRows().map((row) => row.textContent ?? '')
    expect(rows[0]).toContain('review session')
    expect(rows[0]).toContain('turn complete')
    expect(rows[1]).toContain('dialog session')
    expect(rows[1]).toContain('allow write access?')
    expect(rows[2]).toContain('01WAITIN…')
    expect(rows[2]).toContain('waiting for a prompt')
    expect(rows[3]).toContain('worker session')
    expect(rows[3]).toContain('reading main.go')

    // rows badge their own kind while the queues carry shared titles
    expect(rows[0]).toContain('review')
    expect(rows[1]).toContain('input')
    expect(rows[2]).toContain('waiting')
    expect(rows[3]).toContain('running')
    const headings = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(headings).toEqual(['Needs input (2)', 'Waiting (1)', 'Working (1)'])
  })

  it('shows a chained follow-up under Working, not Waiting', async () => {
    // the chained follow-up session the chain pump holds: the digest row is a
    // plain awaiting wait, but the chain fold moves it into Working with the
    // chained badge and the queue-role line
    attention = [
      {
        sessionId: '01QUEUED0000000000',
        pid: 5,
        openInteractions: 0,
        running: false,
        idle: true,
        kind: 'awaiting',
        reason: 'waiting for a prompt',
        chainedOn: DIALOG,
        chainedOnId: 'chn_1',
      },
    ]
    renderFocused()
    await waitFor(() => expect(sockets.length).toBeGreaterThan(0))
    act(() => sockets[0].open())
    await screen.findByText('chained behind dialog session')

    const row = railRows()[0]
    expect(row.textContent).toContain('chained')
    expect(row.textContent).not.toContain('waiting')
    const headings = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(headings).toEqual(['Working (1)'])
  })

  it('lists a chained session directly below its working parent', async () => {
    // the parent keeps a live turn, the child waits behind it: one Working
    // section, parent first, the queued child immediately after
    attention = [
      {
        sessionId: WORKER,
        pid: 3,
        openInteractions: 0,
        running: true,
        idle: false,
        activity: 'reading main.go',
        kind: 'working',
        reason: 'reading main.go',
      },
      {
        sessionId: '01QUEUED0000000000',
        pid: 5,
        openInteractions: 0,
        running: false,
        idle: true,
        kind: 'awaiting',
        reason: 'waiting for a prompt',
        chainedOn: WORKER,
        chainedOnId: 'chn_2',
      },
    ]
    renderFocused()
    await waitFor(() => expect(sockets.length).toBeGreaterThan(0))
    act(() => sockets[0].open())
    await screen.findByText('chained behind worker session')

    const ids = railRows().map((row) => row.dataset.sessionId)
    expect(ids).toEqual([WORKER, '01QUEUED0000000000'])
    const headings = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(headings).toEqual(['Working (2)'])
  })

  it('badges parked prompts by the live turn in the working queue', async () => {
    attention = [
      ...attentionRows().map((row) =>
        row.sessionId === WORKER ? { ...row, parked: 1, parkedPrompt: 'run the tests' } : row,
      ),
      // an idle session holding its queue waits in Working too
      {
        sessionId: '01PARKEDIDLE00000',
        pid: 6,
        openInteractions: 0,
        running: false,
        idle: true,
        kind: 'working',
        reason: 'queued: sweep the tmp dir',
        since: Date.now() - 10_000,
        parked: 2,
        parkedPrompt: 'sweep the tmp dir',
      },
    ]
    renderFocused()
    await openSocket()

    const badge = (i: number) => railRows()[i]!.querySelector('.badge')?.textContent ?? ''
    // a live turn outranks its parked prompt and keeps reading running, while
    // an idle session waiting to deliver its queue badges queued
    expect(railRows().map((row) => row.dataset.sessionId)).toEqual([
      REVIEW,
      DIALOG,
      WORKER,
      '01PARKEDIDLE00000',
    ])
    expect(badge(2)).toBe('running')
    expect(badge(3)).toBe('queued')
    const headings = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(headings).toEqual(['Needs input (2)', 'Working (2)'])
  })

  it('renders rail waits in the shared relative format', async () => {
    attention = [...attentionRows(), waitingRow()]
    renderFocused()
    await openSocket()

    // wait ages share the rewind/run-history dialect: bare durations, never
    // "ago", and rows without a wait stamp render none at all
    const waits = [...rail().querySelectorAll('.rail-wait')].map((w) => w.textContent ?? '')
    expect(waits).toEqual(['1m', expect.stringMatching(/^\d+s$/)])
  })

  it('marks a one-shot run with the glyph alone on its row', async () => {
    attention = attentionRows().map((row) =>
      row.sessionId === WORKER ? { ...row, oneshot: true } : row,
    )
    renderFocused()
    await openSocket()

    const worker = railRows().find((row) => row.dataset.sessionId === WORKER)!
    const mark = worker.querySelector<HTMLElement>('.badge.oneshot.compact')
    expect(mark).toHaveAttribute('role', 'img')
    expect(mark).toHaveAttribute('aria-label', 'one-shot')
    // the glyph stands in for the label
    expect(worker.textContent).not.toContain('one-shot run')
    // rows of every other shape carry no marker
    expect(railRows().filter((row) => row.querySelector('.oneshot') !== null)).toHaveLength(1)
  })

  it('hides empty queue sections', async () => {
    attention = []
    renderFocused()

    // an all-empty rail renders no section chrome, only the empty notice
    expect(await screen.findByText('Select a session from the rail.')).toBeInTheDocument()
    expect(await screen.findByText('No sessions running')).toBeInTheDocument()
    expect(rail().querySelectorAll('.rail-section-title')).toHaveLength(0)
  })

  it('renders no grid state filter in the rail', async () => {
    attention = [...attentionRows(), waitingRow()]
    renderFocused()
    await openSocket()

    // the state select, urgency toggle and bulk select stay on SessionsHome
    expect(screen.queryByRole('combobox', { name: 'Filter by state' })).not.toBeInTheDocument()
    expect(screen.queryByText('Urgency first')).not.toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Select all visible' })).not.toBeInTheDocument()
  })

  it('avoids claiming an empty roster while it loads', async () => {
    attention = []
    let release!: (r: Response) => void
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request, init?: RequestInit) => {
        const path = String(url)
          .replace(/^https?:\/\/[^/]+/, '')
          .split('?')[0]
        const snap = /\/api\/sessions\/([^/]+)\/snapshot/.exec(path)
        if (snap) return Promise.resolve(Response.json(ctlSnapshot(snap[1])))
        if (path === '/api/me')
          return Promise.resolve(Response.json({ username: 'you', via: 'cookie' }))
        if (path === '/api/sessions') {
          // parked like a real fetch, so the empty rail waits out its roster
          return new Promise<Response>((resolve) => {
            release = resolve
          })
        }
        if (
          path === '/api/attention' ||
          path === '/api/saved-sessions' ||
          path === '/api/models/options'
        ) {
          return Promise.resolve(Response.json([]))
        }
        throw new Error(`unexpected fetch ${init?.method ?? 'GET'} ${path}`)
      }),
    )
    renderFocused()

    // the rail claims nothing about the fleet before the roster commits
    const loading = screen.getByText('Loading sessions…')
    expect(loading).toHaveAttribute('role', 'status')
    expect(loading).toHaveAttribute('aria-busy', 'true')
    expect(screen.queryByText('No sessions running')).not.toBeInTheDocument()

    release(Response.json(sessionsList()))
    // the loaded roster with an empty digest settles on the loaded-empty claim
    await screen.findByText('No sessions running')
    expect(screen.queryByText('Loading sessions…')).not.toBeInTheDocument()
  })

  it('hides sections with no sessions', async () => {
    attention = [attentionRows()[2]] // only the busy worker lands
    renderFocused()
    await waitFor(() => expect(sockets.length).toBeGreaterThan(0))
    act(() => sockets[0].open())
    await screen.findByText('worker session') // attention rows have landed

    const titles = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(titles).toEqual(['Working (1)'])
  })

  it('opens the selected row in the main pane and swaps on click', async () => {
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    await user.click(within(rail()).getByText('dialog session'))
    await waitFor(() => expect(mainHeading().textContent).toContain('dialog session'))

    // swapping rows re-hosts the pane; subscriptions stay warm either way
    await user.click(within(rail()).getByText('worker session'))
    await waitFor(() => expect(mainHeading().textContent).toContain('worker session'))
    expect(sockets[0].sent.some((raw) => JSON.parse(raw).type === 'unsubscribe')).toBe(false)
  })

  it('clears a needs-input row from the keyboard', async () => {
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    await user.keyboard('j') // review -> dialog
    await user.keyboard('r')

    // the acked dialog leaves the queue, the review row keeps topping it and
    // the settled session drops to Waiting with no reason line
    await waitFor(() => expect(screen.queryByText('allow write access?')).not.toBeInTheDocument())
    expect(railRows()[0].textContent).toContain('review session')
    const settled = railRows().find((row) => row.textContent?.includes('dialog session'))
    expect(settled?.textContent).not.toContain('input')
  })

  it('offers check-offs only on actionable rows', async () => {
    attention = [...attentionRows(), waitingRow()]
    renderFocused()
    await openSocket()

    // the two needs rows carry one each, waiting and working offer no ack
    const checks = screen.getAllByLabelText(/Mark .* reviewed/)
    expect(checks.map((b) => b.getAttribute('aria-label'))).toEqual([
      'Mark review session reviewed',
      'Mark dialog session reviewed',
    ])
  })

  it('checks a row off from the rail button', async () => {
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    await user.click(screen.getByLabelText('Mark dialog session reviewed'))

    // the ack posts, the digest re-reads settled and nothing opens: the row
    // drops its reason line and check-off, exactly as the r key settles it
    await waitFor(() => {
      expect(screen.queryByLabelText('Mark dialog session reviewed')).not.toBeInTheDocument()
    })
    await waitFor(() => expect(screen.queryByText('allow write access?')).not.toBeInTheDocument())
    expect(screen.getByText('Select a session from the rail.')).toBeInTheDocument()
  })

  it('checks off from the keyboard on the button', async () => {
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    screen.getByLabelText('Mark dialog session reviewed').focus()
    await user.keyboard('{Enter}')

    // the row's own Enter binding stands down for its inner control: the
    // native button acknowledges and nothing opens the session
    await waitFor(() => expect(screen.queryByText('allow write access?')).not.toBeInTheDocument())
    expect(screen.getByText('Select a session from the rail.')).toBeInTheDocument()
  })

  it('activates the focused row with Enter and Space', async () => {
    renderFocused()
    await openSocket()

    for (const row of railRows()) expect(row.getAttribute('tabindex')).toBe('0')

    const user = userEvent.setup()
    // focus diverges from the j/k cursor: activation follows focus, not the
    // cursor the workspace Enter binding would answer
    railRows()[1].focus() // dialog row, while the cursor tops on review
    await user.keyboard('{Enter}')
    await waitFor(() => expect(mainHeading().textContent).toContain('dialog session'))

    railRows()[0].focus()
    await user.keyboard(' ') // Space activates like a native button
    await waitFor(() => expect(mainHeading().textContent).toContain('review session'))
  })

  it('hands focus to the opened session on keyboard activation', async () => {
    renderFocused()
    await openSocket()

    // Enter opens with a handoff: once the selected view can hold a caret,
    // the prompt textarea takes it, never left behind in the rail. The view
    // mounts while its stream connects, so bring that stream live first
    const user = userEvent.setup()
    railRows()[1].focus() // dialog row
    await user.keyboard('{Enter}')

    // the shared stream carries the view's subscribe; a live init answers it
    act(() => {
      sockets[0].message({
        type: 'init',
        sessionId: DIALOG,
        state: ctlSnapshot(DIALOG),
        entries: [],
      })
    })

    await waitFor(() => expect(screen.getByRole('textbox', { name: 'Prompt' })).toHaveFocus())
  })

  it('leaves focus alone on a pointer selection', async () => {
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    await user.click(within(rail()).getByText('dialog session'))
    await waitFor(() => expect(mainHeading().textContent).toContain('dialog session'))

    // pointer selection need not force focus: the click stays on the row and
    // the composer never takes the caret
    expect(screen.getByRole('textbox', { name: 'Prompt' })).not.toHaveFocus()
  })

  it('drives the queue with the keyboard: j, k, Enter and r', async () => {
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    await user.keyboard('j') // review -> dialog
    await user.keyboard('k') // back to the review row
    await user.keyboard('{Enter}') // open the review row

    await waitFor(() => expect(mainHeading().textContent).toContain('review session'))

    await user.keyboard('r') // mark reviewed: the reason leaves the queue
    await waitFor(() => expect(screen.queryByText('turn complete')).not.toBeInTheDocument())
  })

  it('mutes workspace keys while the shortcuts overlay is open', async () => {
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    expect(railRows()[0].getAttribute('data-cursor')).toBe('true')

    await user.keyboard('?')
    expect(screen.getByRole('dialog', { name: 'Keyboard shortcuts' })).toBeInTheDocument()

    // the queue must not move under an overlay the user cannot see through
    await user.keyboard('j')
    expect(railRows()[0].getAttribute('data-cursor')).toBe('true')

    // Escape closes through the overlay's own handling, bindings then return
    await user.keyboard('{Escape}')
    expect(screen.queryByRole('dialog', { name: 'Keyboard shortcuts' })).not.toBeInTheDocument()
    await user.keyboard('j')
    expect(railRows()[1].getAttribute('data-cursor')).toBe('true')
  })

  it('deep-links ?session= into a selection', async () => {
    renderFocused(`/focused?session=${WORKER}`)
    await openSocket()
    await waitFor(() => {
      const opens = sockets[0].sent.map((raw) => JSON.parse(raw))
      expect(opens).toContainEqual({ type: 'subscribe', sessionId: WORKER })
    })
    // the parameter is consumed, leaving a clean URL
    await waitFor(() => expect(window.location.search).toBe(''))
  })

  // dragStub is jsdom's dataTransfer stand-in for the HTML5 gestures; a
  // session drag carries text, never files
  const dragStub = { setData: () => {}, effectAllowed: '', types: ['text/plain'] }

  // dragEvent builds one drag-phase event jsdom cannot: DragEvent is missing
  // there, so dataTransfer rides a plain event through defineProperty.
  function dragEvent(name: string): Event {
    const ev = new Event(name, { bubbles: true, cancelable: true })
    Object.defineProperty(ev, 'dataTransfer', { value: dragStub })
    return ev
  }

  it('groups one row with another by drag and drop', async () => {
    const groups: { path: string; body: unknown }[] = []
    routes.set('/api/sessions/01AAAAAAAAAAAAAA/group', (init?: RequestInit) => {
      groups.push({
        path: '/api/sessions/01AAAAAAAAAAAAAA/group',
        body: JSON.parse(String(init?.body ?? '{}')),
      })
      return Response.json({ id: 'grp_1', color: 3, members: [DIALOG, REVIEW] })
    })
    let sessionsReads = 0
    const listing = routes.get('/api/sessions')!
    routes.set('/api/sessions', (init?: RequestInit) => {
      if (!init?.method || init.method === 'GET') sessionsReads += 1
      return listing(init)
    })
    renderFocused()
    await openSocket()

    const rows = railRows()
    const source = rows[0] // review session, the dragged row
    const target = rows[1] // dialog session, the dropped-on anchor

    act(() => {
      source.dispatchEvent(dragEvent('dragstart'))
    })
    // the drag publishes through the shared context before the hover lands
    await act(async () => {})
    act(() => {
      target.dispatchEvent(dragEvent('dragover'))
    })
    // the hovered row is the group target: highlight, never an insert caret
    expect(target.className).toContain('group-target')

    const readsBefore = sessionsReads
    act(() => {
      target.dispatchEvent(dragEvent('drop'))
      source.dispatchEvent(new Event('dragend', { bubbles: true }))
    })
    // the dropped-on row anchors, the dragged row joins its group, and the
    // write refreshes this device's rows instead of opening any dialog
    await vi.waitFor(() => {
      expect(groups).toEqual([
        { path: '/api/sessions/01AAAAAAAAAAAAAA/group', body: { otherId: REVIEW } },
      ])
      expect(sessionsReads).toBeGreaterThan(readsBefore)
    })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('groups the dragged row with the viewed session on a view drop', async () => {
    const groups: { path: string; body: unknown }[] = []
    routes.set('/api/sessions/01AAAAAAAAAAAAAA/group', (init?: RequestInit) => {
      groups.push({
        path: '/api/sessions/01AAAAAAAAAAAAAA/group',
        body: JSON.parse(String(init?.body ?? '{}')),
      })
      return Response.json({ id: 'grp_2', color: 5, members: [DIALOG, REVIEW] })
    })
    renderFocused()
    await openSocket()

    // the dialog session opens in the main pane and anchors there
    fireEvent.click(railRows()[1])
    expect(mainHeading()).toHaveTextContent('dialog session')

    const rows = railRows()
    act(() => {
      rows[0].dispatchEvent(dragEvent('dragstart'))
    })
    await act(async () => {})
    // the composer is where the old chain strip lived: its own handlers pass
    // a session drag through, so the drop bubbles to the view and groups
    const composer = document.querySelector('.workspace-main .composer')!
    act(() => {
      composer.dispatchEvent(dragEvent('dragover'))
    })
    // the open view reads as one group target while a foreign drag flies
    expect(document.querySelector('.workspace-main')!.className).toContain('group-target')

    act(() => {
      composer.dispatchEvent(dragEvent('drop'))
      rows[0].dispatchEvent(new Event('dragend', { bubbles: true }))
    })
    // the viewed session anchors, the dragged row joins its group, no dialog
    await vi.waitFor(() => {
      expect(groups).toEqual([
        { path: '/api/sessions/01AAAAAAAAAAAAAA/group', body: { otherId: REVIEW } },
      ])
    })
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('drags a picked selection onto one anchor row', async () => {
    const groups: { path: string; body: unknown }[] = []
    routes.set('/api/sessions/01CCCCCCCCCCCCCC/group', (init?: RequestInit) => {
      groups.push({
        path: '/api/sessions/01CCCCCCCCCCCCCC/group',
        body: JSON.parse(String(init?.body ?? '{}')),
      })
      return Response.json({ id: 'grp_3', color: 1, members: [DIALOG, REVIEW] })
    })
    renderFocused()
    await openSocket()

    // the review and dialog rows go picked, then the dialog row drags both
    const user = userEvent.setup()
    const rows = railRows()
    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.click(rows[1])
    await user.keyboard('[/ControlLeft]')
    expect(screen.getByText('2 selected')).toBeInTheDocument()

    act(() => {
      rows[1].dispatchEvent(dragEvent('dragstart'))
    })
    // a foreign drag still highlights the unpicked working row as the target
    await act(async () => {})
    act(() => {
      rows[2].dispatchEvent(dragEvent('dragover'))
    })
    expect(rows[2].className).toContain('group-target')

    act(() => {
      rows[2].dispatchEvent(dragEvent('drop'))
      rows[1].dispatchEvent(new Event('dragend', { bubbles: true }))
    })
    // every picked session joins the anchor's group in one batch write, the
    // grabbed row leading and the anchor itself never riding along
    await vi.waitFor(() => {
      expect(groups).toEqual([
        { path: '/api/sessions/01CCCCCCCCCCCCCC/group', body: { others: [DIALOG, REVIEW] } },
      ])
    })
  })

  it('toasts a refused group drop through the shared stack', async () => {
    routes.set('/api/sessions/01AAAAAAAAAAAAAA/group', () =>
      Response.json({ error: 'too_many_groups', message: 'too many groups' }, { status: 429 }),
    )
    renderFocused()
    await openSocket()

    const rows = railRows()
    act(() => {
      rows[0].dispatchEvent(dragEvent('dragstart'))
    })
    await act(async () => {})
    act(() => {
      rows[1].dispatchEvent(dragEvent('dragover'))
      rows[1].dispatchEvent(dragEvent('drop'))
      rows[0].dispatchEvent(new Event('dragend', { bubbles: true }))
    })

    // the refusal humanizes through the shared stack, nothing opens
    expect(await screen.findByRole('alert')).toHaveTextContent(
      'Too many groups. Dissolve one before creating another.',
    )
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('stacks clustered group members with shared position data', async () => {
    // the dialog row sits in review's group: both stay needs rows, the older
    // wait anchors and the younger member pulls up beside it
    attention = [
      { ...attentionRows()[0], groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
      { ...attentionRows()[1], groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
      waitingRow(),
    ]
    renderFocused()
    await openSocket()

    const rows = railRows()
    expect(rows[0].dataset.sessionId).toBe(REVIEW)
    expect(rows[1].dataset.sessionId).toBe(DIALOG)
    // the clustered run renders first then last, and every grouped row carries
    // its dot, tint class and color variable
    expect(rows[0].getAttribute('data-group-pos')).toBe('first')
    expect(rows[1].getAttribute('data-group-pos')).toBe('last')
    for (const row of [rows[0], rows[1]]) {
      expect(row.className).toContain('grouped')
      expect(row.style.getPropertyValue('--group-color')).toBe('var(--group-2)')
      const dot = row.querySelector('.group-dot')!
      expect(dot).not.toBeNull()
      // the named group's tooltip carries the name, never just a hue
      expect(dot.getAttribute('title')).toBe('the task')
    }
    // the ungrouped waiting row reads no position and carries no dot
    expect(rows[2].getAttribute('data-group-pos')).toBeNull()
    expect(rows[2].querySelector('.group-dot')).toBeNull()
  })

  it('promotes the dot to a labeled button that opens the editor', async () => {
    attention = [
      { ...attentionRows()[0], groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
      { ...attentionRows()[1], groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
    ]
    renderFocused()
    await openSocket()

    // the dot is a real control with an accessible name, one Tab stop the
    // keyboard can reach and fire like a click; the strip above the rows
    // carries a same-named filter dot, so the query scopes to the row
    const user = userEvent.setup()
    const dot = within(railRows()[0]).getByRole('button', { name: 'the task' })
    expect(dot.tagName).toBe('BUTTON')
    dot.focus()
    await user.keyboard('{Enter}')

    // activating it opens the editor without opening the session underneath
    expect(await screen.findByRole('dialog', { name: 'Session group' })).toBeInTheDocument()
    expect(mainHeading()).toBeNull()
  })

  it('never starts a row drag from its dot', async () => {
    attention = [
      { ...attentionRows()[0], groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
      { ...attentionRows()[1] },
    ]
    renderFocused()
    await openSocket()

    const dot = within(railRows()[0]).getByRole('button', { name: 'the task' })
    act(() => {
      dot.dispatchEvent(dragEvent('dragstart'))
    })
    // no drag published, so no row highlights and a stray drop groups nothing
    await userEvent.setup().click(dot) // the editor opens instead
    expect(await screen.findByRole('dialog', { name: 'Session group' })).toBeInTheDocument()
    expect(railRows().every((row) => !row.className.includes('group-target'))).toBe(true)
  })

  // grouped attention rows for the filter strip: two needs rows share one
  // group, the worker sits in another, the waiting row carries none
  function groupedRows(): AttentionRow[] {
    return [
      { ...attentionRows()[0], groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
      { ...attentionRows()[1], groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
      { ...attentionRows()[2], groupId: 'grp_2', groupName: 'other', groupColor: 5 },
      waitingRow(),
    ]
  }

  function filterStrip(): HTMLElement {
    return screen.getByRole('group', { name: 'Filter by group' })
  }

  it('renders no filter strip while no listed session is grouped', async () => {
    attention = [...attentionRows(), waitingRow()]
    renderFocused()
    await openSocket()

    expect(screen.queryByRole('group', { name: 'Filter by group' })).not.toBeInTheDocument()
  })

  it('lists the groups in name order with the ungrouped dot last', async () => {
    attention = groupedRows()
    renderFocused()
    await openSocket()

    // one dot per group in its hue, a hollow one for the ungrouped rows, and
    // nothing pressed or named All while every row shows
    const dots = within(filterStrip()).getAllByRole('button')
    expect(dots.map((dot) => dot.getAttribute('aria-label'))).toEqual([
      'other',
      'the task',
      'Ungrouped',
    ])
    expect(dots[1]!.style.getPropertyValue('--group-color')).toBe('var(--group-2)')
    expect(dots[2]).toHaveClass('ungrouped')
    expect(dots.every((dot) => dot.getAttribute('aria-pressed') === 'false')).toBe(true)
    expect(within(filterStrip()).queryByRole('button', { name: 'All' })).toBeNull()
  })

  it('filters the rail to one group and restores it from All', async () => {
    attention = groupedRows()
    // the worker is pinned: a filter narrows the Pinned section like any
    // other, and All brings the pin back on top
    localStorage.setItem(
      'swarm.workspace.v1',
      JSON.stringify({ focused: { pinnedSessionIds: [WORKER] } }),
    )
    renderFocused()
    await openSocket()
    expect(railRows().map((row) => row.dataset.sessionId)).toEqual([
      WORKER,
      REVIEW,
      DIALOG,
      '01WAITING00000000',
    ])

    const user = userEvent.setup()
    const task = within(filterStrip()).getByRole('button', { name: 'the task' })
    await user.click(task)

    // only the group's two rows stay, under their own re-counted section, and
    // the active dot reads pressed with All beside it
    expect(railRows().map((row) => row.dataset.sessionId)).toEqual([REVIEW, DIALOG])
    const headings = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(headings).toEqual(['Needs input (2)'])
    expect(task).toHaveAttribute('aria-pressed', 'true')
    expect(within(filterStrip()).getByRole('button', { name: 'other' })).toHaveAttribute(
      'aria-pressed',
      'false',
    )

    await user.click(within(filterStrip()).getByRole('button', { name: 'All' }))
    expect(railRows().map((row) => row.dataset.sessionId)).toEqual([
      WORKER,
      REVIEW,
      DIALOG,
      '01WAITING00000000',
    ])
    expect(task).toHaveAttribute('aria-pressed', 'false')
    expect(within(filterStrip()).queryByRole('button', { name: 'All' })).toBeNull()
  })

  it('clears the filter by pressing the active dot again', async () => {
    attention = groupedRows()
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    const other = within(filterStrip()).getByRole('button', { name: 'other' })
    await user.click(other)
    expect(railRows().map((row) => row.dataset.sessionId)).toEqual([WORKER])

    await user.click(other)
    expect(railRows()).toHaveLength(4)
    expect(other).toHaveAttribute('aria-pressed', 'false')
  })

  it('narrows to the ungrouped rows from the hollow dot', async () => {
    attention = groupedRows()
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    const ungrouped = within(filterStrip()).getByRole('button', { name: 'Ungrouped' })
    await user.click(ungrouped)

    expect(railRows().map((row) => row.dataset.sessionId)).toEqual(['01WAITING00000000'])
    expect(ungrouped).toHaveAttribute('aria-pressed', 'true')
  })

  it('keeps the viewed session open and walks the filtered rows', async () => {
    attention = groupedRows()
    renderFocused()
    await openSocket()

    // the worker opens, then the filter hides its row: the view never
    // navigates or clears
    const user = userEvent.setup()
    await user.click(within(rail()).getByText('worker session'))
    await waitFor(() => expect(mainHeading().textContent).toContain('worker session'))
    await user.click(within(filterStrip()).getByRole('button', { name: 'the task' }))
    expect(railRows().map((row) => row.dataset.sessionId)).toEqual([REVIEW, DIALOG])
    expect(mainHeading().textContent).toContain('worker session')

    // j/k and digits bind to the filtered rows: the cursor rests on the first
    // visible one, j reaches the dialog and Enter opens it
    expect(railRows()[0]).toHaveAttribute('data-cursor', 'true')
    await user.keyboard('j')
    expect(railRows()[1]).toHaveAttribute('data-cursor', 'true')
    await user.keyboard('{Enter}')
    await waitFor(() => expect(mainHeading().textContent).toContain('dialog session'))
  })

  it('drops a filter whose last row left the rail', async () => {
    attention = groupedRows()
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    await user.click(within(filterStrip()).getByRole('button', { name: 'the task' }))
    expect(railRows().map((row) => row.dataset.sessionId)).toEqual([REVIEW, DIALOG])

    // both members leave the digest: the filter has nothing left to narrow,
    // so the remaining rows all show and no dot reads pressed
    attention = groupedRows().filter((row) => row.groupId !== 'grp_1')
    act(() => document.dispatchEvent(new Event('visibilitychange')))
    await waitFor(() =>
      expect(railRows().map((row) => row.dataset.sessionId)).toEqual(['01WAITING00000000', WORKER]),
    )
    const dots = within(filterStrip()).getAllByRole('button')
    expect(dots.map((dot) => dot.getAttribute('aria-label'))).toEqual(['other', 'Ungrouped'])
    expect(dots.every((dot) => dot.getAttribute('aria-pressed') === 'false')).toBe(true)
    expect(within(filterStrip()).queryByRole('button', { name: 'All' })).toBeNull()
  })

  it('queues a follow-up from a row right-click', async () => {
    renderFocused()
    await openSocket()

    const target = railRows()[1] // dialog session
    fireEvent.contextMenu(target)

    await userEvent.setup().click(screen.getByRole('menuitem', { name: 'Chain new session…' }))
    expect(
      await screen.findByRole('dialog', { name: 'Chain new session after dialog session' }),
    ).toBeInTheDocument()
  })

  it('pins a row into a leading Pinned section from the menu', async () => {
    attention = [...attentionRows(), waitingRow()]
    renderFocused()
    await openSocket()

    // pin the busy worker: it leaves Working and tops the rail in its own
    // section, and the queues re-count without it
    fireEvent.contextMenu(railRows()[3])
    await userEvent.setup().click(screen.getByRole('menuitem', { name: 'Pin' }))

    await waitFor(() => {
      expect(railRows()[0].dataset.sessionId).toBe(WORKER)
    })
    const headings = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(headings).toEqual(['Pinned (1)', 'Needs input (2)', 'Waiting (1)'])

    // unpinning restores the row to its own queue at the tail
    fireEvent.contextMenu(railRows()[0])
    await userEvent.setup().click(screen.getByRole('menuitem', { name: 'Unpin' }))
    await waitFor(() => {
      const ids = railRows().map((row) => row.dataset.sessionId)
      expect(ids[ids.length - 1]).toBe(WORKER)
    })
    const restored = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(restored).toEqual(['Needs input (2)', 'Waiting (1)', 'Working (1)'])
  })

  it('ctrl-click toggles rows without opening them', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()
    expect(mainHeading()).toBeNull()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.click(rows[1])
    await user.keyboard('[/ControlLeft]')
    expect(rows[0]).toHaveAttribute('aria-pressed', 'true')
    expect(rows[1]).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByText('2 selected')).toBeInTheDocument()
    expect(mainHeading()).toBeNull()

    // the same gesture drops the first row again
    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.keyboard('[/ControlLeft]')
    expect(rows[0]).toHaveAttribute('aria-pressed', 'false')
    // one pick alone reads no count chrome
    expect(screen.queryByText('1 selected')).not.toBeInTheDocument()
  })

  it('shift-click readjusts the range from its anchor', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.keyboard('[/ControlLeft][ShiftLeft>]')
    await user.click(rows[2])
    await user.keyboard('[/ShiftLeft]')
    expect(rows.map((row) => row.getAttribute('aria-pressed'))).toEqual(['true', 'true', 'true'])

    // a second shift press moves the range end back, replacing the old range
    await user.keyboard('[ShiftLeft>]')
    await user.click(rows[1])
    await user.keyboard('[/ShiftLeft]')
    expect(rows.map((row) => row.getAttribute('aria-pressed'))).toEqual(['true', 'true', 'false'])
    expect(screen.getByText('2 selected')).toBeInTheDocument()
  })

  it('right-clicks an unpicked row into a single-selection menu', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.click(rows[1])
    await user.keyboard('[/ControlLeft]')
    expect(screen.getByText('2 selected')).toBeInTheDocument()

    // the third row takes the selection alone, the first two drop out
    fireEvent.contextMenu(rows[2], { clientX: 10, clientY: 10 })
    expect(rows[0]).toHaveAttribute('aria-pressed', 'false')
    expect(rows[1]).toHaveAttribute('aria-pressed', 'false')
    expect(rows[2]).toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('menuitem', { name: 'Group…' })).toBeInTheDocument()
    expect(screen.queryByRole('menuitem', { name: 'Group 2 sessions' })).toBeNull()
  })

  it('right-clicks a picked row into the bulk menu', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.click(rows[1])
    await user.keyboard('[/ControlLeft]')

    fireEvent.contextMenu(rows[1], { clientX: 10, clientY: 10 })
    expect(screen.getByRole('menuitem', { name: 'Group 2 sessions' })).toBeInTheDocument()
    expect(rows[0]).toHaveAttribute('aria-pressed', 'true')
    expect(rows[1]).toHaveAttribute('aria-pressed', 'true')
  })

  it('clears the selection on a click outside the rows', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.keyboard('[/ControlLeft]')
    expect(rows[0]).toHaveAttribute('aria-pressed', 'true')

    // a click on blank rail space drops the selection
    fireEvent.click(rail())
    expect(rows[0]).toHaveAttribute('aria-pressed', 'false')
  })

  it('clears the selection on a right-click outside the rows', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.keyboard('[/ControlLeft]')
    expect(rows[0]).toHaveAttribute('aria-pressed', 'true')

    fireEvent.contextMenu(rail(), { clientX: 10, clientY: 10 })
    expect(rows[0]).toHaveAttribute('aria-pressed', 'false')
  })

  it('clears the selection from the footer button', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.click(rows[1])
    await user.keyboard('[/ControlLeft]')
    expect(screen.getByText('2 selected')).toBeInTheDocument()

    await user.click(screen.getByRole('button', { name: 'Clear selection' }))
    expect(rows[0]).toHaveAttribute('aria-pressed', 'false')
    expect(rows[1]).toHaveAttribute('aria-pressed', 'false')
    expect(rows[0]).not.toHaveClass('picked')
    expect(screen.queryByText('2 selected')).not.toBeInTheDocument()
  })

  it('hides the keyboard cursor outline after a pointer click', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    // the keyboard cursor starts outlined, a pointer click moves it without
    // leaving the accent outline behind
    expect(rows[0]).toHaveAttribute('data-cursor-keyboard', 'true')
    await user.click(rows[1])
    expect(rows[1]).not.toHaveAttribute('data-cursor-keyboard')

    // j brings the outline back on the newly cursor row
    await user.keyboard('j')
    expect(rows[2]).toHaveAttribute('data-cursor-keyboard', 'true')
  })

  it('clears the selection on escape before moving the caret', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.keyboard('[/ControlLeft]')
    expect(rows[0]).toHaveAttribute('aria-pressed', 'true')

    await user.keyboard('{Escape}')
    expect(rows[0]).toHaveAttribute('aria-pressed', 'false')
  })

  it('picks the row alone when a row opens', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.click(rows[1])
    await user.keyboard('[/ControlLeft]')
    expect(screen.getByText('2 selected')).toBeInTheDocument()

    await user.click(rows[2])
    await waitFor(() => expect(mainHeading()).toHaveTextContent('worker session'))
    expect(rows[0]).toHaveAttribute('aria-pressed', 'false')
    // a single pick reads no count chrome
    expect(rows[1]).toHaveAttribute('aria-pressed', 'false')
    expect(rows[2]).toHaveAttribute('aria-pressed', 'true')
    expect(screen.queryByText('1 selected')).not.toBeInTheDocument()
  })

  it('anchors a shift range on a plain click', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    // opening a row is the first selection gesture, so the next shift ranges
    // from it instead of selecting the far row alone
    await user.click(rows[0])
    await user.keyboard('[ShiftLeft>]')
    await user.click(rows[2])
    await user.keyboard('[/ShiftLeft]')
    expect(rows.map((row) => row.getAttribute('aria-pressed'))).toEqual(['true', 'true', 'true'])
    expect(screen.getByText('3 selected')).toBeInTheDocument()
  })

  it('anchors a ctrl toggle on a plain click', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.click(rows[0])
    await user.keyboard('[ControlLeft>]')
    await user.click(rows[2])
    await user.keyboard('[/ControlLeft]')
    expect(rows.map((row) => row.getAttribute('aria-pressed'))).toEqual(['true', 'false', 'true'])
    expect(screen.getByText('2 selected')).toBeInTheDocument()
  })

  it('anchors a shift range on a keyboard open', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    // Enter opens and picks the cursor row, so a later shift ranges from it
    rows[0].focus()
    await user.keyboard('{Enter}')
    await waitFor(() => expect(mainHeading()).toHaveTextContent('review session'))

    await user.keyboard('[ShiftLeft>]')
    await user.click(rows[2])
    await user.keyboard('[/ShiftLeft]')
    expect(rows.map((row) => row.getAttribute('aria-pressed'))).toEqual(['true', 'true', 'true'])
    expect(screen.getByText('3 selected')).toBeInTheDocument()
  })

  it('prunes the selection when a picked row leaves the rail', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    await user.keyboard('[ControlLeft>]')
    await user.click(rows[0])
    await user.click(rows[1])
    await user.click(rows[2])
    await user.keyboard('[/ControlLeft]')
    expect(screen.getByText('3 selected')).toBeInTheDocument()

    // the picked row's attention entry leaves the digest
    attention = attentionRows().filter((row) => row.sessionId !== REVIEW)
    act(() => document.dispatchEvent(new Event('visibilitychange')))
    await waitFor(() => expect(screen.queryByText('3 selected')).not.toBeInTheDocument())
    expect(railRows().some((row) => row.dataset.sessionId === REVIEW)).toBe(false)
  })

  it('stands row activation down behind an open menu', async () => {
    renderFocused()
    await openSocket()
    const user = userEvent.setup()
    const rows = railRows()

    // the caret sits on a row while the menu holds the overlay layer: Enter
    // belongs to the layer, the row neither opens nor picks under it
    rows[0].focus()
    // every real right-click fires pointerdown first, so MenuPopover's shared
    // input-modality flag reads pointer and the open never steals focus into
    // its items (fireEvent.contextMenu alone would leave a stale key press)
    fireEvent.pointerDown(rows[1])
    fireEvent.contextMenu(rows[1], { clientX: 10, clientY: 10 })
    expect(await screen.findByRole('menu')).toBeInTheDocument()
    await user.keyboard('{Enter}')
    expect(mainHeading()).toBeNull()
    expect(rows[0]).not.toHaveAttribute('aria-pressed', 'true')
    expect(screen.getByRole('menu')).toBeInTheDocument()
  })

  it('keeps pins across a reload in pin order', async () => {
    localStorage.setItem(
      'swarm.workspace.v1',
      JSON.stringify({ focused: { pinnedSessionIds: [WORKER, REVIEW] } }),
    )
    attention = [...attentionRows()]
    renderFocused()
    await openSocket()

    // both pinned sessions top the rail in pin order whatever their state,
    // the keyboard cursor starts on the first of them
    const ids = railRows().map((row) => row.dataset.sessionId)
    expect(ids).toEqual([WORKER, REVIEW, DIALOG])
    expect(railRows()[0].getAttribute('data-cursor')).toBe('true')
    const headings = [...rail().querySelectorAll('.rail-section-title')].map((h) => h.textContent)
    expect(headings).toEqual(['Pinned (2)', 'Needs input (1)'])
  })

  it('never starts a row drag from an inner control', async () => {
    renderFocused()
    await openSocket()

    const check = screen.getByLabelText('Mark dialog session reviewed')
    act(() => {
      check.dispatchEvent(dragEvent('dragstart'))
    })
    // no drag published, so no row highlights and a stray drop groups nothing
    const rows = railRows()
    act(() => {
      rows[0].dispatchEvent(dragEvent('dragover'))
      rows[0].dispatchEvent(dragEvent('drop'))
    })
    expect(railRows().every((row) => !row.className.includes('group-target'))).toBe(true)
    expect(screen.queryByRole('dialog')).not.toBeInTheDocument()
  })

  it('presents a switched row fresh instead of reusing the last view', async () => {
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    await user.click(within(rail()).getByText('dialog session'))

    // transient chrome opens over the selected session
    await user.click(await screen.findByRole('button', { name: 'Rewind' }))
    expect(
      await screen.findByRole('dialog', { name: 'Rewind to an earlier point' }),
    ).toBeInTheDocument()

    // selecting another row swaps the hosted view for that session's own:
    // no leftover dialog, and the new session subscribes
    await user.click(within(rail()).getByText('worker session'))
    expect(
      screen.queryByRole('dialog', { name: 'Rewind to an earlier point' }),
    ).not.toBeInTheDocument()
    await waitFor(() => {
      const opens = sockets[0].sent.map((raw) => JSON.parse(raw))
      expect(opens).toContainEqual({ type: 'subscribe', sessionId: WORKER })
    })
  })

  it('bounds cursor movement at both rail ends', async () => {
    attention = [...attentionRows(), waitingRow()]
    renderFocused()
    await openSocket()

    const user = userEvent.setup()
    // k past the top and j past the end clamp to the visible bounds
    await user.keyboard('kkk')
    expect(railRows()[0].getAttribute('data-cursor')).toBe('true')
    await user.keyboard('jjjjj')
    expect(railRows()[3].getAttribute('data-cursor')).toBe('true')
  })
})
