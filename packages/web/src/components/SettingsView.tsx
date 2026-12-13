import { useCallback, useEffect, useMemo, useState } from 'react';
import { Bell, KeyRound, Lock, RefreshCw, Sparkles } from 'lucide-react';
import type {
  CreateNotificationRequest,
  CreateSecretRequest,
  NotificationChannel,
  Project,
  SecretMeta,
} from '../types/api';
import { api } from '../lib/api';
import { Button, Tabs } from './ui';
import {
  PROVIDER_SECRET_KEY_SET,
  ProvidersTab,
  sanitizeProviderToken,
} from './settings/ProvidersTab';
import { SecretsTab } from './settings/SecretsTab';
import { NotificationsTab } from './settings/NotificationsTab';
import { AccessTab } from './settings/AccessTab';

export { sanitizeProviderToken };

type SettingsTabId = 'providers' | 'secrets' | 'notifications' | 'access';

export interface SettingsViewProps {
  projects: Project[];
  secrets?: SecretMeta[];
  notifications?: NotificationChannel[];
  nowMs?: number;
  refreshing?: boolean;
  onRefresh?: () => void | Promise<void>;
  onCreateSecret?: (req: CreateSecretRequest) => Promise<void>;
  onDeleteSecret?: (id: string) => Promise<void>;
  onCreateNotification?: (req: CreateNotificationRequest) => Promise<void>;
  onDeleteNotification?: (id: string) => Promise<void>;
  onTestNotification?: (id: string) => Promise<void>;
}

export function SettingsView({
  projects,
  secrets: secretsProp,
  notifications: notificationsProp,
  nowMs: nowMsProp,
  refreshing = false,
  onRefresh,
  onCreateSecret,
  onDeleteSecret,
  onCreateNotification,
  onDeleteNotification,
  onTestNotification,
}: SettingsViewProps) {
  const [activeTab, setActiveTab] = useState<SettingsTabId>('providers');
  const [localSecrets, setLocalSecrets] = useState<SecretMeta[]>([]);
  const [localNotifications, setLocalNotifications] = useState<NotificationChannel[]>([]);
  const [localRefreshing, setLocalRefreshing] = useState(false);

  const isSecretsControlled = secretsProp !== undefined;
  const isNotificationsControlled = notificationsProp !== undefined;
  const secrets = isSecretsControlled ? secretsProp : localSecrets;
  const notifications = isNotificationsControlled ? notificationsProp : localNotifications;
  const nowMs = nowMsProp ?? Date.now();

  const loadUncontrolled = useCallback(async () => {
    if (isSecretsControlled && isNotificationsControlled) return;
    const tasks: Array<Promise<void>> = [];
    if (!isSecretsControlled) {
      tasks.push(
        api
          .listSecrets()
          .then((list) => setLocalSecrets(Array.isArray(list) ? list : []))
          .catch(() => undefined),
      );
    }
    if (!isNotificationsControlled) {
      tasks.push(
        api
          .listNotifications()
          .then((list) => setLocalNotifications(Array.isArray(list) ? list : []))
          .catch(() => undefined),
      );
    }
    await Promise.all(tasks);
  }, [isSecretsControlled, isNotificationsControlled]);

  // Load once on mount when running uncontrolled; never resets open tab forms or drawers.
  useEffect(() => {
    void loadUncontrolled();
  }, [loadUncontrolled]);

  const handleRefresh = useCallback(async () => {
    setLocalRefreshing(true);
    try {
      await Promise.all([Promise.resolve(onRefresh?.()), loadUncontrolled()]);
    } finally {
      setLocalRefreshing(false);
    }
  }, [onRefresh, loadUncontrolled]);

  const handleCreateSecret = useCallback(
    async (req: CreateSecretRequest) => {
      if (onCreateSecret) {
        await onCreateSecret(req);
        return;
      }
      const created = await api.createSecret(req);
      setLocalSecrets((prev) => [created, ...prev.filter((s) => s.id !== created.id)]);
    },
    [onCreateSecret],
  );

  const handleDeleteSecret = useCallback(
    async (id: string) => {
      if (onDeleteSecret) {
        await onDeleteSecret(id);
        return;
      }
      await api.deleteSecret(id);
      setLocalSecrets((prev) => prev.filter((s) => s.id !== id));
    },
    [onDeleteSecret],
  );

  const handleCreateNotification = useCallback(
    async (req: CreateNotificationRequest) => {
      if (onCreateNotification) {
        await onCreateNotification(req);
        return;
      }
      const created = await api.createNotification(req);
      setLocalNotifications((prev) => [created, ...prev]);
    },
    [onCreateNotification],
  );

  const handleDeleteNotification = useCallback(
    async (id: string) => {
      if (onDeleteNotification) {
        await onDeleteNotification(id);
        return;
      }
      await api.deleteNotification(id);
      setLocalNotifications((prev) => prev.filter((n) => n.id !== id));
    },
    [onDeleteNotification],
  );

  const handleTestNotification = useCallback(
    async (id: string) => {
      if (onTestNotification) {
        await onTestNotification(id);
        return;
      }
      await api.testNotification(id);
    },
    [onTestNotification],
  );

  const customSecretCount = useMemo(
    () =>
      secrets.filter(
        (sec) => !(sec.scope === 'global' && PROVIDER_SECRET_KEY_SET.has(sec.key)),
      ).length,
    [secrets],
  );

  const isBusyRefreshing = refreshing || localRefreshing;

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      {/* Header + Underline Tabs */}
      <header className="shrink-0 border-b border-line-subtle bg-canvas">
        <div className="mx-auto max-w-4xl px-5 pt-5 sm:px-6">
          <div className="flex items-center justify-between gap-3 pb-3">
            <h1 className="text-[18px] font-semibold tracking-tight text-ink">Settings</h1>
            <Button
              variant="ghost"
              size="sm"
              loading={isBusyRefreshing}
              icon={<RefreshCw className="h-3.5 w-3.5" />}
              onClick={() => void handleRefresh()}
            >
              Refresh
            </Button>
          </div>

          <Tabs<SettingsTabId>
            variant="underline"
            size="md"
            ariaLabel="Settings sections"
            value={activeTab}
            onChange={setActiveTab}
            className="border-b-0 overflow-x-auto"
            items={[
              {
                id: 'providers',
                label: 'Agents & Providers',
                icon: <Sparkles className="h-3.5 w-3.5" />,
              },
              {
                id: 'secrets',
                label: 'Secrets',
                icon: <Lock className="h-3.5 w-3.5" />,
                count: customSecretCount > 0 ? customSecretCount : undefined,
              },
              {
                id: 'notifications',
                label: 'Notifications',
                icon: <Bell className="h-3.5 w-3.5" />,
                count: notifications.length > 0 ? notifications.length : undefined,
              },
              {
                id: 'access',
                label: 'Access',
                icon: <KeyRound className="h-3.5 w-3.5" />,
              },
            ]}
          />
        </div>
      </header>

      {/* Active Tab Content */}
      <div className="flex-1 overflow-y-auto">
        <div className="mx-auto max-w-4xl px-5 py-6 sm:px-6">
          {activeTab === 'providers' && (
            <ProvidersTab
              secrets={secrets}
              nowMs={nowMs}
              onCreateSecret={handleCreateSecret}
              onDeleteSecret={handleDeleteSecret}
            />
          )}

          {activeTab === 'secrets' && (
            <SecretsTab
              secrets={secrets}
              projects={projects}
              nowMs={nowMs}
              onCreateSecret={handleCreateSecret}
              onDeleteSecret={handleDeleteSecret}
            />
          )}

          {activeTab === 'notifications' && (
            <NotificationsTab
              notifications={notifications}
              onCreateNotification={handleCreateNotification}
              onDeleteNotification={handleDeleteNotification}
              onTestNotification={handleTestNotification}
            />
          )}

          {activeTab === 'access' && <AccessTab onRefresh={handleRefresh} />}
        </div>
      </div>
    </div>
  );
}
