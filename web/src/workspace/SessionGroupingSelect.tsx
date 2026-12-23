import type { ReactElement } from 'react'

import type { SessionGrouping } from './sessionGrouping'

export function SessionGroupingSelect({
  value,
  onChange,
}: {
  value: SessionGrouping
  onChange: (value: SessionGrouping) => void
}): ReactElement {
  return (
    <label className="session-grouping">
      Group by{' '}
      <select
        aria-label="Group sessions by"
        value={value}
        onChange={(event) => onChange(event.target.value as SessionGrouping)}
      >
        <option value="none">None</option>
        <option value="host">Host</option>
        <option value="state">State</option>
        <option value="group">Existing group</option>
        <option value="host-state">Host → State</option>
      </select>
    </label>
  )
}
