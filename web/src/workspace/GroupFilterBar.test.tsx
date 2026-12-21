import { render, screen, within } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import { describe, expect, it } from 'vitest'

import { GroupFilterBar } from './GroupFilterBar'
import type { GroupFilter } from '../ui/groups'

const rows = [
  { groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
  { groupId: 'grp_1', groupName: 'the task', groupColor: 2 },
  { groupId: 'grp_2', groupName: 'other', groupColor: 5 },
  {},
]

// pressed reads one dot's toggle state by its accessible name
function pressed(name: string): string | null {
  return screen.getByRole('button', { name }).getAttribute('aria-pressed')
}

// Stateful hosts the bar the way the rail does, so a press runs through the
// controlled value and back into the rendered pressed state
function Host({ initial }: { initial: GroupFilter | null }) {
  const [filter, setFilter] = useState<GroupFilter | null>(initial)
  return <GroupFilterBar rows={rows} filter={filter} onChange={setFilter} />
}

describe('GroupFilterBar', () => {
  it('renders nothing until a listed session sits in a group', () => {
    render(<GroupFilterBar rows={[{}, { groupId: undefined }]} filter={null} onChange={() => {}} />)
    expect(screen.queryByRole('group', { name: 'Filter by group' })).not.toBeInTheDocument()
  })

  it('renders one hued dot per group and a hollow one for ungrouped', () => {
    render(<GroupFilterBar rows={rows} filter={null} onChange={() => {}} />)

    const dots = within(screen.getByRole('group', { name: 'Filter by group' })).getAllByRole(
      'button',
    )
    expect(dots.map((dot) => dot.getAttribute('aria-label'))).toEqual([
      'other',
      'the task',
      'Ungrouped',
    ])
    expect(dots[0]!.style.getPropertyValue('--group-color')).toBe('var(--group-5)')
    expect(dots[1]!.style.getPropertyValue('--group-color')).toBe('var(--group-2)')
    expect(dots[2]).toHaveClass('group-dot', 'ungrouped')
    // nothing pressed while everything shows, so All has nothing to restore
    expect(dots.every((dot) => dot.getAttribute('aria-pressed') === 'false')).toBe(true)
    expect(screen.queryByRole('button', { name: 'All' })).not.toBeInTheDocument()
  })

  it('omits the ungrouped dot when every listed session is grouped', () => {
    render(
      <GroupFilterBar
        rows={rows.filter((row) => row.groupId !== undefined)}
        filter={null}
        onChange={() => {}}
      />,
    )
    expect(screen.queryByRole('button', { name: 'Ungrouped' })).not.toBeInTheDocument()
  })

  it('names an unnamed group by its member count', () => {
    render(
      <GroupFilterBar
        rows={[{ groupId: 'grp_1' }, { groupId: 'grp_1' }]}
        filter={null}
        onChange={() => {}}
      />,
    )
    expect(screen.getByRole('button', { name: 'Group of 2 sessions' })).toBeInTheDocument()
  })

  it('rings the active dot and offers All', () => {
    render(<GroupFilterBar rows={rows} filter={{ groupId: 'grp_1' }} onChange={() => {}} />)

    expect(pressed('the task')).toBe('true')
    expect(pressed('other')).toBe('false')
    expect(pressed('Ungrouped')).toBe('false')
    expect(screen.getByRole('button', { name: 'All' })).toBeInTheDocument()
  })

  it('marks the ungrouped dot pressed under an ungrouped filter', () => {
    render(<GroupFilterBar rows={rows} filter={{ groupId: undefined }} onChange={() => {}} />)

    expect(pressed('Ungrouped')).toBe('true')
    expect(pressed('the task')).toBe('false')
  })

  it('toggles a press through the controlled value', async () => {
    const user = userEvent.setup()
    render(<Host initial={null} />)

    // the hollow dot narrows from the unfiltered rail too, where no filter is
    // active for it to mistake for its own, and a switch between dots never
    // passes through the unfiltered rail
    await user.click(screen.getByRole('button', { name: 'Ungrouped' }))
    expect(pressed('Ungrouped')).toBe('true')

    await user.click(screen.getByRole('button', { name: 'the task' }))
    expect(pressed('Ungrouped')).toBe('false')
    expect(pressed('the task')).toBe('true')

    await user.click(screen.getByRole('button', { name: 'the task' }))
    expect(screen.queryByRole('button', { name: 'All' })).not.toBeInTheDocument()
    expect(pressed('the task')).toBe('false')
  })

  it('hands focus back after a pointer press and keeps it on a key press', async () => {
    const user = userEvent.setup()
    render(<Host initial={null} />)

    // a click leaves no focused button behind for the workspace's plain keys
    // to stand down on, while a keyboard activation keeps its place
    await user.click(screen.getByRole('button', { name: 'the task' }))
    expect(screen.getByRole('button', { name: 'the task' })).not.toHaveFocus()

    const other = screen.getByRole('button', { name: 'other' })
    other.focus()
    await user.keyboard('{Enter}')
    expect(pressed('other')).toBe('true')
    expect(other).toHaveFocus()
  })

  it('clears from All', async () => {
    const user = userEvent.setup()
    render(<Host initial={{ groupId: 'grp_2' }} />)

    await user.click(screen.getByRole('button', { name: 'All' }))
    expect(pressed('other')).toBe('false')
    expect(screen.queryByRole('button', { name: 'All' })).not.toBeInTheDocument()
  })
})
