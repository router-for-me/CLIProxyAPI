import { useEffect, useState } from 'react';
import { HashRouter, Navigate, Route, Routes } from 'react-router-dom';
import { useAuthStore } from '@/stores';
import { Shell } from './layout/Shell';
import { LoginPage } from './pages/LoginPage';
import { QuotaPage } from './features/quota/QuotaPage';
import { ModelLimitsPage } from './features/modelUsage/ModelLimitsPage';
import { DashboardPage } from './pages/Dashboard/DashboardPage';
import { QuickStartPage } from './pages/QuickStart/QuickStartPage';
import { ProvidersPage } from './pages/Providers/ProvidersPage';
import { AuthFilesPage } from './pages/AuthFiles/AuthFilesPage';
import { OAuthPage } from './pages/OAuth/OAuthPage';
import { LogsPage } from './pages/Logs/LogsPage';
import { ConfigPage } from './pages/Config/ConfigPage';
import { SystemPage } from './pages/System/SystemPage';
import { PluginsPage } from './pages/Plugins/PluginsPage';

export function App() {
  const isAuthenticated = useAuthStore((st) => st.isAuthenticated);
  const supportsPlugin = useAuthStore((st) => st.supportsPlugin);
  const [restoring, setRestoring] = useState(() => useAuthStore.getState().hasRestorableSession());

  useEffect(() => {
    if (!restoring) return;
    void useAuthStore.getState().restoreSession().finally(() => setRestoring(false));
  }, [restoring]);

  if (restoring) return null;
  if (!isAuthenticated) return <LoginPage />;

  return (
    <HashRouter>
      <Routes>
        <Route element={<Shell />}>
          <Route index element={<DashboardPage />} />
          <Route path="quick-start" element={<QuickStartPage />} />
          <Route path="ai-providers" element={<ProvidersPage />} />
          <Route path="auth-files" element={<AuthFilesPage />} />
          <Route path="oauth" element={<OAuthPage />} />
          <Route path="quota" element={<QuotaPage />} />
          <Route path="model-usage" element={<ModelLimitsPage />} />
          <Route path="logs" element={<LogsPage />} />
          <Route path="config" element={<ConfigPage />} />
          <Route path="system" element={<SystemPage />} />
          {supportsPlugin && <Route path="plugins" element={<PluginsPage view="installed" />} />}
          {supportsPlugin && <Route path="plugin-store" element={<PluginsPage view="store" />} />}
          <Route path="*" element={<Navigate to="/" replace />} />
        </Route>
      </Routes>
    </HashRouter>
  );
}
