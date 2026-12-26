import { useCallback, useEffect, useMemo, useState } from 'react'
import { BrowserRouter as Router, Routes, Route, Navigate } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { MainLayout } from './layouts/MainLayout'
import { ProtectedRoute } from './components/ProtectedRoute'
import { LoginPage } from './pages/LoginPage'
import { SetupWizard } from './pages/SetupWizard'
import { AcceptInvitePage } from './pages/AcceptInvitePage'
import { DashboardPage } from './pages/DashboardPage'
import { SignalTopologyPage } from './pages/SignalTopologyPage'
import { TracePage } from './pages/TracePage'
import { QueryPage } from './pages/QueryPage'
import AppsPage from './pages/AppsPage'
import ConnectorConfigPage from './pages/ConnectorConfigPage'
import SettingsPage from './pages/SettingsPage'
import IncidentsPage from './pages/IncidentsPage'
import AlertsPage from './pages/AlertsPage'
import RulesPage from './pages/RulesPage'
import { UsersPage } from './pages/UsersPage'
import { AuditLogPage } from './pages/AuditLogPage'
import { KairosPage } from './pages/KairosPage'
import { ProfilePage } from './pages/ProfilePage'
import { ConfigPage } from './pages/ConfigPage'
import { useLayerStore } from './stores/layer'
import { useAuthStore } from './stores/auth'
import { ApiError } from './services/types'
import { isSessionOver } from './services/http'
import { Button, ErrorMessage, LoadingRows } from './components/form'
import './styles/globals.css'

/**
 * Root App Component
 * Sets up routing with React Router and initializes stores.
 *
 * Route structure:
 *   Public (no auth required):
 *     /login      → LoginPage
 *     /setup      → SetupWizard
 *
 *   Protected (require authentication via ProtectedRoute):
 *     /           → DashboardPage
 *     /dashboard  → DashboardPage
 *     /trace/:id  → TracePage
 *     /query      → QueryPage (needs query:execute)
 *     /incidents  → IncidentsPage
 *     /alerts     → AlertsPage
 *     /apps       → AppsPage (needs apps:manage)
 *     /connectors → ConnectorConfigPage
 *     /rules      → RulesPage
 *     /settings   → SettingsPage
 *     /config     → ConfigPage
 *     /profile    → ProfilePage
 *     /users      → UsersPage (admin only)
 *     /audit      → AuditLogPage (admin only)
 *     *           → redirect to /
 */
function App() {
  const { initializeStatuses } = useLayerStore()
  const { refreshToken, user } = useAuthStore()
  const queryClient = useMemo(() => new QueryClient({ defaultOptions: { queries: {
    // What the server refuses once, it refuses again
    retry: (failures, error) =>
      failures < 2 && !(error instanceof ApiError && error.status >= 400 && error.status < 500),
  } } }), [])
  const [start, setStart] = useState<'waiting' | 'done' | { error: string }>('waiting')

  // The refresh cookie signs the user in, if there is one
  const restoreSession = useCallback(async () => {
    try {
      await refreshToken()
      setStart('done')
    } catch (error) {
      // A login would not help if the server cannot answer, and they may still have a session
      setStart(isSessionOver(error) ? 'done' : { error: error instanceof Error ? error.message : 'Something went wrong' })
    }
  }, [refreshToken])

  useEffect(() => {
    initializeStatuses()
    restoreSession()
  }, [initializeStatuses, restoreSession])

  // The next user must not see what this one could
  const userID = user?.id
  useEffect(() => () => queryClient.clear(), [queryClient, userID])

  if (start === 'waiting') {
    return <div style={{ padding: 24 }}><LoadingRows /></div>
  }
  if (start !== 'done') {
    return (
      <div style={{ maxWidth: 480, margin: '20vh auto', padding: 24 }}>
        <ErrorMessage>Argus is not available now: {start.error}</ErrorMessage>
        <Button onClick={() => { setStart('waiting'); restoreSession() }}>Try again</Button>
      </div>
    )
  }

  return (
    <QueryClientProvider client={queryClient}>
      <Router>
        <Routes>
          {/* ── Public routes (no layout, no auth guard) ── */}
          <Route path="/login" element={<LoginPage />} />
          <Route path="/setup" element={<SetupWizard />} />
          <Route path="/accept-invite" element={<AcceptInvitePage />} />

          {/* ── Protected routes (auth guard + app shell) ── */}
          <Route
            path="/*"
            element={
              <ProtectedRoute>
                <MainLayout>
                  <Routes>
                    {/* Dashboard */}
                    <Route path="/" element={<DashboardPage />} />
                    <Route path="/dashboard" element={<DashboardPage />} />
                    <Route path="/topology" element={<SignalTopologyPage />} />

                    {/* Investigation */}
                    <Route path="/trace/:traceId" element={<TracePage />} />
                    <Route path="/trace" element={<TracePage />} />
                    <Route
                      path="/query"
                      element={
                        <ProtectedRoute requiredPermission="query:execute">
                          <QueryPage />
                        </ProtectedRoute>
                      }
                    />

                    {/* Kairos */}
                    <Route path="/kairos" element={<KairosPage />} />

                    {/* Operations */}
                    <Route path="/incidents" element={<IncidentsPage />} />
                    <Route path="/alerts" element={<AlertsPage />} />

                    {/* Configuration */}
                    <Route
                      path="/apps"
                      element={
                        <ProtectedRoute requiredPermission="apps:manage">
                          <AppsPage />
                        </ProtectedRoute>
                      }
                    />
                    <Route path="/connectors" element={<ConnectorConfigPage />} />
                    <Route path="/connectors/:appId" element={<ConnectorConfigPage />} />
                    <Route path="/rules" element={<RulesPage />} />
                    <Route path="/config" element={<ConfigPage />} />
                    <Route path="/settings" element={<SettingsPage />} />

                    {/* Account */}
                    <Route path="/profile" element={<ProfilePage />} />

                    {/* Admin */}
                    <Route
                      path="/users"
                      element={
                        <ProtectedRoute requiredRole="admin">
                          <UsersPage />
                        </ProtectedRoute>
                      }
                    />
                    <Route
                      path="/audit"
                      element={
                        <ProtectedRoute requiredRole="admin">
                          <AuditLogPage />
                        </ProtectedRoute>
                      }
                    />

                    {/* Catch-all → dashboard */}
                    <Route path="*" element={<Navigate to="/" replace />} />
                  </Routes>
                </MainLayout>
              </ProtectedRoute>
            }
          />
        </Routes>
      </Router>
    </QueryClientProvider>
  )
}

export default App
