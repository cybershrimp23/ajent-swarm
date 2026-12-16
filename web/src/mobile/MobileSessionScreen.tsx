import { useRef, useState } from 'react'
import type { ReactElement } from 'react'
import { Link, useNavigate, useParams } from 'react-router'

import { sessionBusy } from '../state/eventApplier'
import {
  attendBadgeLabels,
  attendBadgePath,
  headerBadgeOf,
  submitTurnEnd,
} from '../workspace/attention'
import { ChainStrip } from '../session/ChainStrip'
import { Composer } from '../session/Composer'
import { SeatBadge } from '../session/SeatBadge'
import { Notices } from '../session/Notices'
import { StatusBadge } from '../session/StatusBadge'
import { OneshotBadge } from '../session/OneshotBadge'
import { endedBanner, isTransientPhase, PhaseBanner } from '../session/phases'
import { QueuedPrompts } from '../session/QueuedPrompts'
import { ModeMenu } from '../ui/ModeMenu'
import { StatusBar } from '../session/StatusBar'
import { TranscriptView } from '../session/TranscriptView'
import { TurnEndAnnouncement } from '../session/TurnEndAnnouncement'
import { useAgentJobs } from '../session/useAgentJobs'
import { useInterruptStream } from '../session/useInterruptStream'
import { useSessionCompose } from '../session/useSessionCompose'
import { useSessionLabel } from '../session/useSessionLabel'
import { GroupChip } from '../session/GroupChip'
import { Toasts } from '../hooks/Toasts'
import { useCanGoBack } from '../hooks/useCanGoBack'
import { useDocumentTitle } from '../hooks/useDocumentTitle'
import { useSessionChannel } from '../hooks/useSessionChannel'
import { ModelMenu } from '../ui/ModelMenu'
import { ChevronLeftIcon, MoreHorizontalIcon } from '../ui/icons'
import { OverlayMenu } from '../ui/OverlayMenu'
import { useWorkspace } from '../providers/workspace'
import { RewindSheet } from './RewindSheet'
import { SettingsScreen } from './SettingsScreen'
import { ToolsScreen } from './ToolsScreen'
import { DialogDock } from '../session/DialogDock'

// MobileSessionScreen drives one session on a phone. The component tree stays
// shared with desktop (TranscriptView, notices, dialogs, queue chips, Composer,
// StatusBar), only the chrome forks: this screen is immersive, the shell's top
// bar stands down, so its sticky one-line header owns the top safe area and
// carries the back control, the session label, the shared status badge, the
// model chip, mode menu and attention badge, with rewind, tools and both
// settings screens collapsed behind one menu button. The working turn's
// Stop rides beside Send, and dialogs stack as full-width cards above the
// composer, standing in for it and the status bar while one waits.
//
// The content keys on sessionId, so the route reusing this screen for another
// session presents it as a remount: that session's own draft restores from the
// store while open sheets, menus and toasts reset instead of bleeding across
// sessions.
export default function MobileSessionScreen(): ReactElement {
  const { sessionId = '' } = useParams()
  return <MobileSessionSurface key={sessionId} sessionId={sessionId} />
}

// MobileSessionSurface is one session's mounted presentation, the key above
// makes a session swap a remount, so local state never outlives its session.
function MobileSessionSurface({ sessionId }: { sessionId: string }): ReactElement {
  const navigate = useNavigate()
  const { state, phase, loadOlder, dispatch } = useSessionChannel(sessionId)
  const { acknowledgeDialog, acknowledgeTurn, itemFor, needs, needsInputCount } = useWorkspace()
  const snap = state.snapshot

  const {
    draft,
    setDraft,
    placedAbove,
    recall,
    recallToEdit,
    recallParked,
    dialogs,
    composerDisabled,
    disabledReason,
    toasts,
    pushToast,
    dismissToast,
    pauseToast,
    resumeToast,
  } = useSessionCompose(sessionId)
  const [showTools, setShowTools] = useState(false)
  const [showRewind, setShowRewind] = useState(false)
  const [showSettings, setShowSettings] = useState(false)

  const working = sessionBusy(snap)
  // a one-shot steers and exits: no interrupt, rewind, tools or settings controls
  const oneshot = snap.oneshot === true
  const ended = endedBanner(phase, state.exitReason)
  // A live dialog holding the turn takes the composer's and the status bar's
  // room below. An ended run owes no answer, so it keeps both and its composer
  // names how the run stopped.
  const dialogWaiting = dialogs.length > 0 && !ended.show
  // sub-agent job records are pull-only: re-listed while any job is live, so
  // the chips band and poll cards carry stop controls and real statuses
  const agentJobs = useAgentJobs(sessionId, snap.activity, snap.status?.segments, pushToast)
  // Escape shares the composer Stop button's guarded fire, sheets and pushed
  // screens gate it through the shared overlay stack, so the interrupt stands
  // down behind any open layer without naming each one
  const { interrupt, inFlight: stopBusy } = useInterruptStream({
    sessionId,
    busy: working && !oneshot,
    onToast: pushToast,
  })
  // the switcher's own label chain, so a rename follows the user into the view
  const label = useSessionLabel(sessionId)
  useDocumentTitle(label)

  const canGoBack = useCanGoBack()

  return (
    <div className="session-screen mobile-session">
      <header className="mobile-session-header">
        {canGoBack ? (
          <button
            type="button"
            className="back-link"
            aria-label="Back to launcher"
            onClick={() => navigate(-1)}
          >
            <ChevronLeftIcon />
          </button>
        ) : (
          <Link to="/" aria-label="Back to launcher" className="back-link">
            <ChevronLeftIcon />
          </Link>
        )}
        <span className="session-title">{label}</span>
        {/* the same badge desktop's header renders, off the same derivation */}
        <StatusBadge status={headerBadgeOf(working, itemFor(sessionId))} />
        {/* the glyph alone fits the one-line header */}
        {oneshot && <OneshotBadge compact />}
        <GroupChip sessionId={sessionId} />
        {!oneshot && (
          <>
            <ModelMenu sessionId={sessionId} snap={snap} onToast={pushToast} />
            <ModeMenu
              sessionId={sessionId}
              mode={snap.permission}
              onToast={pushToast}
              onApplied={(mode) => dispatch({ type: 'modeApplied', mode })}
            />
          </>
        )}
        {isTransientPhase(phase) && (
          <span className={`badge ${phase === 'resyncing' ? 'warn' : ''}`}>{phase}</span>
        )}
        <SeatBadge sessionId={sessionId} seat={snap.seat} compact onToast={pushToast} />
        {/* the shell top bar's badge, same derivation, placed ahead of the
            menu trigger so the navigation controls keep their space */}
        {needsInputCount > 0 && (
          <Link
            to={attendBadgePath(needs) ?? '/'}
            className="attend-badge"
            {...attendBadgeLabels(needsInputCount)}
          >
            {needsInputCount}
          </Link>
        )}
        <HeaderMenu
          steering={oneshot}
          onRewind={() => setShowRewind(true)}
          onTools={() => setShowTools(true)}
          onSettings={() => setShowSettings(true)}
          onGlobalSettings={() => navigate('/m/settings')}
        />
      </header>

      {ended.show && (
        <div className="banner warn" role="status">
          {ended.text}{' '}
          <Link to={`/m/read/${encodeURIComponent(sessionId)}`}>Read the transcript</Link> or resume
          from the launcher.
        </div>
      )}
      <PhaseBanner phase={phase} />

      <TranscriptView
        sessionId={sessionId}
        state={state}
        loadOlder={loadOlder}
        pullDownToLatest
        agentJobs={agentJobs}
        onThinkingToggle={(open) => dispatch({ type: 'liveThinkingToggled', open })}
      />
      <TurnEndAnnouncement state={state} />

      <Notices notices={state.notices} />
      <DialogDock
        touch
        sessionId={sessionId}
        dialogs={dialogs}
        outcomes={state.resolvedElsewhere}
        ended={ended.show}
        onAnsweredLocally={(dialogId) => {
          dispatch({ type: 'dialogAnswered', dialogId })
          acknowledgeDialog(sessionId, dialogId)
        }}
        onOutcomeDismissed={(dialogId) => dispatch({ type: 'outcomeDismissed', dialogId })}
      />
      {/* the chain strip leads: its handoff lands before anything queued */}
      <ChainStrip sessionId={sessionId} />
      <QueuedPrompts
        queuedRows={snap.queuedRows ?? []}
        parkedRows={snap.parkedRows}
        pendings={state.pendings}
        droppedRows={state.droppedRows}
        onEdit={() => void recallToEdit()}
        onEditParked={() => void recallParked()}
      />
      {/* desktop keeps its composer visible but disabled behind a dialog. A
          phone hands that room to the answer cards instead, the draft waiting
          in the store for the remount once the dialog settles */}
      {dialogWaiting ? (
        <p className="composer-placeholder muted">
          {dialogs.length > 1
            ? `Answer the ${dialogs.length} dialogs above`
            : 'Answer the dialog above'}
        </p>
      ) : (
        <Composer
          sessionId={sessionId}
          value={draft}
          onChange={setDraft}
          disabled={composerDisabled}
          disabledReason={disabledReason}
          onSubmit={(line, pendingId) => {
            dispatch({ type: 'pendingSubmitted', pendingId, text: line })
            // the raised review row's server turn end settles, a later turn re-raises
            acknowledgeTurn(sessionId, submitTurnEnd(itemFor(sessionId)))
          }}
          onSubmitFailed={(pendingId) => dispatch({ type: 'pendingFailed', pendingId })}
          onQueue={(line, pendingId) =>
            dispatch({ type: 'pendingSubmitted', pendingId, text: line, parked: true })
          }
          onQueueFailed={(pendingId) => dispatch({ type: 'pendingFailed', pendingId })}
          recall={recall}
          steering={oneshot}
          stop={working && !oneshot ? { onClick: interrupt, busy: stopBusy } : undefined}
        />
      )}
      {!dialogWaiting && <StatusBar snap={snap} live={state.live} />}

      <ToolsScreen
        sessionId={sessionId}
        snap={snap}
        open={showTools}
        onClose={() => setShowTools(false)}
        onToast={pushToast}
      />
      <SettingsScreen
        sessionId={sessionId}
        open={showSettings}
        onClose={() => setShowSettings(false)}
      />
      <RewindSheet
        sessionId={sessionId}
        open={showRewind}
        onClose={() => setShowRewind(false)}
        // a rewound prompt lands above the draft to edit, announced like every
        // other prefill that merges above existing text
        onPrefill={placedAbove}
        onToast={pushToast}
      />

      <Toasts
        toasts={toasts}
        onDismiss={dismissToast}
        onPause={pauseToast}
        onResume={resumeToast}
      />
    </div>
  )
}

// HeaderMenu collapses the header's secondary actions behind one entry point:
// Rewind, Tools and agent settings open from the menu, the global settings
// screen is a route, so the sticky row keeps a single line while every target
// keeps its touch floor. A one-shot serves none of the three, so its menu
// keeps the global route alone. The menu carries the trigger's own name, a
// popup never inherits it.
function HeaderMenu({
  steering = false,
  onRewind,
  onTools,
  onSettings,
  onGlobalSettings,
}: {
  steering?: boolean
  onRewind: () => void
  onTools: () => void
  onSettings: () => void
  onGlobalSettings: () => void
}): ReactElement {
  const [open, setOpen] = useState(false)
  const triggerRef = useRef<HTMLButtonElement>(null)

  const item = (label: string, run: () => void): ReactElement => (
    <button
      key={label}
      type="button"
      role="menuitem"
      onClick={() => {
        setOpen(false)
        run()
      }}
    >
      {label}
    </button>
  )

  return (
    <>
      <button
        ref={triggerRef}
        type="button"
        className="header-menu-trigger icon-btn"
        aria-label="Session actions"
        aria-haspopup="menu"
        aria-expanded={open}
        onClick={() => setOpen((v) => !v)}
      >
        <MoreHorizontalIcon />
      </button>
      {open && (
        <OverlayMenu anchorRef={triggerRef} label="Session actions" onClose={() => setOpen(false)}>
          {!steering && item('Rewind', onRewind)}
          {!steering && item('Tools', onTools)}
          {!steering && item('Agent settings', onSettings)}
          {item('Global settings', onGlobalSettings)}
        </OverlayMenu>
      )}
    </>
  )
}
