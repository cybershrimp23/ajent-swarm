import { useState } from 'react'
import type { ReactElement, ReactNode } from 'react'

import { ModalShell } from '../ui/ModalShell'
import { SettingsIcon } from '../ui/icons'
import { childEnded } from '../api/types'
import { ChainTargets } from '../workspace/ChainPicker'
import { useSwarm } from '../providers/swarm'
import { useWorkspace } from '../providers/workspace'
import { SettingsMenu } from './SettingsMenu'

// HamburgerDialog is the open/close shell both hamburger settings menus
// share: a trigger plus, when open, children in a centered modal so
// edge-of-grid cards keep the menu on page. `label` names trigger and
// dialog, `title` overrides the trigger hover text. The dialog carries a
// visible close beside its Escape convention, pointer users included.
export function HamburgerDialog({
  label,
  title,
  children,
}: {
  label: string
  title?: string
  children: ReactNode
}): ReactElement {
  const [open, setOpen] = useState(false)

  return (
    <>
      <button
        type="button"
        className="icon-btn"
        aria-label={label}
        aria-expanded={open}
        title={title ?? label}
        onClick={() => setOpen(true)}
      >
        <SettingsIcon />
      </button>
      {open && (
        <ModalShell
          className="settings-modal"
          label={label}
          showClose
          onClose={() => setOpen(false)}
        >
          {children}
        </ModalShell>
      )}
    </>
  )
}

// AgentSettingsMenu is the settings affordance a session's own chrome
// carries: the shared settings.get/settings.set menu over that session's
// control socket, plus the keyboard routes into chaining and grouping. "Chain
// new session" lands a fresh-session draft with this session as the parent,
// "Chain after this session" swaps the modal into a target picker, picking
// one hands the draft to the shared chain dialog with this session as the
// parent. Both entries stand down once the session ends: nothing runs to
// hand off from. "Group…" opens the shared group editor, grouped or not, and
// stays for an ended session. It lives in the chat header and on session
// cards, so a session is always the context for its agent settings, never a
// picker elsewhere.
export function AgentSettingsMenu({ sessionId }: { sessionId: string }): ReactElement {
  const { sessions } = useSwarm()
  const { setChainDraft, setQueueDraft, setGroupDraft } = useWorkspace()
  const [picking, setPicking] = useState(false)
  // the listing is the state of record, a session missing from it reads live
  // until proven otherwise
  const session = sessions.find((s) => s.sessionId === sessionId)
  const ended = childEnded(session?.state ?? '')
  const remote = session?.spawnedBy === 'remote'

  return (
    <HamburgerDialog label="Agent settings" title="Agent settings for this session">
      {picking ? (
        <>
          <p className="muted">Pick the session that runs after this one:</p>
          <ChainTargets
            parentId={sessionId}
            onPick={(childId) => {
              setPicking(false)
              setChainDraft({ parentId: sessionId, childId })
            }}
          />
        </>
      ) : (
        <>
          <SettingsMenu sessionId={sessionId} />
          {/* chain entries stand down once the session ends, nothing runs to
              hand off from; grouping works for ended rows too, so its entry
              stays, and an ungrouped session lands on the picker */}
          <div className="settings-chain-entry">
            {!ended && !remote && (
              <>
                <button type="button" onClick={() => setQueueDraft({ parentId: sessionId })}>
                  Chain new session…
                </button>
                <button type="button" onClick={() => setPicking(true)}>
                  Chain after this session…
                </button>
              </>
            )}
            <button type="button" onClick={() => setGroupDraft({ sessionId })}>
              Group…
            </button>
          </div>
        </>
      )}
    </HamburgerDialog>
  )
}
