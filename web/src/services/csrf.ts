/**
 * The CSRF token, which requests that change something under /api/v1/auth send in a
 * header. It is in memory only. The server compares it with the cookie that came with it.
 */
let csrfToken: string | null = null
let inflight: Promise<string | null> | null = null

/** Gets a token from the server, or null if there is none to be had. */
export function fetchCsrfToken(): Promise<string | null> {
  inflight ??= (async () => {
    try {
      const response = await fetch('/api/v1/auth/csrf-token', { credentials: 'include' })
      csrfToken = response.ok ? ((await response.json()).csrf_token ?? null) : null
      return csrfToken
    } catch {
      return null // the request that needs it then says what is wrong
    } finally {
      inflight = null
    }
  })()
  return inflight
}

export function getCsrfToken(): string | null {
  return csrfToken
}

export function clearCsrfToken(): void {
  csrfToken = null
}
