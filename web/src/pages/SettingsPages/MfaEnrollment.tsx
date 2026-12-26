import { useState } from 'react'
import { mfaDisable, mfaEnroll, mfaVerify, type MfaEnrollResponse } from '../../services/auth-service'
import { ApiError } from '../../services/types'
import { Button, CopyButton, ErrorMessage, Field, Section } from '../../components/form'

/**
 * Turns MFA on (password, then a code from the app, then backup codes to keep) and off
 * (a code of either kind).
 */
export function MfaEnrollment() {
  const [password, setPassword] = useState('')
  const [enrolment, setEnrolment] = useState<MfaEnrollResponse | null>(null)
  const [code, setCode] = useState('')
  const [backupCodes, setBackupCodes] = useState<string[] | null>(null)
  const [disableCode, setDisableCode] = useState('')
  const [disabled, setDisabled] = useState(false)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  const submit = (act: () => Promise<void>) => async (e: React.FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError('')
    try {
      await act()
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Something went wrong')
      if (err instanceof ApiError && err.status === 410) setEnrolment(null) // took too long
    } finally {
      setBusy(false)
    }
  }

  const enroll = submit(async () => {
    setEnrolment(await mfaEnroll(password))
    setPassword('')
    setCode('')
    setDisabled(false)
  })
  const verify = submit(async () => {
    setBackupCodes((await mfaVerify(code)).backup_codes)
    setEnrolment(null)
  })
  const disable = submit(async () => {
    await mfaDisable(disableCode.trim())
    setDisableCode('')
    setDisabled(true)
  })

  if (backupCodes) {
    return (
      <Section title="Multi-factor authentication">
        <div role="status" className="form-success">MFA is on. Your other sessions are signed out.</div>
        <div className="form-panel">
          <p className="form-warning">
            These backup codes are shown once. Keep them somewhere safe: without your phone, each
            of them signs you in one time.
          </p>
          <ul data-testid="backup-codes" style={{ columns: 2, maxWidth: 320, listStyle: 'none', padding: 0, margin: '0 0 16px', lineHeight: 2 }}>
            {backupCodes.map((c) => <li key={c}>{c}</li>)}
          </ul>
          <div className="form-row">
            <CopyButton text={backupCodes.join('\n')} label="Copy codes" />
            <Button kind="plain" onClick={() => setBackupCodes(null)}>I have saved them</Button>
          </div>
        </div>
      </Section>
    )
  }

  if (enrolment) {
    return (
      <Section title="Multi-factor authentication">
        <p>Scan the picture with an authenticator app, or type the key into it. Then enter the code that it shows.</p>
        <div style={{ display: 'flex', flexWrap: 'wrap', gap: 24 }}>
          <img src={enrolment.qr_code_data_url} alt="MFA QR code" width={200} height={200}
            style={{ background: '#FFFFFF', padding: 8 }} />
          <div style={{ flex: '1 1 320px', maxWidth: 480 }}>
            <div className="form-label">Key</div>
            <pre data-testid="mfa-secret" className="form-secret">{enrolment.secret}</pre>
            <CopyButton text={enrolment.secret} label="Copy key" />
          </div>
        </div>
        <form onSubmit={verify} style={{ marginTop: 24 }}>
          <Field label="6-digit code" value={code} onChange={(e) => setCode(e.target.value.replace(/\D/g, ''))}
            inputMode="numeric" autoComplete="one-time-code" maxLength={6} required autoFocus />
          <ErrorMessage>{error}</ErrorMessage>
          <div className="form-row">
            <Button type="submit" disabled={busy || code.length !== 6}>Verify</Button>
            <Button kind="plain" onClick={() => { setEnrolment(null); setError('') }}>Cancel</Button>
          </div>
        </form>
      </Section>
    )
  }

  return (
    <Section title="Multi-factor authentication">
      <p>With MFA, signing in takes your password and a code from an authenticator app.</p>
      {disabled && <div role="status" className="form-success">MFA is off.</div>}
      <ErrorMessage>{error}</ErrorMessage>
      <form onSubmit={enroll} className="form-panel">
        <Field label="Current password" type="password" autoComplete="current-password" required
          value={password} onChange={(e) => setPassword(e.target.value)} />
        <div className="form-row">
          <Button type="submit" disabled={busy || !password}>Begin enrollment</Button>
        </div>
      </form>
      <details>
        <summary style={{ minHeight: 44, cursor: 'pointer', fontSize: 13 }}>MFA is on and I want to turn it off</summary>
        <form onSubmit={disable} className="form-panel">
          <Field label="Authenticator or backup code" autoComplete="one-time-code" required
            value={disableCode} onChange={(e) => setDisableCode(e.target.value)} />
          <div className="form-row">
            <Button type="submit" kind="danger" disabled={busy || !disableCode.trim()}>Turn off MFA</Button>
          </div>
        </form>
      </details>
    </Section>
  )
}
