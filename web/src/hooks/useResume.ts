import { useCallback, useEffect, useRef, useState } from 'react'
import { useNavigate } from 'react-router'

import { describeError } from '../api/errors'
import { fleet } from '../api/endpoints'
import type { LaunchRequest } from '../api/types'
import { useAuth } from '../providers/auth'
import { reportLaunchGroup } from './reportLaunchGroup'

// ResumeOptions are the launch options a manual resume passes back, so the
// relaunched session runs the way it was launched. Ajent restores the model
// and tools from the transcript, the command prefix only swarm knows.
export interface ResumeOptions {
  model?: string
  commandPrefix?: string
}

// useResume is the one resume path for an ended session: launch headless
// --resume under its recorded workspace, then navigate to the new instance or
// hand it to onResumed when a screen reacts itself. Every resume button shares
// this busy and error story, so a request-shape change lands in one place.
export function useResume(onResumed?: (sessionId: string) => void | Promise<void>): {
  // overlapping calls are dropped while one is in flight
  resume: (workspace: string, target: string, options?: ResumeOptions) => Promise<void>
  resumingId: string | null // target of the resume in flight, if any
  error: string
} {
  const navigate = useNavigate()
  const { home } = useAuth()
  const [resumingId, setResumingId] = useState<string | null>(null)
  const [error, setError] = useState('')
  // onResumed rides a ref so resume stays stable across renders
  const onResumedRef = useRef(onResumed)
  useEffect(() => {
    onResumedRef.current = onResumed
  })
  // home rides a ref beside it, for the same stability
  const homeRef = useRef(home)
  useEffect(() => {
    homeRef.current = home
  })
  // mirrors resumingId synchronously, so an overlapping click cannot start a
  // second launch behind a button that has not re-rendered disabled yet
  const inflightRef = useRef(false)

  const resume = useCallback(
    async (workspace: string, target: string, options?: ResumeOptions): Promise<void> => {
      if (inflightRef.current) return
      inflightRef.current = true
      setResumingId(target)
      setError('')
      try {
        const req: LaunchRequest = { workspace, mode: 'resume', target, ...options }
        const res = await fleet.launch(req)
        reportLaunchGroup(res, homeRef.current)
        if (onResumedRef.current !== undefined) await onResumedRef.current(res.sessionId)
        else navigate(`/s/${encodeURIComponent(res.sessionId)}`)
      } catch (err) {
        setError(describeError(err, 'Resume failed.'))
      } finally {
        inflightRef.current = false
        setResumingId(null)
      }
    },
    [navigate],
  )

  return { resume, resumingId, error }
}
