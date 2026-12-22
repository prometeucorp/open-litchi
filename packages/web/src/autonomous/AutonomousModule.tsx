import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Bell } from 'lucide-react';
import type { Environment, Node, Project } from '../hub/types';
import { APIError } from '../shared/api/client';
import type {
  ActiveRunBadgeSummary,
  EnvironmentRunBridge,
  ProjectBlueprintExtension,
  SettingsExtensionTab,
} from '../shared/types/slots';
import { autonomousApi } from './api';
import { isRunActive, sortRunsATC } from './format';
import { AutomationsView } from './automations/AutomationsView';
import { ControlTowerView } from './runs/ControlTowerView';
import { NewRunModal } from './runs/NewRunModal';
import { getRunStateMeta } from './runs/RunStateBadge';
import { NotificationsTab } from './settings/NotificationsTab';
import { ProjectAutonomousSection } from './settings/ProjectAutonomousSection';
import type {
  AgentRun,
  Automation,
  CreateAutomationRequest,
  CreateNotificationRequest,
  CreateRunRequest,
  NotificationChannel,
  UpdateAutomationRequest,
} from './types';

export interface AutonomousHostCallbacks {
  onNeedsAttentionChange: (needsAttention: boolean) => void;
  onRunBridgeChange: (bridge: EnvironmentRunBridge) => void;
  onSettingsTabsChange: (tabs: SettingsExtensionTab[]) => void;
  onBlueprintExtensionChange: (ext: ProjectBlueprintExtension) => void;
  onAutonomousDisabledDetected: () => void;
}

export interface AutonomousModuleProps {
  activeSection: 'runs' | 'automations' | 'background';
  selectedRunId: string | null;
  initialRunTab?: string;
  launchEnvIdRequest: { envId: string | null; seq: number } | null;
  authRequired: boolean;
  hasAuthToken: boolean;
  nowMs: number;
  nodes: Node[];
  projects: Project[];
  environments: Environment[];
  callbacks: AutonomousHostCallbacks;
  onNavigateRun: (runId: string | null, tab?: string) => void;
  onNavigateEnvironment: (envId: string) => void;
  onOpenConnectEnvironment: (env: Environment) => void;
  onUpsertEnvironment: (env: Environment) => void;
  onHibernateEnvironment: (envId: string, force?: boolean) => Promise<void>;
  onResumeEnvironment: (envId: string) => Promise<void>;
  onRefreshHub: (silent?: boolean) => Promise<void>;
  onOpenMobileRail: () => void;
  onApiError: (err: unknown, silent?: boolean) => void;
}

export function AutonomousModule({
  activeSection,
  selectedRunId,
  initialRunTab,
  launchEnvIdRequest,
  authRequired,
  hasAuthToken,
  nowMs,
  nodes,
  projects,
  environments,
  callbacks,
  onNavigateRun,
  onNavigateEnvironment,
  onOpenConnectEnvironment,
  onUpsertEnvironment,
  onHibernateEnvironment,
  onResumeEnvironment,
  onRefreshHub,
  onOpenMobileRail,
  onApiError,
}: AutonomousModuleProps) {
  const [runs, setRuns] = useState<AgentRun[]>([]);
  const [automations, setAutomations] = useState<Automation[]>([]);
  const [notifications, setNotifications] = useState<NotificationChannel[]>([]);

  const [newRunOpen, setNewRunOpen] = useState(false);
  const [newRunEnvId, setNewRunEnvId] = useState<string | null>(null);

  const hasAutoSelectedRef = useRef(false);
  const callbacksRef = useRef(callbacks);
  callbacksRef.current = callbacks;
  const onNavigateRunRef = useRef(onNavigateRun);
  onNavigateRunRef.current = onNavigateRun;
  const activeSectionRef = useRef(activeSection);
  activeSectionRef.current = activeSection;
  const selectedRunIdRef = useRef(selectedRunId);
  selectedRunIdRef.current = selectedRunId;
  const lastRunBridgeJsonRef = useRef<string>('');

  const handleL2Error = useCallback(
    (err: unknown, silent = false) => {
      if (
        err instanceof APIError &&
        (err.status === 501 || err.code === 'autonomous_disabled')
      ) {
        callbacksRef.current.onAutonomousDisabledDetected();
        return;
      }
      onApiError(err, silent);
    },
    [onApiError],
  );

  const upsertRun = useCallback((updated: AgentRun) => {
    setRuns((prev) => {
      const idx = prev.findIndex((r) => r.id === updated.id);
      if (idx === -1) return [updated, ...prev];
      const next = [...prev];
      next[idx] = updated;
      return next;
    });
  }, []);

  const fetchRuns = useCallback(
    async (silent = true) => {
      try {
        const list = await autonomousApi.listRuns();
        const safe = Array.isArray(list) ? list : [];
        setRuns((prev) => {
          if (prev.length === safe.length && JSON.stringify(prev) === JSON.stringify(safe)) {
            return prev;
          }
          return safe;
        });
        if (
          activeSectionRef.current === 'runs' &&
          !selectedRunIdRef.current &&
          !hasAutoSelectedRef.current &&
          safe.length > 0
        ) {
          hasAutoSelectedRef.current = true;
          onNavigateRunRef.current(sortRunsATC(safe)[0].id);
        }
      } catch (err) {
        handleL2Error(err, silent);
      }
    },
    [handleL2Error],
  );

  const fetchMeta = useCallback(
    async (silent = true) => {
      try {
        const [autoList, notifList] = await Promise.all([
          autonomousApi.listAutomations().catch((err) => {
            if (err instanceof APIError && (err.status === 501 || err.code === 'autonomous_disabled')) {
              throw err;
            }
            return [] as Automation[];
          }),
          autonomousApi.listNotifications().catch((err) => {
            if (err instanceof APIError && (err.status === 501 || err.code === 'autonomous_disabled')) {
              throw err;
            }
            return [] as NotificationChannel[];
          }),
        ]);
        const safeAutos = Array.isArray(autoList) ? autoList : [];
        const safeNotifs = Array.isArray(notifList) ? notifList : [];
        setAutomations((prev) =>
          prev.length === safeAutos.length && JSON.stringify(prev) === JSON.stringify(safeAutos)
            ? prev
            : safeAutos,
        );
        setNotifications((prev) =>
          prev.length === safeNotifs.length && JSON.stringify(prev) === JSON.stringify(safeNotifs)
            ? prev
            : safeNotifs,
        );
      } catch (err) {
        handleL2Error(err, silent);
      }
    },
    [handleL2Error],
  );

  const fetchMetaRef = useRef(fetchMeta);
  fetchMetaRef.current = fetchMeta;

  useEffect(() => {
    if (authRequired) return;
    void fetchRuns(true);
    void fetchMeta(true);
    const timer = window.setInterval(() => {
      if (typeof document !== 'undefined' && document.hidden) return;
      void fetchRuns(true);
    }, 4000);
    const onVisibility = () => {
      if (typeof document !== 'undefined' && !document.hidden) {
        void fetchRuns(true);
      }
    };
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [authRequired, fetchRuns, fetchMeta]);

  useEffect(() => {
    if (
      activeSection === 'runs' &&
      !selectedRunId &&
      !hasAutoSelectedRef.current &&
      runs.length > 0
    ) {
      hasAutoSelectedRef.current = true;
      onNavigateRunRef.current(sortRunsATC(runs)[0].id);
    }
  }, [activeSection, selectedRunId, runs]);

  useEffect(() => {
    if (activeSection === 'automations') {
      void fetchMeta(false);
    }
  }, [activeSection, fetchMeta]);

  // Open NewRunModal when App triggers launch from Hub or Cmd+N in Autonomous space
  useEffect(() => {
    if (!launchEnvIdRequest) return;
    setNewRunEnvId(launchEnvIdRequest.envId);
    setNewRunOpen(true);
  }, [launchEnvIdRequest]);

  // Report attention badge to AppShell
  const needsAttention = useMemo(
    () => runs.some((r) => r.state === 'needs_human'),
    [runs],
  );
  useEffect(() => {
    callbacksRef.current.onNeedsAttentionChange(needsAttention);
  }, [needsAttention]);

  // Report linked run summaries & bridge handlers to Hub Environments views.
  // Prioritize active / ready_for_review runs via ATC priority first, then fall back
  // to the most recent terminal run (completed / failed / cancelled) per environment.
  const activeRunByEnvId = useMemo<Record<string, ActiveRunBadgeSummary>>(() => {
    const map: Record<string, ActiveRunBadgeSummary> = {};
    const orderedATC = sortRunsATC(runs);
    for (const run of orderedATC) {
      if (!run.environment_id || map[run.environment_id]) continue;
      if (isRunActive(run.state) || run.state === 'ready_for_review') {
        const meta = getRunStateMeta(run.state);
        map[run.environment_id] = {
          runId: run.id,
          label: meta.label,
          tone: meta.tone,
          needsAttention: run.state === 'needs_human',
          isActive: isRunActive(run.state),
        };
      }
    }
    const newestFirst = [...runs].sort(
      (a, b) =>
        (Date.parse(b.finished_at || b.created_at) || 0) -
        (Date.parse(a.finished_at || a.created_at) || 0),
    );
    for (const run of newestFirst) {
      if (!run.environment_id || map[run.environment_id]) continue;
      const meta = getRunStateMeta(run.state);
      map[run.environment_id] = {
        runId: run.id,
        label: meta.label,
        tone: meta.tone,
        needsAttention: false,
        isActive: false,
      };
    }
    return map;
  }, [runs]);

  useEffect(() => {
    const serialized = JSON.stringify(activeRunByEnvId);
    if (lastRunBridgeJsonRef.current === serialized) return;
    lastRunBridgeJsonRef.current = serialized;
    callbacksRef.current.onRunBridgeChange({
      onLaunchRun: (envId: string) => {
        setNewRunEnvId(envId);
        setNewRunOpen(true);
      },
      onInspectRun: (runId: string) => {
        onNavigateRunRef.current(runId);
      },
      activeRunByEnvId,
    });
  }, [activeRunByEnvId]);

  // Report Project blueprint extension slot
  useEffect(() => {
    const ext: ProjectBlueprintExtension = ({ yaml, onChangeYaml }) => (
      <ProjectAutonomousSection yaml={yaml} onChangeYaml={onChangeYaml} />
    );
    callbacksRef.current.onBlueprintExtensionChange(ext);
  }, []);

  // Notification handlers
  const handleCreateNotification = useCallback(async (req: CreateNotificationRequest) => {
    const created = await autonomousApi.createNotification(req);
    setNotifications((prev) => [created, ...prev]);
  }, []);

  const handleDeleteNotification = useCallback(async (id: string) => {
    await autonomousApi.deleteNotification(id);
    setNotifications((prev) => prev.filter((n) => n.id !== id));
  }, []);

  const handleTestNotification = useCallback(async (id: string) => {
    await autonomousApi.testNotification(id);
  }, []);

  // Report Settings Notifications tab to HubSettingsView
  useEffect(() => {
    callbacksRef.current.onSettingsTabsChange([
      {
        id: 'notifications',
        label: 'Notifications',
        icon: <Bell className="h-3.5 w-3.5" />,
        count: notifications.length > 0 ? notifications.length : undefined,
        onRefresh: () => fetchMetaRef.current(false),
        render: () => (
          <NotificationsTab
            notifications={notifications}
            onCreateNotification={handleCreateNotification}
            onDeleteNotification={handleDeleteNotification}
            onTestNotification={handleTestNotification}
          />
        ),
      },
    ]);
  }, [
    notifications,
    handleCreateNotification,
    handleDeleteNotification,
    handleTestNotification,
  ]);

  const handleCreateRun = useCallback(
    async (req: CreateRunRequest) => {
      const created = await autonomousApi.createRun(req);
      upsertRun(created);
      onNavigateRun(created.id);
      void onRefreshHub(true);
    },
    [upsertRun, onNavigateRun, onRefreshHub],
  );

  const handleDeleteRun = useCallback(
    async (runId: string, destroyEnvironment: boolean) => {
      await autonomousApi.deleteRun(runId, destroyEnvironment);
      setRuns((prev) => {
        const remaining = prev.filter((r) => r.id !== runId);
        onNavigateRun(remaining.length > 0 ? sortRunsATC(remaining)[0].id : null);
        return remaining;
      });
      if (destroyEnvironment) void onRefreshHub(true);
    },
    [onNavigateRun, onRefreshHub],
  );

  const handleCreateAutomation = useCallback(async (req: CreateAutomationRequest) => {
    const created = await autonomousApi.createAutomation(req);
    setAutomations((prev) => [created, ...prev]);
    return created;
  }, []);

  const handleUpdateAutomation = useCallback(
    async (id: string, req: UpdateAutomationRequest) => {
      const updated = await autonomousApi.updateAutomation(id, req);
      setAutomations((prev) => prev.map((a) => (a.id === id ? updated : a)));
      return updated;
    },
    [],
  );

  const handleDeleteAutomation = useCallback(async (id: string) => {
    await autonomousApi.deleteAutomation(id);
    setAutomations((prev) => prev.filter((a) => a.id !== id));
  }, []);

  const handleTriggerAutomation = useCallback(
    async (id: string) => {
      const res = await autonomousApi.triggerAutomation(id);
      const run =
        res && typeof res === 'object' && 'id' in res
          ? (res as AgentRun)
          : res && typeof res === 'object' && 'run' in res && res.run
            ? res.run
            : null;
      await Promise.all([fetchRuns(true), fetchMeta(true), onRefreshHub(true)]);
      if (run) {
        upsertRun(run);
        onNavigateRun(run.id);
      }
    },
    [fetchRuns, fetchMeta, onRefreshHub, upsertRun, onNavigateRun],
  );

  return (
    <>
      {activeSection === 'runs' && (
        <ControlTowerView
          runs={runs}
          environments={environments}
          nodes={nodes}
          selectedRunId={selectedRunId}
          initialTab={initialRunTab}
          nowMs={nowMs}
          hasAuthToken={hasAuthToken}
          onSelectRun={(id, tab) => onNavigateRun(id, tab)}
          onOpenNewRun={() => {
            setNewRunEnvId(null);
            setNewRunOpen(true);
          }}
          onOpenEnvironment={onNavigateEnvironment}
          onOpenConnectEnvironment={onOpenConnectEnvironment}
          onUpsertRun={upsertRun}
          onUpsertEnvironment={onUpsertEnvironment}
          onHibernateEnvironment={onHibernateEnvironment}
          onResumeEnvironment={onResumeEnvironment}
          onDeleteRun={handleDeleteRun}
          onOpenMobileRail={onOpenMobileRail}
          onApiError={handleL2Error}
        />
      )}

      {activeSection === 'automations' && (
        <AutomationsView
          automations={automations}
          projects={projects}
          nowMs={nowMs}
          onRefresh={() => fetchMeta(false)}
          onCreate={handleCreateAutomation}
          onUpdate={handleUpdateAutomation}
          onDelete={handleDeleteAutomation}
          onTrigger={handleTriggerAutomation}
        />
      )}

      <NewRunModal
        open={newRunOpen}
        nodes={nodes}
        projects={projects}
        environments={environments}
        initialEnvironmentId={newRunEnvId}
        onClose={() => {
          setNewRunOpen(false);
          setNewRunEnvId(null);
        }}
        onCreateRun={handleCreateRun}
      />
    </>
  );
}

export default AutonomousModule;
