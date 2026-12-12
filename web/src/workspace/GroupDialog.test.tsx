import { act, render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter, Route, Routes } from 'react-router'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { GroupDialog } from './GroupDialog'
import { AuthProvider } from '../providers/auth'
import { SwarmProvider } from '../providers/swarm'
import { WorkspaceProvider, useWorkspace } from '../providers/workspace'
import type { SessionStatus } from '../api/types'

// The editor's contract with the wire: rename commits on blur and Enter and an
// empty commit clears, Enter plus blur ride one write, a swatch rides one patch,
// the picker joins through the opening session's anchor path, removal and
// dissolution both ride armed confirms.

const SELF = '01SELFSESSION000000A'
const MATE = '01MATESESSION00000C'
const PEER = '01PEERSESSION00000B'

function listingRow(overrides: Partial<SessionStatus>): SessionStatus {
  return {
    sessionId: 'x',
    state: 'online',
    seatHeld: false,
    seatOurs: false,
    running: false,
    idle: true,
    queued: 0,
    openInteractions: 0,
    spawnedBy: 'swarm',
    ...overrides,
  }
}

function listing(): SessionStatus[] {
  return [
    listingRow({
      sessionId: SELF,
      title: 'self',
      groupId: 'grp_1',
      groupName: 'the task',
      groupColor: 1,
    }),
    listingRow({ sessionId: MATE, title: 'mate', groupId: 'grp_1', groupColor: 1 }),
    // an unnamed auto-group, the copy a picker row carries
    listingRow({ sessionId: PEER, title: 'peer', groupId: 'grp_2', groupColor: 4 }),
    listingRow({ sessionId: '01ENDEDSESSION0000D', title: 'ended', state: 'exited' }),
  ]
}

describe('GroupDialog', () => {
  const bodies: { method: string; path: string; body?: string }[] = []
  let roster: SessionStatus[]
  let sessionsReads = 0

  beforeEach(() => {
    bodies.length = 0
    sessionsReads = 0
    roster = listing()
    vi.stubGlobal(
      'fetch',
      vi.fn(async (url: string | URL, init?: RequestInit) => {
        const path = String(url)
          .replace(/^https?:\/\/[^/]+/, '')
          .split('?')[0]
        const method = init?.method ?? 'GET'
        if (method !== 'GET')
          bodies.push({ method, path, body: init?.body ? String(init.body) : undefined })
        if (path === '/api/me') return Response.json({ username: 'you', via: 'cookie' })
        if (path === '/api/sessions') {
          if (method === 'GET') sessionsReads += 1
          return Response.json(roster)
        }
        if (path === '/api/attention' || path === '/api/chains') return Response.json([])
        throw new Error(`unexpected fetch ${method} ${path}`)
      }),
    )
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  // stubReply answers one mutating call, recording it like the base mock does.
  function stubReply(path: string, reply: () => Response) {
    const inner = vi.mocked(fetch).getMockImplementation()!
    vi.mocked(fetch).mockImplementation(async (url, init) => {
      const clean = String(url)
        .replace(/^https?:\/\/[^/]+/, '')
        .split('?')[0]
      const method = init?.method ?? 'GET'
      if (clean === path && method !== 'GET') {
        bodies.push({ method, path: clean, body: init?.body ? String(init.body) : undefined })
        return reply()
      }
      return inner(url, init)
    })
  }

  // DraftProbe publishes the workspace setter so a test opens the editor like
  // every entry point does.
  function DraftProbe({ sessionId }: { sessionId: string }) {
    const { setGroupDraft } = useWorkspace()
    return <button data-testid="open-draft" onClick={() => setGroupDraft({ sessionId })} />
  }

  function renderDialog() {
    render(
      <MemoryRouter initialEntries={['/']}>
        <AuthProvider>
          <SwarmProvider>
            <WorkspaceProvider>
              <Routes>
                <Route path="/" element={<div>home</div>} />
                {/* the member rows open a session through this route */}
                <Route path="/s/:sessionId" element={<div>opened session</div>} />
              </Routes>
              <DraftProbe sessionId={SELF} />
              <GroupDialog />
            </WorkspaceProvider>
          </SwarmProvider>
        </AuthProvider>
      </MemoryRouter>,
    )
  }

  async function open() {
    await act(async () => {}) // the roster lands before the editor reads it
    const user = userEvent.setup()
    await user.click(screen.getByTestId('open-draft'))
    expect(await screen.findByRole('dialog', { name: 'Session group' })).toBeInTheDocument()
    return user
  }

  it('saves a rename on blur and Enter, empty clears', async () => {
    renderDialog()
    const user = await open()

    const input = screen.getByLabelText('Name')
    expect(input).toHaveValue('the task')

    // blur commits the typed draft
    await user.clear(input)
    await user.type(input, 'nightly sweep')
    await user.tab()
    await waitFor(() => {
      expect(bodies).toContainEqual({
        method: 'PATCH',
        path: '/api/groups/grp_1',
        body: '{"name":"nightly sweep"}',
      })
    })

    // Enter commits too
    bodies.length = 0
    const inputAgain = screen.getByLabelText('Name')
    await user.clear(inputAgain)
    await user.type(inputAgain, 'sweep two{Enter}')
    await waitFor(() => {
      expect(bodies).toContainEqual({
        method: 'PATCH',
        path: '/api/groups/grp_1',
        body: '{"name":"sweep two"}',
      })
    })

    // an empty commit clears instead of writing nothing
    bodies.length = 0
    const inputLast = screen.getByLabelText('Name')
    await user.clear(inputLast)
    await user.tab()
    expect(bodies).toContainEqual({
      method: 'PATCH',
      path: '/api/groups/grp_1',
      body: '{"name":""}',
    })
  })

  it('never patches an unchanged name', async () => {
    renderDialog()
    const user = await open()

    // blur without a change rides no wire at all
    await user.click(screen.getByRole('radio', { name: 'Color 8' }))
    expect(bodies).toEqual([{ method: 'PATCH', path: '/api/groups/grp_1', body: '{"color":8}' }])
  })

  it('sends a recolor through the patch endpoint', async () => {
    renderDialog()
    const user = await open()

    expect(screen.getByRole('radio', { name: 'Color 1' })).toBeChecked()
    stubReply('/api/groups/grp_1', () => Response.json({ id: 'grp_1', color: 3, members: [SELF] }))
    await user.click(screen.getByRole('radio', { name: 'Color 3' }))

    // the write lands and this device's rows refresh at once
    await waitFor(() => {
      expect(bodies).toEqual([{ method: 'PATCH', path: '/api/groups/grp_1', body: '{"color":3}' }])
      expect(sessionsReads).toBeGreaterThan(0)
    })
  })

  it('lists the roster members with a count and opens one', async () => {
    renderDialog()
    const user = await open()

    expect(screen.getByText('Members (2)')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'mate' }))

    // clicking a member closes the editor and lands that session's view
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: 'Session group' })).not.toBeInTheDocument()
      expect(screen.getByText('opened session')).toBeInTheDocument()
    })
  })

  it('joins through the picker with this session anchoring', async () => {
    renderDialog()
    const user = await open()

    await user.click(screen.getByRole('button', { name: 'Add sessions…' }))
    expect(await screen.findByText(/Pick a session to group with/)).toBeInTheDocument()

    // ended candidates never list
    expect(screen.queryByRole('button', { name: /ended/ })).not.toBeInTheDocument()
    // a session already inside the managed group has nothing to add
    expect(screen.queryByRole('button', { name: 'mate' })).not.toBeInTheDocument()
    stubReply(`/api/sessions/${SELF}/group`, () =>
      Response.json({ id: 'grp_1', color: 1, members: [SELF, MATE, PEER] }),
    )
    await user.click(screen.getByRole('button', { name: 'peer · unnamed group' }))

    // the managed session anchors, so the picked session joins this one's
    // group instead of the anchor joining the picked one's
    await waitFor(() => {
      expect(bodies).toEqual([
        { method: 'POST', path: `/api/sessions/${SELF}/group`, body: `{"otherId":"${PEER}"}` },
      ])
      expect(sessionsReads).toBeGreaterThan(0)
    })
  })

  it('hides members of the managed group', async () => {
    renderDialog()
    const user = await open()

    await user.click(screen.getByRole('button', { name: 'Add sessions…' }))
    expect(await screen.findByText(/Pick a session to group with/)).toBeInTheDocument()

    // the row beside this one in the same group never lists, a peer in
    // another group still does
    const picker = screen.getByRole('list', { name: 'Sessions to join' })
    expect(picker).not.toHaveTextContent('mate')
    expect(picker).toHaveTextContent('peer')
  })

  it('shows the empty copy once the group holds every live session', async () => {
    // the peer moves into the managed group, so no live session remains
    roster = roster.map((row) =>
      row.sessionId === PEER
        ? { ...row, groupId: 'grp_1', groupName: 'the task', groupColor: 1 }
        : row,
    )
    renderDialog()
    const user = await open()

    await user.click(screen.getByRole('button', { name: 'Add sessions…' }))
    expect(await screen.findByText('No other live sessions.')).toBeInTheDocument()
    expect(screen.queryByRole('list', { name: 'Sessions to join' })).not.toBeInTheDocument()
  })

  it('removes the session behind its armed confirm', async () => {
    renderDialog()
    const user = await open()

    // one stray activation arms, it never deletes
    await user.click(screen.getByRole('button', { name: 'Remove this session from group' }))
    expect(bodies).toEqual([])

    stubReply(`/api/sessions/${SELF}/group`, () => new Response(null, { status: 204 }))
    await user.click(await screen.findByRole('button', { name: 'Remove?' }))
    await waitFor(() => {
      expect(bodies).toEqual([{ method: 'DELETE', path: `/api/sessions/${SELF}/group` }])
      // the removal closes the editor, nothing is left to manage
      expect(screen.queryByRole('dialog', { name: 'Session group' })).not.toBeInTheDocument()
    })
  })

  it('dissolves only behind the armed confirm', async () => {
    renderDialog()
    const user = await open()

    await user.click(screen.getByRole('button', { name: 'Dissolve group' }))
    expect(bodies).toEqual([])

    stubReply('/api/groups/grp_1', () => new Response(null, { status: 204 }))
    await user.click(await screen.findByRole('button', { name: 'Dissolve?' }))
    await waitFor(() => {
      expect(bodies).toEqual([{ method: 'DELETE', path: '/api/groups/grp_1' }])
      expect(screen.queryByRole('dialog', { name: 'Session group' })).not.toBeInTheDocument()
    })
  })

  it('commits one rename for Enter and the blur after it', async () => {
    renderDialog()
    const user = await open()

    const input = screen.getByLabelText('Name')
    stubReply('/api/groups/grp_1', () => Response.json({ id: 'grp_1', name: 'once' }))
    await user.clear(input)
    await user.type(input, 'once{Enter}')
    // leaving the input commits too, but the same value rides no second write
    await user.tab()

    await waitFor(() => {
      expect(bodies).toEqual([
        { method: 'PATCH', path: '/api/groups/grp_1', body: '{"name":"once"}' },
      ])
    })
  })

  it('opens an ungrouped session straight onto the picker', async () => {
    // no group on the session's own row, so the editor has nothing to manage
    roster = roster.map((row) =>
      row.sessionId === SELF || row.sessionId === PEER
        ? { ...row, groupId: undefined, groupName: undefined, groupColor: undefined }
        : row,
    )
    renderDialog()
    const user = await open()

    // no name, swatches or actions before a group exists
    expect(screen.queryByLabelText('Name')).not.toBeInTheDocument()
    expect(screen.getByText(/Pick a session to group with self/)).toBeInTheDocument()
    // ungrouped, this session anchoring joins the picked session's group the
    // same way the picked session anchoring would
    stubReply(`/api/sessions/${SELF}/group`, () =>
      Response.json({ id: 'grp_9', color: 2, members: [SELF, PEER] }),
    )
    await user.click(screen.getByRole('button', { name: 'peer · no group' }))

    await waitFor(() => {
      expect(bodies).toEqual([
        { method: 'POST', path: `/api/sessions/${SELF}/group`, body: `{"otherId":"${PEER}"}` },
      ])
    })
  })

  it('toasts a refused write and keeps the editor open', async () => {
    renderDialog()
    const user = await open()

    stubReply('/api/groups/grp_1', () =>
      Response.json({ error: 'group_not_found' }, { status: 404 }),
    )
    await user.click(screen.getByRole('radio', { name: 'Color 5' }))

    // a stale group id reads as gone, not as a failed write
    expect(await screen.findByRole('alert')).toHaveTextContent('This group no longer exists.')
    expect(screen.getByRole('dialog', { name: 'Session group' })).toBeInTheDocument()
  })
})
