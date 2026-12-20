import { render, screen, waitFor, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import RecoveryScreen from './RecoveryScreen'
import type { RecoveryReply } from '../api/types'
import { AuthProvider, useAuth } from '../providers/auth'
import { SwarmProvider } from '../providers/swarm'
import { WorkspaceProvider } from '../providers/workspace'
import { MockWebSocket } from '../test/mockWebSocket'

// The rebuild prompt against fetch stubs shaped like the Go handlers answer:
// the chain forest with its prompts, the selection cascade, a resume posting
// the selection, the armed skip, and the Continue that opens the shell.

const PARENT = '01LOSTPARENT000001'
const CHILD = '01LOSTCHILD0000002'

function pendingReply(): RecoveryReply {
  return {
    state: 'pending',
    createdAt: Date.now() - 60_000,
    entries: [
      {
        sessionId: PARENT,
        childId: 3,
        workspace: '/home/you/repo',
        title: 'Refactor parser',
        model: 'anthropic/claude-x',
        origin: 'swarm',
        resumable: true,
        status: 'lost',
        deliveringTo: CHILD,
        deliveringId: 'chn_pc',
        groupId: 'grp',
        groupColor: 2,
        parked: 1,
        parkedPrompt: 'next please',
      },
      {
        sessionId: CHILD,
        childId: 2,
        workspace: '/home/you/repo',
        resumable: false,
        status: 'lost',
        chainedOn: PARENT,
        chainedOnId: 'chn_pc',
      },
    ],
    chains: [
      {
        id: 'chn_pc',
        parentId: PARENT,
        childId: CHILD,
        finalPrompt: 'wrap up the parser',
        childPrompt: 'continue with the tests',
        state: 'waiting',
        stopParent: true,
      },
    ],
    peers: [],
  }
}

function settledReply(
  statuses: Record<string, RecoveryReply['entries'][number]['status']>,
): RecoveryReply {
  const reply = pendingReply()
  reply.state = 'resumed'
  reply.resolvedAt = Date.now()
  reply.entries = reply.entries.map((e) => ({ ...e, status: statuses[e.sessionId] ?? e.status }))
  return reply
}

// Gate mirrors AuthGate's recovery branch over the screen, so a test can see
// the shell open once Continue clears the record.
function Gate() {
  const { recovery } = useAuth()
  if (recovery === 'pending' || recovery === 'resuming') return <RecoveryScreen />
  return <div data-testid="shell">shell</div>
}

describe('RecoveryScreen', () => {
  let fetchSpy: ReturnType<typeof vi.fn<typeof fetch>>
  let recovery: RecoveryReply
  let meRecovery: string | undefined
  let resumeBody: unknown
  let skipCalls: number
  let resumeStatus = 202

  beforeEach(() => {
    localStorage.clear()
    recovery = pendingReply()
    meRecovery = 'pending'
    resumeBody = undefined
    skipCalls = 0
    resumeStatus = 202
    fetchSpy = vi.fn<typeof fetch>(async (url: string | URL | Request, init?: RequestInit) => {
      const path = String(url)
      const method = init?.method ?? 'GET'
      if (path === '/api/me') {
        return Response.json({
          username: 'you',
          via: 'cookie',
          home: '/home/you',
          recovery: meRecovery,
        })
      }
      if (path === '/api/sessions') return Response.json([])
      if (path === '/api/attention') return Response.json([])
      if (path === '/api/attention/ack') return new Response(null, { status: 204 })
      if (path === '/api/recovery' && method === 'GET') return Response.json(recovery)
      if (path === '/api/recovery/resume') {
        resumeBody = JSON.parse(String(init?.body))
        if (resumeStatus !== 202) {
          return Response.json(
            { error: 'invalid_request', message: 'resume both' },
            { status: resumeStatus },
          )
        }
        recovery = settledReply({ [PARENT]: 'resumed', [CHILD]: 'recreated' })
        return Response.json({ ...recovery, state: 'resuming' }, { status: 202 })
      }
      if (path === '/api/recovery/skip') {
        skipCalls++
        recovery = {
          ...recovery,
          state: 'skipped',
          entries: recovery.entries.map((e) => ({ ...e, status: 'skipped' })),
        }
        return Response.json(recovery)
      }
      throw new Error(`unexpected fetch ${method} ${path}`)
    })
    vi.stubGlobal('WebSocket', MockWebSocket)
    vi.stubGlobal('fetch', fetchSpy)
  })

  afterEach(() => {
    vi.unstubAllGlobals()
  })

  function renderScreen() {
    return render(
      <MemoryRouter initialEntries={['/']}>
        <AuthProvider>
          <SwarmProvider>
            <WorkspaceProvider>
              <Gate />
            </WorkspaceProvider>
          </SwarmProvider>
        </AuthProvider>
      </MemoryRouter>,
    )
  }

  it('renders the chain forest with its prompts and checks every lost session', async () => {
    renderScreen()

    const parent = await screen.findByTestId(`recovery-${PARENT}`)
    expect(within(parent).getByText('Refactor parser')).toBeVisible()
    expect(within(parent).getByText('1 parked')).toBeVisible()
    expect(within(parent).getByText('stops parent after delivery')).toBeVisible()
    expect(within(parent).getByText('wrap up the parser')).toBeVisible()
    expect(within(parent).getByText('continue with the tests')).toBeVisible()
    // the child nests under its parent, labelled by its workspace
    const child = within(parent).getByTestId(`recovery-${CHILD}`)
    expect(within(child).getByText('~/repo')).toBeVisible()
    expect(screen.getByRole('button', { name: 'Resume selected (2)' })).toBeEnabled()
    expect(screen.getByText(/2 sessions stopped with the service/)).toBeVisible()
    expect(screen.getAllByRole('checkbox')).toHaveLength(2)
    expect(screen.getAllByRole('checkbox').every((box) => (box as HTMLInputElement).checked)).toBe(
      true,
    )
  })

  it('unchecking a parent drops its chained child, checking the child lifts the parent', async () => {
    renderScreen()
    const user = userEvent.setup()
    await screen.findByTestId(`recovery-${PARENT}`)

    await user.click(screen.getByRole('checkbox', { name: 'Resume Refactor parser' }))
    expect(screen.getByRole('checkbox', { name: 'Resume ~/repo' })).not.toBeChecked()
    expect(screen.getByRole('button', { name: 'Resume selected (0)' })).toBeDisabled()

    await user.click(screen.getByRole('checkbox', { name: 'Resume ~/repo' }))
    expect(screen.getByRole('checkbox', { name: 'Resume Refactor parser' })).toBeChecked()
    expect(screen.getByRole('button', { name: 'Resume selected (2)' })).toBeEnabled()
  })

  it('resume posts the selection and the finished summary opens the shell', async () => {
    renderScreen()
    const user = userEvent.setup()
    await screen.findByTestId(`recovery-${PARENT}`)

    await user.click(screen.getByRole('button', { name: 'Resume selected (2)' }))

    await vi.waitFor(() => {
      expect(resumeBody).toEqual({ sessionIds: [PARENT, CHILD] })
    })
    expect(await screen.findByTestId('recovery-summary')).toHaveTextContent(
      '1 resumed · 1 recreated · 0 failed · 0 skipped',
    )
    expect(await screen.findByTestId(`status-${PARENT}`)).toHaveTextContent('Resumed')
    expect(await screen.findByTestId(`status-${CHILD}`)).toHaveTextContent('Recreated')
    // the lifecycle settles on the next poll, the summary's Continue follows
    await user.click(await screen.findByRole('button', { name: 'Continue' }))
    expect(screen.getByTestId('shell')).toBeVisible()
  })

  it('a refused resume surfaces the server reason and keeps the record', async () => {
    resumeStatus = 400
    renderScreen()
    const user = userEvent.setup()
    await screen.findByTestId(`recovery-${PARENT}`)

    await user.click(screen.getByRole('button', { name: 'Resume selected (2)' }))

    expect(await screen.findByRole('alert')).toHaveTextContent('resume both')
    expect(screen.getByRole('button', { name: 'Resume selected (2)' })).toBeEnabled()
  })

  it('a session that came back between the poll and the click never posts', async () => {
    renderScreen()
    const user = userEvent.setup()
    await screen.findByTestId(`recovery-${PARENT}`)

    // the parent comes back by hand: the next poll shows it resumed, the
    // selection keeps it until the click, the post drops it
    recovery = {
      ...pendingReply(),
      entries: pendingReply().entries.map((e) =>
        e.sessionId === PARENT ? { ...e, status: 'resumed' as const } : e,
      ),
    }
    await waitFor(
      () => expect(screen.getByTestId(`status-${PARENT}`)).toHaveTextContent('Resumed'),
      { timeout: 3000 },
    )

    await user.click(screen.getByRole('button', { name: 'Resume selected (2)' }))

    await vi.waitFor(() => {
      expect(resumeBody).toEqual({ sessionIds: [CHILD] })
    })
  })

  it('a second live parent shows its link beside the spine', async () => {
    const second = pendingReply()
    second.chains = [
      ...second.chains,
      {
        id: 'chn_pc2',
        parentId: '01OTHERPARENT003',
        childId: CHILD,
        childPrompt: 'go on',
        state: 'waiting',
      },
    ]
    recovery = second
    renderScreen()

    const row = await screen.findByTestId(`recovery-${CHILD}`)
    const link = await within(row).findByTestId('recovery-chain-chn_pc2')
    expect(within(link).getByText('Also chained from 01OTHERPARENT003')).toBeVisible()
  })

  it('skip arms first, then leaves every session skipped', async () => {
    renderScreen()
    const user = userEvent.setup()
    await screen.findByTestId(`recovery-${PARENT}`)

    await user.click(screen.getByRole('button', { name: 'Skip' }))
    expect(skipCalls).toBe(0)
    await user.click(screen.getByRole('button', { name: 'Skip, chains keep waiting?' }))
    expect(skipCalls).toBe(1)

    expect(await screen.findByTestId('recovery-summary')).toHaveTextContent(
      '0 resumed · 0 recreated · 0 failed · 2 skipped',
    )
    await user.click(screen.getByRole('button', { name: 'Continue' }))
    expect(screen.getByTestId('shell')).toBeVisible()
  })

  it('select all and none move the whole selection', async () => {
    renderScreen()
    const user = userEvent.setup()
    await screen.findByTestId(`recovery-${PARENT}`)

    await user.click(screen.getByRole('button', { name: 'Select none' }))
    expect(screen.getByRole('button', { name: 'Resume selected (0)' })).toBeDisabled()
    await user.click(screen.getByRole('button', { name: 'Select all' }))
    expect(screen.getByRole('button', { name: 'Resume selected (2)' })).toBeEnabled()
  })
})
