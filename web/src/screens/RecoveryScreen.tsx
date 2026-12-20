import { useCallback, useMemo, useState } from 'react'
import type { ReactElement } from 'react'

import { describeError } from '../api/errors'
import { fleet } from '../api/endpoints'
import type { RecoveryEntry, RecoveryReply } from '../api/types'
import { useArmedConfirm } from '../hooks/useArmedConfirm'
import { useDocumentTitle } from '../hooks/useDocumentTitle'
import { useMediaQuery, mobileLayout } from '../hooks/useMediaQuery'
import { useNow } from '../hooks/useNow'
import { usePoll } from '../hooks/usePoll'
import { useAuth } from '../providers/auth'
import { displayName, tildePath } from '../session/names'
import { relativeTime } from '../session/rewind'
import { groupSwatchStyle } from '../ui/groups'
import {
  buildRecoveryTree,
  defaultSelection,
  recoveryStatusCopy,
  selectableEntry,
  toggleRecoverySelection,
  type RecoveryNode,
  type RecoveryTree,
} from '../workspace/recoveryTree'

// pollMs is the progress cadence while a resume runs.
const pollMs = 1000

// RecoveryScreen replaces the shell while a startup recovery is pending or
// resuming: every session the restart lost, laid out as the chain forest it
// was part of, with the chain prompts beside their sessions. Resume relaunches
// the checked sessions and rebinds what cannot resume, Skip leaves them ended
// for a manual resume while their chains keep waiting. The screen blocks the
// shell on purpose: nothing can race the held chains from the roster.
export default function RecoveryScreen(): ReactElement {
  const { home, clearRecovery } = useAuth()
  const mobile = useMediaQuery(mobileLayout)
  useDocumentTitle('Rebuild sessions')
  const now = useNow(pollMs)

  const [reply, setReply] = useState<RecoveryReply | null>(null)
  const [error, setError] = useState('')
  const [selection, setSelection] = useState<ReadonlySet<string>>(new Set())
  const [selectionSeeded, setSelectionSeeded] = useState(false)
  const [busy, setBusy] = useState(false)
  const settled = reply?.state === 'resumed' || reply?.state === 'skipped'

  const load = useCallback(async () => {
    if (settled) return // the summary waits for Continue, nothing polls
    try {
      const next = await fleet.recovery()
      setReply(next)
      setError('')
      if (!selectionSeeded) {
        setSelection(defaultSelection(next))
        setSelectionSeeded(true)
      }
    } catch (err) {
      setError(describeError(err, 'Reading the recovery record failed.'))
    }
  }, [selectionSeeded, settled])
  usePoll(() => void load(), pollMs)

  const tree = useMemo<RecoveryTree | null>(
    () => (reply ? buildRecoveryTree(reply) : null),
    [reply],
  )
  const state = reply?.state ?? ''
  const deciding = state === 'pending'
  const running = state === 'resuming'

  const lostCount =
    reply?.entries.filter((e) => e.status === 'lost' || e.status === 'skipped').length ?? 0
  const summary = useMemo(() => tally(reply), [reply])

  const resume = async () => {
    if (reply === null || busy) return
    // a session that came back by hand between the last poll and the click
    // would refuse the whole request, so only the undecided ones post
    const ids = reply.entries
      .filter((e) => selection.has(e.sessionId) && selectableEntry(e))
      .map((e) => e.sessionId)
    if (ids.length === 0) {
      setError('Nothing to resume: every selected session is already back.')
      return
    }
    setBusy(true)
    setError('')
    try {
      const next = await fleet.recoveryResume(ids)
      setReply(next)
    } catch (err) {
      setError(describeError(err, 'Resume failed.'))
    } finally {
      setBusy(false)
    }
  }

  const skipAll = async () => {
    if (busy) return
    setBusy(true)
    setError('')
    try {
      setReply(await fleet.recoverySkip())
    } catch (err) {
      setError(describeError(err, 'Skip failed.'))
    } finally {
      setBusy(false)
    }
  }
  const skipConfirm = useArmedConfirm(() => void skipAll(), { disabled: busy, resetKey: state })

  const toggle = (id: string, checked: boolean) => {
    if (tree === null) return
    setSelection(toggleRecoverySelection(selection, tree, id, checked))
  }

  return (
    <div className={`recovery-screen${mobile ? ' mobile' : ''}`}>
      <header className="recovery-header">
        <h1 className="page-title">Rebuild sessions</h1>
        <p className="muted">
          {lostCount === 0
            ? 'The restart lost no running sessions.'
            : `${lostCount} session${lostCount === 1 ? '' : 's'} stopped with the service`}
          {reply?.createdAt !== undefined && ` · detected ${relativeTime(reply.createdAt, now)}`}
        </p>
        <p className="muted recovery-limits">
          Transcripts, titles, groups, chain prompts and parked prompts come back. Prompts still
          queued upstream, open dialogs and live sub-agents were lost with the processes.
        </p>
        {reply !== null &&
          reply.entries.some((e) => e.status === 'resumed' || e.status === 'recreated') && (
            <p className="muted" role="status">
              Resumed sessions start idle. A chain waits for its parent to run a turn and stop again
              before it hands off, so type “continue” where work was cut off.
            </p>
          )}
      </header>

      {error !== '' && (
        <p className="error-text" role="alert">
          {error}
        </p>
      )}

      {reply === null ? (
        <p className="muted">Reading the recovery record…</p>
      ) : (
        <div className="recovery-body">
          <div
            className="recovery-tree"
            role={deciding ? 'group' : undefined}
            aria-label="Lost sessions"
          >
            {tree !== null && tree.roots.length === 0 && (
              <p className="muted">Nothing to rebuild.</p>
            )}
            {tree?.roots.map((node) => (
              <RecoveryRow
                key={node.sessionId}
                node={node}
                home={home}
                selectable={deciding}
                selected={selection}
                onToggle={toggle}
              />
            ))}
          </div>

          <div className="recovery-actions">
            {deciding && reply.entries.length > 0 && (
              <>
                <div className="recovery-select">
                  <button
                    type="button"
                    className="btn"
                    onClick={() => setSelection(new Set(selectableIds(reply)))}
                  >
                    Select all
                  </button>
                  <button type="button" className="btn" onClick={() => setSelection(new Set())}>
                    Select none
                  </button>
                </div>
                <button
                  type="button"
                  className="primary"
                  disabled={busy || selection.size === 0}
                  onClick={() => void resume()}
                >
                  {busy ? 'Starting…' : `Resume selected (${selection.size})`}
                </button>
                <button
                  type="button"
                  className="danger"
                  disabled={busy}
                  onClick={skipConfirm.onClick}
                  onBlur={skipConfirm.onBlur}
                  title={
                    skipConfirm.armed
                      ? 'Confirm: leave every lost session ended, chains keep waiting for a manual resume'
                      : 'Leave the lost sessions ended. Their chains keep waiting until you resume them by hand.'
                  }
                >
                  {skipConfirm.armed ? 'Skip, chains keep waiting?' : 'Skip'}
                </button>
              </>
            )}
            {(running || settled) && (
              <p className="muted" data-testid="recovery-summary">
                {running ? 'Rebuilding… ' : ''}
                {summary.resumed} resumed · {summary.recreated} recreated · {summary.failed} failed
                · {summary.skipped} skipped
                {summary.starting > 0 && ` · ${summary.starting} still starting`}
              </p>
            )}
            {settled && (
              <button type="button" className="primary" onClick={clearRecovery}>
                Continue
              </button>
            )}
          </div>
        </div>
      )}
    </div>
  )
}

// selectableIds lists the entries a pending record may resume.
function selectableIds(reply: RecoveryReply): string[] {
  return reply.entries.filter(selectableEntry).map((e) => e.sessionId)
}

// RecoveryTally counts entries by outcome for the summary line.
type RecoveryTally = Record<'resumed' | 'recreated' | 'failed' | 'skipped' | 'starting', number>

function tally(reply: RecoveryReply | null): RecoveryTally {
  const out: RecoveryTally = { resumed: 0, recreated: 0, failed: 0, skipped: 0, starting: 0 }
  for (const e of reply?.entries ?? []) {
    switch (e.status) {
      case 'resumed':
      case 'recreated':
      case 'failed':
      case 'skipped':
      case 'starting':
        out[e.status]++
    }
  }
  return out
}

// RecoveryRow renders one session and, recursively, the sessions chained
// behind it. A lost session carries a checkbox while the record is pending,
// a peer only lends its context to the tree.
function RecoveryRow({
  node,
  home,
  selectable,
  selected,
  onToggle,
}: {
  node: RecoveryNode
  home: string | undefined
  selectable: boolean
  selected: ReadonlySet<string>
  onToggle: (id: string, checked: boolean) => void
}): ReactElement {
  const entry = node.entry
  const label = entry
    ? displayName(
        { sessionId: entry.sessionId, title: entry.title, workspace: entry.workspace },
        home,
      )
    : node.peer
      ? displayName(
          {
            sessionId: node.peer.sessionId,
            title: node.peer.title,
            workspace: node.peer.workspace,
          },
          home,
        )
      : node.sessionId
  const workspace = entry?.workspace ?? node.peer?.workspace
  // the path only repeats under the name when a richer label led the row
  const path = workspace !== undefined && workspace !== '' ? tildePath(workspace, home) : ''
  const color = entry?.groupColor
  const lost = entry !== undefined
  const checkable = selectable && lost && selectableEntry(entry)

  return (
    <div
      className={`recovery-row${lost ? '' : ' recovery-peer'}`}
      data-testid={`recovery-${node.sessionId}`}
    >
      <div className="recovery-row-head">
        {selectable && lost && (
          <input
            type="checkbox"
            checked={selected.has(entry.sessionId)}
            disabled={!checkable}
            aria-label={`Resume ${label}`}
            onChange={(ev) => onToggle(entry.sessionId, ev.target.checked)}
          />
        )}
        {color !== undefined && color > 0 && (
          <span className="group-dot recovery-dot" style={groupSwatchStyle(color)} aria-hidden />
        )}
        <span className="recovery-name">{label}</span>
        {entry?.origin === 'external' && <span className="badge">external</span>}
        {entry?.status !== undefined && (
          <span
            className={`badge ${statusTone(entry.status)}`}
            data-testid={`status-${entry.sessionId}`}
          >
            {recoveryStatusCopy(entry.status)}
          </span>
        )}
        {node.peer && <span className="badge">{node.peer.state}</span>}
        {entry?.parked !== undefined && entry.parked > 0 && (
          <span className="badge" title={entry.parkedPrompt}>
            {entry.parked} parked
          </span>
        )}
        {node.inbound?.stopParent && <span className="badge">stops parent after delivery</span>}
      </div>
      <div className="muted recovery-meta">
        {path !== '' && path !== label && <span className="recovery-path">{path}</span>}
        {entry?.model && <span>{entry.model}</span>}
        {entry?.detail && (
          <span className={entry.status === 'failed' ? 'error-text' : undefined}>
            {entry.detail}
          </span>
        )}
        {entry?.newSessionId && <span>now {entry.newSessionId}</span>}
      </div>
      {node.inbound && (
        <div className="recovery-chain">
          <ChainPrompt label="Final prompt" prompt={node.inbound.finalPrompt} />
          <ChainPrompt label="Child prompt" prompt={node.inbound.childPrompt} />
          {node.inbound.reason && <span className="muted">{node.inbound.reason}</span>}
        </div>
      )}
      {node.extraInbound.map((chain) => (
        <div key={chain.id} className="recovery-chain" data-testid={`recovery-chain-${chain.id}`}>
          <span className="muted">Also chained from {chain.parentId}</span>
          <ChainPrompt label="Final prompt" prompt={chain.finalPrompt} />
          <ChainPrompt label="Child prompt" prompt={chain.childPrompt} />
          {chain.reason && <span className="muted">{chain.reason}</span>}
        </div>
      ))}
      {node.children.map((child) => (
        <RecoveryRow
          key={child.sessionId}
          node={child}
          home={home}
          selectable={selectable}
          selected={selected}
          onToggle={onToggle}
        />
      ))}
    </div>
  )
}

// ChainPrompt renders one prompt preview under its role, nothing when the
// chain carries none.
function ChainPrompt({
  label,
  prompt,
}: {
  label: string
  prompt: string | undefined
}): ReactElement | null {
  if (prompt === undefined || prompt === '') return null
  return (
    <div className="recovery-prompt">
      <span className="muted recovery-prompt-label">{label}</span>
      <span className="recovery-prompt-text">{prompt}</span>
    </div>
  )
}

// statusTone maps an entry status onto the badge tone classes.
function statusTone(status: RecoveryEntry['status']): string {
  switch (status) {
    case 'resumed':
    case 'recreated':
      return 'ok'
    case 'failed':
      return 'danger'
    case 'starting':
      return 'accent'
    case 'skipped':
      return ''
    default:
      return 'warn'
  }
}
