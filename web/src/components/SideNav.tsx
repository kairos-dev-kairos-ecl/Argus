import { NavLink } from 'react-router-dom'
import { useAuthStore } from '../stores/auth'
import { Button, ErrorMessage } from './form'

interface NavItem {
  label: string
  path: string
  /** Who sees it: everybody, unless there is a role or a permission */
  adminOnly?: boolean
  permission?: string
}

const NAV_ITEMS: NavItem[] = [
  { label: 'Telemetry', path: '/dashboard' },
  { label: 'Topology',  path: '/topology' },
  { label: 'Traces',    path: '/trace' },
  { label: 'Hunting',   path: '/query', permission: 'query:execute' },
  { label: 'Audit',     path: '/audit', adminOnly: true },
  { label: 'Incidents', path: '/incidents' },
  { label: 'Kairos',    path: '/kairos' },
  { label: 'Apps',      path: '/apps', permission: 'apps:manage' },
  { label: 'IAM',       path: '/users', adminOnly: true },
  { label: 'Settings',  path: '/settings' },
  { label: 'Profile',   path: '/profile' },
]

export function SideNav() {
  const { user, isAdmin, hasPermission, logout, logoutError, loading } = useAuthStore()

  const visibleItems = NAV_ITEMS.filter(
    (item) => (!item.adminOnly || isAdmin()) && (!item.permission || hasPermission(item.permission)),
  )

  return (
    <div
      style={{
        width: '240px',
        minHeight: '100vh',
        display: 'flex',
        flexDirection: 'column',
        background: 'var(--color-surface)',
        borderRight: 'var(--border-stark)',
        fontFamily: 'var(--font-mono)',
        flexShrink: 0,
      }}
    >
      {/* Brand header */}
      <div
        style={{
          padding: '20px 16px',
          borderBottom: 'var(--border-stark)',
          fontFamily: 'var(--font-display)',
          color: 'var(--color-primary)',
          fontSize: '14px',
          letterSpacing: '0.1em',
          fontWeight: 700,
        }}
      >
        ARGUS_XDR
      </div>

      {/* Nav items */}
      <nav style={{ flex: 1, paddingTop: '8px' }}>
        {visibleItems.map(item => (
          <NavLink
            key={item.path}
            to={item.path}
            style={({ isActive }) => ({
              display: 'flex',
              alignItems: 'center',
              minHeight: '44px',
              padding: '0 16px',
              fontSize: '12px',
              textTransform: 'uppercase' as const,
              letterSpacing: '0.08em',
              textDecoration: 'none',
              color: isActive ? 'var(--color-primary)' : 'var(--color-text)',
              background: isActive ? 'var(--color-background)' : 'transparent',
              borderLeft: isActive
                ? '2px solid var(--color-primary)'
                : '2px solid transparent',
            })}
          >
            {item.label}
          </NavLink>
        ))}
      </nav>

      {/* Footer */}
      {user && (
        <div
          style={{
            borderTop: 'var(--border-stark)',
            padding: '12px 16px',
            fontSize: '11px',
            color: '#A0A0A0',
          }}
        >
          <div style={{ marginBottom: '2px', color: 'var(--color-text)', overflow: 'hidden', textOverflow: 'ellipsis' }}>
            {user.display_name}
          </div>
          <div style={{ marginBottom: '2px', overflow: 'hidden', textOverflow: 'ellipsis', whiteSpace: 'nowrap' }}>
            {user.email}
          </div>
          <div style={{ marginBottom: '8px' }}>
            {user.role.toUpperCase()}
          </div>
          {logoutError && (
            <ErrorMessage>Signing out failed: {logoutError}. You are still signed in.</ErrorMessage>
          )}
          <Button kind="plain" onClick={logout} disabled={loading}>
            {logoutError ? 'Try again' : 'Sign out'}
          </Button>
        </div>
      )}
    </div>
  )
}
