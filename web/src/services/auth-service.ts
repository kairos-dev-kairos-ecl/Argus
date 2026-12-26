/** Signing in and out, and multi-factor authentication. */
import { request, settleRefresh } from './http'

export { ApiError } from './types'

/** Has either an access token or, if the account has MFA, a token to send with a code. */
export interface LoginResponse {
  access_token?: string
  mfa_required?: boolean
  mfa_token?: string
}

export interface MfaEnrollResponse {
  secret: string
  qr_code_data_url: string
}

function post<T>(path: string, body?: unknown, isPublic = false): Promise<T> {
  return request<T>(`/api/v1/auth/${path}`, { method: 'POST', body, isPublic })
}

export function login(email: string, password: string): Promise<LoginResponse> {
  return post('login', { email, password }, true)
}

/** Completes a login with a code from an authenticator app, or with a backup code. */
export function mfaChallenge(mfaToken: string, code: string): Promise<LoginResponse> {
  const kind = /^\d{6}$/.test(code) ? 'code' : 'backup_code'
  return post('mfa/challenge', { mfa_token: mfaToken, [kind]: code }, true)
}

/** Begins to turn on MFA. It is on after mfaVerify. */
export function mfaEnroll(password: string): Promise<MfaEnrollResponse> {
  return post('mfa/enroll', { password })
}

/** Turns on MFA. The backup codes are shown this once. */
export function mfaVerify(code: string): Promise<{ backup_codes: string[] }> {
  return post('mfa/verify', { code })
}

/** Turns off MFA with a code of either kind. */
export function mfaDisable(code: string): Promise<unknown> {
  return post('mfa/disable', { code })
}

/** Ends the session on the server. If this fails, the user still has it. */
export async function logout(): Promise<void> {
  // Else an answer that comes later would sign the user in again
  await settleRefresh()
  await post('logout')
}
