import { render, screen } from '@testing-library/react'
import type { ReactElement } from 'react'
import { MemoryRouter, Route, Routes, useLocation } from 'react-router'
import { afterEach, describe, expect, it, vi } from 'vitest'

import AuthGate from './AuthGate'
import { AuthProvider } from './providers/auth'
import { SwarmProvider } from './providers/swarm'
import { WorkspaceProvider } from './providers/workspace'
import { MockWebSocket } from './test/mockWebSocket'

// LocationProbe prints where the router landed, so tests can read both halves
// of the login redirect contract: the /login URL and the state riding with it.
function LocationProbe(): ReactElement {
  const location = useLocation()
  return (
    <div>
      <span data-testid="url">{location.pathname}</span>
      <span data-testid="search">{location.search}</span>
      <span data-testid="state">{JSON.stringify(location.state ?? null)}</span>
    </div>
  )
}

describe('AuthGate', () => {
  afterEach(() => {
    vi.unstubAllGlobals()
  })

  function renderGate(initialEntry: string) {
    return render(
      <MemoryRouter initialEntries={[initialEntry]}>
        <AuthProvider>
          <Routes>
            <Route path="/login" element={<LocationProbe />} />
            <Route path="*" element={<AuthGate />} />
          </Routes>
        </AuthProvider>
      </MemoryRouter>,
    )
  }

  it.each([
    ['tile selection', '/tile?open=a,b'],
    ['session deep link', '/s/01ABC?tab=files'],
  ])('keeps path and query when an expired session redirects (%s)', async (_name, start) => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() => Promise.resolve(Response.json({ error: 'unauthorized' }, { status: 401 }))),
    )
    renderGate(start)

    expect(await screen.findByTestId('url')).toHaveTextContent('/login')
    expect(screen.getByTestId('search').textContent).toBe('')
    expect(screen.getByTestId('state').textContent).toBe(JSON.stringify({ from: start }))
  })

  it('replaces the shell with the recovery screen while a recovery blocks', async () => {
    // the auth probe names the recovery state on the same fetch that resolves
    // the principal, so the gate never flashes the shell first
    vi.stubGlobal('WebSocket', MockWebSocket)
    vi.stubGlobal(
      'fetch',
      vi.fn((url: string | URL | Request) => {
        const path = String(url)
        if (path === '/api/me') {
          return Promise.resolve(
            Response.json({ username: 'you', via: 'cookie', recovery: 'pending' }),
          )
        }
        if (path === '/api/sessions' || path === '/api/attention') {
          return Promise.resolve(Response.json([]))
        }
        if (path === '/api/recovery') {
          return Promise.resolve(
            Response.json({
              state: 'pending',
              entries: [
                {
                  sessionId: '01LOST0000000000001',
                  childId: 1,
                  workspace: '/repo',
                  resumable: true,
                  status: 'lost',
                },
              ],
              chains: [],
              peers: [],
            }),
          )
        }
        return Promise.reject(new Error(`unexpected fetch ${path}`))
      }),
    )
    render(
      <MemoryRouter initialEntries={['/deep/link']}>
        <AuthProvider>
          <SwarmProvider>
            <WorkspaceProvider>
              <AuthGate />
            </WorkspaceProvider>
          </SwarmProvider>
        </AuthProvider>
      </MemoryRouter>,
    )

    expect(await screen.findByRole('heading', { name: 'Rebuild sessions' })).toBeVisible()
    expect(await screen.findByRole('button', { name: 'Resume selected (1)' })).toBeEnabled()
    expect(document.title).toBe('Rebuild sessions · ajent-swarm')
  })
})
