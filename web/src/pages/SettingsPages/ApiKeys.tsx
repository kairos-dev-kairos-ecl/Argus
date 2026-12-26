import { useCallback, useEffect, useState } from 'react'
import {
  createApiKey, fetchApiKeys, fetchApps, revokeApiKey, type APIKey, type App, type Scope,
} from '../../services/iam-service'
import { Button, ErrorMessage, Field, LoadingRows, NewKey, Section, SelectField } from '../../components/form'
import { formatTime } from '../../lib/utils'
import { useAuthStore } from '../../stores/auth'

const SCOPES: { value: Scope; label: string }[] = [
  { value: 'signals:write', label: 'Send signals' },
  { value: 'signals:read', label: 'Read signals' },
]

/** The API keys of the signed-in user. Each is for one app. */
export function ApiKeys() {
  const canCreate = useAuthStore((s) => s.hasPermission('api_keys:create'))
  const [keys, setKeys] = useState<APIKey[] | null>(null)
  const [error, setError] = useState('')
  const [newKey, setNewKey] = useState<{ id: string; key: string } | null>(null)

  const load = useCallback(async (first?: () => Promise<unknown>) => {
    try {
      await first?.()
      setKeys((await fetchApiKeys()).filter((k) => !k.revoked_at))
      setError('')
      return true
    } catch (e) {
      setError(e instanceof Error ? e.message : 'Failed to load API keys')
      return false
    }
  }, [])

  useEffect(() => { load() }, [load])

  const revoke = (id: string) => load(async () => {
    await revokeApiKey(id)
    if (newKey?.id === id) setNewKey(null)
  })

  return (
    <Section title="API keys">
      {canCreate && (
        <CreateKey onCreate={(body) => load(async () => setNewKey(await createApiKey(body)))} />
      )}
      {newKey && (
        <NewKey apiKey={newKey.key}>
          <Button kind="plain" onClick={() => setNewKey(null)}>Done</Button>
        </NewKey>
      )}
      <ErrorMessage>{error}</ErrorMessage>
      {!keys && !error && <LoadingRows />}
      {keys?.length === 0 && <p>No active API keys.</p>}
      {keys && keys.length > 0 && (
        <table className="data-table">
          <thead>
            <tr><th>Name</th><th>App ID</th><th>Key</th><th>May</th><th>Created</th><th>Last used</th><th>Actions</th></tr>
          </thead>
          <tbody>
            {keys.map((k) => (
              <tr key={k.id}>
                <td>{k.name}</td>
                <td>{k.app_id}</td>
                <td>{k.prefix}…</td>
                <td>{k.scopes.map((s) => SCOPES.find((known) => known.value === s)?.label ?? s).join(', ')}</td>
                <td>{formatTime(k.created_at)}</td>
                <td>{formatTime(k.last_used_at)}</td>
                <td><Button kind="danger" onClick={() => revoke(k.id)}>Revoke</Button></td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </Section>
  )
}

function CreateKey({ onCreate }: {
  onCreate: (body: { name: string; app_id: string; scopes: Scope[] }) => Promise<boolean>
}) {
  const canListApps = useAuthStore((s) => s.hasPermission('apps:manage'))
  const [apps, setApps] = useState<App[] | null>(null)
  const [name, setName] = useState('')
  const [appID, setAppID] = useState('')
  const [scopes, setScopes] = useState<Scope[]>(['signals:write'])
  const [busy, setBusy] = useState(false)

  useEffect(() => {
    if (!canListApps) return
    // Without the list, the ID can still be typed
    fetchApps().then((list) => {
      setApps(list)
      setAppID((id) => id || (list[0]?.app_id ?? ''))
    }).catch(() => {})
  }, [canListApps])

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setBusy(true)
    if (await onCreate({ name: name.trim(), app_id: appID.trim(), scopes })) setName('')
    setBusy(false)
  }

  return (
    <form onSubmit={submit} className="form-panel">
      <div className="form-row">
        <Field label="Key name" value={name} onChange={(e) => setName(e.target.value)} required />
        {apps?.length ? (
          <SelectField label="App" value={appID} onChange={setAppID} options={apps.map((a) => ({
            value: a.app_id, label: a.name === a.app_id ? a.name : `${a.name} (${a.app_id})`,
          }))} />
        ) : (
          <Field label="App ID" value={appID} onChange={(e) => setAppID(e.target.value)} required
            placeholder="my-app" autoCapitalize="none" spellCheck={false} />
        )}
      </div>
      {!canListApps && <p className="form-help">An administrator can tell you the IDs of the apps.</p>}
      <div className="form-row">
        {SCOPES.map(({ value, label }) => (
          <label key={value} className="form-check">
            <input type="checkbox" checked={scopes.includes(value)} onChange={(e) =>
              setScopes(SCOPES.map((s) => s.value).filter((s) => (s === value ? e.target.checked : scopes.includes(s))))} />
            {label}
          </label>
        ))}
        <Button type="submit" disabled={busy || !name.trim() || !appID.trim() || !scopes.length}>Create</Button>
      </div>
    </form>
  )
}
