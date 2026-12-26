import axios, { AxiosError, type InternalAxiosRequestConfig } from 'axios'
import { useAuthStore } from '../stores/auth'
import { apiError, replaceToken } from '../services/http'

/**
 * Axios for the pages that use it, with URLs under /api/v1. It has the same access
 * token, refresh and errors as services/http.ts, but no CSRF token, so it is not for
 * /auth.
 */
export const apiClient = axios.create({ baseURL: '/api/v1', withCredentials: true })

type Config = InternalAxiosRequestConfig & { sentToken?: string | null; retried?: boolean }

apiClient.interceptors.request.use((config: Config) => {
  config.sentToken = useAuthStore.getState().token
  if (config.sentToken) config.headers.Authorization = `Bearer ${config.sentToken}`
  return config
})

apiClient.interceptors.response.use(undefined, async (error: unknown) => {
  if (!(error instanceof AxiosError) || !error.response) throw error
  const { status, data, headers } = error.response
  const config = error.config as Config | undefined
  if (status === 401 && config?.sentToken && !config.retried) {
    config.retried = true
    await replaceToken(config.sentToken)
    return apiClient(config)
  }
  throw apiError(status, data, headers['retry-after'])
})
