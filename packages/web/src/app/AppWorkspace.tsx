import {
  Suspense,
  lazy,
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
} from 'react';
import { Loader2 } from 'lucide-react';
import {
  APIError,
  getAuthToken,
  getPreviewReturnToFromLocation,
  syncAuthCookie,
} from '../shared/api/client';
import { AuthModal } from '../shared/components/AuthModal';
import type {
  EnvironmentRunBridge,
  ProjectBlueprintExtension,
  SettingsExtensionTab,
} from '../shared/types/slots';
import { useHub } from '../hub/HubProvider';
import { ConnectDrawer } from '../hub/environments/ConnectDrawer';
import { CreateEnvironmentModal } from '../hub/environments/CreateEnvironmentModal';
import { EnvironmentDetailView } from '../hub/environments/EnvironmentDetailView';
import { EnvironmentsView } from '../hub/environments/EnvironmentsView';
import { AddNodeDrawer } from '../hub/fleet/AddNodeDrawer';
import { FleetView } from '../hub/fleet/FleetView';
import { ProjectsView } from '../hub/projects/ProjectsView';
import { HubSettingsView } from '../hub/settings/HubSettingsView';
import type { Environment, Project } from '../hub/types';
import { AppShell } from './AppShell';
import { useCapabilities } from './CapabilityContext';
import { useAppRouter, type NavSection } from './router';

// Layer 2 (Autonomous Control Tower) & Layer 3 (Brain Core) are loaded ONLY via
// dynamic import() when serverInfo.capabilities reports them enabled.
const LazyAutonomousModule = lazy(() => import('../autonomous/AutonomousModule'));
const LazyBrainModule = lazy(() => import('../brain/BrainModule'));

export interface AppWorkspaceProps {
  authRequired: boolean;
  authModalOpen: boolean;
  hasAuthToken: boolean;
  bannerError: string | null;
  onOpenAuth: () => void;
  onCloseAuth: () => void;
  onAuthSaved: () => void;
  onClearError: () => void;
  onApiError: (err: unknown, silent?: boolean) => void;
}

export function AppWorkspace({
  authRequired,
  authModalOpen,
  hasAuthToken,
  bannerError,
  onOpenAuth,
  onCloseAuth,
  onAuthSaved,
  onClearError,
  onApiError,
}: AppWorkspaceProps) {
  const {
    serverInfo,
    loaded: capabilitiesLoaded,
    autonomousEnabled,
    brainEnabled,
    previewWildcardDomain,
    refreshServerInfo,
    setServerInfo,
  } = useCapabilities();
  const hub = useHub();
  const { route, navigate } = useAppRouter();

  const [nowMs, setNowMs] = useState(() => Date.now());
  const [mobileMenuOpen, setMobileMenuOpen] = useState(false);
  const [bannerNotice, setBannerNotice] = useState<string | null>(null);
  const [refreshing, setRefreshing] = useState(false);

  // Layer 1 modals & drawers
  const [createEnvOpen, setCreateEnvOpen] = useState(false);
  const [createEnvProject, setCreateEnvProject] = useState<Project | null>(null);
  const [connectEnvId, setConnectEnvId] = useState<string | null>(null);
  const [addNodeOpen, setAddNodeOpen] = useState(false);

  // Layer 2 IoC extension state (populated ONLY if LazyAutonomousModule mounts)
  const [autonomousNeedsAttention, setAutonomousNeedsAttention] = useState(false);
  const [runBridge, setRunBridge] = useState<EnvironmentRunBridge | undefined>(undefined);
  const [autonomousSettingsTabs, setAutonomousSettingsTabs] = useState<SettingsExtensionTab[]>([]);
  const [blueprintExtension, setBlueprintExtension] = useState<
    ProjectBlueprintExtension | undefined
  >(undefined);
  const [launchRunReq, setLaunchRunReq] = useState<{ envId: string | null; seq: number } | null>(
    null,
  );
  const launchSeqRef = useRef(0);

  // Layer 3 Brain Core IoC extension state (populated ONLY if LazyBrainModule mounts)
  const [brainSettingsTabs, setBrainSettingsTabs] = useState<SettingsExtensionTab[]>([]);
  const [brainUnreadCount, setBrainUnreadCount] = useState(0);
  const [brainPendingOverseeCount, setBrainPendingOverseeCount] = useState(0);
  const [brainLiveConnected, setBrainLiveConnected] = useState(false);

  const extraSettingsTabs = useMemo<SettingsExtensionTab[]>(
    () => [
      ...(brainEnabled ? brainSettingsTabs : []),
      ...(autonomousEnabled ? autonomousSettingsTabs : []),
    ],
    [brainEnabled, brainSettingsTabs, autonomousEnabled, autonomousSettingsTabs],
  );

  const previewReturnTo = useMemo(() => getPreviewReturnToFromLocation(), []);

  // Complete preview SSO bounce automatically if already authenticated with a valid token
  useEffect(() => {
    if (previewReturnTo && capabilitiesLoaded && serverInfo && !authRequired) {
      syncAuthCookie();
      window.location.assign(previewReturnTo);
    }
  }, [previewReturnTo, capabilitiesLoaded, serverInfo, authRequired]);

  useEffect(() => {
    const tick = () => {
      if (typeof document !== 'undefined' && document.hidden) return;
      setNowMs(Date.now());
    };
    const onVisibility = () => {
      if (typeof document !== 'undefined' && !document.hidden) {
        setNowMs(Date.now());
      }
    };
    const timer = window.setInterval(tick, 1000);
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, []);

  // Clear L2 slot contributions & guard /autonomous/* routes whenever autonomous mode is off
  useEffect(() => {
    if (!autonomousEnabled) {
      setAutonomousNeedsAttention(false);
      setRunBridge(undefined);
      setAutonomousSettingsTabs([]);
      setBlueprintExtension(undefined);
      if (capabilitiesLoaded && route.space === 'autonomous') {
        navigate({ space: 'hub', section: 'environments', envId: null }, { replace: true });
        setBannerNotice('Autonomous Control Tower is disabled on this server.');
      }
    }
  }, [autonomousEnabled, capabilitiesLoaded, route.space, navigate]);

  // Clear L3 Brain slot contributions & guard /brain/* routes whenever brain mode is off
  useEffect(() => {
    if (!brainEnabled) {
      setBrainSettingsTabs([]);
      setBrainUnreadCount(0);
      setBrainPendingOverseeCount(0);
      setBrainLiveConnected(false);
      if (capabilitiesLoaded && route.space === 'brain') {
        navigate({ space: 'hub', section: 'environments', envId: null }, { replace: true });
        setBannerNotice('Brain Core is disabled on this server.');
      }
    }
  }, [brainEnabled, capabilitiesLoaded, route.space, navigate]);

  // Context-aware Cmd/Ctrl+N shortcut: New Environment in Hub, New Run in Autonomous
  useEffect(() => {
    const onKeyDown = (e: KeyboardEvent) => {
      if (!(e.metaKey || e.ctrlKey) || e.altKey || e.shiftKey) return;
      if (e.key.toLowerCase() !== 'n') return;
      const target = e.target as HTMLElement | null;
      if (
        target &&
        (target.tagName === 'INPUT' ||
          target.tagName === 'TEXTAREA' ||
          target.tagName === 'SELECT' ||
          target.isContentEditable)
      ) {
        return;
      }
      e.preventDefault();
      if (route.space === 'autonomous' && autonomousEnabled) {
        launchSeqRef.current += 1;
        setLaunchRunReq({ envId: null, seq: launchSeqRef.current });
      } else {
        setCreateEnvProject(null);
        setCreateEnvOpen(true);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [route.space, autonomousEnabled]);

  const handleSelectSection = useCallback(
    (section: NavSection) => {
      if (section === 'environments') {
        navigate({ space: 'hub', section: 'environments', envId: null });
      } else if (section === 'projects') {
        navigate({ space: 'hub', section: 'projects', projectId: null });
      } else if (section === 'fleet') {
        navigate({ space: 'hub', section: 'fleet' });
      } else if (section === 'settings') {
        navigate({ space: 'hub', section: 'settings' });
      } else if (section === 'runs' && autonomousEnabled) {
        navigate({ space: 'autonomous', section: 'runs', runId: null });
      } else if (section === 'automations' && autonomousEnabled) {
        navigate({ space: 'autonomous', section: 'automations' });
      } else if (section === 'brain' && brainEnabled) {
        navigate({ space: 'brain', section: 'brain', threadId: null });
      } else if (section === 'brain_circuits' && brainEnabled) {
        navigate({ space: 'brain', section: 'brain_circuits', flowId: null });
      } else if (section === 'brain_studio' && brainEnabled) {
        navigate({ space: 'brain', section: 'brain_studio' });
      }
    },
    [navigate, autonomousEnabled, brainEnabled],
  );

  const handleManualRefresh = useCallback(async () => {
    setRefreshing(true);
    try {
      await Promise.all([hub.refreshHub(false), hub.refreshSecrets(true)]);
    } finally {
      setRefreshing(false);
    }
  }, [hub]);

  const handleAutonomousDisabledDetected = useCallback(() => {
    void refreshServerInfo();
    navigate({ space: 'hub', section: 'environments', envId: null }, { replace: true });
    setBannerNotice('Autonomous Control Tower is disabled on this server.');
  }, [refreshServerInfo, navigate]);

  const handleBrainDisabledDetected = useCallback(() => {
    void refreshServerInfo();
    navigate({ space: 'hub', section: 'environments', envId: null }, { replace: true });
    setBannerNotice('Brain Core is disabled on this server.');
  }, [refreshServerInfo, navigate]);

  const autonomousCallbacks = useMemo(
    () => ({
      onNeedsAttentionChange: setAutonomousNeedsAttention,
      onRunBridgeChange: setRunBridge,
      onSettingsTabsChange: setAutonomousSettingsTabs,
      onBlueprintExtensionChange: (ext: ProjectBlueprintExtension) =>
        setBlueprintExtension(() => ext),
      onAutonomousDisabledDetected: handleAutonomousDisabledDetected,
    }),
    [handleAutonomousDisabledDetected],
  );

  const brainCallbacks = useMemo(
    () => ({
      onSettingsTabsChange: setBrainSettingsTabs,
      onUnreadCountChange: setBrainUnreadCount,
      onPendingOverseeCountChange: setBrainPendingOverseeCount,
      onLiveConnectedChange: setBrainLiveConnected,
      onBrainDisabledDetected: handleBrainDisabledDetected,
    }),
    [handleBrainDisabledDetected],
  );

  const connectEnv = useMemo(
    () => (connectEnvId ? hub.environments.find((e) => e.id === connectEnvId) ?? null : null),
    [connectEnvId, hub.environments],
  );

  const selectedDetailEnv = useMemo(
    () =>
      route.section === 'environments' && route.envId
        ? hub.environments.find((e) => e.id === route.envId) ?? null
        : null,
    [route, hub.environments],
  );

  const handleOpenConnect = useCallback((env: Environment) => {
    setConnectEnvId(env.id);
  }, []);

  const handleNavigateRun = useCallback(
    (runId: string | null, tab?: string) => {
      navigate({ space: 'autonomous', section: 'runs', runId, tab });
    },
    [navigate],
  );

  const handleNavigateEnvironment = useCallback(
    (envId: string, tab?: string) => {
      navigate({ space: 'hub', section: 'environments', envId, tab });
    },
    [navigate],
  );

  const handleNavigateEnvironmentOnly = useCallback(
    (envId: string) => {
      navigate({ space: 'hub', section: 'environments', envId });
    },
    [navigate],
  );

  const handleOpenMobileRail = useCallback(() => {
    setMobileMenuOpen(true);
  }, []);

  const handleNavigateBrainThread = useCallback(
    (threadId: string | null) => {
      navigate({ space: 'brain', section: 'brain', threadId });
    },
    [navigate],
  );

  const handleNavigateBrainCircuits = useCallback(
    (opts?: {
      flowId?: string | null;
      threadId?: string | null;
      calibrationCaseId?: string | null;
    }) => {
      navigate({
        space: 'brain',
        section: 'brain_circuits',
        flowId: opts?.flowId ?? null,
        threadId: opts?.threadId ?? null,
        calibrationCaseId: opts?.calibrationCaseId ?? null,
      });
    },
    [navigate],
  );

  const handleNavigateBrainStudio = useCallback(
    (tab?: string) => {
      navigate({ space: 'brain', section: 'brain_studio', tab });
    },
    [navigate],
  );

  const handleNavigateSlackSettings = useCallback(() => {
    navigate({ space: 'hub', section: 'settings', tab: 'slack' });
  }, [navigate]);

  const handleNavigateCredentialsSettings = useCallback(() => {
    navigate({ space: 'hub', section: 'settings', tab: 'credentials' });
  }, [navigate]);

  const handleNavigateBrainInbox = useCallback(() => {
    navigate({ space: 'brain', section: 'brain', threadId: null });
  }, [navigate]);

  const handleTogglePublicPreviews = useCallback(
    async (envId: string, next: boolean) => {
      return hub.updateEnvironment(envId, { public_previews: next });
    },
    [hub],
  );

  const handleHibernate = useCallback(
    async (envId: string, force = false) => {
      await hub.hibernateEnvironment(envId, force);
    },
    [hub],
  );

  const handleResume = useCallback(
    async (envId: string) => {
      await hub.resumeEnvironment(envId);
    },
    [hub],
  );

  const handleForceStop = useCallback(
    async (envId: string) => {
      await hub.stopEnvironment(envId, true);
    },
    [hub],
  );

  const handleDeleteEnv = useCallback(
    async (envId: string, force = false) => {
      await hub.deleteEnvironment(envId, force);
    },
    [hub],
  );

  const handleCreateSecret = useCallback(
    async (req: Parameters<typeof hub.createSecret>[0]) => {
      await hub.createSecret(req);
    },
    [hub],
  );

  const handleL2ApiError = useCallback(
    (err: unknown, silent = false) => {
      if (err instanceof APIError && (err.status === 501 || err.code === 'autonomous_disabled')) {
        handleAutonomousDisabledDetected();
        return;
      }
      onApiError(err, silent);
    },
    [handleAutonomousDisabledDetected, onApiError],
  );

  return (
    <AppShell
      activeSection={route.section}
      autonomousEnabled={autonomousEnabled}
      autonomousNeedsAttention={autonomousNeedsAttention}
      brainEnabled={brainEnabled}
      brainUnreadCount={brainUnreadCount}
      brainPendingOverseeCount={brainPendingOverseeCount}
      brainLiveConnected={brainLiveConnected}
      serverInfo={serverInfo}
      hasAuthToken={hasAuthToken}
      mobileMenuOpen={mobileMenuOpen}
      bannerError={bannerError}
      bannerNotice={bannerNotice}
      hideMobileTopBar={route.section === 'runs'}
      onSelectSection={handleSelectSection}
      onOpenAuth={onOpenAuth}
      onOpenMobileMenu={() => setMobileMenuOpen(true)}
      onCloseMobileMenu={() => setMobileMenuOpen(false)}
      onDismissError={onClearError}
      onDismissNotice={() => setBannerNotice(null)}
    >
      {/* LAYER 1: ENVIRONMENT HUB VIEWS */}
      {route.section === 'environments' && !route.envId && (
        <EnvironmentsView
          environments={hub.environments}
          projects={hub.projects}
          nodes={hub.nodes}
          nowMs={nowMs}
          hasAuthToken={hasAuthToken}
          refreshing={refreshing}
          runBridge={autonomousEnabled ? runBridge : undefined}
          onRefresh={() => void handleManualRefresh()}
          onOpenCreate={() => {
            setCreateEnvProject(null);
            setCreateEnvOpen(true);
          }}
          onSelectEnvironment={handleNavigateEnvironment}
          onOpenConnect={handleOpenConnect}
          onHibernate={handleHibernate}
          onResume={handleResume}
          onForceStop={handleForceStop}
          onDelete={handleDeleteEnv}
        />
      )}

      {route.section === 'environments' && route.envId && (
        <EnvironmentDetailView
          environmentId={route.envId}
          initialEnvironment={selectedDetailEnv}
          initialTab={route.tab}
          projects={hub.projects}
          nodes={hub.nodes}
          nowMs={nowMs}
          hasAuthToken={hasAuthToken}
          runBridge={autonomousEnabled ? runBridge : undefined}
          onTabChange={(tab) => handleNavigateEnvironment(route.envId!, tab)}
          onBack={() => navigate({ space: 'hub', section: 'environments', envId: null })}
          onOpenConnect={handleOpenConnect}
          onEnvironmentUpdated={hub.upsertEnvironment}
          onTogglePublicPreviews={handleTogglePublicPreviews}
          onHibernate={handleHibernate}
          onResume={handleResume}
          onForceStop={handleForceStop}
          onDelete={handleDeleteEnv}
        />
      )}

      {route.section === 'projects' && (
        <ProjectsView
          projects={hub.projects}
          nodes={hub.nodes}
          environments={hub.environments}
          secrets={hub.secrets}
          selectedProjectId={route.projectId}
          initialTab={route.tab}
          nowMs={nowMs}
          blueprintExtension={autonomousEnabled ? blueprintExtension : undefined}
          onSelectProject={(projectId, tab) =>
            navigate({ space: 'hub', section: 'projects', projectId, tab })
          }
          onCreateProject={hub.createProject}
          onUpdateProject={hub.updateProject}
          onCreateSecret={handleCreateSecret}
          onDeleteSecret={hub.deleteSecret}
          onLaunchEnvironmentForProject={(proj) => {
            setCreateEnvProject(proj);
            setCreateEnvOpen(true);
          }}
          onSelectEnvironment={(envId) => handleNavigateEnvironment(envId)}
          onRefreshProjects={() => hub.refreshHub(false)}
        />
      )}

      {route.section === 'fleet' && (
        <FleetView
          nodes={hub.nodes}
          serverInfo={serverInfo}
          nowMs={nowMs}
          refreshing={refreshing}
          onRefresh={() => void handleManualRefresh()}
          onOpenAddNode={() => setAddNodeOpen(true)}
        />
      )}

      {route.section === 'settings' && (
        <HubSettingsView
          projects={hub.projects}
          secrets={hub.secrets}
          nowMs={nowMs}
          initialTab={route.tab}
          extraTabs={extraSettingsTabs}
          refreshing={refreshing}
          onTabChange={(tab) => navigate({ space: 'hub', section: 'settings', tab })}
          onRefresh={() => hub.refreshSecrets(false)}
          onCreateSecret={handleCreateSecret}
          onDeleteSecret={hub.deleteSecret}
        />
      )}

      {/* LAYER 2: AUTONOMOUS CONTROL TOWER (Lazy-mounted ONLY when autonomousEnabled === true) */}
      {autonomousEnabled && (
        <Suspense
          fallback={
            route.space === 'autonomous' ? (
              <div className="flex flex-1 items-center justify-center gap-2 text-[13px] text-ink-muted">
                <Loader2 className="h-4 w-4 animate-spin" />
                Loading Control Tower…
              </div>
            ) : null
          }
        >
          <LazyAutonomousModule
            activeSection={
              route.section === 'runs'
                ? 'runs'
                : route.section === 'automations'
                  ? 'automations'
                  : 'background'
            }
            selectedRunId={route.section === 'runs' ? route.runId : null}
            initialRunTab={route.section === 'runs' ? route.tab : undefined}
            launchEnvIdRequest={launchRunReq}
            authRequired={authRequired}
            hasAuthToken={Boolean(getAuthToken()) || hasAuthToken}
            nowMs={nowMs}
            nodes={hub.nodes}
            projects={hub.projects}
            environments={hub.environments}
            callbacks={autonomousCallbacks}
            onNavigateRun={handleNavigateRun}
            onNavigateEnvironment={handleNavigateEnvironmentOnly}
            onOpenConnectEnvironment={handleOpenConnect}
            onUpsertEnvironment={hub.upsertEnvironment}
            onHibernateEnvironment={handleHibernate}
            onResumeEnvironment={handleResume}
            onRefreshHub={hub.refreshHub}
            onOpenMobileRail={handleOpenMobileRail}
            onApiError={handleL2ApiError}
          />
        </Suspense>
      )}

      {/* LAYER 3: BRAIN CORE (Lazy-mounted ONLY when brainEnabled === true) */}
      {brainEnabled && (
        <Suspense
          fallback={
            route.space === 'brain' ? (
              <div className="flex flex-1 items-center justify-center gap-2 text-[13px] text-ink-muted">
                <Loader2 className="h-4 w-4 animate-spin" />
                Loading Brain Core…
              </div>
            ) : null
          }
        >
          <LazyBrainModule
            activeSection={route.space === 'brain' ? route.section : 'background'}
            selectedThreadId={route.section === 'brain' ? route.threadId : null}
            selectedFlowId={route.section === 'brain_circuits' ? route.flowId : null}
            simulateThreadId={route.section === 'brain_circuits' ? route.threadId ?? null : null}
            simulateCaseId={
              route.section === 'brain_circuits' ? route.calibrationCaseId ?? null : null
            }
            studioTab={route.section === 'brain_studio' ? route.tab : undefined}
            projects={hub.projects}
            authRequired={authRequired}
            nowMs={nowMs}
            callbacks={brainCallbacks}
            onNavigateThread={handleNavigateBrainThread}
            onNavigateCircuits={handleNavigateBrainCircuits}
            onNavigateStudio={handleNavigateBrainStudio}
            onNavigateEnvironment={handleNavigateEnvironmentOnly}
            onNavigateRun={autonomousEnabled ? handleNavigateRun : undefined}
            onNavigateSlackSettings={handleNavigateSlackSettings}
            onNavigateCredentialsSettings={handleNavigateCredentialsSettings}
            onNavigateBrainInbox={handleNavigateBrainInbox}
            onApiError={onApiError}
          />
        </Suspense>
      )}

      {/* LAYER 1 MODALS & DRAWERS */}
      <CreateEnvironmentModal
        open={createEnvOpen}
        nodes={hub.nodes}
        projects={hub.projects}
        initialProject={createEnvProject}
        previewWildcardDomain={previewWildcardDomain}
        onClose={() => {
          setCreateEnvOpen(false);
          setCreateEnvProject(null);
        }}
        onCreateEnvironment={hub.createEnvironment}
        onCreated={(created) => handleNavigateEnvironment(created.id)}
      />

      <ConnectDrawer
        open={Boolean(connectEnv)}
        environment={connectEnv}
        hasAuthToken={hasAuthToken}
        onClose={() => setConnectEnvId(null)}
        onResume={handleResume}
      />

      <AddNodeDrawer
        open={addNodeOpen}
        nodes={hub.nodes}
        nowMs={nowMs}
        initialServerInfo={serverInfo}
        onClose={() => setAddNodeOpen(false)}
        onRefreshFleet={() => void hub.refreshHub(true)}
        onServerInfoLoaded={setServerInfo}
      />

      <AuthModal
        open={authModalOpen}
        required={authRequired}
        returnTo={previewReturnTo}
        onClose={onCloseAuth}
        onSaved={onAuthSaved}
      />
    </AppShell>
  );
}
