import { useState } from 'react'
import { changePassword } from '../../services/iam-service'
import { Button, ErrorMessage, Field, Section } from '../../components/form'
import { MIN_PASSWORD_CHARS, passwordProblem } from '../../lib/utils'

export function PasswordChange() {
  const [current, setCurrent] = useState('')
  const [next, setNext] = useState('')
  const [confirm, setConfirm] = useState('')
  const [error, setError] = useState('')
  const [changed, setChanged] = useState(false)
  const [busy, setBusy] = useState(false)

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setChanged(false)
    const problem = next === current ? 'The new password must be another' : passwordProblem(next, confirm)
    setError(problem ?? '')
    if (problem) return
    setBusy(true)
    try {
      await changePassword(current, next)
      setChanged(true)
      setCurrent('')
      setNext('')
      setConfirm('')
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Password change failed')
    } finally {
      setBusy(false)
    }
  }

  return (
    <Section title="Change password">
      <form onSubmit={submit}>
        <Field label="Current password" type="password" autoComplete="current-password" required
          value={current} onChange={(e) => setCurrent(e.target.value)} />
        <Field label={`New password (min ${MIN_PASSWORD_CHARS} characters)`} type="password" autoComplete="new-password" required
          value={next} onChange={(e) => setNext(e.target.value)} />
        <Field label="Confirm new password" type="password" autoComplete="new-password" required
          value={confirm} onChange={(e) => setConfirm(e.target.value)} />
        <ErrorMessage>{error}</ErrorMessage>
        {changed && <div role="status" className="form-success">Password updated. Your other sessions are signed out.</div>}
        <Button type="submit" disabled={busy || !current || !next || !confirm}>Change password</Button>
      </form>
    </Section>
  )
}
