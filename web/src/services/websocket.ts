/** The live stream of signals, at /v1/signals/stream. */
import type { ArgusSignal } from '../types'
import { useAuthStore } from '../stores/auth'
import { isSessionOver, replaceToken } from './http'

/** stopped: the server refuses the user, so there are no more attempts. */
export type StreamStatus = 'connecting' | 'open' | 'reconnecting' | 'stopped'

export interface SignalSocketHandlers {
  onSignal: (signal: ArgusSignal) => void
  onStatus?: (status: StreamStatus) => void
}

const POLICY_VIOLATION = 1008 // the access token was refused, or the session has ended
const LONGEST_WAIT = 30_000
// A stream that lasted this long worked, so the next failure is a new one
const STABLE_AFTER = 10_000

/**
 * Opens the stream and keeps it open until the returned function is called. After a
 * failure it waits longer each time, and for a random part of that, so that not all
 * dashboards come back at once.
 *
 * The first message is the access token: a browser can send no header with a
 * WebSocket, and URLs end up in logs. If the token is refused, it is replaced once.
 */
export function createSignalSocket({ onSignal, onStatus }: SignalSocketHandlers): () => void {
  let socket: WebSocket | null = null
  let timer: ReturnType<typeof setTimeout> | undefined
  let closed = false
  let failures = 0
  let refreshed = false

  const again = () => {
    onStatus?.('reconnecting')
    const wait = Math.min(LONGEST_WAIT, 1000 * 2 ** failures++)
    timer = setTimeout(connect, wait * (0.5 + Math.random() / 2))
  }

  const connect = () => {
    const { token } = useAuthStore.getState()
    const current = new WebSocket(`${location.origin.replace(/^http/, 'ws')}/v1/signals/stream`)
    socket = current
    let openSince = 0
    current.onopen = () => current.send(JSON.stringify({ type: 'auth', token }))
    current.onmessage = (event) => {
      let message
      try {
        message = JSON.parse(event.data)
      } catch {
        return
      }
      if (message.type === 'ready') {
        openSince = Date.now()
        onStatus?.('open')
      } else if (message.signal_id) {
        onSignal(message as ArgusSignal)
      }
    }
    current.onclose = async (event) => {
      if (openSince && Date.now() - openSince > STABLE_AFTER) {
        failures = 0
        refreshed = false
      }
      let over = false
      if (event.code === POLICY_VIOLATION) {
        over = refreshed
        try {
          if (!over) await replaceToken(token)
          refreshed = true
        } catch (error) {
          over = isSessionOver(error)
        }
      }
      if (closed) return
      if (over) onStatus?.('stopped')
      else again()
    }
  }

  onStatus?.('connecting')
  connect()

  return () => {
    closed = true
    clearTimeout(timer)
    if (socket) {
      socket.onopen = socket.onmessage = socket.onclose = null
      socket.close()
    }
  }
}
