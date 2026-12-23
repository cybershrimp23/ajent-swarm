import type { ReactElement } from 'react'

import { HamburgerDialog } from '../session/AgentSettingsMenu'
import { AutoGroupToggle } from '../ui/AutoGroupToggle'
import { TitleModelSelect } from './TitleModelSelect'
import { HostsSettings } from './HostsSettings'

// GlobalSettingsMenu is the top-bar hamburger: swarm's own settings, which
// need no session behind them. Per-session agent settings moved into the chat
// header and session cards, where the session they edit is the one on screen.
export function GlobalSettingsMenu(): ReactElement {
  return (
    <HamburgerDialog label="Global settings">
      <h3 className="modal-title">Global settings</h3>
      <AutoGroupToggle />
      <TitleModelSelect />
      <HostsSettings />
      <p className="muted" style={{ margin: 0, fontSize: 'var(--fs-small)' }}>
        Per-session agent settings live in each chat's header menu.
      </p>
    </HamburgerDialog>
  )
}
