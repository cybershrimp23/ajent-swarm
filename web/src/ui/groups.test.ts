import { describe, expect, it } from 'vitest'

import { groupLabel, groupsIn, inGroup } from './groups'

describe('groupsIn', () => {
  it('lists each group once with its first hue and member count', () => {
    const entries = groupsIn([
      { groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
      { groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
      { groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
    ])
    expect(entries).toEqual([{ groupId: 'grp_1', name: 'the task', color: 2, members: 3 }])
  })

  it('orders named groups by name and the unnamed after them by id', () => {
    const entries = groupsIn([
      { groupId: 'grp_zeta', groupName: 'zeta', groupColor: 1 },
      { groupId: 'grp_b', groupColor: 3 },
      { groupId: 'grp_alpha', groupName: 'alpha', groupColor: 4 },
      { groupId: 'grp_a', groupColor: 5 },
    ])
    expect(entries.map((entry) => entry.groupId)).toEqual([
      'grp_alpha',
      'grp_zeta',
      'grp_a',
      'grp_b',
    ])
  })

  it('holds the order through a queue move', () => {
    const zeta = { groupId: 'grp_zeta', groupName: 'zeta', groupColor: 1 }
    const alpha = { groupId: 'grp_alpha', groupName: 'alpha', groupColor: 4 }
    expect(groupsIn([zeta, alpha]).map((entry) => entry.groupId)).toEqual(['grp_alpha', 'grp_zeta'])
    expect(groupsIn([alpha, zeta]).map((entry) => entry.groupId)).toEqual(['grp_alpha', 'grp_zeta'])
  })

  it('skips ungrouped rows', () => {
    expect(groupsIn([{}, { groupId: undefined }])).toEqual([])
  })
})

describe('inGroup', () => {
  it('matches the group id, undefined standing for ungrouped', () => {
    expect(inGroup({ groupId: 'grp_1' }, { groupId: 'grp_1' })).toBe(true)
    expect(inGroup({ groupId: 'grp_2' }, { groupId: 'grp_1' })).toBe(false)
    expect(inGroup({}, { groupId: undefined })).toBe(true)
    expect(inGroup({ groupId: 'grp_1' }, { groupId: undefined })).toBe(false)
  })
})

describe('groupLabel', () => {
  it('prefers the name, else counts members', () => {
    expect(groupLabel('the task', 2)).toBe('the task')
    expect(groupLabel(undefined, 1)).toBe('Group of 1 session')
    expect(groupLabel(undefined, 2)).toBe('Group of 2 sessions')
  })
})
