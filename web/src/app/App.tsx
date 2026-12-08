import { lazy, Suspense, useState } from 'react'
import { BrowserRouter, Routes, Route, Navigate, useLocation } from '../shared/router'
import { AppSidebar, routeCapability } from './AppSidebar'
import { AppTopbar } from './AppTopbar'
import { AppProvider, useApp } from './components/Toast'
import { ErrorBoundary } from './components/ErrorBoundary'
import { LoadingState } from './components/States'
import { LoginPage } from './pages/LoginPage'
import { PlatformLoginPage } from './pages/PlatformLoginPage'
import { AIAssistant } from './components/AIAssistant'
import { canUser, getObservedTenant } from '../shared/api'

// 路由级代码分割：除登录页外全部懒加载，首屏只保留 shell + 登录逻辑
const OverviewPage = lazy(() => import('./pages/OverviewPage').then((m) => ({ default: m.OverviewPage })))
const TopologyPage = lazy(() => import('./pages/TopologyPage').then((m) => ({ default: m.TopologyPage })))
const IntegrationsPage = lazy(() => import('./pages/IntegrationsPage').then((m) => ({ default: m.IntegrationsPage })))
const IntegrationDetailPage = lazy(() => import('./pages/IntegrationDetailPage').then((m) => ({ default: m.IntegrationDetailPage })))
const IntegrationCreatePage = lazy(() => import('./pages/IntegrationCreatePage').then((m) => ({ default: m.IntegrationCreatePage })))
const ConnectorsPage = lazy(() => import('./pages/ConnectorsPage').then((m) => ({ default: m.ConnectorsPage })))
const ConnectorDetailPage = lazy(() => import('./pages/ConnectorDetailPage').then((m) => ({ default: m.ConnectorDetailPage })))
const TargetsPage = lazy(() => import('./pages/TargetsPage').then((m) => ({ default: m.TargetsPage })))
const ResourcesPage = lazy(() => import('./pages/ResourcesPage').then((m) => ({ default: m.ResourcesPage })))
const ExecutionsPage = lazy(() => import('./pages/ExecutionsPage').then((m) => ({ default: m.ExecutionsPage })))
const ApprovalsPage = lazy(() => import('./pages/ApprovalsPage').then((m) => ({ default: m.ApprovalsPage })))
const MyRequestsPage = lazy(() => import('./pages/MyRequestsPage').then((m) => ({ default: m.MyRequestsPage })))
const AuditPage = lazy(() => import('./pages/AuditPage').then((m) => ({ default: m.AuditPage })))
const PoliciesPage = lazy(() => import('./pages/PoliciesPage').then((m) => ({ default: m.PoliciesPage })))
const AgentsPage = lazy(() => import('./pages/AgentsPage').then((m) => ({ default: m.AgentsPage })))
const DingTalkApprovalsPage = lazy(() => import('./pages/DingTalkApprovalsPage').then((m) => ({ default: m.DingTalkApprovalsPage })))
const ProjectsPage = lazy(() => import('./pages/ProjectsPage').then((m) => ({ default: m.ProjectsPage })))
const TenantsPage = lazy(() => import('./pages/TenantsPage').then((m) => ({ default: m.TenantsPage })))
const ProjectUsersPage = lazy(() => import('./pages/ProjectUsersPage').then((m) => ({ default: m.ProjectUsersPage })))
const AccountsPage = lazy(() => import('./pages/AccountsPage').then((m) => ({ default: m.AccountsPage })))
const UnaffiliatedPage = lazy(() => import('./pages/UnaffiliatedPage').then((m) => ({ default: m.UnaffiliatedPage })))

function PlatformOnly({ children }: { children: React.ReactElement }) {
  const { auth } = useApp()
  return canUser(auth.user, 'warden:admin') ? children : <Navigate to="/overview" replace />
}

/**
 * Enforces the capability declared for a route in the sidebar's nav table, so
 * a menu item hidden from an identity cannot be reached by typing its URL.
 * Without this the shell rendered the page and the user only saw whatever the
 * backend's 403 happened to produce.
 *
 * The path comes from the router rather than a prop so every route — including
 * detail routes like /connectors/:id — is covered without repeating the path.
 */
function Guarded({ children }: { children: React.ReactElement }) {
  const { auth } = useApp()
  const location = useLocation()
  const required = routeCapability(location.pathname)
  return !required || canUser(auth.user, required) ? children : <Navigate to="/overview" replace />
}

// The super admin's home is the platform management domain, not an empty
// business overview; everyone else lands on their organization's overview.
function HomeRedirect() {
  const { auth } = useApp()
  if (canUser(auth.user, 'warden:admin')) {
    return <Navigate to={getObservedTenant() ? '/overview' : '/platform/tenants'} replace />
  }
  return <Navigate to="/overview" replace />
}

function AppShell() {
  const [mobileNav, setMobileNav] = useState(false)
  const location = useLocation()
  return (
    <div className="app-shell">
      <AppSidebar mobileOpen={mobileNav} onClose={() => setMobileNav(false)} />
      {mobileNav && <button className="nav-scrim" aria-label="关闭导航" onClick={() => setMobileNav(false)} />}
      <main>
        <AppTopbar onMenu={() => setMobileNav(true)} />
        <div className="page-content">
          {/* Keyed by route: a crashed page resets when the user navigates away. */}
          <ErrorBoundary key={location.pathname}>
            <Suspense fallback={<LoadingState label="正在加载页面" />}>
              <Routes>
                <Route path="/" element={<HomeRedirect />} />
                <Route path="/overview" element={<OverviewPage />} />
                <Route path="/projects" element={<ProjectsPage />} />
                <Route
                  path="/project-users"
                  element={
                    <Guarded>
                      <ProjectUsersPage />
                    </Guarded>
                  }
                />
                <Route
                  path="/platform/tenants"
                  element={
                    <PlatformOnly>
                      <TenantsPage />
                    </PlatformOnly>
                  }
                />
                <Route
                  path="/platform/accounts"
                  element={
                    <PlatformOnly>
                      <AccountsPage />
                    </PlatformOnly>
                  }
                />
                <Route
                  path="/topology"
                  element={
                    <Guarded>
                      <TopologyPage />
                    </Guarded>
                  }
                />
                <Route
                  path="/integrations"
                  element={
                    <Guarded>
                      <IntegrationsPage />
                    </Guarded>
                  }
                />
                <Route
                  path="/integrations/new"
                  element={
                    <Guarded>
                      <IntegrationCreatePage />
                    </Guarded>
                  }
                />
                <Route
                  path="/integrations/:id"
                  element={
                    <Guarded>
                      <IntegrationDetailPage />
                    </Guarded>
                  }
                />
                <Route
                  path="/targets"
                  element={
                    <Guarded>
                      <TargetsPage />
                    </Guarded>
                  }
                />
                <Route
                  path="/targets/:id"
                  element={
                    <Guarded>
                      <ConnectorDetailPage mode="target" />
                    </Guarded>
                  }
                />
                <Route
                  path="/connectors"
                  element={
                    <Guarded>
                      <ConnectorsPage />
                    </Guarded>
                  }
                />
                <Route
                  path="/connectors/:id"
                  element={
                    <Guarded>
                      <ConnectorDetailPage />
                    </Guarded>
                  }
                />
                <Route path="/resources" element={<ResourcesPage />} />
                <Route path="/executions" element={<ExecutionsPage />} />
                <Route
                  path="/approvals"
                  element={
                    <Guarded>
                      <ApprovalsPage />
                    </Guarded>
                  }
                />
                <Route path="/my-requests" element={<MyRequestsPage />} />
                <Route
                  path="/audit"
                  element={
                    <Guarded>
                      <AuditPage />
                    </Guarded>
                  }
                />
                <Route
                  path="/policies"
                  element={
                    <Guarded>
                      <PoliciesPage />
                    </Guarded>
                  }
                />
                <Route
                  path="/agents"
                  element={
                    <Guarded>
                      <AgentsPage />
                    </Guarded>
                  }
                />
                <Route path="*" element={<HomeRedirect />} />
              </Routes>
            </Suspense>
          </ErrorBoundary>
        </div>
      </main>
      <AIAssistant />
    </div>
  )
}

function AppRoutes() {
  const { auth } = useApp()
  if (auth.loading) return <LoadingState label="正在验证登录状态" />
  // A federated identity that authenticated but has no organization is shown a
  // dedicated waiting screen instead of the console; every business route would
  // otherwise 403 with the session's self-profile-only capability.
  if (auth.user?.unaffiliated) {
    return (
      <ErrorBoundary>
        <Suspense fallback={<LoadingState label="正在加载页面" />}>
          <UnaffiliatedPage />
        </Suspense>
      </ErrorBoundary>
    )
  }
  return (
    <Routes>
      <Route
        path="/login"
        element={
          auth.user ? <Navigate to={canUser(auth.user, 'warden:admin') ? '/platform/tenants' : '/overview'} replace /> : <LoginPage />
        }
      />
      <Route path="/platform/login" element={auth.user ? <Navigate to="/platform/tenants" replace /> : <PlatformLoginPage />} />
      <Route path="*" element={auth.user ? <AppShell /> : <Navigate to="/login" replace />} />
    </Routes>
  )
}

function App() {
  return (
    <BrowserRouter>
      {/* Last resort: shell-level crashes still get a recovery screen. */}
      <ErrorBoundary>
        <Routes>
          <Route
            path="/dingtalk/approvals"
            element={
              <ErrorBoundary>
                <Suspense fallback={<LoadingState label="正在加载页面" />}>
                  <DingTalkApprovalsPage />
                </Suspense>
              </ErrorBoundary>
            }
          />
          <Route
            path="*"
            element={
              <AppProvider>
                <AppRoutes />
              </AppProvider>
            }
          />
        </Routes>
      </ErrorBoundary>
    </BrowserRouter>
  )
}

export default App
