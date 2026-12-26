import { useCallback, useEffect, useState } from 'react'
import { createInvite, deactivateUser, fetchUsers, updateUser, type Role, type User } from '../services/iam-service'
import { useAuthStore } from '../stores/auth'
import { Button, CopyButton, ErrorMessage, Field, LoadingRows, Section, Sections, SelectField } from '../components/form'
import { RolePermissionMatrix } from '../components/iam/RolePermissionMatrix'
import { MfaEnrollment, ActiveSessions, ApiKeys, PasswordChange } from './SettingsPages'

const ROLES = [
  { value: 'admin', label: 'Admin' },
  { value: 'analyst', label: 'Analyst' },
  { value: 'viewer', label: 'Viewer' },
]

/** The IAM console, for administrators. The sections after Roles are about their own account. */
export function UsersPage() {
  return (
    <Sections label="IAM sections" sections={[
      { name: 'Users', content: <Users /> },
      { name: 'Roles', content: <RolePermissionMatrix /> },
      { name: 'MFA', content: <MfaEnrollment /> },
      { name: 'Sessions', content: <ActiveSessions /> },
      { name: 'API keys', content: <ApiKeys /> },
      { name: 'Password', content: <PasswordChange /> },
    ]} />
  )
}

function Users() {
  const me = useAuthStore((s) => s.user?.id)
  const [users, setUsers] = useState<User[] | null>(null)
  const [error, setError] = useState('')
  const [inviting, setInviting] = useState(false)

  const load = useCallback(async (first?: () => Promise<unknown>) => {
    try {
      await first?.()
      setUsers(await fetchUsers())
      setError('')
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to load users')
    }
  }, [])

  useEffect(() => { load() }, [load])

  return (
    <Section title="Users">
      <div className="form-row">
        <Button kind={inviting ? 'plain' : 'primary'} onClick={() => setInviting(!inviting)}>
          {inviting ? 'Cancel' : 'Invite user'}
        </Button>
      </div>
      {inviting && <Invite />}
      <ErrorMessage>{error}</ErrorMessage>
      {!users && !error && <LoadingRows />}
      {users && (
        <table className="data-table">
          <thead>
            <tr><th>Email</th><th>Name</th><th>Role</th><th>Status</th><th>Actions</th></tr>
          </thead>
          <tbody>
            {users.map((u) => (
              <tr key={u.id}>
                <td>{u.email}</td>
                <td>{u.display_name}</td>
                <td>
                  {u.id === me ? `${u.role} (you)` : (
                    <select aria-label={`Role of ${u.email}`} value={u.role}
                      onChange={(e) => load(() => updateUser(u.id, { role: e.target.value as Role }))}>
                      {ROLES.map((r) => <option key={r.value} value={r.value}>{r.label}</option>)}
                    </select>
                  )}
                </td>
                <td>{u.status}</td>
                <td>
                  {u.id !== me && (u.status === 'active'
                    ? <Button kind="danger" onClick={() => load(() => deactivateUser(u.id))}>Deactivate</Button>
                    : <Button onClick={() => load(() => updateUser(u.id, { status: 'active' }))}>Reactivate</Button>)}
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </Section>
  )
}

function Invite() {
  const [email, setEmail] = useState('')
  const [role, setRole] = useState<Role>('analyst')
  const [link, setLink] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError('')
    setLink('')
    try {
      setLink((await createInvite({ email, role })).invite_url)
      setEmail('')
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to create the invite')
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="form-panel">
      <form onSubmit={submit} className="form-row">
        <Field label="Email" type="email" required value={email} onChange={(e) => setEmail(e.target.value)} />
        <SelectField label="Role" value={role} onChange={(r) => setRole(r as Role)} options={ROLES} />
        <Button type="submit" disabled={busy}>Create invite</Button>
      </form>
      <ErrorMessage>{error}</ErrorMessage>
      {link && (
        <>
          <Field label="Invite link" readOnly value={link} onFocus={(e) => e.target.select()}
            help="Argus sends no email: give this link to the person yourself." />
          <div className="form-row"><CopyButton text={link} label="Copy link" /></div>
        </>
      )}
    </div>
  )
}
