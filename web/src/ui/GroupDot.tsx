import type { ReactElement } from 'react'

import { groupLabel } from './groups'

// GroupDot is a group's mark leading a session's name: a real button that
// opens the management editor through `onOpen`, hued by the --group-color
// property its host spreads, so it carries no color of its own. A press never
// reaches the host row or tab: the click and the pointer press stay its own,
// and the dot is its own drag source, so its canceled dragstart cannot lift
// the host the way a plain child's press would.

export function GroupDot({
  name,
  members,
  onOpen,
}: {
  name?: string
  members: number
  onOpen: () => void
}): ReactElement {
  const label = groupLabel(name, members)
  return (
    <button
      type="button"
      className="group-dot"
      aria-label={label}
      title={label}
      draggable
      onClick={(ev) => {
        ev.stopPropagation()
        onOpen()
      }}
      onPointerDown={(ev) => ev.stopPropagation()}
      onDragStart={(ev) => {
        ev.preventDefault()
        ev.stopPropagation()
      }}
    />
  )
}
