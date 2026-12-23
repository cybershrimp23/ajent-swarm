import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { beforeEach, describe, expect, it, vi } from 'vitest'

import { hosts } from '../api/endpoints'
import { HostsSettings } from './HostsSettings'

vi.mock('../api/endpoints', () => ({
  hosts: { list: vi.fn(), create: vi.fn(), revoke: vi.fn() },
}))
vi.mock('../session/CopyButton', () => ({ CopyButton: () => <button>Copy</button> }))

const list = vi.mocked(hosts.list)
const create = vi.mocked(hosts.create)
const revoke = vi.mocked(hosts.revoke)

describe('HostsSettings', () => {
  beforeEach(() => {
    vi.clearAllMocks()
    list.mockResolvedValue([{ id: 'host_1', name: 'laptop', createdAt: '', connected: true }])
  })

  it('shows connection state', async () => {
    render(<HostsSettings />)
    expect(await screen.findByText('laptop')).toBeInTheDocument()
    expect(screen.getByText('(connected)')).toBeInTheDocument()
  })

  it('shows one time command', async () => {
    create.mockResolvedValue({
      name: 'laptop',
      token: 'swr_once',
      command: '~/.local/bin/ajent-swarm agent install',
      expiresAt: '2026-12-23T17:00:00Z',
    })
    render(<HostsSettings />)
    await userEvent.type(screen.getByLabelText('Host name'), 'laptop')
    await userEvent.click(screen.getByRole('button', { name: 'Add host' }))
    expect(await screen.findByText('~/.local/bin/ajent-swarm agent install')).toBeInTheDocument()
    expect(screen.queryByText(/save this one-time registration token/i)).not.toBeInTheDocument()
  })

  it('confirms revocation', async () => {
    revoke.mockResolvedValue(undefined)
    render(<HostsSettings />)
    await userEvent.click(await screen.findByRole('button', { name: 'Revoke' }))
    await userEvent.click(screen.getByRole('button', { name: 'Confirm revoke' }))
    await waitFor(() => expect(revoke).toHaveBeenCalledWith('host_1'))
  })
})
