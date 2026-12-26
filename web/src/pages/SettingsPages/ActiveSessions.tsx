import { useCallback, useEffect, useState } from 'react'
import { fetchSessions, revokeAllOther, revokeSession, type Session } from '../../services/iam-service'
import { Button, ErrorMessage, LoadingRows, Section } from '../../components/form'
import { formatTime } from '../../lib/utils'

/** The sessions of the signed-in user, who can end all but the current one. */
export function ActiveSessions() {
  const [sessions, setSessions] = useState<Session[] | null>(null)
  const [error, setError] = useState('')

  const load = useCallback(async (first?: () => Promise<unknown>) => {
    try {
      await first?.()
      setSessions(await fetchSessions())
      setError('')
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to load sessions')
    }
  }, [])

  useEffect(() => { load() }, [load])

  return (
    <Section title="Active sessions">
      <ErrorMessage>{error}</ErrorMessage>
      {!sessions && !error && <LoadingRows />}
      {sessions && (
        <>
          <div className="form-row">
            <Button kind="danger" onClick={() => load(revokeAllOther)} disabled={sessions.length < 2}>
              Revoke all other sessions
            </Button>
          </div>
          <table className="data-table">
            <thead>
              <tr><th>Device</th><th>IP</th><th>Created</th><th>Last used</th><th>Actions</th></tr>
            </thead>
            <tbody>
              {sessions.map((s) => (
                <tr key={s.id}>
                  <td>{s.user_agent || '—'}</td>
                  <td>{s.ip_address || '—'}</td>
                  <td>{formatTime(s.created_at)}</td>
                  <td>{formatTime(s.last_used_at)}</td>
                  <td>
                    {s.is_current
                      ? <span style={{ color: 'var(--color-primary)' }}>Current</span>
                      : <Button kind="danger" onClick={() => load(() => revokeSession(s.id))}>Revoke</Button>}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </>
      )}
    </Section>
  )
}
