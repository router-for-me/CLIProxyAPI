import { useEffect, useState, type ReactNode } from 'react';
import { NavLink, Outlet } from 'react-router-dom';
import { useAuthStore } from '@/stores';
import { Icon, type IconName } from '~/components/Icon';
import { IconButton, cx } from '~/components/ui';
import { useTheme } from '~/lib/theme';
import { useCredentials } from '~/lib/credentials';
import { Toasts } from '~/components/Toasts';
import s from './Shell.module.css';

interface NavItem {
  to: string;
  label: string;
  icon: IconName;
  badge?: ReactNode;
}

const COLLAPSE_KEY = 'prox-sidebar-collapsed';

export function Logo({ size = 36 }: { size?: number }) {
  return (
    <svg width={size} height={size} viewBox="0 0 36 36" aria-hidden="true">
      <rect width="36" height="36" rx="9" fill="#1c1c1c" />
      <path d="M8 13.5h9.5M8 22.5h9.5" stroke="#f5f5f5" strokeWidth="2.6" strokeLinecap="round" />
      <path d="m16 9.5 10 8.5-10 8.5" fill="none" stroke="#f5f5f5" strokeWidth="2.6" strokeLinecap="round" strokeLinejoin="round" />
      <path d="M8 18h11" stroke="#e8805a" strokeWidth="2.6" strokeLinecap="round" />
    </svg>
  );
}

export function Shell() {
  const supportsPlugin = useAuthStore((st) => st.supportsPlugin);
  const logout = useAuthStore((st) => st.logout);
  const { theme, toggle } = useTheme();
  const credentials = useCredentials();
  const [collapsed, setCollapsed] = useState(() => localStorage.getItem(COLLAPSE_KEY) === '1');
  useEffect(() => localStorage.setItem(COLLAPSE_KEY, collapsed ? '1' : '0'), [collapsed]);

  const groups: NavItem[][] = [
    [
      { to: '/', label: 'Dashboard', icon: 'dashboard' },
      { to: '/quick-start', label: 'Quick Start', icon: 'zap' },
    ],
    [
      { to: '/ai-providers', label: 'AI Providers', icon: 'providers' },
      {
        to: '/auth-files',
        label: 'Auth Files',
        icon: 'shield',
        badge: credentials.data?.length ?? undefined,
      },
      { to: '/oauth', label: 'OAuth Login', icon: 'user' },
    ],
    [
      { to: '/quota', label: 'Quota Management', icon: 'gauge' },
      { to: '/model-usage', label: 'Model Limits', icon: 'activity' },
      { to: '/logs', label: 'Logs Viewer', icon: 'logs' },
    ],
    [
      { to: '/config', label: 'Config Panel', icon: 'sliders' },
      ...(supportsPlugin
        ? [
            { to: '/plugins', label: 'Plugins', icon: 'plug' as const },
            { to: '/plugin-store', label: 'Plugin Store', icon: 'store' as const },
          ]
        : []),
      { to: '/system', label: 'Management Center Info', icon: 'server' },
    ],
  ];

  return (
    <div className={cx(s.shell, collapsed && s.collapsed)}>
      <aside className={s.sidebar}>
        <div className={s.brand}>
          <Logo />
          {!collapsed && <span className={s.brandName}>prox</span>}
        </div>
        <nav className={s.nav} aria-label="Main">
          {groups.map((group, index) => (
            <div key={index} className={s.navGroup}>
              {group.map((item) => (
                <NavLink
                  key={item.to}
                  to={item.to}
                  end={item.to === '/'}
                  title={collapsed ? item.label : undefined}
                  className={({ isActive }) => cx(s.navItem, isActive && s.navItemActive)}
                >
                  <Icon name={item.icon} size={18} />
                  {!collapsed && <span className={s.navLabel}>{item.label}</span>}
                  {!collapsed && item.badge !== undefined && (
                    <span className={s.navBadge}>{item.badge}</span>
                  )}
                </NavLink>
              ))}
            </div>
          ))}
        </nav>
        <button
          type="button"
          className={s.collapse}
          aria-label={collapsed ? 'Expand sidebar' : 'Collapse sidebar'}
          onClick={() => setCollapsed((v) => !v)}
        >
          <Icon name={collapsed ? 'chevronRight' : 'chevronLeft'} size={16} />
        </button>
      </aside>
      <div className={s.main}>
        <div className={s.topbar}>
          <IconButton
            icon="refresh"
            label="Refresh"
            onClick={() => window.dispatchEvent(new Event('prox:refresh'))}
          />
          <IconButton
            icon={theme === 'dark' ? 'sun' : 'moon'}
            label={theme === 'dark' ? 'Light theme' : 'Dark theme'}
            onClick={toggle}
          />
          <IconButton icon="logout" label="Log out" onClick={logout} />
        </div>
        <main className={s.content}>
          <Outlet />
        </main>
      </div>
      <Toasts />
    </div>
  );
}
