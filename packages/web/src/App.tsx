import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Box,
  Clock,
  DollarSign,
  ExternalLink,
  FileDiff,
  GitBranch,
  GitPullRequest,
  Globe,
  Hand,
  Infinity as InfinityIcon,
  Loader2,
  Menu,
  MessageSquare,
  Monitor,
  Moon,
  Play,
  Server,
  Shield,
  Square,
  Terminal as TerminalIcon,
  Trash2,
  X,
  Zap,
} from 'lucide-react';
import type {
  Artifact,
  Automation,
  CreateAutomationRequest,
  CreateNotificationRequest,
  CreatePRRequest,
  CreateProjectRequest,
  CreateSecretRequest,
  CreateSessionRequest,
  Node,
  NotificationChannel,
  Preview,
  Project,
  SecretMeta,
  ServerInfo,
  Session,
  SessionDiffResponse,
  SessionEvent,
  UpdateAutomationRequest,
  UpdateProjectRequest,
  WSEventEnvelope,
} from './types/api';
import {
  APIError,
  api,
  buildEventsWsUrl,
  consumeHashToken,
  getAuthToken,
  syncAuthCookie,
} from './lib/api';
import {
  formatElapsed,
  formatMemMB,
  formatUSD,
  isSessionTerminal,
  sessionDisplayTitle,
  sortSessionsATC,
  triggerBadgeLabel,
} from './lib/format';
import { AddNodeModal } from './components/AddNodeModal';
import { ArtifactLightbox, type LightboxImage } from './components/ArtifactLightbox';
import { AuthModal } from './components/AuthModal';
import { AutomationsView } from './components/AutomationsView';
import { BrowserPanel } from './components/BrowserPanel';
import { CreatePRModal } from './components/CreatePRModal';
import { DiffPreviewPanel } from './components/DiffPreviewPanel';
import { FleetModal } from './components/FleetModal';
import { NewSessionModal } from './components/NewSessionModal';
import { ProjectsView } from './components/ProjectsView';
import { SettingsView } from './components/SettingsView';
import { Sidebar, type ActiveView } from './components/Sidebar';
import { StateBadge } from './components/StateBadge';
import { TerminalPanel } from './components/TerminalPanel';
import { Timeline } from './components/Timeline';

type RightTab = 'browser' | 'terminal' | 'diff';
type MobilePane = 'timeline' | 'right';

// Consume #token=... from the URL hash synchronously before any API request fires
consumeHashToken();

export function App() {
  const [activeView, setActiveView] = useState<ActiveView>('sessions');
  const [nodes, setNodes] = useState<Node[]>([]);
  const [projects, setProjects] = useState<Project[]>([]);
  const [sessions, setSessions] = useState<Session[]>([]);
  const [secrets, setSecrets] = useState<SecretMeta[]>([]);
  const [automations, setAutomations] = useState<Automation[]>([]);
  const [notifications, setNotifications] = useState<NotificationChannel[]>([]);
  const [serverInfo, setServerInfo] = useState<ServerInfo | null>(null);
  const [selectedSessionId, setSelectedSessionId] = useState<string | null>(null);

  // Active session live details
  const [activeSession, setActiveSession] = useState<Session | null>(null);
  const [events, setEvents] = useState<SessionEvent[]>([]);
  const [artifacts, setArtifacts] = useState<Artifact[]>([]);
  const [previews, setPreviews] = useState<Preview[]>([]);
  const [wsStatus, setWsStatus] = useState<'connecting' | 'connected' | 'disconnected'>('disconnected');

  // Diff state per session
  const [diffData, setDiffData] = useState<SessionDiffResponse | null>(null);
  const [diffLoading, setDiffLoading] = useState(false);
  const [diffError, setDiffError] = useState<string | null>(null);

  // UI chrome state
  const [rightTab, setRightTab] = useState<RightTab>('browser');
  const [mobilePane, setMobilePane] = useState<MobilePane>('timeline');
  const [mobileMenuOpen, setMobileMenuOpen] = useState(false);
  const [newSessionOpen, setNewSessionOpen] = useState(false);
  const [newSessionInitialProject, setNewSessionInitialProject] = useState<Project | null>(null);
  const [addNodeOpen, setAddNodeOpen] = useState(false);
  const [prModalOpen, setPrModalOpen] = useState(false);
  const [authModalOpen, setAuthModalOpen] = useState(false);
  const [authRequired, setAuthRequired] = useState(false);
  const [hasAuthToken, setHasAuthToken] = useState(() => {
    consumeHashToken();
    return Boolean(getAuthToken());
  });
  const [lightboxImage, setLightboxImage] = useState<LightboxImage | null>(null);
  const [refreshingFleet, setRefreshingFleet] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [hibernating, setHibernating] = useState(false);
  const [resuming, setResuming] = useState(false);
  const [destroying, setDestroying] = useState(false);
  const [confirmDestroy, setConfirmDestroy] = useState(false);
  const [bannerError, setBannerError] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());

  const lastSeqRef = useRef<number>(0);
  const hasAutoSelectedRef = useRef(false);
  const diffLoadedSessionRef = useRef<string | null>(null);
  const confirmTimerRef = useRef<number | null>(null);

  useEffect(() => {
    syncAuthCookie();
    return () => {
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
      }
    };
  }, []);

  // Live 1s clock for elapsed time and heartbeat timestamps
  useEffect(() => {
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  const handleApiError = useCallback((err: unknown, silent = false) => {
    if (err instanceof APIError && err.status === 401) {
      setAuthRequired(true);
      setAuthModalOpen(true);
      return;
    }
    if (!silent) {
      setBannerError(err instanceof Error ? err.message : 'Erro de comunicação com o servidor');
    }
  }, []);

  const fetchCoreData = useCallback(
    async (silent = false) => {
      try {
        const [nodeList, sessionList, projectList] = await Promise.all([
          api.listNodes(),
          api.listSessions(),
          api.listProjects(),
        ]);
        setNodes(Array.isArray(nodeList) ? nodeList : []);
        setSessions(Array.isArray(sessionList) ? sessionList : []);
        setProjects(Array.isArray(projectList) ? projectList : []);
        setAuthRequired(false);

        if (!hasAutoSelectedRef.current) {
          hasAutoSelectedRef.current = true;
          if (sessionList.length > 0) {
            const top = sortSessionsATC(sessionList)[0];
            setSelectedSessionId(top.id);
            setActiveView('sessions');
          } else {
            setActiveView('fleet');
          }
        }
      } catch (err) {
        handleApiError(err, silent);
      }
    },
    [handleApiError],
  );

  const fetchM3Data = useCallback(
    async (silent = true) => {
      try {
        const [secList, autoList, notifList] = await Promise.all([
          api.listSecrets().catch(() => [] as SecretMeta[]),
          api.listAutomations().catch(() => [] as Automation[]),
          api.listNotifications().catch(() => [] as NotificationChannel[]),
        ]);
        setSecrets(Array.isArray(secList) ? secList : []);
        setAutomations(Array.isArray(autoList) ? autoList : []);
        setNotifications(Array.isArray(notifList) ? notifList : []);
      } catch (err) {
        handleApiError(err, silent);
      }
    },
    [handleApiError],
  );

  const fetchServerInfo = useCallback(async () => {
    try {
      const info = await api.getServerInfo();
      setServerInfo(info);
    } catch (err) {
      if (err instanceof APIError && err.status === 401) {
        handleApiError(err, true);
      }
    }
  }, [handleApiError]);

  // Fetch server info once on load and whenever auth token status changes
  useEffect(() => {
    void fetchServerInfo();
  }, [fetchServerInfo, hasAuthToken]);

  // Initial fetch + background polling every 4s
  useEffect(() => {
    void fetchCoreData(false);
    void fetchM3Data(true);
    const interval = window.setInterval(() => {
      if (!authRequired) {
        void fetchCoreData(true);
      }
    }, 4000);
    return () => window.clearInterval(interval);
  }, [fetchCoreData, fetchM3Data, authRequired]);

  // Refresh M3 data whenever switching to Automations or Settings
  useEffect(() => {
    if (activeView === 'automations' || activeView === 'settings') {
      void fetchM3Data(false);
    }
  }, [activeView, fetchM3Data]);

  // Keep activeSession synced with sidebar list when selected changes
  const currentSession = useMemo(() => {
    if (!selectedSessionId) return null;
    if (activeSession && activeSession.id === selectedSessionId) return activeSession;
    return sessions.find((s) => s.id === selectedSessionId) ?? null;
  }, [activeSession, selectedSessionId, sessions]);

  const currentNodeName = useMemo(() => {
    if (!currentSession?.node_id) return '';
    return nodes.find((n) => n.id === currentSession.node_id)?.name ?? currentSession.node_id;
  }, [currentSession?.node_id, nodes]);

  const upsertSessionInList = useCallback((updated: Session) => {
    setSessions((prev) => {
      const idx = prev.findIndex((s) => s.id === updated.id);
      if (idx === -1) return [updated, ...prev];
      const next = [...prev];
      next[idx] = updated;
      return next;
    });
  }, []);

  // Load session detail + live WebSocket stream when selectedSessionId changes
  useEffect(() => {
    if (!selectedSessionId) {
      setActiveSession(null);
      setEvents([]);
      setArtifacts([]);
      setPreviews([]);
      setDiffData(null);
      setDiffError(null);
      setWsStatus('disconnected');
      return;
    }

    let cancelled = false;
    let ws: WebSocket | null = null;
    let reconnectTimer: number | null = null;
    let backoffMs = 800;

    setEvents([]);
    setArtifacts([]);
    setPreviews([]);
    setDiffData(null);
    setDiffError(null);
    setConfirmDestroy(false);
    lastSeqRef.current = 0;
    diffLoadedSessionRef.current = null;

    void api
      .getSession(selectedSessionId)
      .then((detail) => {
        if (cancelled) return;
        setActiveSession(detail.session);
        upsertSessionInList(detail.session);
        setArtifacts(detail.artifacts ?? []);
        setPreviews(detail.previews ?? []);
      })
      .catch((err) => {
        if (!cancelled) handleApiError(err, true);
      });

    const connectWS = () => {
      if (cancelled) return;
      setWsStatus('connecting');
      const url = buildEventsWsUrl(selectedSessionId, lastSeqRef.current);
      const sock = new WebSocket(url);
      ws = sock;

      sock.onopen = () => {
        if (cancelled) return;
        backoffMs = 800;
        setWsStatus('connected');
      };

      sock.onmessage = (msg: MessageEvent) => {
        if (cancelled || typeof msg.data !== 'string') return;
        try {
          const env = JSON.parse(msg.data) as WSEventEnvelope;
          if (env.kind === 'session' && env.session) {
            setActiveSession(env.session);
            upsertSessionInList(env.session);
          } else if (env.kind === 'event' && env.event) {
            const incoming = env.event;
            if (incoming.seq > lastSeqRef.current) {
              lastSeqRef.current = incoming.seq;
            }
            setEvents((prev) => {
              if (prev.some((e) => e.seq === incoming.seq)) return prev;
              const next = [...prev, incoming];
              next.sort((a, b) => a.seq - b.seq);
              return next;
            });
          } else if (env.kind === 'artifact' && env.artifact) {
            const incoming = env.artifact;
            setArtifacts((prev) => {
              const idx = prev.findIndex((a) => a.id === incoming.id);
              if (idx >= 0) {
                const next = [...prev];
                next[idx] = incoming;
                return next;
              }
              return [...prev, incoming];
            });
          } else if (env.kind === 'preview' && env.preview) {
            const incoming = env.preview;
            setPreviews((prev) => {
              const idx = prev.findIndex(
                (p) => p.id === incoming.id || p.vm_port === incoming.vm_port,
              );
              if (idx >= 0) {
                const next = [...prev];
                next[idx] = incoming;
                return next;
              }
              return [...prev, incoming].sort((a, b) => a.vm_port - b.vm_port);
            });
          }
        } catch {
          // Ignore malformed frame
        }
      };

      sock.onerror = () => {
        if (!cancelled) setWsStatus('disconnected');
      };

      sock.onclose = () => {
        if (cancelled) return;
        setWsStatus('disconnected');
        reconnectTimer = window.setTimeout(() => {
          backoffMs = Math.min(8000, Math.round(backoffMs * 1.6));
          connectWS();
        }, backoffMs);
      };
    };

    connectWS();

    return () => {
      cancelled = true;
      if (reconnectTimer !== null) window.clearTimeout(reconnectTimer);
      if (ws && (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING)) {
        ws.close();
      }
    };
  }, [selectedSessionId, upsertSessionInList, handleApiError]);

  const handleRefreshDiff = useCallback(async () => {
    if (!selectedSessionId) return;
    setDiffLoading(true);
    setDiffError(null);
    try {
      const res = await api.getSessionDiff(selectedSessionId);
      setDiffData(res);
      diffLoadedSessionRef.current = selectedSessionId;
    } catch (err) {
      setDiffError(err instanceof Error ? err.message : 'Falha ao obter git diff');
    } finally {
      setDiffLoading(false);
    }
  }, [selectedSessionId]);

  useEffect(() => {
    if (
      rightTab === 'diff' &&
      selectedSessionId &&
      activeView === 'sessions' &&
      diffLoadedSessionRef.current !== selectedSessionId &&
      !diffLoading
    ) {
      diffLoadedSessionRef.current = selectedSessionId;
      void handleRefreshDiff();
    }
  }, [rightTab, selectedSessionId, activeView, diffLoading, handleRefreshDiff]);

  const handleCreateProject = useCallback(async (req: CreateProjectRequest): Promise<Project> => {
    const created = await api.createProject(req);
    setProjects((prev) => [created, ...prev]);
    return created;
  }, []);

  const handleUpdateProject = useCallback(
    async (id: string, req: UpdateProjectRequest): Promise<Project> => {
      const updated = await api.updateProject(id, req);
      setProjects((prev) => prev.map((p) => (p.id === id ? updated : p)));
      return updated;
    },
    [],
  );

  const handleCreateSession = useCallback(async (req: CreateSessionRequest) => {
    const created = await api.createSession(req);
    setSessions((prev) => [created, ...prev]);
    setSelectedSessionId(created.id);
    setActiveSession(created);
    setActiveView('sessions');
    setMobilePane('timeline');
  }, []);

  const handleSendMessage = useCallback(
    async (message: string, requestId?: string) => {
      if (!selectedSessionId) return;
      await api.sendMessage(selectedSessionId, {
        message,
        request_id: requestId,
      });
    },
    [selectedSessionId],
  );

  const handleToggleTakeover = useCallback(
    async (nextActive: boolean) => {
      if (!selectedSessionId) return;
      try {
        const res = await api.setTakeover(selectedSessionId, { active: nextActive });
        if (res && typeof res === 'object' && 'id' in res) {
          const updated = res as Session;
          setActiveSession(updated);
          upsertSessionInList(updated);
        } else {
          setActiveSession((prev) => (prev ? { ...prev, takeover_active: nextActive } : prev));
        }
      } catch (err) {
        handleApiError(err);
      }
    },
    [selectedSessionId, upsertSessionInList, handleApiError],
  );

  const handleOpenBrowserAndTakeover = useCallback(async () => {
    setRightTab('browser');
    setMobilePane('right');
    if (currentSession && !currentSession.takeover_active) {
      await handleToggleTakeover(true);
    }
  }, [currentSession, handleToggleTakeover]);

  const handleHibernateSession = useCallback(async () => {
    if (!selectedSessionId) return;
    setHibernating(true);
    try {
      const res = await api.hibernateSession(selectedSessionId);
      const updated =
        res && typeof res === 'object' && 'id' in res
          ? (res as Session)
          : res && typeof res === 'object' && 'session' in res && res.session
            ? res.session
            : null;
      if (updated) {
        setActiveSession(updated);
        upsertSessionInList(updated);
      }
      void fetchCoreData(true);
    } catch (err) {
      handleApiError(err);
    } finally {
      setHibernating(false);
    }
  }, [selectedSessionId, upsertSessionInList, fetchCoreData, handleApiError]);

  const handleResumeSession = useCallback(async () => {
    if (!selectedSessionId) return;
    setResuming(true);
    try {
      const res = await api.resumeSession(selectedSessionId);
      const updated =
        res && typeof res === 'object' && 'id' in res
          ? (res as Session)
          : res && typeof res === 'object' && 'session' in res && res.session
            ? res.session
            : null;
      if (updated) {
        setActiveSession(updated);
        upsertSessionInList(updated);
      }
      void fetchCoreData(true);
    } catch (err) {
      handleApiError(err);
    } finally {
      setResuming(false);
    }
  }, [selectedSessionId, upsertSessionInList, fetchCoreData, handleApiError]);

  const handleCreatePR = useCallback(
    async (req: CreatePRRequest) => {
      if (!selectedSessionId) return;
      const res = await api.createSessionPR(selectedSessionId, req);
      if (res?.pr_url) {
        setActiveSession((prev) => (prev ? { ...prev, pr_url: res.pr_url } : prev));
        setSessions((prev) =>
          prev.map((s) => (s.id === selectedSessionId ? { ...s, pr_url: res.pr_url } : s)),
        );
      }
    },
    [selectedSessionId],
  );

  const handleStopSession = useCallback(async () => {
    if (!selectedSessionId) return;
    setStopping(true);
    try {
      await api.stopSession(selectedSessionId);
      void fetchCoreData(true);
    } catch (err) {
      handleApiError(err);
    } finally {
      setStopping(false);
    }
  }, [selectedSessionId, fetchCoreData, handleApiError]);

  const handleDestroySession = useCallback(async () => {
    if (!selectedSessionId) return;
    if (!confirmDestroy) {
      setConfirmDestroy(true);
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
      }
      confirmTimerRef.current = window.setTimeout(() => {
        setConfirmDestroy(false);
        confirmTimerRef.current = null;
      }, 4000);
      return;
    }
    if (confirmTimerRef.current !== null) {
      window.clearTimeout(confirmTimerRef.current);
      confirmTimerRef.current = null;
    }
    setDestroying(true);
    try {
      const deletedId = selectedSessionId;
      await api.deleteSession(deletedId);
      setConfirmDestroy(false);
      setSessions((prev) => {
        const remaining = prev.filter((s) => s.id !== deletedId);
        if (remaining.length > 0) {
          setSelectedSessionId(sortSessionsATC(remaining)[0].id);
        } else {
          setSelectedSessionId(null);
          setActiveView('fleet');
        }
        return remaining;
      });
    } catch (err) {
      handleApiError(err);
    } finally {
      setDestroying(false);
    }
  }, [selectedSessionId, confirmDestroy, handleApiError]);

  // M3 handlers
  const handleCreateSecret = useCallback(async (req: CreateSecretRequest) => {
    const created = await api.createSecret(req);
    setSecrets((prev) => {
      const filtered = prev.filter((s) => s.id !== created.id);
      return [created, ...filtered];
    });
  }, []);

  const handleDeleteSecret = useCallback(async (id: string) => {
    await api.deleteSecret(id);
    setSecrets((prev) => prev.filter((s) => s.id !== id));
  }, []);

  const handleCreateAutomation = useCallback(async (req: CreateAutomationRequest) => {
    const created = await api.createAutomation(req);
    setAutomations((prev) => [created, ...prev]);
    return created;
  }, []);

  const handleUpdateAutomation = useCallback(
    async (id: string, req: UpdateAutomationRequest) => {
      const updated = await api.updateAutomation(id, req);
      setAutomations((prev) => prev.map((a) => (a.id === id ? updated : a)));
      return updated;
    },
    [],
  );

  const handleDeleteAutomation = useCallback(async (id: string) => {
    await api.deleteAutomation(id);
    setAutomations((prev) => prev.filter((a) => a.id !== id));
  }, []);

  const handleTriggerAutomation = useCallback(
    async (id: string) => {
      const res = await api.triggerAutomation(id);
      const sess =
        res && typeof res === 'object' && 'id' in res
          ? (res as Session)
          : res && typeof res === 'object' && 'session' in res && res.session
            ? res.session
            : null;
      await fetchCoreData(true);
      await fetchM3Data(true);
      if (sess) {
        setSelectedSessionId(sess.id);
        setActiveSession(sess);
        setActiveView('sessions');
      }
    },
    [fetchCoreData, fetchM3Data],
  );

  const handleCreateNotification = useCallback(async (req: CreateNotificationRequest) => {
    const created = await api.createNotification(req);
    setNotifications((prev) => [created, ...prev]);
  }, []);

  const handleDeleteNotification = useCallback(async (id: string) => {
    await api.deleteNotification(id);
    setNotifications((prev) => prev.filter((n) => n.id !== id));
  }, []);

  const handleTestNotification = useCallback(async (id: string) => {
    await api.testNotification(id);
  }, []);

  const handleManualFleetRefresh = useCallback(async () => {
    setRefreshingFleet(true);
    try {
      await fetchCoreData(false);
    } finally {
      setRefreshingFleet(false);
    }
  }, [fetchCoreData]);

  const handleAuthSaved = useCallback(() => {
    setHasAuthToken(Boolean(getAuthToken()));
    setAuthModalOpen(false);
    setAuthRequired(false);
    setBannerError(null);
    void fetchServerInfo();
    void fetchCoreData(false);
    void fetchM3Data(true);
  }, [fetchServerInfo, fetchCoreData, fetchM3Data]);

  // Also accept #token=... pasted into the URL bar of an already-open tab
  useEffect(() => {
    const onHashChange = () => {
      if (consumeHashToken()) {
        handleAuthSaved();
      }
    };
    window.addEventListener('hashchange', onHashChange);
    return () => window.removeEventListener('hashchange', onHashChange);
  }, [handleAuthSaved]);

  const showSessionWorkspace = activeView === 'sessions' && currentSession !== null;
  const currentSessionState = currentSession?.state as string | undefined;
  const canHibernate =
    currentSessionState === 'running' || currentSessionState === 'ready_for_review';
  const isHibernated = currentSessionState === 'hibernated';
  const canResume =
    isHibernated ||
    ((currentSessionState === 'failed' || currentSessionState === 'stopped') &&
      Boolean(currentSession?.vm_instance_name));
  const canOpenPR =
    Boolean(currentSession) &&
    !currentSession?.pr_url &&
    currentSession?.state !== 'queued' &&
    currentSession?.state !== 'provisioning' &&
    currentSession?.state !== 'destroyed';

  const budgetUSD = currentSession?.budget_usd ?? 0;
  const spentUSD = currentSession?.spent_usd ?? 0;
  const budgetPct = budgetUSD > 0 ? Math.min(100, Math.round((spentUSD / budgetUSD) * 100)) : 0;

  return (
    <div className="flex h-screen w-screen overflow-hidden bg-zinc-950 text-zinc-100">
      {/* Left Navigation Sidebar */}
      <Sidebar
        activeView={activeView}
        nodes={nodes}
        projects={projects}
        automations={automations}
        sessions={sessions}
        selectedSessionId={selectedSessionId}
        serverInfo={serverInfo}
        nowMs={nowMs}
        mobileOpen={mobileMenuOpen}
        hasAuthToken={hasAuthToken}
        onChangeView={(view) => {
          setActiveView(view);
          if (view === 'sessions' && !selectedSessionId && sessions.length > 0) {
            setSelectedSessionId(sortSessionsATC(sessions)[0].id);
          }
        }}
        onSelectSession={(id) => {
          setSelectedSessionId(id);
          setActiveView('sessions');
          setMobilePane('timeline');
        }}
        onOpenNewSession={() => {
          setNewSessionInitialProject(null);
          setNewSessionOpen(true);
        }}
        onOpenAuth={() => setAuthModalOpen(true)}
        onCloseMobile={() => setMobileMenuOpen(false)}
      />

      {/* Main Content Area */}
      <div className="flex min-w-0 flex-1 flex-col overflow-hidden">
        {/* Global Error Banner */}
        {bannerError && (
          <div className="flex items-center justify-between gap-2 border-b border-rose-500/40 bg-rose-500/10 px-4 py-2 text-xs text-rose-200">
            <span className="truncate">{bannerError}</span>
            <button
              type="button"
              onClick={() => setBannerError(null)}
              className="rounded p-0.5 text-rose-300 hover:bg-rose-500/20"
              aria-label="Dispensar erro"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        )}

        {/* Mobile Top Bar for non-session views */}
        {!showSessionWorkspace && (
          <div className="flex items-center justify-between border-b border-zinc-800/80 bg-[#0b0c0f] px-3 py-2 lg:hidden">
            <button
              type="button"
              onClick={() => setMobileMenuOpen(true)}
              className="inline-flex items-center gap-2 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 text-xs font-medium text-zinc-200"
            >
              <Menu className="h-4 w-4" />
              Menu
            </button>
            <span className="text-xs font-semibold text-zinc-300">Open Litchi</span>
          </div>
        )}

        {showSessionWorkspace && currentSession ? (
          <>
            {/* Session Top Header */}
            <header className="border-b border-zinc-800/85 bg-[#0b0c0f] px-4 py-2.5">
              <div className="flex flex-wrap items-center justify-between gap-3">
                <div className="flex items-center gap-2.5 min-w-0">
                  <button
                    type="button"
                    onClick={() => setMobileMenuOpen(true)}
                    className="rounded-md border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-300 lg:hidden"
                    aria-label="Abrir menu"
                  >
                    <Menu className="h-4 w-4" />
                  </button>

                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <h2 className="truncate text-sm font-semibold text-zinc-100">
                        {sessionDisplayTitle(currentSession)}
                      </h2>
                      <StateBadge state={currentSession.state} />

                      {currentSession.persistent && (
                        <span className="inline-flex items-center gap-1 rounded-full border border-violet-500/35 bg-violet-500/12 px-2 py-0.5 text-[10px] font-medium text-violet-300">
                          <InfinityIcon className="h-3 w-3" />
                          Persistente
                        </span>
                      )}

                      {currentSession.trigger_type && currentSession.trigger_type !== 'ui' && (
                        <span
                          className="inline-flex items-center gap-1 rounded-full border border-sky-500/30 bg-sky-500/10 px-2 py-0.5 text-[10px] font-medium text-sky-300"
                          title={currentSession.trigger_ref || currentSession.trigger_type}
                        >
                          <Zap className="h-2.5 w-2.5" />
                          {triggerBadgeLabel(currentSession.trigger_type)}
                        </span>
                      )}

                      {currentSession.takeover_active && (
                        <span className="inline-flex items-center gap-1 rounded-full border border-amber-400/50 bg-amber-400/15 px-2 py-0.5 text-[10px] font-semibold text-amber-200">
                          <Hand className="h-3 w-3" />
                          Takeover Ativo
                        </span>
                      )}

                      {currentSession.pr_url && (
                        <a
                          href={currentSession.pr_url}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center gap-1 rounded-full border border-emerald-500/40 bg-emerald-500/12 px-2.5 py-0.5 text-[10.5px] font-semibold text-emerald-300 transition hover:bg-emerald-500/20"
                        >
                          <GitPullRequest className="h-3 w-3" />
                          PR Aberto
                          <ExternalLink className="h-2.5 w-2.5" />
                        </a>
                      )}
                    </div>

                    <div className="mt-1 flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[11px] text-zinc-400">
                      {currentSession.branch_name && (
                        <span className="inline-flex items-center gap-1 text-emerald-400/90">
                          <GitBranch className="h-3 w-3" />
                          {currentSession.branch_name}
                        </span>
                      )}
                      {currentSession.vm_instance_name && (
                        <span className="inline-flex items-center gap-1 text-zinc-300">
                          {currentSession.runtime_type === 'container' ? (
                            <Box className="h-3 w-3 text-sky-400" />
                          ) : (
                            <Shield className="h-3 w-3 text-emerald-400" />
                          )}
                          {currentSession.vm_instance_name}
                        </span>
                      )}
                      {currentNodeName && (
                        <span className="hidden items-center gap-1 sm:inline-flex">
                          <Server className="h-3 w-3 text-zinc-500" />
                          {currentNodeName}
                        </span>
                      )}
                      <span className="hidden text-zinc-500 md:inline tabular-nums">
                        {currentSession.vcpu} vCPU • {formatMemMB(currentSession.memory_mb)} •{' '}
                        {currentSession.disk_gb} GB
                      </span>
                      <span className="inline-flex items-center gap-1 text-zinc-400 tabular-nums">
                        <Clock className="h-3 w-3 text-zinc-500" />
                        {formatElapsed(
                          currentSession.started_at,
                          currentSession.finished_at,
                          currentSession.created_at,
                          nowMs,
                        )}
                      </span>

                      {/* Compact Budget Meter */}
                      {budgetUSD > 0 && (
                        <span
                          className="inline-flex items-center gap-1.5 rounded border border-zinc-800 bg-zinc-900/90 px-2 py-0.5 text-[10px] tabular-nums"
                          title={`Gasto LLM: ${formatUSD(spentUSD)} de ${formatUSD(budgetUSD)}`}
                        >
                          <DollarSign
                            className={`h-3 w-3 ${
                              budgetPct >= 100
                                ? 'text-rose-400'
                                : budgetPct >= 75
                                  ? 'text-amber-400'
                                  : 'text-emerald-400'
                            }`}
                          />
                          <span
                            className={
                              budgetPct >= 100
                                ? 'text-rose-300'
                                : budgetPct >= 75
                                  ? 'text-amber-300'
                                  : 'text-zinc-200'
                            }
                          >
                            {formatUSD(spentUSD)} / {formatUSD(budgetUSD)}
                          </span>
                          <span className="h-1.5 w-10 overflow-hidden rounded-full bg-zinc-800">
                            <span
                              className={`block h-full rounded-full ${
                                budgetPct >= 100
                                  ? 'bg-rose-500'
                                  : budgetPct >= 75
                                    ? 'bg-amber-400'
                                    : 'bg-emerald-500'
                              }`}
                              style={{ width: `${budgetPct}%` }}
                            />
                          </span>
                        </span>
                      )}
                    </div>
                  </div>
                </div>

                {/* Quick Actions: Resume / Hibernate / PR / Stop / Destroy */}
                <div className="flex flex-wrap items-center gap-1.5 shrink-0">
                  {canResume && (
                    <button
                      type="button"
                      onClick={() => void handleResumeSession()}
                      disabled={resuming}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-2.5 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                      title={isHibernated ? 'Acordar VM hibernada' : 'Retomar VM encerrada'}
                    >
                      {resuming ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <Play className="h-3 w-3 fill-current" />
                      )}
                      {isHibernated ? 'Acordar' : 'Retomar VM'}
                    </button>
                  )}

                  {canHibernate && (
                    <button
                      type="button"
                      onClick={() => void handleHibernateSession()}
                      disabled={hibernating}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-indigo-500/40 bg-indigo-500/12 px-2.5 py-1.5 text-xs font-medium text-indigo-200 transition hover:bg-indigo-500/20 disabled:opacity-50"
                      title="Hibernar VM (RAM=0, mantém estado em disco)"
                    >
                      {hibernating ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <Moon className="h-3.5 w-3.5" />
                      )}
                      Hibernar
                    </button>
                  )}

                  {canOpenPR && (
                    <button
                      type="button"
                      onClick={() => setPrModalOpen(true)}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/40 bg-emerald-500/12 px-2.5 py-1.5 text-xs font-medium text-emerald-200 transition hover:bg-emerald-500/20"
                      title="Push da branch e abrir Pull Request no GitHub"
                    >
                      <GitPullRequest className="h-3.5 w-3.5" />
                      Abrir PR
                    </button>
                  )}

                  {!isSessionTerminal(currentSession.state) && currentSession.state !== 'hibernated' && (
                    <button
                      type="button"
                      onClick={() => void handleStopSession()}
                      disabled={stopping}
                      className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-700/80 bg-zinc-900 px-2.5 py-1.5 text-xs font-medium text-zinc-200 transition hover:border-amber-500/50 hover:text-amber-200 disabled:opacity-50"
                      title="Parar agente e VM"
                    >
                      {stopping ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <Square className="h-3 w-3 fill-current" />
                      )}
                      Parar
                    </button>
                  )}

                  <button
                    type="button"
                    onClick={() => void handleDestroySession()}
                    disabled={destroying}
                    className={`inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1.5 text-xs font-medium transition disabled:opacity-50 ${
                      confirmDestroy
                        ? 'border-rose-500 bg-rose-500 text-zinc-950 font-semibold'
                        : 'border-zinc-800 bg-zinc-900/90 text-zinc-300 hover:border-rose-500/50 hover:text-rose-300'
                    }`}
                    title="Destruir VM e remover sessão"
                  >
                    {destroying ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <Trash2 className="h-3.5 w-3.5" />
                    )}
                    {confirmDestroy ? 'Confirmar Destruir?' : 'Destruir'}
                  </button>
                </div>
              </div>

              {/* Mobile Pane Switcher */}
              <div className="mt-2.5 grid grid-cols-2 gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 p-1 lg:hidden">
                <button
                  type="button"
                  onClick={() => setMobilePane('timeline')}
                  className={`flex items-center justify-center gap-1.5 rounded-md py-1.5 text-xs font-medium transition ${
                    mobilePane === 'timeline'
                      ? 'bg-zinc-800 text-zinc-100'
                      : 'text-zinc-400 hover:text-zinc-200'
                  }`}
                >
                  <MessageSquare className="h-3.5 w-3.5" />
                  Timeline
                </button>
                <button
                  type="button"
                  onClick={() => setMobilePane('right')}
                  className={`flex items-center justify-center gap-1.5 rounded-md py-1.5 text-xs font-medium transition ${
                    mobilePane === 'right'
                      ? 'bg-zinc-800 text-zinc-100'
                      : 'text-zinc-400 hover:text-zinc-200'
                  }`}
                >
                  <Monitor className="h-3.5 w-3.5" />
                  Browser / Terminal / Diff
                </button>
              </div>
            </header>

            {/* Split Workspace: Left Timeline | Right Interactive Tabs */}
            <div className="flex min-h-0 flex-1 overflow-hidden">
              {/* Left Pane — Live Timeline */}
              <div
                className={`${
                  mobilePane === 'timeline' ? 'flex' : 'hidden'
                } h-full min-h-0 w-full flex-col border-r border-zinc-800/80 lg:flex lg:w-[46%] xl:w-[44%]`}
              >
                <Timeline
                  session={currentSession}
                  events={events}
                  wsStatus={wsStatus}
                  onSendMessage={handleSendMessage}
                  onOpenBrowserAndTakeover={handleOpenBrowserAndTakeover}
                  onOpenImage={setLightboxImage}
                />
              </div>

              {/* Right Pane — Browser / Terminal / Preview & Diff */}
              <div
                className={`${
                  mobilePane === 'right' ? 'flex' : 'hidden'
                } h-full min-h-0 min-w-0 flex-1 flex-col bg-zinc-950 lg:flex`}
              >
                {/* Interactive Tab Bar */}
                <div className="flex items-center gap-1 border-b border-zinc-800/80 bg-[#0c0d10] px-3 py-1.5">
                  <button
                    type="button"
                    onClick={() => setRightTab('browser')}
                    className={`inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition ${
                      rightTab === 'browser'
                        ? 'bg-zinc-800/95 text-zinc-100 shadow-xs'
                        : 'text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200'
                    }`}
                  >
                    <Monitor className="h-3.5 w-3.5" />
                    Browser
                    {currentSession.takeover_active && (
                      <span className="h-2 w-2 rounded-full bg-amber-400 animate-pulse" />
                    )}
                  </button>

                  <button
                    type="button"
                    onClick={() => setRightTab('terminal')}
                    className={`inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition ${
                      rightTab === 'terminal'
                        ? 'bg-zinc-800/95 text-zinc-100 shadow-xs'
                        : 'text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200'
                    }`}
                  >
                    <TerminalIcon className="h-3.5 w-3.5" />
                    Terminal
                  </button>

                  <button
                    type="button"
                    onClick={() => setRightTab('diff')}
                    className={`inline-flex items-center gap-1.5 rounded-md px-3 py-1.5 text-xs font-medium transition ${
                      rightTab === 'diff'
                        ? 'bg-zinc-800/95 text-zinc-100 shadow-xs'
                        : 'text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200'
                    }`}
                  >
                    <FileDiff className="h-3.5 w-3.5" />
                    Preview & Diff
                    {(previews.length > 0 || artifacts.length > 0) && (
                      <span className="ml-0.5 inline-flex items-center gap-1 rounded-full bg-zinc-900 px-1.5 py-0.2 font-mono text-[10px] text-emerald-400 tabular-nums">
                        {previews.length > 0 && <Globe className="h-2.5 w-2.5" />}
                        {previews.length + artifacts.length}
                      </span>
                    )}
                  </button>
                </div>

                {/* Tab Panels */}
                <div className="relative min-h-0 flex-1 overflow-hidden">
                  <div className={`h-full ${rightTab === 'browser' ? 'block' : 'hidden'}`}>
                    <BrowserPanel
                      sessionId={currentSession.id}
                      sessionState={currentSession.state}
                      active={rightTab === 'browser'}
                      takeoverActive={currentSession.takeover_active}
                      canResume={canResume}
                      onToggleTakeover={handleToggleTakeover}
                      onResumeSession={handleResumeSession}
                      resuming={resuming}
                    />
                  </div>

                  <div className={`h-full ${rightTab === 'terminal' ? 'block' : 'hidden'}`}>
                    <TerminalPanel
                      sessionId={currentSession.id}
                      active={rightTab === 'terminal'}
                    />
                  </div>

                  {rightTab === 'diff' && (
                    <DiffPreviewPanel
                      session={currentSession}
                      previews={previews}
                      artifacts={artifacts}
                      diff={diffData}
                      diffLoading={diffLoading}
                      diffError={diffError}
                      onRefreshDiff={() => void handleRefreshDiff()}
                      onOpenImage={setLightboxImage}
                    />
                  )}
                </div>
              </div>
            </div>
          </>
        ) : activeView === 'projects' ? (
          <ProjectsView
            projects={projects}
            nodes={nodes}
            nowMs={nowMs}
            onCreateProject={handleCreateProject}
            onUpdateProject={handleUpdateProject}
            onLaunchSessionForProject={(proj) => {
              setNewSessionInitialProject(proj);
              setNewSessionOpen(true);
            }}
            onRefreshProjects={() => fetchCoreData(false)}
          />
        ) : activeView === 'automations' ? (
          <AutomationsView
            automations={automations}
            projects={projects}
            nowMs={nowMs}
            onRefresh={() => fetchM3Data(false)}
            onCreate={handleCreateAutomation}
            onUpdate={handleUpdateAutomation}
            onDelete={handleDeleteAutomation}
            onTrigger={handleTriggerAutomation}
          />
        ) : activeView === 'settings' ? (
          <SettingsView
            secrets={secrets}
            notifications={notifications}
            projects={projects}
            nowMs={nowMs}
            onRefresh={() => fetchM3Data(false)}
            onCreateSecret={handleCreateSecret}
            onDeleteSecret={handleDeleteSecret}
            onCreateNotification={handleCreateNotification}
            onDeleteNotification={handleDeleteNotification}
            onTestNotification={handleTestNotification}
          />
        ) : (
          <FleetModal
            nodes={nodes}
            sessions={sessions}
            serverInfo={serverInfo}
            nowMs={nowMs}
            refreshing={refreshingFleet}
            onRefresh={() => void handleManualFleetRefresh()}
            onOpenNewSession={() => {
              setNewSessionInitialProject(null);
              setNewSessionOpen(true);
            }}
            onOpenAddNode={() => setAddNodeOpen(true)}
            onSelectSession={(id) => {
              setSelectedSessionId(id);
              setActiveView('sessions');
            }}
          />
        )}
      </div>

      {/* Modals */}
      <NewSessionModal
        open={newSessionOpen}
        nodes={nodes}
        projects={projects}
        initialProject={newSessionInitialProject}
        onClose={() => {
          setNewSessionOpen(false);
          setNewSessionInitialProject(null);
        }}
        onCreateProject={handleCreateProject}
        onCreateSession={handleCreateSession}
      />

      <AddNodeModal
        open={addNodeOpen}
        nodes={nodes}
        nowMs={nowMs}
        initialServerInfo={serverInfo}
        onClose={() => setAddNodeOpen(false)}
        onRefreshFleet={() => void fetchCoreData(true)}
        onServerInfoLoaded={(info) => setServerInfo(info)}
      />

      <CreatePRModal
        open={prModalOpen}
        session={currentSession}
        onClose={() => setPrModalOpen(false)}
        onSubmit={handleCreatePR}
      />

      <AuthModal
        open={authModalOpen}
        required={authRequired}
        onClose={() => setAuthModalOpen(false)}
        onSaved={handleAuthSaved}
      />

      <ArtifactLightbox image={lightboxImage} onClose={() => setLightboxImage(null)} />
    </div>
  );
}

export default App;
