import type { SessionStatus } from '../api/types'

export type SessionGrouping = 'none' | 'host' | 'state' | 'group' | 'host-state'

export interface SessionGroupFacts {
  state: string
  spawnedBy: SessionStatus['spawnedBy']
  hostName?: string
  hostId?: string
  groupId?: string
  groupName?: string
}

export interface SessionGroupSection<T> {
  id: string
  title: string
  detail?: string
  rows: T[]
}

export function sessionStateLabel(state: string): string {
  switch (state) {
    case 'online':
      return 'Online'
    case 'reconnecting':
      return 'Reconnecting'
    case 'exited':
      return 'Exited'
    case 'gone':
      return 'Gone'
    default:
      return state === '' ? 'Unknown state' : state
  }
}

export function sessionHostLabel(
  session: Pick<SessionGroupFacts, 'spawnedBy' | 'hostName'>,
): string {
  if (session.spawnedBy === 'remote') return session.hostName || 'Remote host'
  return 'This host'
}

function sessionHostKey(session: SessionGroupFacts): string {
  if (session.spawnedBy === 'remote') return session.hostId || session.hostName || 'remote'
  return 'local'
}

function groupTitle(session: SessionGroupFacts): string {
  return session.groupName || (session.groupId === undefined ? 'Ungrouped' : 'Unnamed group')
}

function section<T>(id: string, title: string, rows: T[], detail?: string): SessionGroupSection<T> {
  return { id, title, rows, detail }
}

// groupSessionRows is view-only: manual group ids, colors, and membership are
// never changed. Input order is retained inside each heading.
export function groupSessionRows<T extends SessionGroupFacts>(
  rows: readonly T[],
  grouping: SessionGrouping,
): SessionGroupSection<T>[] {
  if (grouping === 'none') return rows.length === 0 ? [] : [section('all', '', [...rows])]
  const sections = new Map<string, SessionGroupSection<T>>()
  const add = (id: string, title: string, row: T, detail?: string) => {
    const current = sections.get(id)
    if (current) current.rows.push(row)
    else sections.set(id, section(id, title, [row], detail))
  }
  for (const row of rows) {
    switch (grouping) {
      case 'host':
        add(`host:${sessionHostKey(row)}`, sessionHostLabel(row), row)
        break
      case 'state':
        add(`state:${row.state}`, sessionStateLabel(row.state), row)
        break
      case 'group':
        add(`group:${row.groupId ?? 'none'}`, groupTitle(row), row)
        break
      case 'host-state': {
        const host = sessionHostLabel(row)
        add(
          `host-state:${sessionHostKey(row)}:${row.state}`,
          `${host} · ${sessionStateLabel(row.state)}`,
          row,
          host,
        )
        break
      }
    }
  }
  return [...sections.values()]
}
