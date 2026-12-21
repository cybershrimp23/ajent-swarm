import type { CSSProperties } from 'react'

// Group helpers every surface shares: the one mapping from a wire palette
// index onto the --group-color property the tint and dot rules read, so no
// surface repeats a token name, the member counts unnamed dots report, and
// the group listing and filter the focused rail's strip narrows by.
// Colors arrive as 1..8 (pkg/fleet's paletteSize); an out-of-range index reads
// hue 1 rather than leaving a grouped row unstyled.

const groupPaletteSize = 8

// hueOf clamps one wire index onto the palette.
function hueOf(color: number | undefined): number {
  return color !== undefined && color >= 1 && color <= groupPaletteSize ? color : 1
}

// groupColorStyle returns the style a grouped row spreads onto its element,
// empty for a row without a group.
export function groupColorStyle(
  groupId: string | undefined,
  color: number | undefined,
): CSSProperties & Record<string, string> {
  if (groupId === undefined) return {}
  return { '--group-color': `var(--group-${hueOf(color)})` }
}

// groupSwatchStyle styles one palette radio with its hue through the same
// --group-color token every grouped row spreads.
export function groupSwatchStyle(index: number): CSSProperties & Record<string, string> {
  return { '--group-color': `var(--group-${hueOf(index)})` }
}

// groupPaletteIndexes lists the wire palette indexes in order, one swatch
// radio each.
export const groupPaletteIndexes: readonly number[] = Array.from(
  { length: groupPaletteSize },
  (_, index) => index + 1,
)

// groupMemberCounts tallies one roster by group id over its rows, twins
// included, the member counts unnamed dots report.
export function groupMemberCounts<T extends { groupId?: string }>(
  rows: readonly T[],
): Map<string, number> {
  const counts = new Map<string, number>()
  for (const row of rows) {
    if (row.groupId === undefined) continue
    counts.set(row.groupId, (counts.get(row.groupId) ?? 0) + 1)
  }
  return counts
}

// groupLabel names a group for a dot's tooltip and accessible name: its name,
// else its member count.
export function groupLabel(name: string | undefined, members: number): string {
  return name ?? `Group of ${members} session${members === 1 ? '' : 's'}`
}

// GroupedRow is the least a listing or attention row carries for the group
// listing and filter below: its folded group facts.
export interface GroupedRow {
  groupId?: string
  groupName?: string
  groupColor?: number
}

// GroupEntry is one group present in a row set: the name and hue its first
// member carries, and how many of those rows sit in it.
export interface GroupEntry {
  groupId: string
  name?: string
  color?: number
  members: number
}

// groupsIn lists the groups a row set carries, the named ones by name and the
// unnamed after them by id, so the order holds through queue moves and a
// strip of dots never swaps under a pointer. Ungrouped rows form no entry.
export function groupsIn(rows: readonly GroupedRow[]): GroupEntry[] {
  const entries = new Map<string, GroupEntry>()
  for (const row of rows) {
    const groupId = row.groupId
    if (groupId === undefined) continue
    const entry = entries.get(groupId)
    if (entry === undefined) {
      entries.set(groupId, {
        groupId,
        name: row.groupName,
        color: row.groupColor,
        members: 1,
      })
      continue
    }
    entry.members += 1
  }
  return [...entries.values()].sort(
    (a, b) =>
      Number(a.name === undefined) - Number(b.name === undefined) ||
      (a.name ?? '').localeCompare(b.name ?? '') ||
      a.groupId.localeCompare(b.groupId),
  )
}

// GroupFilter narrows a row set to one group: that group's id, or undefined
// for the rows carrying no group.
export interface GroupFilter {
  groupId: string | undefined
}

// inGroup reports whether a row falls under one filter.
export function inGroup(row: GroupedRow, filter: GroupFilter): boolean {
  return row.groupId === filter.groupId
}
