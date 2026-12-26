import { type ClassValue, clsx } from 'clsx'
import { twMerge } from 'tailwind-merge'

/**
 * Utility to merge Tailwind class names safely.
 * Resolves conflicting classes (e.g., p-4 + p-2 → p-2).
 */
export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs))
}

/**
 * Text for a place that takes HTML. ECharts puts what a tooltip formatter returns into
 * the page as HTML, and most data in charts comes from the monitored apps. Everywhere
 * else React does this.
 */
export function escapeHtml(value: unknown): string {
  return String(value).replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`)
}

/** An app ID made from a name. The server allows a-z, 0-9 and hyphens, up to 63. */
export function suggestAppID(name: string): string {
  return name
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, '-')
    .replace(/^-/, '')
    .slice(0, 63)
    .replace(/-$/, '')
}

export const MIN_PASSWORD_CHARS = 15

/** What the server would say about a new password, or null. It also checks for data breaches. */
export function passwordProblem(password: string, confirmation: string): string | null {
  if ([...password].length < MIN_PASSWORD_CHARS) {
    return `Password must have at least ${MIN_PASSWORD_CHARS} characters`
  }
  if (new TextEncoder().encode(password).length > 72) {
    return 'Password is too long: it can have 72 plain letters, but fewer accented letters or emoji'
  }
  return password === confirmation ? null : 'Passwords do not match'
}

/** A time from the server, to the minute and in UTC like all times in Argus. */
export function formatTime(time: string | null): string {
  const date = new Date(time ?? '')
  return Number.isNaN(date.getTime()) ? '—' : `${date.toISOString().slice(0, 16).replace('T', ' ')} UTC`
}
