/**
 * What every request to the server has in common: the access token, the CSRF token
 * for /api/v1/auth, one refresh when the access token has expired, and errors as
 * ApiError with what the server said.
 *
 * URLs are relative: the server, or Vite when developing, has the dashboard on the
 * same origin.
 */
import { useAuthStore } from '../stores/auth'
import { clearCsrfToken, fetchCsrfToken, getCsrfToken } from './csrf'
import { ApiError } from './types'

export interface RequestOptions {
  method?: 'GET' | 'POST' | 'PUT' | 'PATCH' | 'DELETE'
  /** Sent as JSON */
  body?: unknown
  /** For what anybody may ask, such as a login: a 401 then has nothing to do with the session */
  isPublic?: boolean
}

const REFRESH = '/api/v1/auth/refresh'

const statusMessages: Record<number, string> = {
  401: 'You are not signed in',
  403: 'You may not do this',
  404: 'Not found',
  429: 'Too many requests',
  503: 'The server is unavailable',
}

/** The error in an answer that is not a success. */
export function apiError(status: number, body: unknown, retryAfter?: string | null): ApiError {
  const data = body !== null && typeof body === 'object' ? (body as Record<string, unknown>) : {}
  const seconds = Number(retryAfter ?? data.retry_after)
  const details = seconds > 0 ? { ...data, retry_after_seconds: Math.ceil(seconds) } : data
  const said = typeof data.error === 'string' && data.error !== '' ? data.error : null
  return new ApiError(status, details, said ?? statusMessages[status] ?? `The server answered with status ${status}`)
}

/** Says whether the server has ended the session, unlike when it could not tell. */
export function isSessionOver(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 401 || error.status === 403)
}

async function send(url: string, options: RequestOptions, token: string | null): Promise<unknown> {
  const method = options.method ?? 'GET'
  const needsCsrf = method !== 'GET' && url.startsWith('/api/v1/auth/') && url !== REFRESH
  const headers: Record<string, string> = {}
  if (token) headers['Authorization'] = `Bearer ${token}`
  if (options.body !== undefined) headers['Content-Type'] = 'application/json'

  for (let attempt = 0; ; attempt++) {
    if (needsCsrf) {
      const csrf = getCsrfToken() ?? (await fetchCsrfToken())
      if (csrf) headers['X-CSRF-Token'] = csrf
    }
    let response: Response
    try {
      response = await fetch(url, {
        method,
        headers,
        credentials: 'include',
        body: options.body === undefined ? undefined : JSON.stringify(options.body),
      })
    } catch {
      throw new ApiError(0, null, 'The server cannot be reached')
    }
    const body: unknown = await response.json().catch(() => null)
    if (response.ok) return body
    const error = apiError(response.status, body, response.headers.get('Retry-After'))
    // The cookie has expired, or another tab got a new one
    if (needsCsrf && attempt === 0 && error.status === 403 && /csrf/i.test(error.message)) {
      clearCsrfToken()
      continue
    }
    throw error
  }
}

let refreshing: Promise<void> | null = null

/**
 * Gets a new access token with the refresh cookie. Everyone who asks at the same time
 * shares one request, because the server takes the reuse of a cookie for a theft.
 *
 * Only if the server refuses the cookie (isSessionOver) is the user signed out. After
 * any other error they still have their session.
 */
export function refreshSession(): Promise<void> {
  refreshing ??= (async () => {
    try {
      const { access_token } = (await send(REFRESH, { method: 'POST' }, null)) as { access_token: string }
      useAuthStore.getState().setAccessToken(access_token)
    } catch (error) {
      if (isSessionOver(error)) useAuthStore.getState().clearSession()
      throw error
    } finally {
      refreshing = null
    }
  })()
  return refreshing
}

/** Waits for a refresh that has begun, whatever comes of it. */
export async function settleRefresh(): Promise<void> {
  await refreshing?.catch(() => {})
}

/** Makes sure that there is another access token than the one that the server refused. */
export async function replaceToken(refused: string | null): Promise<void> {
  if (useAuthStore.getState().token === refused) await refreshSession()
}

/** Sends a request and returns the JSON of the answer, null if it has none. */
export async function request<T>(url: string, options: RequestOptions = {}): Promise<T> {
  const { token } = useAuthStore.getState()
  try {
    return (await send(url, options, options.isPublic ? null : token)) as T
  } catch (error) {
    if (options.isPublic || !token || !(error instanceof ApiError) || error.status !== 401) throw error
  }
  await replaceToken(token)
  return (await send(url, options, useAuthStore.getState().token)) as T
}
