import { useMemo, useState } from 'react';
import { KeyRound, Lock, RefreshCw, Shield } from 'lucide-react';
import { PROVIDER_SECRET_KEY_SET } from '../../shared/lib/secrets';
import type { SettingsExtensionTab } from '../../shared/types/slots';
import { Button, Tabs, type TabItem } from '../../shared/components/ui';
import type { CreateSecretRequest, Project, SecretMeta } from '../types';
import { AccessTab } from './AccessTab';
import { CredentialsTab } from './CredentialsTab';
import { VaultSecretsTab } from './VaultSecretsTab';

export interface HubSettingsViewProps {
  projects: Project[];
  secrets: SecretMeta[];
  nowMs: number;
  initialTab?: string;
  extraTabs?: SettingsExtensionTab[];
  refreshing?: boolean;
  onTabChange?: (tabId: string) => void;
  onRefresh: () => void | Promise<void>;
  onCreateSecret: (req: CreateSecretRequest) => Promise<void>;
  onDeleteSecret: (id: string) => Promise<void>;
}

export function HubSettingsView({
  projects,
  secrets,
  nowMs,
  initialTab,
  extraTabs = [],
  refreshing = false,
  onTabChange,
  onRefresh,
  onCreateSecret,
  onDeleteSecret,
}: HubSettingsViewProps) {
  const [localRefreshing, setLocalRefreshing] = useState(false);

  const customSecretCount = useMemo(
    () =>
      secrets.filter(
        (sec) => !(sec.scope === 'global' && PROVIDER_SECRET_KEY_SET.has(sec.key)),
      ).length,
    [secrets],
  );

  const tabs = useMemo<TabItem<string>[]>(() => {
    const base: TabItem<string>[] = [
      {
        id: 'vault',
        label: 'Vault & Secrets',
        icon: <Lock className="h-3.5 w-3.5" />,
        count: customSecretCount > 0 ? customSecretCount : undefined,
      },
      {
        id: 'credentials',
        label: 'Git & Credentials',
        icon: <Shield className="h-3.5 w-3.5" />,
      },
      {
        id: 'access',
        label: 'Access',
        icon: <KeyRound className="h-3.5 w-3.5" />,
      },
    ];
    for (const ext of extraTabs) {
      base.push({
        id: ext.id,
        label: ext.label,
        icon: ext.icon,
        count: ext.count,
      });
    }
    return base;
  }, [customSecretCount, extraTabs]);

  const validTabIds = useMemo(() => new Set(tabs.map((t) => t.id)), [tabs]);
  const resolveTabId = (candidate?: string): string | undefined => {
    if (!candidate) return undefined;
    if (validTabIds.has(candidate)) return candidate;
    if (
      (candidate === 'slack' || candidate === 'github') &&
      validTabIds.has('sources')
    ) {
      return 'sources';
    }
    return undefined;
  };
  const [internalTab, setInternalTab] = useState<string>(initialTab || 'vault');
  const activeTab =
    resolveTabId(initialTab) ?? resolveTabId(internalTab) ?? 'vault';

  const handleSelectTab = (next: string) => {
    setInternalTab(next);
    onTabChange?.(next);
  };

  const activeExtra = extraTabs.find((t) => t.id === activeTab);

  const handleRefresh = async () => {
    setLocalRefreshing(true);
    try {
      await Promise.all([
        Promise.resolve(onRefresh()),
        activeExtra?.onRefresh ? Promise.resolve(activeExtra.onRefresh()) : Promise.resolve(),
      ]);
    } finally {
      setLocalRefreshing(false);
    }
  };

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      <header className="shrink-0 border-b border-line-subtle bg-canvas">
        <div className="mx-auto max-w-4xl px-5 pt-5 sm:px-6">
          <div className="flex items-center justify-between gap-3 pb-3">
            <h1 className="text-[18px] font-semibold tracking-tight text-ink">Settings</h1>
            <Button
              variant="ghost"
              size="sm"
              loading={refreshing || localRefreshing}
              icon={<RefreshCw className="h-3.5 w-3.5" />}
              onClick={() => void handleRefresh()}
            >
              Refresh
            </Button>
          </div>

          <Tabs<string>
            variant="underline"
            size="md"
            ariaLabel="Settings sections"
            value={activeTab}
            onChange={handleSelectTab}
            className="overflow-x-auto border-b-0"
            items={tabs}
          />
        </div>
      </header>

      <div className="flex-1 overflow-y-auto">
        <div className="mx-auto max-w-4xl px-5 py-6 sm:px-6">
          {activeTab === 'vault' && (
            <VaultSecretsTab
              secrets={secrets}
              projects={projects}
              nowMs={nowMs}
              onCreateSecret={onCreateSecret}
              onDeleteSecret={onDeleteSecret}
            />
          )}

          {activeTab === 'credentials' && (
            <CredentialsTab
              secrets={secrets}
              nowMs={nowMs}
              onCreateSecret={onCreateSecret}
              onDeleteSecret={onDeleteSecret}
              onRefreshSecrets={onRefresh}
            />
          )}

          {activeTab === 'access' && <AccessTab onRefresh={handleRefresh} />}

          {activeExtra && activeExtra.render()}
        </div>
      </div>
    </div>
  );
}
