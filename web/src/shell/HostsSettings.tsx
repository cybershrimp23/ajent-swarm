import { useCallback, useEffect, useState } from 'react'
import type { FormEvent, ReactElement } from 'react'

import { hosts as hostsAPI } from '../api/endpoints'
import type { RemoteHost, RemoteHostCreated } from '../api/types'
import { CopyButton } from '../session/CopyButton'

// HostsSettings manages outbound connectors behind the authenticated UI.
export function HostsSettings(): ReactElement {
  const [hosts, setHosts] = useState<RemoteHost[]>([])
  const [name, setName] = useState('')
  const [created, setCreated] = useState<RemoteHostCreated | null>(null)
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')
  const [confirm, setConfirm] = useState<string | null>(null)

  const load = useCallback(() => {
    hostsAPI
      .list()
      .then((rows) => setHosts(rows ?? []))
      .catch((err: unknown) =>
        setError(err instanceof Error ? err.message : 'Loading hosts failed'),
      )
  }, [])

  useEffect(load, [load])

  const create = (event: FormEvent) => {
    event.preventDefault()
    setBusy(true)
    setError('')
    hostsAPI
      .create(name)
      .then((reply) => {
        setCreated(reply)
        setName('')
        load()
      })
      .catch((err: unknown) => setError(err instanceof Error ? err.message : 'Adding host failed'))
      .finally(() => setBusy(false))
  }

  const revoke = (host: RemoteHost) => {
    setBusy(true)
    setError('')
    hostsAPI
      .revoke(host.id)
      .then(() => {
        setConfirm(null)
        load()
      })
      .catch((err: unknown) =>
        setError(err instanceof Error ? err.message : 'Revoking host failed'),
      )
      .finally(() => setBusy(false))
  }

  return (
    <section aria-label="Remote hosts" className="hosts-settings">
      <h3>Remote hosts</h3>
      <p className="muted">
        Run the generated command on another machine. Its ajent sessions connect out to this server;
        no inbound port is needed there. Use HTTPS/WSS outside loopback development.
      </p>
      <form onSubmit={create} className="setting-row">
        <label htmlFor="remote-host-name">Host name</label>
        <input
          id="remote-host-name"
          value={name}
          maxLength={64}
          required
          disabled={busy}
          onChange={(event) => setName(event.target.value)}
          placeholder="laptop"
        />
        <button type="submit" disabled={busy || name.trim() === ''}>
          Add host
        </button>
      </form>
      {created && (
        <div className="card" role="status">
          <strong>
            Save this one-time registration token now. It expires at{' '}
            {new Date(created.expiresAt).toLocaleString()} and cannot be reused.
          </strong>
          <div className="setting-row">
            <code style={{ overflowWrap: 'anywhere' }}>{created.token}</code>
            <CopyButton text={created.token} className="" />
          </div>
          <p>
            Run this once on the remote host and paste the registration token when prompted. It
            saves the shared secret and enables a per-user systemd service:
          </p>
          <div className="setting-row">
            <code style={{ overflowWrap: 'anywhere' }}>{created.command}</code>
            <CopyButton text={created.command} className="" />
          </div>
          <button type="button" onClick={() => setCreated(null)}>
            Done
          </button>
        </div>
      )}
      {error !== '' && (
        <p className="error-text" role="alert">
          {error}
        </p>
      )}
      <ul>
        {hosts.map((host) => (
          <li key={host.id} className="setting-row">
            <span>
              {host.name}{' '}
              <span className="muted">({host.connected ? 'connected' : 'offline'})</span>
            </span>
            {confirm === host.id ? (
              <span>
                <button type="button" disabled={busy} onClick={() => revoke(host)}>
                  Confirm revoke
                </button>
                <button type="button" disabled={busy} onClick={() => setConfirm(null)}>
                  Cancel
                </button>
              </span>
            ) : (
              <button type="button" disabled={busy} onClick={() => setConfirm(host.id)}>
                Revoke
              </button>
            )}
          </li>
        ))}
      </ul>
      <p className="muted">
        Remote launching, scheduled jobs, attachments, and workspace file completion are not yet
        available. Revoking a host disconnects it and removes its sessions.
      </p>
    </section>
  )
}
