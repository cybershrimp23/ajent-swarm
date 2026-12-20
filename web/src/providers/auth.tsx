import { createContext, useCallback, useContext, useEffect, useMemo, useState } from 'react'
import type { ReactNode } from 'react'

import { ApiError, bumpAuthEpoch, onUnauthorized } from '../api/client'
import { auth } from '../api/endpoints'
import type { RecoveryState } from '../api/types'

type AuthStatus = 'loading' | 'bootstrap' | 'anon' | 'authed'

interface AuthContextValue {
  status: AuthStatus
  username?: string
  home?: string // the service host's home directory, for ~-relative paths
  // the startup recovery state while it blocks the shell (pending or
  // resuming), absent once the record settled or the operator continued
  recovery?: RecoveryState
  login: (username: string, password: string) => Promise<void>
  bootstrap: (password: string) => Promise<void>
  logout: () => Promise<void>
  // clearRecovery opens the shell after the recovery screen's Continue, so a
  // reload is not the only way past a settled record
  clearRecovery: () => void
}

const AuthContext = createContext<AuthContextValue | null>(null)

// AuthProvider resolves the gate state from /api/me once per mount and keeps
// watching for session expiry: a fresh 401 drops back to anon so expired
// sessions land on the login screen with the current location kept.
export function AuthProvider({ children }: { children: ReactNode }) {
  const [status, setStatus] = useState<AuthStatus>('loading')
  const [principal, setPrincipal] = useState<{
    username?: string
    home?: string
    recovery?: RecoveryState
  }>({})

  useEffect(() => {
    let alive = true
    auth
      .me()
      .then((me) => {
        if (!alive) return
        setStatus('authed')
        setPrincipal({ username: me.username, home: me.home, recovery: me.recovery })
      })
      .catch((err: unknown) => {
        if (!alive) return
        setStatus(
          err instanceof ApiError && err.code === 'bootstrap_required' ? 'bootstrap' : 'anon',
        )
      })
    return () => {
      alive = false
    }
  }, [])

  useEffect(
    () =>
      onUnauthorized(() => {
        // An expired session surfaces anywhere, the login screen reads the
        // current location from the router to restore it afterwards.
        setStatus((prev) => (prev === 'authed' ? 'anon' : prev))
      }),
    [],
  )

  const login = useCallback(async (username: string, password: string) => {
    await auth.login(username, password)
    // The cookie is set, but polls dispatched while anon may still resolve
    // 401; the bump retires their notifications before status turns authed.
    bumpAuthEpoch()
    const me = await auth.me()
    setPrincipal({ username: me.username, home: me.home, recovery: me.recovery })
    setStatus('authed')
  }, [])

  const bootstrap = useCallback(async (password: string) => {
    // Bootstrap sets the first password but issues no session, the login
    // screen takes over once the gate clears.
    try {
      await auth.bootstrap(password)
    } catch (err) {
      // A 409 means another tab set a password first, so this gate drops to
      // the login screen. Any other failure stays on the form.
      if (!(err instanceof ApiError && err.code === 'already_bootstrapped')) throw err
    }
    setStatus('anon')
  }, [])

  const logout = useCallback(async () => {
    try {
      await auth.logout()
    } finally {
      setPrincipal({})
      setStatus('anon')
    }
  }, [])

  const clearRecovery = useCallback(() => {
    setPrincipal((prev) => ({ ...prev, recovery: undefined }))
  }, [])

  const value = useMemo<AuthContextValue>(
    () => ({
      status,
      username: principal.username,
      home: principal.home,
      recovery: principal.recovery,
      login,
      bootstrap,
      logout,
      clearRecovery,
    }),
    [
      status,
      principal.username,
      principal.home,
      principal.recovery,
      login,
      bootstrap,
      logout,
      clearRecovery,
    ],
  )

  return <AuthContext.Provider value={value}>{children}</AuthContext.Provider>
}

export function useAuth(): AuthContextValue {
  const ctx = useContext(AuthContext)
  if (!ctx) throw new Error('useAuth outside AuthProvider')
  return ctx
}
