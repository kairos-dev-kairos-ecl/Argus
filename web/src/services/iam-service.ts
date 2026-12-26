/** Users, invites, sessions, apps, API keys, passwords and the first setup. */
import { request } from './http'

export type Role = 'admin' | 'analyst' | 'viewer'
export type Scope = 'signals:write' | 'signals:read'

export interface Session {
  id: string
  user_agent: string
  ip_address: string
  created_at: string
  last_used_at: string
  is_current: boolean
}

export interface APIKey {
  id: string
  name: string
  prefix: string
  app_id: string
  scopes: Scope[]
  last_used_at: string | null
  expires_at: string | null
  revoked_at: string | null
  created_at: string
}

export interface User {
  id: string
  email: string
  display_name: string
  role: Role
  status: string
}

export interface App {
  id: string
  app_id: string
  name: string
  description: string
  created_at: string
}

/** A key as the list of an app has it. */
export interface AppKey {
  id: string
  name: string
  prefix: string
  scopes: Scope[]
  active: boolean
  last_used_at: string | null
  expires_at: string | null
  created_at: string
}

const id = encodeURIComponent

export const fetchUsers = async () => (await request<{ users: User[] | null }>('/api/v1/users')).users ?? []
export const updateUser = (userID: string, body: { role?: Role; status?: 'active' }) =>
  request<unknown>(`/api/v1/users/${id(userID)}`, { method: 'PATCH', body })
/** Ends all sessions of the user, who can be made active again. */
export const deactivateUser = (userID: string) =>
  request<null>(`/api/v1/users/${id(userID)}`, { method: 'DELETE' })
export const createInvite = (body: { email: string; role: Role }) =>
  request<{ invite_url: string; expires_at: string }>('/api/v1/users/invite', { method: 'POST', body })

export const fetchSessions = async () => (await request<Session[] | null>('/api/v1/auth/sessions')) ?? []
export const revokeSession = (sessionID: string) =>
  request<null>(`/api/v1/auth/sessions/${id(sessionID)}`, { method: 'DELETE' })
export const revokeAllOther = () => request<unknown>('/api/v1/auth/sessions', { method: 'DELETE' })
export const changePassword = (current: string, next: string) =>
  request<unknown>('/api/v1/auth/password', {
    method: 'POST',
    body: { current_password: current, new_password: next },
  })

export const fetchApiKeys = async () => (await request<APIKey[] | null>('/api/v1/api-keys')) ?? []
/** The answer is the only one with the key itself. */
export const createApiKey = (body: { name: string; app_id: string; scopes: Scope[] }) =>
  request<{ id: string; key: string }>('/api/v1/api-keys', { method: 'POST', body })
export const revokeApiKey = (keyID: string) =>
  request<null>(`/api/v1/api-keys/${id(keyID)}`, { method: 'DELETE' })

export const fetchApps = async () => (await request<{ apps: App[] | null }>('/api/v1/apps')).apps ?? []
/** The answer is the only one with the key itself, like that of rotateAppKey. */
export const createApp = (body: { name: string; app_id: string; description: string }) =>
  request<App & { api_key: string }>('/api/v1/apps', { method: 'POST', body })
export const fetchAppKeys = async (app: string) =>
  (await request<{ keys: AppKey[] | null }>(`/api/v1/apps/${id(app)}/key`)).keys ?? []
export const rotateAppKey = (app: string, keyID: string) =>
  request<{ api_key: string }>(`/api/v1/apps/${id(app)}/key/rotate`, { method: 'POST', body: { key_id: keyID } })

export const checkSetupStatus = () => request<{ needs_setup: boolean }>('/api/v1/setup/status', { isPublic: true })
/** Without an access token in the answer, all is set up but the admin has to sign in. */
export const performSetup = (body: {
  setup_code: string
  email: string
  password: string
  display_name: string
  instance_name: string
  app_name: string
  app_id: string
}) =>
  request<{ api_key: string; access_token?: string }>('/api/v1/auth/setup', { method: 'POST', body, isPublic: true })

export const getInvite = (token: string) =>
  request<{ email: string; role: string; valid: boolean; reason?: string }>(`/api/v1/invite/${id(token)}`, {
    isPublic: true,
  })
export const acceptInvite = (token: string, body: { display_name: string; password: string }) =>
  request<{ access_token?: string }>(`/api/v1/invite/${id(token)}/accept`, { method: 'POST', body, isPublic: true })
