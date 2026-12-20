import { useRef, useState } from 'react'
import type { RefObject } from 'react'
import { Link } from 'react-router'

import { childEnded, type Run, type SessionStatus } from '../api/types'
import { useSwarm } from '../providers/swarm'
import { runStatusClass, formatDuration, formatTimestamp } from './schedule'
import { TranscriptPreview } from './TranscriptPreview'
import { ModalShell } from '../ui/ModalShell'

// RunDetail explains what one run did: its facts, the prompt and error in
// full, then the session it produced. Live sessions open into a view,
// finished ones render their recorded transcript right here.
export function RunDetail({ run, onClose }: { run: Run; onClose: () => void }) {
  const [showLiveTranscript, setShowLiveTranscript] = useState(false)
  // the modal card owns vertical scrolling, the recorded transcript flows
  // uncapped inside it, so the detail never nests a second scroller
  const scrollRef = useRef<HTMLDivElement>(null)
  // a recovery may have recreated the run's session under a new id, every
  // link and read follows the successor
  const sessionId = run.successorId ?? run.sessionId
  const status = useSwarm().sessions.find((s) => s.sessionId === sessionId)

  return (
    <ModalShell
      label={`Run ${run.id}`}
      className="run-detail"
      showClose
      cardRef={scrollRef}
      onClose={onClose}
    >
      <h2 className="modal-title">
        Run #{run.id}{' '}
        <span className={runStatusClass(run.status)} data-testid="detail-status">
          {run.status}
        </span>
      </h2>

      <RunFacts run={run} />

      {run.prompt && (
        <>
          <h3 className="section-title">Prompt</h3>
          <pre className="mono run-prompt">{run.prompt}</pre>
        </>
      )}

      {run.error && (
        <>
          <h3 className="section-title">What went wrong</h3>
          <p className="error-text run-error">{run.error}</p>
        </>
      )}

      {sessionId && (
        <RunSessionFacts
          sessionId={sessionId}
          recreated={run.successorId !== undefined && run.successorId !== run.sessionId}
          status={status}
          scrollOwner={scrollRef}
          showTranscript={showLiveTranscript}
          onShowTranscript={() => setShowLiveTranscript(true)}
        />
      )}
    </ModalShell>
  )
}

function RunFacts({ run }: { run: Run }) {
  return (
    <dl className="run-facts">
      <dt>Started</dt>
      <dd>{formatTimestamp(run.startedAt)}</dd>
      <dt>Finished</dt>
      <dd>{formatTimestamp(run.finishedAt)}</dd>
      <dt>Duration</dt>
      <dd>{formatDuration(run.startedAt, run.finishedAt)}</dd>
      <dt>Trigger</dt>
      <dd>{run.trigger}</dd>
    </dl>
  )
}

// RunSessionFacts routes to what the run created: a live session opens in the
// session view, anything else renders its recorded transcript inline.
function RunSessionFacts({
  sessionId,
  recreated,
  status,
  scrollOwner,
  showTranscript,
  onShowTranscript,
}: {
  sessionId: string
  recreated: boolean
  status?: SessionStatus
  scrollOwner: RefObject<HTMLDivElement | null>
  showTranscript: boolean
  onShowTranscript: () => void
}) {
  const live = status !== undefined && !childEnded(status.state)
  return (
    <>
      <h3 className="section-title">Session</h3>
      <p className="mono muted">
        {sessionId}
        {status?.state ? ` · ${status.state}` : ''}
      </p>
      {recreated && (
        <p className="muted">Rebuilt after a restart; history above predates the recreate.</p>
      )}
      {live && !showTranscript && (
        <p>
          <Link to={`/s/${encodeURIComponent(sessionId)}`} className="btn primary">
            Open session view
          </Link>{' '}
          <button type="button" onClick={onShowTranscript}>
            View transcript here
          </button>
        </p>
      )}
      {(!live || showTranscript) && (
        <TranscriptPreview sessionId={sessionId} scrollOwner={scrollOwner} />
      )}
    </>
  )
}
