import { describe, expect, it } from 'vitest'

import type { SessionStatus } from '../api/types'
import { groupSessionRows, sessionHostLabel, sessionStateLabel } from './sessionGrouping'

const session = (patch: Partial<SessionStatus>): SessionStatus => ({
  sessionId: 's1',
  state: 'online',
  spawnedBy: 'external',
  seatHeld: false,
  seatOurs: false,
  running: false,
  idle: true,
  queued: 0,
  openInteractions: 0,
  ...patch,
})

describe('session grouping', () => {
  it('labels lifecycle and hosts', () => {
    expect(sessionStateLabel('reconnecting')).toBe('Reconnecting')
    expect(sessionHostLabel(session({ spawnedBy: 'remote', hostName: 'laptop' }))).toBe('laptop')
    expect(sessionHostLabel(session({ spawnedBy: 'swarm' }))).toBe('This host')
  })

  it('groups by host', () => {
    const sections = groupSessionRows(
      [
        session({ sessionId: 'a' }),
        session({ sessionId: 'b', spawnedBy: 'remote', hostName: 'laptop' }),
      ],
      'host',
    )
    expect(sections.map((s) => s.title)).toEqual(['This host', 'laptop'])
  })

  it('distinguishes same named hosts by id', () => {
    const sections = groupSessionRows(
      [
        session({ sessionId: 'a', spawnedBy: 'remote', hostId: 'host-a', hostName: 'laptop' }),
        session({ sessionId: 'b', spawnedBy: 'remote', hostId: 'host-b', hostName: 'laptop' }),
      ],
      'host',
    )
    expect(sections).toHaveLength(2)
    expect(sections.map((s) => s.title)).toEqual(['laptop', 'laptop'])
  })

  it('groups by state', () => {
    const sections = groupSessionRows(
      [session({ sessionId: 'a' }), session({ sessionId: 'b', state: 'exited' })],
      'state',
    )
    expect(sections.map((s) => s.title)).toEqual(['Online', 'Exited'])
  })

  it('nests host and state without changing groups', () => {
    const input = session({ groupId: 'g1', groupName: 'Manual', groupColor: 2 })
    const sections = groupSessionRows([input], 'host-state')
    expect(sections[0].title).toBe('This host · Online')
    expect(sections[0].rows[0]).toBe(input)
    expect(input.groupId).toBe('g1')
  })

  it('uses existing manual groups', () => {
    const sections = groupSessionRows(
      [
        session({ sessionId: 'a', groupId: 'g1', groupName: 'Review' }),
        session({ sessionId: 'b' }),
      ],
      'group',
    )
    expect(sections.map((s) => s.title)).toEqual(['Review', 'Ungrouped'])
  })
})
