import { create } from 'zustand'
import type { User, AuthState } from '../types'
import * as authService from '../services/auth-service'
import { clearCsrfToken } from '../services/csrf'
import { refreshSession } from '../services/http'

/**
 * Decode user claims from a JWT access token without verifying the signature.
 * Safe here because the token was issued by our own backend — we're just
 * reading the payload that the backend already validated and signed.
 */
function decodeUserFromJWT(token: string): User | null {
  try {
    const base64 = token.split('.')[1].replace(/-/g, '+').replace(/_/g, '/')
    const bytes = Uint8Array.from(atob(base64), (c) => c.charCodeAt(0))
    const payload = JSON.parse(new TextDecoder().decode(bytes))
    return {
      id: payload.sub,
      email: payload.email,
      display_name: payload.name,
      role: payload.role,
      permissions: payload.permissions ?? [],
      status: 'active',
      created_at: new Date(payload.iat * 1000).toISOString(),
    } as User
  } catch {
    return null
  }
}

interface AuthStateStore extends AuthState {
  // State
  loading: boolean
  error: string | null
  /** Why the last attempt to sign out failed. The user is then still signed in */
  logoutError: string | null
  mfaPending: { mfaToken: string } | null
  // Actions
  login(email: string, password: string): Promise<void>
  completeMfa(code: string): Promise<void>
  /** Goes back from the MFA code to the password */
  cancelMfa(): void
  logout(): Promise<void>
  /** Signs in with the refresh cookie. See refreshSession for when it fails */
  refreshToken(): Promise<void>
  /** Signs in with an access token from the server, or replaces the one there was */
  setAccessToken(token: string): void
  /** Forgets the session because the server has ended it */
  clearSession(): void
  clearError(): void
  // Checks
  hasPermission(action: string): boolean
  isAdmin(): boolean
  isAnalyst(): boolean
  isViewer(): boolean
  canAccess(requiredRole: 'admin' | 'analyst' | 'viewer'): boolean
}

const signedOut = { user: null, token: null, is_authenticated: false, mfaPending: null }

function messageOf(error: unknown, fallback: string): string {
  return error instanceof Error ? error.message : fallback
}

/**
 * Who is signed in. The access token (15 minutes) is only in memory. The refresh token
 * is in a cookie that scripts cannot read. services/http.ts uses both.
 */
export const useAuthStore = create<AuthStateStore>((set, get) => ({
  ...signedOut,
  loading: false,
  error: null,
  logoutError: null,

  login: async (email, password) => {
    set({ loading: true, error: null })
    try {
      const response = await authService.login(email, password)
      if (response.mfa_required) set({ mfaPending: { mfaToken: response.mfa_token ?? '' } })
      else get().setAccessToken(response.access_token ?? '')
    } catch (error) {
      set({ error: messageOf(error, 'Login failed') })
      throw error
    } finally {
      set({ loading: false })
    }
  },

  completeMfa: async (code) => {
    const { mfaPending } = get()
    if (!mfaPending) throw new Error('No MFA challenge pending')
    set({ loading: true, error: null })
    try {
      const response = await authService.mfaChallenge(mfaPending.mfaToken, code)
      get().setAccessToken(response.access_token ?? '')
    } catch (error) {
      const message = messageOf(error, 'MFA verification failed')
      set({ error: message })
      // Only the password gives another token
      if (/MFA token/i.test(message)) set({ mfaPending: null, error: 'That took too long. Sign in again.' })
      throw error
    } finally {
      set({ loading: false })
    }
  },

  cancelMfa: () => set({ mfaPending: null, error: null }),

  logout: async () => {
    set({ loading: true, logoutError: null })
    try {
      await authService.logout()
      clearCsrfToken()
      set({ ...signedOut, error: null })
    } catch (error) {
      // The cookie is still there, so the next visit would be signed in again
      set({ logoutError: messageOf(error, 'The server cannot be reached') })
    } finally {
      set({ loading: false })
    }
  },

  refreshToken: refreshSession,

  setAccessToken: (token) => {
    const user = decodeUserFromJWT(token)
    if (!user) throw new Error('The server sent no valid access token')
    set({ token, user, is_authenticated: true, mfaPending: null, error: null })
  },

  clearSession: () => {
    const wasSignedIn = get().is_authenticated
    set({ ...signedOut, logoutError: null, error: wasSignedIn ? 'Your session has ended. Sign in again.' : null })
  },

  clearError: () => set({ error: null }),

  hasPermission: (action: string): boolean => {
    const { user } = get()
    return user?.permissions.includes(action) ?? false
  },

  isAdmin: (): boolean => {
    const { user } = get()
    return user?.role === 'admin'
  },

  isAnalyst: (): boolean => {
    const { user } = get()
    return user?.role === 'analyst'
  },

  isViewer: (): boolean => {
    const { user } = get()
    return user?.role === 'viewer'
  },

  canAccess: (requiredRole: 'admin' | 'analyst' | 'viewer'): boolean => {
    const { user } = get()
    if (!user) return false

    // Hierarchical check (admin > analyst > viewer for read operations)
    const hierarchy: Record<string, number> = { viewer: 1, analyst: 2, admin: 3 }
    return (hierarchy[user.role] ?? 0) >= (hierarchy[requiredRole] ?? 0)
  },
}))
