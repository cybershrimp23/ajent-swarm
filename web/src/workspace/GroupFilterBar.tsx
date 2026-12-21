import { useMemo } from 'react'
import type { MouseEvent, ReactElement } from 'react'

import { groupColorStyle, groupLabel, groupsIn } from '../ui/groups'
import type { GroupFilter, GroupedRow } from '../ui/groups'

// GroupFilterBar is the thin strip capping the focused rail: one dot per
// group the listed sessions carry in the row dots' own hue, then a hollow
// dashed dot for the ungrouped rows. A press narrows the rail to that dot's
// sessions, the active dot rings in its hue, and pressing it again or All
// restores everything. Nothing renders until a listed session sits in a group:
// an all-ungrouped rail has nothing to narrow.
export function GroupFilterBar({
  rows,
  filter,
  onChange,
}: {
  rows: readonly GroupedRow[] // the whole live roster, never the filtered view
  filter: GroupFilter | null
  onChange: (filter: GroupFilter | null) => void
}): ReactElement | null {
  const groups = useMemo(() => groupsIn(rows), [rows])
  const ungrouped = useMemo(() => rows.some((row) => row.groupId === undefined), [rows])
  // the workspace's plain keys stand down on a focused button, so a pointer
  // press hands focus back for the j/k that follows a filter; a keyboard
  // activation (detail 0) keeps its place on the dot
  const press = (next: GroupFilter | null) => (ev: MouseEvent<HTMLButtonElement>) => {
    if (ev.detail > 0) ev.currentTarget.blur()
    onChange(next !== null && filter !== null && filter.groupId === next.groupId ? null : next)
  }

  if (groups.length === 0) return null

  return (
    <div className="rail-filter" role="group" aria-label="Filter by group">
      {groups.map((group) => {
        const label = groupLabel(group.name, group.members)
        return (
          <button
            key={group.groupId}
            type="button"
            className="group-dot"
            style={groupColorStyle(group.groupId, group.color)}
            aria-label={label}
            title={label}
            aria-pressed={filter?.groupId === group.groupId}
            onClick={press({ groupId: group.groupId })}
          />
        )
      })}
      {ungrouped && (
        <button
          type="button"
          className="group-dot ungrouped"
          aria-label="Ungrouped"
          title="Ungrouped"
          aria-pressed={filter !== null && filter.groupId === undefined}
          onClick={press({ groupId: undefined })}
        />
      )}
      {filter !== null && (
        <button type="button" className="rail-filter-all" onClick={press(null)}>
          All
        </button>
      )}
    </div>
  )
}
