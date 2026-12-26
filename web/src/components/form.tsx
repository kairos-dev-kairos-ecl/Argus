/** Fields, buttons and messages for the pages about accounts, apps and keys. */
import { useId, useState, type ButtonHTMLAttributes, type InputHTMLAttributes, type ReactNode } from 'react'
import './form.css'

interface FieldProps extends InputHTMLAttributes<HTMLInputElement> {
  label: string
  help?: ReactNode
}

export function Field({ label, help, ...input }: FieldProps) {
  const id = useId()
  return (
    <div className="form-field">
      <label htmlFor={id}>{label}</label>
      <input id={id} aria-describedby={help ? `${id}-help` : undefined} {...input} />
      {help && <span id={`${id}-help`} className="form-help">{help}</span>}
    </div>
  )
}

/** The ID that the signals of an app carry. */
export function AppIDField({ value, onChange }: { value: string; onChange: (id: string) => void }) {
  return (
    <Field label="App ID" value={value} onChange={(e) => onChange(e.target.value)} required
      pattern="[a-z0-9][a-z0-9\-]{1,62}" title="2 to 63 characters: a-z, 0-9 and hyphens, not beginning with a hyphen"
      autoCapitalize="none" spellCheck={false}
      help="Each signal of the app has it as its app_id. It cannot be changed later." />
  )
}

interface SelectFieldProps {
  label: string
  value: string
  onChange: (value: string) => void
  options: { value: string; label: string }[]
}

export function SelectField({ label, value, onChange, options }: SelectFieldProps) {
  const id = useId()
  return (
    <div className="form-field">
      <label htmlFor={id}>{label}</label>
      <select id={id} value={value} onChange={(e) => onChange(e.target.value)}>
        {options.map((o) => <option key={o.value} value={o.value}>{o.label}</option>)}
      </select>
    </div>
  )
}

interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  kind?: 'primary' | 'plain' | 'danger'
}

export function Button({ kind = 'primary', type = 'button', ...button }: ButtonProps) {
  return <button type={type} className={`form-button form-button-${kind}`} {...button} />
}

export function ErrorMessage({ children }: { children: ReactNode }) {
  return children ? <div role="alert" className="form-error">{children}</div> : null
}

export function CopyButton({ text, label = 'Copy' }: { text: string; label?: string }) {
  const [state, setState] = useState<'' | 'Copied' | 'Select it to copy'>('')
  const copy = async () => {
    try {
      await navigator.clipboard.writeText(text)
      setState('Copied')
    } catch {
      setState('Select it to copy') // there is no clipboard without HTTPS
    }
    setTimeout(() => setState(''), 2000)
  }
  return <Button onClick={copy}>{state || label}</Button>
}

/** An API key, which the server shows only once. */
export function NewKey({ apiKey, children }: { apiKey: string; children?: ReactNode }) {
  return (
    <div className="form-panel">
      <p className="form-warning">This key is shown once. Copy it now: it cannot be retrieved later.</p>
      <pre data-testid="new-key" className="form-secret">{apiKey}</pre>
      <div className="form-row">
        <CopyButton text={apiKey} label="Copy key" />
        {children}
      </div>
    </div>
  )
}

/** A page with a list of sections at the left. */
export function Sections({ label, sections }: { label: string; sections: { name: string; content: ReactNode }[] }) {
  const [current, setCurrent] = useState(sections[0].name)
  return (
    <div className="sections">
      <nav aria-label={label}>
        {sections.map(({ name }) => (
          <button key={name} type="button" aria-current={name === current} onClick={() => setCurrent(name)}>
            {name}
          </button>
        ))}
      </nav>
      <div className="sections-content">{sections.find((s) => s.name === current)?.content}</div>
    </div>
  )
}

export function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="section">
      <h2>{title}</h2>
      {children}
    </section>
  )
}

/** Rows that stand where a table will be. */
export function LoadingRows() {
  return (
    <div role="status" aria-label="Loading">
      {[0, 1, 2].map((i) => <div key={i} className="form-skeleton animate-pulse" />)}
    </div>
  )
}
