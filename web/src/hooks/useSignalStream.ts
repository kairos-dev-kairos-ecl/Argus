import { useCallback, useEffect, useState } from 'react'
import { getSignals } from '../services/api'
import { createSignalSocket, type StreamStatus } from '../services/websocket'
import { useSignalStore } from '../stores/signal'

/** Fills the signal store with the latest signals and then with each new one. */
export function useSignalStream() {
  const { signals, error, filter, addSignal, setError, setLoading, clearSignals, setSubscribed, updateFilter } =
    useSignalStore()
  const [status, setStatus] = useState<StreamStatus>('connecting')

  const refetchSignals = useCallback(async () => {
    setLoading(true)
    try {
      const response = await getSignals({ limit: 100 })
      clearSignals()
      response.signals?.forEach(addSignal) // oldest first, and the store puts each before the others
      setError(null)
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to fetch signals')
    } finally {
      setLoading(false)
    }
  }, [addSignal, clearSignals, setError, setLoading])

  useEffect(() => {
    refetchSignals()
    const close = createSignalSocket({
      onSignal: addSignal,
      onStatus: (next) => {
        setStatus(next)
        setSubscribed(next === 'open')
      },
    })
    return () => {
      close()
      setSubscribed(false)
    }
  }, [refetchSignals, addSignal, setSubscribed])

  return { signals, status, isConnected: status === 'open', error, filter, setFilter: updateFilter, refetchSignals }
}
