import { useState, useEffect } from 'react'
import { useNavigate, useSearchParams, Link } from 'react-router-dom'
import { useAuthStore } from '../stores/auth'
import { getInvite, acceptInvite } from '../services/iam-service'
import { Button, ErrorMessage, Field } from '../components/form'
import { MIN_PASSWORD_CHARS, passwordProblem } from '../lib/utils'
import backdropUrl from '../assets/backdrop.png'

export function AcceptInvitePage() {
  const navigate = useNavigate()
  const [searchParams] = useSearchParams()
  const token = searchParams.get('token') ?? ''
  const { setAccessToken } = useAuthStore()

  const [validating, setValidating] = useState(true)
  const [invite, setInvite] = useState<{ email: string; role: string } | null>(null)
  const [invalidReason, setInvalidReason] = useState<string | null>(null)

  const [displayName, setDisplayName] = useState('')
  const [password, setPassword] = useState('')
  const [confirmPassword, setConfirmPassword] = useState('')
  const [submitting, setSubmitting] = useState(false)
  const [error, setError] = useState<string | null>(null)

  useEffect(() => {
    if (!token) {
      setInvalidReason('No invite token found in URL. Check the link in your invitation email.')
      setValidating(false)
      return
    }
    getInvite(token)
      .then(res => {
        if (!res.valid) {
          setInvalidReason(res.reason ?? 'This invite link is invalid or has expired.')
        } else {
          setInvite({ email: res.email, role: res.role })
        }
      })
      .catch(() => {
        setInvalidReason('Could not validate invite link. The server may be unavailable.')
      })
      .finally(() => setValidating(false))
  }, [token])

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!displayName.trim()) { setError('Display name required'); return }
    const problem = passwordProblem(password, confirmPassword)
    if (problem) { setError(problem); return }

    setSubmitting(true)
    setError(null)
    try {
      const res = await acceptInvite(token, { display_name: displayName, password })

      if (res.access_token) setAccessToken(res.access_token)
      navigate('/')
    } catch (e: unknown) {
      setError(e instanceof Error ? e.message : 'Failed to accept invite')
    } finally {
      setSubmitting(false)
    }
  }

  return (
    <div style={{
      minHeight: '100vh',
      position: 'relative',
      color: 'var(--color-text)',
      fontFamily: 'var(--font-mono)',
      display: 'flex',
      alignItems: 'center',
      justifyContent: 'center',
      padding: '24px',
    }}>
      {/* Backdrop */}
      <div style={{
        position: 'fixed',
        inset: 0,
        backgroundImage: `url(${backdropUrl})`,
        backgroundSize: 'cover',
        backgroundPosition: 'center right',
        zIndex: 0,
      }} />
      <div style={{
        position: 'fixed',
        inset: 0,
        background: 'rgba(10, 10, 11, 0.82)',
        zIndex: 1,
      }} />

      {/* Panel */}
      <div style={{
        position: 'relative',
        zIndex: 2,
        width: '100%',
        maxWidth: '480px',
        border: 'var(--border-stark)',
        background: 'rgba(10, 10, 11, 0.92)',
        backdropFilter: 'blur(12px)',
        padding: '32px',
      }}>
        {/* Header row */}
        <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'baseline', marginBottom: '24px' }}>
          <div style={{
            fontFamily: 'var(--font-display)',
            fontSize: '22px',
            color: 'var(--color-primary)',
            letterSpacing: '0.02em',
          }}>
            ACCEPT INVITE<span style={{ animation: 'blink 1s steps(1) infinite' }}>_</span>
          </div>
          <Link
            to="/login"
            style={{ fontSize: '11px', color: '#A0A0A0', textDecoration: 'none', textTransform: 'uppercase', letterSpacing: '0.06em' }}
          >
            ← LOGIN
          </Link>
        </div>

        {validating && (
          <div style={{ color: '#A0A0A0', fontSize: '12px', textTransform: 'uppercase', letterSpacing: '0.06em' }}>
            VALIDATING INVITE LINK...
          </div>
        )}

        {!validating && invalidReason && (
          <div>
            <div style={{ padding: '12px 14px', border: '1px solid var(--color-alert)', color: 'var(--color-alert)', fontSize: '12px', marginBottom: '20px', lineHeight: 1.6 }}>
              {invalidReason}
            </div>
            <p style={{ fontSize: '12px', color: '#A0A0A0', lineHeight: 1.5 }}>
              If you believe this is an error, contact your administrator to resend the invitation.
            </p>
            <Link
              to="/login"
              style={{
                display: 'inline-block',
                marginTop: '16px',
                padding: '8px 16px',
                border: '1px solid var(--color-primary)',
                color: 'var(--color-primary)',
                fontSize: '12px',
                textDecoration: 'none',
                textTransform: 'uppercase',
                letterSpacing: '0.06em',
              }}
            >
              ← BACK TO LOGIN
            </Link>
          </div>
        )}

        {!validating && invite && (
          <form onSubmit={handleSubmit}>
            <p style={{ fontSize: '12px', color: '#A0A0A0', marginBottom: '4px', lineHeight: 1.5 }}>
              You've been invited to join Argus XDR. Set your display name and password to create your account.
            </p>

            <Field label="Email" type="email" value={invite.email} readOnly />
            <Field label="Role" value={invite.role} readOnly />
            <Field label="Display name" value={displayName} onChange={e => setDisplayName(e.target.value)} placeholder="Your name" required autoFocus autoComplete="name" />
            <Field label={`Password (min ${MIN_PASSWORD_CHARS} characters)`} type="password" value={password} onChange={e => setPassword(e.target.value)} required autoComplete="new-password" />
            <Field label="Confirm password" type="password" value={confirmPassword} onChange={e => setConfirmPassword(e.target.value)} required autoComplete="new-password" />
            <ErrorMessage>{error}</ErrorMessage>
            <Button type="submit" disabled={submitting}>{submitting ? 'Creating account...' : 'Create account →'}</Button>
          </form>
        )}
      </div>

      <style>{`@keyframes blink { 0%, 50% { opacity: 1; } 51%, 100% { opacity: 0; } }`}</style>
    </div>
  )
}
