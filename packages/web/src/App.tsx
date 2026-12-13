import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
} from 'react';
import {
  ExternalLink,
  FileDiff,
  GitBranch,
  GitPullRequest,
  Globe,
  Info,
  Menu,
  MessageSquare,
  Monitor,
  Pause,
  Play,
  Plus,
  Square,
  Terminal as TerminalIcon,
  Trash2,
  X,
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
} from './lib/format';
import { AddNodeModal } from './components/AddNodeModal';
import { ArtifactLightbox, type LightboxImage } from './components/ArtifactLightbox';
import { AuthModal } from './components/AuthModal';
import { AutomationsView } from './components/AutomationsView';
import { BrowserPanel } from './components/BrowserPanel';
import { CreatePRModal } from './components/CreatePRModal';
import { DiffPreviewPanel, parseUnifiedDiff } from './components/DiffPreviewPanel';
import { FleetModal } from './components/FleetModal';
import { NewSessionModal } from './components/NewSessionModal';
import { ProjectsView } from './components/ProjectsView';
import { SettingsView } from './components/SettingsView';
import { Sidebar, type ActiveView } from './components/Sidebar';
import { StateBadge } from './components/StateBadge';
import { TerminalPanel } from './components/TerminalPanel';
import { Timeline } from './components/Timeline';
import {
  Button,
  Dialog,
  DropdownMenu,
  EmptyState,
  ProgressBar,
  StatusDot,
  Tabs,
  type DropdownMenuItem,
  type TabItem,
} from './components/ui';

type RightTab = 'browser' | 'terminal' | 'changes' | 'previews';
type MobilePane = 'timeline' | 'right';

const SPLIT_STORAGE_KEY = 'litchi_workspace_split_pct';
const DEFAULT_SPLIT_PCT = 45;
const MIN_SPLIT_PCT = 28;
const MAX_SPLIT_PCT = 72;

// Consume #token=... from the URL hash synchronously before any API request fires
consumeHashToken();

function readInitialSplitPct(): number {
  if (typeof window === 'undefined') return DEFAULT_SPLIT_PCT;
  try {
    const raw = window.localStorage.getItem(SPLIT_STORAGE_KEY);
    if (!raw) return DEFAULT_SPLIT_PCT;
    const n = Number(raw);
    if (Number.isFinite(n) && n >= MIN_SPLIT_PCT && n <= MAX_SPLIT_PCT) {
      return n;
    }
  } catch {
    // ignore storage errors
  }
  return DEFAULT_SPLIT_PCT;
}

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
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const [infoOpen, setInfoOpen] = useState(false);
  const [bannerError, setBannerError] = useState<string | null>(null);
  const [nowMs, setNowMs] = useState(() => Date.now());

  // Resizable split pane
  const [splitPct, setSplitPct] = useState<number>(readInitialSplitPct);
  const [draggingSplit, setDraggingSplit] = useState(false);
  const splitContainerRef = useRef<HTMLDivElement | null>(null);
  const infoPopoverRef = useRef<HTMLDivElement | null>(null);

  const lastSeqRef = useRef<number>(0);
  const hasAutoSelectedRef = useRef(false);
  const diffLoadedSessionRef = useRef<string | null>(null);

  useEffect(() => {
    syncAuthCookie();
  }, []);

  // Live 1s clock for elapsed time and relative timestamps
  useEffect(() => {
    const timer = window.setInterval(() => setNowMs(Date.now()), 1000);
    return () => window.clearInterval(timer);
  }, []);

  // Safe Cmd/Ctrl+N shortcut to open New Session modal when not typing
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
      setNewSessionInitialProject(null);
      setNewSessionOpen(true);
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, []);

  // Close environment info popover on outside click / Escape
  useEffect(() => {
    if (!infoOpen) return;
    const onPointerDown = (e: MouseEvent) => {
      if (infoPopoverRef.current && !infoPopoverRef.current.contains(e.target as globalThis.Node)) {
        setInfoOpen(false);
      }
    };
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') setInfoOpen(false);
    };
    document.addEventListener('mousedown', onPointerDown);
    window.addEventListener('keydown', onKeyDown);
    return () => {
      document.removeEventListener('mousedown', onPointerDown);
      window.removeEventListener('keydown', onKeyDown);
    };
  }, [infoOpen]);

  const handleApiError = useCallback((err: unknown, silent = false) => {
    if (err instanceof APIError && err.status === 401) {
      setAuthRequired(true);
      setAuthModalOpen(true);
      return;
    }
    if (!silent) {
      setBannerError(err instanceof Error ? err.message : 'Unable to reach server.');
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
        const safeNodes = Array.isArray(nodeList) ? nodeList : [];
        const safeSessions = Array.isArray(sessionList) ? sessionList : [];
        const safeProjects = Array.isArray(projectList) ? projectList : [];
        setNodes(safeNodes);
        setSessions(safeSessions);
        setProjects(safeProjects);
        setAuthRequired(false);

        if (!hasAutoSelectedRef.current) {
          hasAutoSelectedRef.current = true;
          if (safeSessions.length > 0) {
            const top = sortSessionsATC(safeSessions)[0];
            setSelectedSessionId(top.id);
          }
          setActiveView('sessions');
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

  useEffect(() => {
    void fetchServerInfo();
  }, [fetchServerInfo, hasAuthToken]);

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

  useEffect(() => {
    if (activeView === 'automations' || activeView === 'settings') {
      void fetchM3Data(false);
    }
  }, [activeView, fetchM3Data]);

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
      setInfoOpen(false);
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
    setInfoOpen(false);
    setDeleteDialogOpen(false);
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
      setDiffError(err instanceof Error ? err.message : 'Failed to load file changes.');
    } finally {
      setDiffLoading(false);
    }
  }, [selectedSessionId]);

  useEffect(() => {
    if (
      rightTab === 'changes' &&
      selectedSessionId &&
      activeView === 'sessions' &&
      diffLoadedSessionRef.current !== selectedSessionId &&
      !diffLoading
    ) {
      diffLoadedSessionRef.current = selectedSessionId;
      void handleRefreshDiff();
    }
  }, [rightTab, selectedSessionId, activeView, diffLoading, handleRefreshDiff]);

  const changedFilesCount = useMemo(() => {
    if (!diffData) return 0;
    if (diffData.changed_files && diffData.changed_files.length > 0) {
      return diffData.changed_files.length;
    }
    return parseUnifiedDiff(diffData.diff || '').length;
  }, [diffData]);

  // Split pane pointer drag handlers
  const handleSplitPointerDown = useCallback((e: ReactPointerEvent<HTMLDivElement>) => {
    e.preventDefault();
    e.currentTarget.setPointerCapture(e.pointerId);
    setDraggingSplit(true);
  }, []);

  const handleSplitPointerMove = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      if (!draggingSplit || !splitContainerRef.current) return;
      const rect = splitContainerRef.current.getBoundingClientRect();
      if (rect.width <= 0) return;
      const rawPct = ((e.clientX - rect.left) / rect.width) * 100;
      const clamped = Math.max(MIN_SPLIT_PCT, Math.min(MAX_SPLIT_PCT, rawPct));
      setSplitPct(clamped);
    },
    [draggingSplit],
  );

  const handleSplitPointerUp = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      if (!draggingSplit) return;
      setDraggingSplit(false);
      if (e.currentTarget.hasPointerCapture(e.pointerId)) {
        e.currentTarget.releasePointerCapture(e.pointerId);
      }
      try {
        window.localStorage.setItem(SPLIT_STORAGE_KEY, String(Math.round(splitPct)));
      } catch {
        // ignore storage errors
      }
    },
    [draggingSplit, splitPct],
  );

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

  const handleConfirmDeleteSession = useCallback(async () => {
    if (!selectedSessionId) return;
    setDestroying(true);
    try {
      const deletedId = selectedSessionId;
      await api.deleteSession(deletedId);
      setDeleteDialogOpen(false);
      setSessions((prev) => {
        const remaining = prev.filter((s) => s.id !== deletedId);
        if (remaining.length > 0) {
          setSelectedSessionId(sortSessionsATC(remaining)[0].id);
        } else {
          setSelectedSessionId(null);
        }
        return remaining;
      });
    } catch (err) {
      handleApiError(err);
    } finally {
      setDestroying(false);
    }
  }, [selectedSessionId, handleApiError]);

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
  const canStop =
    Boolean(currentSession) &&
    !isSessionTerminal(currentSession!.state) &&
    currentSession!.state !== 'hibernated';

  // Single contextual primary CTA decision
  const primaryAction: 'open_pr' | 'resume' | 'pause' | null = useMemo(() => {
    if (!currentSession) return null;
    if (
      canOpenPR &&
      Boolean(currentSession.repo_url) &&
      (currentSessionState === 'ready_for_review' || currentSessionState === 'completed')
    ) {
      return 'open_pr';
    }
    if (canResume) {
      return 'resume';
    }
    if (currentSessionState === 'running') {
      return 'pause';
    }
    return null;
  }, [currentSession, canOpenPR, canResume, currentSessionState]);

  const overflowMenuItems = useMemo<DropdownMenuItem[]>(() => {
    if (!currentSession) return [];
    const items: DropdownMenuItem[] = [];

    if (canHibernate && primaryAction !== 'pause') {
      items.push({
        id: 'pause',
        label: hibernating ? 'Pausing…' : 'Pause',
        icon: <Pause className="h-3.5 w-3.5" />,
        disabled: hibernating,
        onSelect: () => void handleHibernateSession(),
      });
    }

    if (canResume && primaryAction !== 'resume') {
      items.push({
        id: 'resume',
        label: resuming ? 'Resuming…' : 'Resume',
        icon: <Play className="h-3.5 w-3.5" />,
        disabled: resuming,
        onSelect: () => void handleResumeSession(),
      });
    }

    if (canOpenPR && primaryAction !== 'open_pr') {
      items.push({
        id: 'open_pr',
        label: 'Open PR',
        icon: <GitPullRequest className="h-3.5 w-3.5" />,
        onSelect: () => setPrModalOpen(true),
      });
    }

    if (canStop) {
      items.push({
        id: 'stop',
        label: stopping ? 'Stopping…' : 'Stop',
        icon: <Square className="h-3.5 w-3.5" />,
        disabled: stopping,
        onSelect: () => void handleStopSession(),
      });
    }

    items.push({
      id: 'delete',
      label: 'Delete session',
      icon: <Trash2 className="h-3.5 w-3.5" />,
      danger: true,
      separatorBefore: items.length > 0,
      onSelect: () => setDeleteDialogOpen(true),
    });

    return items;
  }, [
    currentSession,
    canHibernate,
    canResume,
    canOpenPR,
    canStop,
    primaryAction,
    hibernating,
    resuming,
    stopping,
    handleHibernateSession,
    handleResumeSession,
    handleStopSession,
  ]);

  const rightTabs = useMemo<TabItem<RightTab>[]>(() => {
    const previewArtifactCount = previews.length + artifacts.length;
    return [
      {
        id: 'browser',
        label: 'Browser',
        icon: <Monitor className="h-3.5 w-3.5" />,
        badge: currentSession?.takeover_active ? (
          <StatusDot tone="attention" pulse size="sm" />
        ) : undefined,
      },
      {
        id: 'terminal',
        label: 'Terminal',
        icon: <TerminalIcon className="h-3.5 w-3.5" />,
      },
      {
        id: 'changes',
        label: 'Changes',
        icon: <FileDiff className="h-3.5 w-3.5" />,
        count: changedFilesCount > 0 ? changedFilesCount : undefined,
      },
      {
        id: 'previews',
        label: 'Previews',
        icon: <Globe className="h-3.5 w-3.5" />,
        count: previewArtifactCount > 0 ? previewArtifactCount : undefined,
      },
    ];
  }, [currentSession?.takeover_active, changedFilesCount, previews.length, artifacts.length]);

  const budgetUSD = currentSession?.budget_usd ?? 0;
  const spentUSD = currentSession?.spent_usd ?? 0;
  const budgetPct = budgetUSD > 0 ? Math.min(100, Math.round((spentUSD / budgetUSD) * 100)) : 0;

  return (
    <div className="flex h-screen w-screen overflow-hidden bg-canvas text-ink">
      {/* Two-Layer Navigation Sidebar */}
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
      <div className="flex min-w-0 flex-1 flex-col overflow-hidden bg-canvas">
        {/* Global Error Banner */}
        {bannerError && (
          <div className="flex shrink-0 items-center justify-between gap-2 border-b border-status-danger/35 bg-status-danger-soft px-4 py-2 text-[12.5px] text-status-danger">
            <span className="truncate">{bannerError}</span>
            <button
              type="button"
              onClick={() => setBannerError(null)}
              className="rounded p-0.5 text-status-danger hover:bg-status-danger/15 cursor-pointer"
              aria-label="Dismiss error"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        )}

        {/* Mobile Top Bar for non-session views or empty sessions state */}
        {!showSessionWorkspace && (
          <div className="flex h-12 shrink-0 items-center justify-between border-b border-line-subtle bg-canvas px-3 lg:hidden">
            <Button
              variant="secondary"
              size="xs"
              onClick={() => setMobileMenuOpen(true)}
              icon={<Menu className="h-4 w-4" />}
            >
              Menu
            </Button>
            <span className="text-[13px] font-semibold text-ink">Open Litchi</span>
          </div>
        )}

        {showSessionWorkspace && currentSession ? (
          <>
            {/* Single-Row Quiet Session Header */}
            <header className="flex h-13 shrink-0 items-center justify-between gap-3 border-b border-line-subtle bg-canvas px-4">
              {/* Left: Title + StateBadge + Branch */}
              <div className="flex min-w-0 items-center gap-2.5">
                <Button
                  variant="ghost"
                  size="xs"
                  iconOnly
                  onClick={() => setMobileMenuOpen(true)}
                  aria-label="Open menu"
                  icon={<Menu className="h-4 w-4" />}
                  className="lg:hidden"
                />

                <h1 className="truncate text-[15px] font-semibold tracking-tight text-ink">
                  {sessionDisplayTitle(currentSession)}
                </h1>

                <StateBadge state={currentSession.state} compact />

                {currentSession.branch_name && (
                  <span className="hidden max-w-[200px] items-center gap-1 rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink-secondary sm:inline-flex">
                    <GitBranch className="h-3 w-3 shrink-0 text-ink-muted" />
                    <span className="truncate">{currentSession.branch_name}</span>
                  </span>
                )}

                {currentSession.pr_url && (
                  <a
                    href={currentSession.pr_url}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="hidden items-center gap-1 rounded-md border border-line bg-surface px-2 py-0.5 text-[11.5px] font-medium text-ink transition-colors hover:bg-elevated md:inline-flex"
                  >
                    <GitPullRequest className="h-3 w-3 text-status-success" />
                    <span>PR</span>
                    <ExternalLink className="h-2.5 w-2.5 text-ink-muted" />
                  </a>
                )}
              </div>

              {/* Right: 1 contextual CTA + i details popover + ... overflow menu */}
              <div className="flex shrink-0 items-center gap-1.5">
                {primaryAction === 'open_pr' && (
                  <Button
                    variant="primary"
                    size="sm"
                    onClick={() => setPrModalOpen(true)}
                    icon={<GitPullRequest className="h-3.5 w-3.5" />}
                  >
                    Open PR
                  </Button>
                )}

                {primaryAction === 'resume' && (
                  <Button
                    variant="primary"
                    size="sm"
                    loading={resuming}
                    onClick={() => void handleResumeSession()}
                    icon={<Play className="h-3.5 w-3.5 fill-current" />}
                  >
                    Resume
                  </Button>
                )}

                {primaryAction === 'pause' && (
                  <Button
                    variant="secondary"
                    size="sm"
                    loading={hibernating}
                    onClick={() => void handleHibernateSession()}
                    icon={<Pause className="h-3.5 w-3.5" />}
                  >
                    Pause
                  </Button>
                )}

                {/* Environment Details Popover */}
                <div ref={infoPopoverRef} className="relative">
                  <Button
                    variant="ghost"
                    size="sm"
                    iconOnly
                    onClick={() => setInfoOpen((v) => !v)}
                    aria-label="Environment details"
                    aria-expanded={infoOpen}
                    icon={<Info className="h-4 w-4" />}
                    className={infoOpen ? 'bg-elevated text-ink' : ''}
                  />

                  {infoOpen && (
                    <div className="absolute right-0 top-full z-40 mt-1.5 w-76 rounded-xl border border-line bg-surface p-4 text-[12px] text-ink shadow-popover">
                      <div className="mb-3 flex items-center justify-between">
                        <span className="text-[12.5px] font-semibold text-ink">
                          Environment details
                        </span>
                        <span className="font-mono text-[10.5px] text-ink-muted tabular-nums">
                          {formatElapsed(
                            currentSession.started_at,
                            currentSession.finished_at,
                            currentSession.created_at,
                            nowMs,
                          )}
                        </span>
                      </div>

                      <dl className="space-y-2 text-[12px]">
                        <div className="flex items-center justify-between gap-3">
                          <dt className="text-ink-secondary">Machine</dt>
                          <dd className="truncate font-mono text-[11.5px] text-ink">
                            {currentNodeName || 'Auto'}
                          </dd>
                        </div>

                        <div className="flex items-center justify-between gap-3">
                          <dt className="text-ink-secondary">Agent</dt>
                          <dd className="truncate font-mono text-[11.5px] text-ink">
                            {currentSession.cli_adapter || 'claude-code'}
                          </dd>
                        </div>

                        <div className="flex items-center justify-between gap-3">
                          <dt className="text-ink-secondary">Resources</dt>
                          <dd className="font-mono text-[11.5px] text-ink tabular-nums">
                            {currentSession.vcpu} vCPU · {formatMemMB(currentSession.memory_mb)} ·{' '}
                            {currentSession.disk_gb} GB
                          </dd>
                        </div>

                        <div className="flex items-center justify-between gap-3">
                          <dt className="text-ink-secondary">Runtime</dt>
                          <dd className="text-ink">
                            {currentSession.runtime_type === 'container'
                              ? 'Container'
                              : 'Virtual Machine'}
                            {currentSession.persistent ? ' · Persistent' : ''}
                          </dd>
                        </div>

                        {currentSession.repo_url && (
                          <div className="flex items-center justify-between gap-3">
                            <dt className="shrink-0 text-ink-secondary">Repository</dt>
                            <dd
                              className="truncate font-mono text-[11px] text-ink"
                              title={currentSession.repo_url}
                            >
                              {currentSession.repo_url.replace(/^https?:\/\//i, '')}
                            </dd>
                          </div>
                        )}

                        {currentSession.branch_name && (
                          <div className="flex items-center justify-between gap-3">
                            <dt className="shrink-0 text-ink-secondary">Branch</dt>
                            <dd className="truncate font-mono text-[11px] text-ink">
                              {currentSession.branch_name}
                            </dd>
                          </div>
                        )}
                      </dl>

                      {budgetUSD > 0 && (
                        <div className="mt-3.5 border-t border-line-subtle pt-3">
                          <ProgressBar
                            value={budgetPct}
                            tone={
                              budgetPct >= 100
                                ? 'danger'
                                : budgetPct >= 75
                                  ? 'attention'
                                  : 'success'
                            }
                            size="xs"
                            label="Budget"
                            valueLabel={`${formatUSD(spentUSD)} / ${formatUSD(budgetUSD)}`}
                          />
                        </div>
                      )}
                    </div>
                  )}
                </div>

                {/* Secondary Actions Overflow Menu */}
                <DropdownMenu items={overflowMenuItems} ariaLabel="Session actions" />
              </div>
            </header>

            {/* Mobile Pane Switcher */}
            <div className="flex shrink-0 items-center justify-center border-b border-line-subtle bg-canvas px-3 py-1.5 lg:hidden">
              <Tabs<MobilePane>
                variant="segmented"
                size="sm"
                value={mobilePane}
                onChange={setMobilePane}
                ariaLabel="Workspace panes"
                items={[
                  {
                    id: 'timeline',
                    label: 'Conversation',
                    icon: <MessageSquare className="h-3.5 w-3.5" />,
                  },
                  {
                    id: 'right',
                    label: 'Workspace',
                    icon: <Monitor className="h-3.5 w-3.5" />,
                  },
                ]}
              />
            </div>

            {/* Resizable Split Workspace */}
            <div
              ref={splitContainerRef}
              className={`flex min-h-0 flex-1 overflow-hidden ${
                draggingSplit ? 'select-none' : ''
              }`}
            >
              {/* Left Pane — Conversation Timeline */}
              <div
                style={{ flexBasis: `${splitPct}%` }}
                className={`${
                  mobilePane === 'timeline' ? 'flex' : 'hidden'
                } h-full min-h-0 w-full flex-col lg:flex lg:shrink-0 lg:grow-0`}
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

              {/* Draggable Resize Handle (Desktop) */}
              <div
                role="separator"
                aria-orientation="vertical"
                aria-label="Resize workspace panels"
                onPointerDown={handleSplitPointerDown}
                onPointerMove={handleSplitPointerMove}
                onPointerUp={handleSplitPointerUp}
                onPointerCancel={handleSplitPointerUp}
                onDoubleClick={() => setSplitPct(DEFAULT_SPLIT_PCT)}
                className={`hidden w-1 shrink-0 cursor-col-resize transition-colors lg:block ${
                  draggingSplit ? 'bg-accent' : 'bg-line-subtle hover:bg-accent/50'
                }`}
              />

              {/* Right Pane — 4 Neutral Underline Tabs */}
              <div
                className={`${
                  mobilePane === 'right' ? 'flex' : 'hidden'
                } h-full min-h-0 min-w-0 flex-1 flex-col bg-canvas lg:flex`}
              >
                <div className="shrink-0 bg-canvas px-3">
                  <Tabs<RightTab>
                    variant="underline"
                    size="sm"
                    value={rightTab}
                    onChange={setRightTab}
                    ariaLabel="Session views"
                    items={rightTabs}
                  />
                </div>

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

                  {rightTab === 'changes' && (
                    <DiffPreviewPanel
                      session={currentSession}
                      previews={previews}
                      artifacts={artifacts}
                      diff={diffData}
                      diffLoading={diffLoading}
                      diffError={diffError}
                      mode="changes"
                      onRefreshDiff={() => void handleRefreshDiff()}
                      onOpenImage={setLightboxImage}
                    />
                  )}

                  {rightTab === 'previews' && (
                    <DiffPreviewPanel
                      session={currentSession}
                      previews={previews}
                      artifacts={artifacts}
                      diff={diffData}
                      diffLoading={diffLoading}
                      diffError={diffError}
                      mode="previews"
                      onRefreshDiff={() => void handleRefreshDiff()}
                      onOpenImage={setLightboxImage}
                    />
                  )}
                </div>
              </div>
            </div>
          </>
        ) : activeView === 'sessions' ? (
          <div className="flex flex-1 items-center justify-center bg-canvas">
            <EmptyState
              icon={<MessageSquare className="h-5 w-5" />}
              title={sessions.length === 0 ? 'No sessions yet' : 'Select a session'}
              description={
                sessions.length === 0
                  ? 'Launch an isolated coding session with a live browser, terminal, and pull request workflow.'
                  : 'Choose a session from the list or start a new one.'
              }
              action={
                <Button
                  variant="primary"
                  size="md"
                  onClick={() => {
                    setNewSessionInitialProject(null);
                    setNewSessionOpen(true);
                  }}
                  icon={<Plus className="h-4 w-4" />}
                >
                  New Session
                </Button>
              }
            />
          </div>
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

      {/* Delete Session Confirmation Dialog */}
      <Dialog
        open={deleteDialogOpen}
        onClose={() => {
          if (!destroying) setDeleteDialogOpen(false);
        }}
        closeOnBackdrop={!destroying}
        size="sm"
        title="Delete session"
        description="This permanently stops the environment and removes the session history."
        footer={
          <>
            <Button
              variant="secondary"
              size="sm"
              onClick={() => setDeleteDialogOpen(false)}
              disabled={destroying}
            >
              Cancel
            </Button>
            <Button
              variant="danger"
              size="sm"
              loading={destroying}
              onClick={() => void handleConfirmDeleteSession()}
              icon={<Trash2 className="h-3.5 w-3.5" />}
            >
              {destroying ? 'Deleting…' : 'Delete session'}
            </Button>
          </>
        }
      >
        <p className="text-[13px] leading-relaxed text-ink-secondary">
          Are you sure you want to delete{' '}
          <span className="font-medium text-ink">
            {currentSession ? sessionDisplayTitle(currentSession) : 'this session'}
          </span>
          ? Unpushed changes in the session environment will be lost.
        </p>
      </Dialog>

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
