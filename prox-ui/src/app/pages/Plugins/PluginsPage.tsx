import { PageHeader } from '~/components/ui';

export function PluginsPage({ view }: { view: 'installed' | 'store' }) {
  return <PageHeader title={view === 'store' ? 'Plugin Store' : 'Plugins'} />;
}
