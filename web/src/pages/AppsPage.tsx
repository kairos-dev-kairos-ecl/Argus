import { useState } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import { createApp, fetchAppKeys, fetchApps, rotateAppKey, type App, type AppKey } from '../services/iam-service'
import { AppIDField, Button, ErrorMessage, Field, LoadingRows, NewKey, Section } from '../components/form'
import { formatTime, suggestAppID } from '../lib/utils'

/** The monitored apps and their API keys, for administrators. */
export default function AppsPage() {
  const apps = useQuery({ queryKey: ['apps'], queryFn: fetchApps })
  const [creating, setCreating] = useState(false)
  const [selected, setSelected] = useState<App | null>(null)

  return (
    <Section title="Apps">
      <p>Each app sends its signals with an API key of its own.</p>
      {creating
        ? <CreateApp onClose={() => setCreating(false)} />
        : <div className="form-row"><Button onClick={() => setCreating(true)}>New app</Button></div>}
      <ErrorMessage>{apps.error?.message}</ErrorMessage>
      {apps.isPending && <LoadingRows />}
      {apps.data?.length === 0 && <p>There are no apps yet.</p>}
      {apps.data && apps.data.length > 0 && (
        <table className="data-table">
          <thead>
            <tr><th>Name</th><th>App ID</th><th>Description</th><th>Created</th><th>Actions</th></tr>
          </thead>
          <tbody>
            {apps.data.map((app) => (
              <tr key={app.id}>
                <td>{app.name}</td>
                <td>{app.app_id}</td>
                <td>{app.description || '—'}</td>
                <td>{formatTime(app.created_at)}</td>
                <td>
                  <Button kind="plain" aria-expanded={selected?.id === app.id}
                    onClick={() => setSelected(selected?.id === app.id ? null : app)}>
                    Keys
                  </Button>
                </td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {selected && <AppKeys key={selected.id} app={selected} />}
    </Section>
  )
}

function CreateApp({ onClose }: { onClose: () => void }) {
  const queries = useQueryClient()
  const [name, setName] = useState('')
  const [typedID, setTypedID] = useState<string | null>(null)
  const [description, setDescription] = useState('')
  const [apiKey, setApiKey] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const appID = typedID ?? suggestAppID(name)

  const submit = async (e: React.FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError('')
    try {
      setApiKey((await createApp({ name: name.trim(), app_id: appID, description: description.trim() })).api_key)
      queries.invalidateQueries({ queryKey: ['apps'] })
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to create the app')
    } finally {
      setBusy(false)
    }
  }

  if (apiKey) {
    return <NewKey apiKey={apiKey}><Button kind="plain" onClick={onClose}>Done</Button></NewKey>
  }
  return (
    <form onSubmit={submit} className="form-panel">
      <Field label="Name" value={name} onChange={(e) => setName(e.target.value)} required autoFocus />
      <AppIDField value={appID} onChange={setTypedID} />
      <Field label="Description" value={description} onChange={(e) => setDescription(e.target.value)} />
      <ErrorMessage>{error}</ErrorMessage>
      <div className="form-row">
        <Button type="submit" disabled={busy || !name.trim()}>Create</Button>
        <Button kind="plain" onClick={onClose}>Cancel</Button>
      </div>
    </form>
  )
}

function AppKeys({ app }: { app: App }) {
  const queries = useQueryClient()
  const queryKey = ['app-keys', app.id]
  const keys = useQuery({ queryKey, queryFn: () => fetchAppKeys(app.id) })
  const [replacing, setReplacing] = useState<AppKey | null>(null)
  const [apiKey, setApiKey] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)

  const rotate = async () => {
    if (!replacing) return
    setBusy(true)
    setError('')
    try {
      setApiKey((await rotateAppKey(app.id, replacing.id)).api_key)
      setReplacing(null)
      queries.invalidateQueries({ queryKey })
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to replace the key')
    } finally {
      setBusy(false)
    }
  }

  const active = keys.data?.filter((k) => k.active) ?? []
  return (
    <div style={{ marginTop: 24 }}>
      <h3 style={{ marginBottom: 16, fontSize: 16 }}>Keys of {app.name}</h3>
      {apiKey && <NewKey apiKey={apiKey}><Button kind="plain" onClick={() => setApiKey('')}>Done</Button></NewKey>}
      {replacing && (
        <div className="form-panel">
          <p className="form-warning">
            {replacing.name} stops working at once. The app cannot send signals until it has the new key.
          </p>
          <div className="form-row">
            <Button kind="danger" disabled={busy} onClick={rotate}>Replace key</Button>
            <Button kind="plain" onClick={() => setReplacing(null)}>Cancel</Button>
          </div>
        </div>
      )}
      <ErrorMessage>{error || keys.error?.message}</ErrorMessage>
      {keys.isPending && <LoadingRows />}
      {keys.data && active.length === 0 && <p className="form-help">No active keys. Create one under Profile, API keys.</p>}
      {active.length > 0 && (
        <table className="data-table">
          <thead><tr><th>Name</th><th>Key</th><th>Created</th><th>Last used</th><th>Actions</th></tr></thead>
          <tbody>
            {active.map((k) => (
              <tr key={k.id}>
                <td>{k.name}</td>
                <td>{k.prefix}…</td>
                <td>{formatTime(k.created_at)}</td>
                <td>{formatTime(k.last_used_at)}</td>
                <td><Button kind="danger" onClick={() => setReplacing(k)}>Rotate</Button></td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </div>
  )
}
