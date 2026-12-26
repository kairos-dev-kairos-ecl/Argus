import { useState, useEffect } from 'react';
import { useNavigate, Link } from 'react-router-dom';
import { useAuthStore } from '../stores/auth';
import { fetchCsrfToken } from '../services/csrf';
import { scrambleText } from '../lib/text-scramble';
import { checkSetupStatus } from '../services/iam-service';
import { ApiError } from '../services/types';
import { Button, ErrorMessage, Field } from '../components/form';
import backdropUrl from '../assets/backdrop.png';

/**
 * LoginPage — brutalist terminal-style authentication panel.
 *
 * Navigation flow:
 *   - On mount: checks /api/v1/setup/status. If needs_setup → shows "FIRST RUN" banner + setup link.
 *   - Bottom links: "First time setup →" (shown when needs_setup) | "Have an invite? →"
 *   - MFA challenge shown after successful credential submission.
 *   - 429 responses show a Retry-After countdown.
 */
export function LoginPage() {
  const navigate = useNavigate();
  const { login, completeMfa, cancelMfa, mfaPending, loading, error } = useAuthStore();
  const [email, setEmail] = useState('');
  const [password, setPassword] = useState('');
  const [code, setCode] = useState('');
  const [useBackup, setUseBackup] = useState(false);
  const [headline, setHeadline] = useState('ARGUS XDR');
  const [retryAfter, setRetryAfter] = useState<number | null>(null);
  const [needsSetup, setNeedsSetup] = useState(false);
  const [inviteToken, setInviteToken] = useState('');
  const [showInviteInput, setShowInviteInput] = useState(false);

  // On mount: check if instance needs first-run setup
  useEffect(() => {
    checkSetupStatus()
      .then(({ needs_setup }) => {
        if (needs_setup) {
          setNeedsSetup(true);
          // Auto-redirect only on first check — makes the flow obvious
          navigate('/setup', { replace: true });
        }
      })
      .catch(() => {}); // fail silently — don't block login if endpoint errors
  }, [navigate]);

  // Pre-fetch CSRF token so it is ready when the form is submitted
  useEffect(() => { fetchCsrfToken().catch(() => {}); }, []);

  // Scramble headline while loading
  useEffect(() => {
    if (loading) {
      const cancel = scrambleText('AUTHENTICATING…', setHeadline);
      return cancel;
    } else {
      setHeadline(mfaPending ? 'MFA CHALLENGE' : 'ARGUS XDR');
    }
  }, [loading, mfaPending]);

  // Countdown timer for rate-limit feedback
  useEffect(() => {
    if (retryAfter === null || retryAfter <= 0) return;
    const id = setInterval(() => setRetryAfter(s => (s ?? 1) - 1), 1000);
    return () => clearInterval(id);
  }, [retryAfter]);

  const blocked = (retryAfter ?? 0) > 0;
  const blockedText = `Rate limited: retry in ${retryAfter} s`;

  /** The store has the message of each error, so only a wait is left to do here. */
  const attempt = async (act: () => Promise<void>) => {
    try {
      await act();
      if (useAuthStore.getState().is_authenticated) navigate('/');
    } catch (err) {
      const seconds = err instanceof ApiError && (err.details as { retry_after_seconds?: number } | null)?.retry_after_seconds;
      if (seconds) setRetryAfter(seconds);
    }
  };

  const submitCreds = (e: React.FormEvent) => {
    e.preventDefault();
    setCode('');
    setUseBackup(false);
    attempt(() => login(email, password));
  };

  const submitMfa = (e: React.FormEvent) => {
    e.preventDefault();
    attempt(() => completeMfa(useBackup ? code.trim().toUpperCase() : code));
  };

  const backToPassword = () => {
    cancelMfa();
    setPassword('');
  };

  const goToInvite = () => {
    const t = inviteToken.trim();
    if (t) navigate(`/accept-invite?token=${encodeURIComponent(t)}`);
  };

  const inputStyle: React.CSSProperties = {
    background: 'var(--color-background)',
    border: 'var(--border-stark)',
    color: 'var(--color-text)',
    fontFamily: 'var(--font-mono)',
    padding: '8px 12px',
    width: '100%',
    boxSizing: 'border-box',
    outline: 'none',
    fontSize: '13px',
  };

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
      {/* Backdrop image with dark overlay */}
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
        maxWidth: '440px',
        border: 'var(--border-stark)',
        background: 'rgba(10, 10, 11, 0.92)',
        backdropFilter: 'blur(12px)',
        padding: '36px 32px 28px',
      }}>
        {/* First-run banner */}
        {needsSetup && (
          <div style={{
            marginBottom: '20px',
            padding: '8px 12px',
            border: '1px solid var(--color-primary)',
            background: 'rgba(0,200,150,0.06)',
            fontSize: '11px',
            color: 'var(--color-primary)',
            textTransform: 'uppercase',
            letterSpacing: '0.06em',
          }}>
            FIRST RUN DETECTED —{' '}
            <Link to="/setup" style={{ color: 'var(--color-primary)', textDecoration: 'underline' }}>
              SET UP YOUR INSTANCE →
            </Link>
          </div>
        )}

        {/* Headline */}
        <div style={{
          fontFamily: 'var(--font-display)',
          fontSize: '28px',
          color: 'var(--color-primary)',
          marginBottom: '28px',
          letterSpacing: '0.02em',
        }}>
          {headline}<span className="animate-pulse">_</span>
        </div>

        {/* Credential form */}
        {!mfaPending ? (
          <form onSubmit={submitCreds}>
            <Field label="Email" type="email" value={email} onChange={e => setEmail(e.target.value)} required autoComplete="email" />
            <Field label="Password" type="password" value={password} onChange={e => setPassword(e.target.value)} required autoComplete="current-password" />
            <Button type="submit" disabled={loading || blocked} style={{ width: '100%' }}>
              {blocked ? blockedText : 'Authenticate'}
            </Button>
          </form>
        ) : (
          <form onSubmit={submitMfa}>
            {useBackup ? (
              <Field key="backup" label="Backup code" value={code} onChange={e => setCode(e.target.value)}
                required autoFocus autoComplete="off" autoCapitalize="characters" spellCheck={false} />
            ) : (
              <Field key="totp" label="6-digit authenticator code" value={code} onChange={e => setCode(e.target.value.replace(/\D/g, ''))}
                inputMode="numeric" pattern="[0-9]{6}" maxLength={6} required autoFocus autoComplete="one-time-code" />
            )}
            <Button type="submit" disabled={loading || blocked || !code.trim()} style={{ width: '100%' }}>
              {blocked ? blockedText : 'Verify'}
            </Button>
            <div className="form-row" style={{ marginTop: 16 }}>
              <Button kind="plain" onClick={() => { setUseBackup(!useBackup); setCode(''); }}>
                {useBackup ? 'Use the authenticator' : 'Use a backup code'}
              </Button>
              <Button kind="plain" onClick={backToPassword}>Back</Button>
            </div>
          </form>
        )}

        <div style={{ marginTop: 16 }}><ErrorMessage>{error}</ErrorMessage></div>

        {/* ── Navigation footer ── */}
        <div style={{
          marginTop: '28px',
          paddingTop: '20px',
          borderTop: 'var(--border-stark)',
          display: 'flex',
          flexDirection: 'column',
          gap: '12px',
        }}>
          {/* Invite code entry */}
          {showInviteInput ? (
            <div style={{ display: 'flex', flexDirection: 'column', gap: '6px' }}>
              <label style={{ fontSize: '11px', textTransform: 'uppercase', color: '#A0A0A0', letterSpacing: '0.06em' }}>
                PASTE INVITE TOKEN
              </label>
              <div style={{ display: 'flex', gap: '8px' }}>
                <input
                  type="text"
                  value={inviteToken}
                  onChange={e => setInviteToken(e.target.value)}
                  placeholder="argus-inv-..."
                  style={{ ...inputStyle, flexGrow: 1 }}
                  autoFocus
                />
                <button
                  onClick={goToInvite}
                  disabled={!inviteToken.trim()}
                  style={{
                    padding: '8px 14px',
                    border: '1px solid var(--color-primary)',
                    color: 'var(--color-primary)',
                    background: 'transparent',
                    fontFamily: 'var(--font-mono)',
                    fontSize: '11px',
                    cursor: inviteToken.trim() ? 'pointer' : 'not-allowed',
                    opacity: inviteToken.trim() ? 1 : 0.4,
                    textTransform: 'uppercase',
                    whiteSpace: 'nowrap',
                  }}
                >
                  GO →
                </button>
              </div>
              <button
                onClick={() => { setShowInviteInput(false); setInviteToken(''); }}
                style={{ background: 'none', border: 'none', color: '#A0A0A0', fontSize: '11px', cursor: 'pointer', textAlign: 'left', padding: 0, fontFamily: 'var(--font-mono)' }}
              >
                ← CANCEL
              </button>
            </div>
          ) : (
            <div style={{ display: 'flex', justifyContent: 'space-between', alignItems: 'center' }}>
              <button
                onClick={() => setShowInviteInput(true)}
                style={{ background: 'none', border: 'none', color: '#A0A0A0', fontSize: '11px', cursor: 'pointer', fontFamily: 'var(--font-mono)', textTransform: 'uppercase', letterSpacing: '0.06em', padding: 0 }}
              >
                HAVE AN INVITE →
              </button>
            </div>
          )}
        </div>
      </div>

      <style>{`@keyframes blink { 0%, 50% { opacity: 1; } 51%, 100% { opacity: 0; } }`}</style>
    </div>
  );
}
