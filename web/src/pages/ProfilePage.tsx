import { Section, Sections } from '../components/form'
import { useAuthStore } from '../stores/auth'
import { ActiveSessions, ApiKeys, MfaEnrollment, PasswordChange } from './SettingsPages'

/** What each user, of any role, can see and change of their own account. */
export function ProfilePage() {
  return (
    <Sections label="Profile sections" sections={[
      { name: 'Account', content: <Account /> },
      { name: 'MFA', content: <MfaEnrollment /> },
      { name: 'Sessions', content: <ActiveSessions /> },
      { name: 'API keys', content: <ApiKeys /> },
      { name: 'Password', content: <PasswordChange /> },
    ]} />
  )
}

function Account() {
  const user = useAuthStore((s) => s.user)
  if (!user) return null
  return (
    <Section title="Account">
      <dl style={{ display: 'grid', gridTemplateColumns: '160px 1fr', gap: 16, margin: 0 }}>
        <dt className="form-label">Name</dt><dd style={{ margin: 0 }}>{user.display_name}</dd>
        <dt className="form-label">Email</dt><dd style={{ margin: 0 }}>{user.email}</dd>
        <dt className="form-label">Role</dt><dd style={{ margin: 0 }}>{user.role}</dd>
      </dl>
    </Section>
  )
}
