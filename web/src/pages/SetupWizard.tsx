import { useEffect, useState } from 'react'
import { useNavigate, Link } from 'react-router-dom'
import { useAuthStore } from '../stores/auth'
import { checkSetupStatus, performSetup } from '../services/iam-service'
import { ApiError } from '../services/types'
import { AppIDField, Button, ErrorMessage, Field, NewKey } from '../components/form'
import { MIN_PASSWORD_CHARS, passwordProblem, suggestAppID } from '../lib/utils'
import backdropUrl from '../assets/backdrop.png'

type Step = 'ACCOUNT' | 'ORG' | 'TOKEN' | 'DONE'
const STEPS: Step[] = ['ACCOUNT', 'ORG', 'TOKEN', 'DONE']

export function SetupWizard() {
  const navigate = useNavigate()
  const { setAccessToken, is_authenticated } = useAuthStore()

  const [step, setStep] = useState<Step>('ACCOUNT')
  const [error, setError] = useState<string | null>(null)
  const [loading, setLoading] = useState(false)

  // ACCOUNT step fields
  const [setupCode, setSetupCode] = useState('')
  const [email, setEmail] = useState('')
  const [displayName, setDisplayName] = useState('')
  const [password, setPassword] = useState('')
  const [confirmPassword, setConfirmPassword] = useState('')

  // ORG step fields
  const [instanceName, setInstanceName] = useState('')
  const [appName, setAppName] = useState('')
  const [typedAppID, setTypedAppID] = useState<string | null>(null)
  const appID = typedAppID ?? suggestAppID(appName)

  // TOKEN step data
  const [apiKey, setApiKey] = useState<string | null>(null)

  useEffect(() => {
    checkSetupStatus()
      .then(({ needs_setup }) => { if (!needs_setup) navigate('/login', { replace: true }) })
      .catch(() => {}) // the server says so again when the form is sent
  }, [navigate])

  const validateAccount = (): string | null => {
    if (!setupCode.trim()) return 'Setup code required'
    if (!email || !/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email)) return 'Valid email required'
    if (!displayName.trim()) return 'Display name required'
    return passwordProblem(password, confirmPassword)
  }

  const handleAccountNext = (e: React.FormEvent) => {
    e.preventDefault()
    const err = validateAccount()
    if (err) { setError(err); return }
    setError(null)
    setStep('ORG')
  }

  const handleOrgSubmit = async (e: React.FormEvent) => {
    e.preventDefault()
    if (!instanceName.trim()) { setError('Instance name required'); return }
    if (!appName.trim()) { setError('App name required'); return }

    setLoading(true)
    setError(null)
    try {
      const res = await performSetup({
        setup_code: setupCode.trim(),
        email,
        password,
        display_name: displayName,
        instance_name: instanceName,
        app_name: appName,
        app_id: appID,
      })
      setApiKey(res.api_key)
      setStep('TOKEN')
      if (res.access_token) setAccessToken(res.access_token)
    } catch (e: unknown) {
      if (e instanceof ApiError && e.status === 409) { // there is an administrator already
        navigate('/login', { replace: true })
        return
      }
      setError(e instanceof Error ? e.message : 'Setup failed')
      if (e instanceof ApiError && e.status === 403) setStep('ACCOUNT') // to the setup code
    } finally {
      setLoading(false)
    }
  }

  return (
    <div style={{
      minHeight: '100vh',
      position: 'relative',
      display: 'flex',
      alignItems: 'center',
      justifyContent: 'center',
      color: 'var(--color-text)',
      fontFamily: 'var(--font-mono)',
      padding: '24px',
    }}>
      {/* Backdrop image */}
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

      {/* Wizard panel */}
      <div style={{
        position: 'relative',
        zIndex: 2,
        width: '100%',
        maxWidth: '820px',
        display: 'grid',
        gridTemplateColumns: '220px 1fr',
        border: 'var(--border-stark)',
        background: 'rgba(10, 10, 11, 0.92)',
        backdropFilter: 'blur(12px)',
        minHeight: '480px',
      }}>
        {/* Left: progress tracker */}
        <aside style={{
          borderRight: 'var(--border-stark)',
          padding: '28px 20px',
          display: 'flex',
          flexDirection: 'column',
        }}>
          <div style={{
            fontFamily: 'var(--font-display)',
            fontSize: '15px',
            color: 'var(--color-primary)',
            textTransform: 'uppercase',
            marginBottom: '28px',
            letterSpacing: '0.04em',
          }}>
            ARGUS_XDR<span style={{ animation: 'blink 1s steps(1) infinite' }}>_</span>
          </div>

          {STEPS.map((s, i) => {
            const stepIdx = STEPS.indexOf(step)
            const isDone = stepIdx > i
            const isActive = s === step
            return (
              <div key={s} style={{
                padding: '9px 0',
                paddingLeft: '10px',
                fontSize: '11px',
                textTransform: 'uppercase',
                letterSpacing: '0.06em',
                color: isActive ? 'var(--color-primary)' : isDone ? 'var(--color-text)' : '#A0A0A0',
                borderLeft: isActive ? '2px solid var(--color-primary)' : '2px solid transparent',
                marginBottom: '2px',
              }}>
                {isDone ? '✓' : String(i + 1).padStart(2, '0')} · {s}
              </div>
            )
          })}

          {/* Back to login link */}
          <div style={{ marginTop: 'auto', paddingTop: '24px', borderTop: 'var(--border-stark)' }}>
            <Link
              to="/login"
              style={{ fontSize: '11px', color: '#A0A0A0', textDecoration: 'none', textTransform: 'uppercase', letterSpacing: '0.06em' }}
            >
              ← BACK TO LOGIN
            </Link>
          </div>
        </aside>

        {/* Right: active step */}
        <main style={{ padding: '28px 28px' }}>
          {step === 'ACCOUNT' && (
            <form onSubmit={handleAccountNext}>
              <h2 style={{ fontFamily: 'var(--font-display)', fontSize: '17px', color: 'var(--color-primary)', textTransform: 'uppercase', marginBottom: '20px', marginTop: 0, letterSpacing: '0.04em' }}>
                01 · ADMIN ACCOUNT
              </h2>
              <p style={{ fontSize: '12px', color: '#A0A0A0', marginBottom: '16px', lineHeight: 1.5 }}>
                Create the first administrator account. This will be the owner of this Argus instance.
              </p>
              <Field label="Setup code" value={setupCode} onChange={e => setSetupCode(e.target.value)} required
                autoComplete="off" autoCapitalize="none" spellCheck={false} autoFocus
                help={<>
                  It is in the log of the server, as <code>setup_code</code>. The server makes a new one each
                  time it starts, so take the last. With Docker: <code>docker compose logs argus-server | grep setup_code</code>
                </>} />
              <Field label="Email" type="email" value={email} onChange={e => setEmail(e.target.value)} placeholder="admin@example.com" required autoComplete="email" />
              <Field label="Display name" value={displayName} onChange={e => setDisplayName(e.target.value)} placeholder="Your name" required autoComplete="name" />
              <Field label={`Password (min ${MIN_PASSWORD_CHARS} characters)`} type="password" value={password} onChange={e => setPassword(e.target.value)} required autoComplete="new-password" />
              <Field label="Confirm password" type="password" value={confirmPassword} onChange={e => setConfirmPassword(e.target.value)} required autoComplete="new-password" />
              <ErrorMessage>{error}</ErrorMessage>
              <Button type="submit">Next →</Button>
            </form>
          )}

          {step === 'ORG' && (
            <form onSubmit={handleOrgSubmit}>
              <h2 style={{ fontFamily: 'var(--font-display)', fontSize: '17px', color: 'var(--color-primary)', textTransform: 'uppercase', marginBottom: '20px', marginTop: 0, letterSpacing: '0.04em' }}>
                02 · ORGANIZATION
              </h2>
              <p style={{ fontSize: '12px', color: '#A0A0A0', marginBottom: '16px', lineHeight: 1.5 }}>
                Name your Argus instance and the first application you want to monitor.
              </p>
              <Field label="Instance name" value={instanceName} onChange={e => setInstanceName(e.target.value)} placeholder="acme-argus" required autoFocus />
              <Field label="App name" value={appName} onChange={e => setAppName(e.target.value)} placeholder="My LLM app" required
                help="It gets an API key to send signals with." />
              <AppIDField value={appID} onChange={setTypedAppID} />
              <ErrorMessage>{error}</ErrorMessage>
              <div className="form-row">
                <Button kind="plain" onClick={() => { setError(null); setStep('ACCOUNT') }}>← Back</Button>
                <Button type="submit" disabled={loading}>{loading ? 'Creating...' : 'Create instance'}</Button>
              </div>
            </form>
          )}

          {step === 'TOKEN' && apiKey && (
            <div>
              <h2 style={{ fontFamily: 'var(--font-display)', fontSize: '17px', color: 'var(--color-primary)', textTransform: 'uppercase', marginBottom: '16px', marginTop: 0, letterSpacing: '0.04em' }}>
                03 · SAVE YOUR API KEY
              </h2>
              <NewKey apiKey={apiKey}>
                <Button kind="plain" onClick={() => setStep('DONE')}>I have saved it →</Button>
              </NewKey>
            </div>
          )}

          {step === 'DONE' && (
            <div>
              <h2 style={{ fontFamily: 'var(--font-display)', fontSize: '17px', color: 'var(--color-primary)', textTransform: 'uppercase', marginBottom: '20px', marginTop: 0, letterSpacing: '0.04em' }}>
                04 · SETUP COMPLETE
              </h2>
              <p style={{ fontSize: '13px', color: 'var(--color-text)', lineHeight: 1.7, marginBottom: '8px' }}>
                Your Argus instance is ready. {is_authenticated ? 'You are signed in as its administrator.' : 'Sign in with your new account.'}
              </p>
              <p style={{ fontSize: '12px', color: '#A0A0A0', lineHeight: 1.6, marginBottom: '24px' }}>
                Use the API key to configure your SDK. Invite your team from the <strong style={{ color: 'var(--color-text)' }}>IAM</strong> page in the dashboard.
              </p>
              <Button onClick={() => navigate('/')}>{is_authenticated ? 'Go to dashboard →' : 'Go to login →'}</Button>
            </div>
          )}
        </main>
      </div>

      <style>{`@keyframes blink { 0%, 50% { opacity: 1; } 51%, 100% { opacity: 0; } }`}</style>
    </div>
  )
}
