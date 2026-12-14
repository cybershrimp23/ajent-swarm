import type { ReactElement } from 'react'

import { BoltIcon } from '../ui/icons'

// oneshotTitle explains the one-shot marker: a cli prompted run that steers
// its turn with prompts and exits once that turn ends.
export const oneshotTitle =
  'One-shot run: a CLI prompt that exits once its turn ends.'

// OneshotBadge marks a one-shot run on every surface that lists or heads a
// session: a labelled chip, or the glyph alone where the row is tight.
export function OneshotBadge({ compact = false }: { compact?: boolean }): ReactElement {
  if (compact) {
    return (
      <span className="badge oneshot compact" role="img" aria-label="one-shot" title={oneshotTitle}>
        <BoltIcon size={12} />
      </span>
    )
  }
  return (
    <span className="badge oneshot" title={oneshotTitle}>
      <BoltIcon size={12} />
      one-shot
    </span>
  )
}
