import { useEffect, useState, type ReactNode } from 'react';
import { NavLink, Outlet, useLocation } from 'react-router-dom';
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
  /** Label in the phone tab bar, where the full one does not fit. */
  short?: string;
}

/** Pages in the phone tab bar; the rest live behind More. */
const TABS = ['/', '/quota', '/auth-files', '/logs'];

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
  const { pathname } = useLocation();
  const [sheetOpen, setSheetOpen] = useState(false);
  useEffect(() => setSheetOpen(false), [pathname]);

  const groups: NavItem[][] = [
    [
      { to: '/', label: 'Dashboard', icon: 'dashboard', short: 'Home' },
      { to: '/quick-start', label: 'Quick Start', icon: 'zap' },
    ],
    [
      { to: '/ai-providers', label: 'AI Providers', icon: 'providers' },
      {
        to: '/auth-files',
        label: 'Auth Files',
        icon: 'shield',
        short: 'Accounts',
        badge: credentials.data?.length ?? undefined,
      },
      { to: '/oauth', label: 'OAuth Login', icon: 'user' },
    ],
    [
      { to: '/quota', label: 'Quota Management', icon: 'gauge', short: 'Quota' },
      { to: '/model-usage', label: 'Model Limits', icon: 'activity' },
      { to: '/logs', label: 'Logs Viewer', icon: 'logs', short: 'Logs' },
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
  const items = groups.flat();
  const tabs = TABS.map((to) => items.find((item) => item.to === to)).filter((item) => item !== undefined);
  const inSheet = !TABS.includes(pathname);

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
          <div className={s.topbarBrand}>
            <Logo size={30} />
            <span className={s.brandName}>prox</span>
          </div>
          <div className={s.topbarActions}>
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
        </div>
        <main className={s.content}>
          <Outlet />
        </main>
      </div>
      <nav className={s.tabbar} aria-label="Pages">
        {tabs.map((item) => (
          <NavLink
            key={item.to}
            to={item.to}
            end={item.to === '/'}
            className={({ isActive }) => cx(s.tab, isActive && !sheetOpen && s.tabActive)}
          >
            <Icon name={item.icon} size={21} />
            <span>{item.short ?? item.label}</span>
          </NavLink>
        ))}
        <button
          type="button"
          className={cx(s.tab, (sheetOpen || inSheet) && s.tabActive)}
          aria-expanded={sheetOpen}
          onClick={() => setSheetOpen((open) => !open)}
        >
          <Icon name="more" size={21} />
          <span>More</span>
        </button>
      </nav>
      {sheetOpen && (
        <div className={s.sheetScrim} onClick={() => setSheetOpen(false)}>
          <nav className={s.sheet} aria-label="All pages" onClick={(e) => e.stopPropagation()}>
            {groups.map((group, index) => (
              <div key={index} className={s.sheetGroup}>
                {group.map((item) => (
                  <NavLink
                    key={item.to}
                    to={item.to}
                    end={item.to === '/'}
                    onClick={() => setSheetOpen(false)}
                    className={({ isActive }) => cx(s.sheetItem, isActive && s.sheetItemActive)}
                  >
                    <Icon name={item.icon} size={20} />
                    <span className={s.sheetLabel}>{item.label}</span>
                    {item.badge !== undefined && <span className={s.sheetBadge}>{item.badge}</span>}
                  </NavLink>
                ))}
              </div>
            ))}
          </nav>
        </div>
      )}
      <Toasts />
    </div>
  );
}
