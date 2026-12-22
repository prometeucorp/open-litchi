import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
} from 'react';
import {
  Box,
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
  Plug,
  Plus,
  Square,
  Terminal as TerminalIcon,
  Trash2,
} from 'lucide-react';
import { environmentDisplayName } from '../../hub/format';
import type { Environment, EnvironmentPreview, Node } from '../../hub/types';
import { formatElapsed, formatMemMB } from '../../shared/lib/format';
import { TerminalPanel } from '../../shared/components/TerminalPanel';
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
} from '../../shared/components/ui';
import { autonomousApi, buildRunEventsWsUrl } from '../api';
import {
  detectCodingAgentsFromEvents,
  formatCodingAgentLabel,
  formatUSD,
  isRunTerminal,
  runDisplayTitle,
} from '../format';
import type {
  AgentRun,
  Artifact,
  CreatePRRequest,
  RunDiffResponse,
  RunEvent,
  RunWSEnvelope,
} from '../types';
import { ArtifactLightbox, type LightboxImage } from './ArtifactLightbox';
import { ArtifactsGrid } from './ArtifactsGrid';
import { BrowserPanel } from './BrowserPanel';
import { CodingAgentBadge } from './CodingAgentBadge';
import { CreatePRModal } from './CreatePRModal';
import { DiffPanel, parseUnifiedDiff } from './DiffPanel';
import { RunQueuePane } from './RunQueuePane';
import { RunStateBadge } from './RunStateBadge';
import { Timeline } from './Timeline';

type RightTab = 'browser' | 'terminal' | 'changes' | 'previews';
type MobilePane = 'timeline' | 'right';

const SPLIT_STORAGE_KEY = 'litchi_workspace_split_pct';
const DEFAULT_SPLIT_PCT = 45;
const MIN_SPLIT_PCT = 28;
const MAX_SPLIT_PCT = 72;

function readInitialSplitPct(): number {
  if (typeof window === 'undefined') return DEFAULT_SPLIT_PCT;
  try {
    const raw = window.localStorage.getItem(SPLIT_STORAGE_KEY);
    if (!raw) return DEFAULT_SPLIT_PCT;
    const n = Number(raw);
    if (Number.isFinite(n) && n >= MIN_SPLIT_PCT && n <= MAX_SPLIT_PCT) return n;
  } catch {
    // ignore
  }
  return DEFAULT_SPLIT_PCT;
}

export interface ControlTowerViewProps {
  runs: AgentRun[];
  environments: Environment[];
  nodes: Node[];
  selectedRunId: string | null;
  initialTab?: string;
  nowMs: number;
  hasAuthToken: boolean;
  onSelectRun: (runId: string, tab?: RightTab) => void;
  onOpenNewRun: () => void;
  onOpenEnvironment: (envId: string) => void;
  onOpenConnectEnvironment: (env: Environment) => void;
  onUpsertRun: (run: AgentRun) => void;
  onUpsertEnvironment: (env: Environment) => void;
  onHibernateEnvironment: (envId: string, force?: boolean) => Promise<void>;
  onResumeEnvironment: (envId: string) => Promise<void>;
  onDeleteRun: (runId: string, destroyEnvironment: boolean) => Promise<void>;
  onOpenMobileRail: () => void;
  onApiError: (err: unknown, silent?: boolean) => void;
}

export function ControlTowerView({
  runs,
  environments,
  nodes,
  selectedRunId,
  initialTab,
  nowMs,
  hasAuthToken,
  onSelectRun,
  onOpenNewRun,
  onOpenEnvironment,
  onOpenConnectEnvironment,
  onUpsertRun,
  onUpsertEnvironment,
  onHibernateEnvironment,
  onResumeEnvironment,
  onDeleteRun,
  onOpenMobileRail,
  onApiError,
}: ControlTowerViewProps) {
  const [activeRun, setActiveRun] = useState<AgentRun | null>(null);
  const [boundEnv, setBoundEnv] = useState<Environment | null>(null);
  const [events, setEvents] = useState<RunEvent[]>([]);
  const [artifacts, setArtifacts] = useState<Artifact[]>([]);
  const [previews, setPreviews] = useState<EnvironmentPreview[]>([]);
  const [wsStatus, setWsStatus] = useState<'connecting' | 'connected' | 'disconnected'>(
    'disconnected',
  );

  const [diffRepo, setDiffRepo] = useState('');
  const [diffData, setDiffData] = useState<RunDiffResponse | null>(null);
  const [diffLoading, setDiffLoading] = useState(false);
  const [diffError, setDiffError] = useState<string | null>(null);

  const normalizedRightTab: RightTab =
    initialTab === 'terminal' || initialTab === 'changes' || initialTab === 'previews'
      ? initialTab
      : 'browser';
  const [rightTab, setRightTabState] = useState<RightTab>(normalizedRightTab);
  const [mobilePane, setMobilePane] = useState<MobilePane>('timeline');
  const [mobileQueueOpen, setMobileQueueOpen] = useState(false);

  const [prModalOpen, setPrModalOpen] = useState(false);
  const [lightboxImage, setLightboxImage] = useState<LightboxImage | null>(null);
  const [infoOpen, setInfoOpen] = useState(false);
  const [deleteDialogOpen, setDeleteDialogOpen] = useState(false);
  const [destroyEnvOnDelete, setDestroyEnvOnDelete] = useState(false);

  const [stopping, setStopping] = useState(false);
  const [hibernating, setHibernating] = useState(false);
  const [resuming, setResuming] = useState(false);
  const [destroying, setDestroying] = useState(false);

  const [splitPct, setSplitPct] = useState<number>(readInitialSplitPct);
  const [draggingSplit, setDraggingSplit] = useState(false);
  const splitContainerRef = useRef<HTMLDivElement | null>(null);
  const infoPopoverRef = useRef<HTMLDivElement | null>(null);
  const lastSeqRef = useRef(0);
  const diffLoadedKeyRef = useRef<string | null>(null);

  useEffect(() => {
    setRightTabState(normalizedRightTab);
  }, [normalizedRightTab]);

  const setRightTab = (next: RightTab) => {
    setRightTabState(next);
    if (selectedRunId) onSelectRun(selectedRunId, next);
  };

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

  const currentRun = useMemo(() => {
    if (!selectedRunId) return null;
    if (activeRun && activeRun.id === selectedRunId) return activeRun;
    return runs.find((r) => r.id === selectedRunId) ?? null;
  }, [activeRun, selectedRunId, runs]);

  const currentEnv = useMemo(() => {
    if (!currentRun?.environment_id) return null;
    if (boundEnv && boundEnv.id === currentRun.environment_id) return boundEnv;
    return environments.find((e) => e.id === currentRun.environment_id) ?? null;
  }, [boundEnv, currentRun?.environment_id, environments]);

  const currentNodeName = useMemo(() => {
    if (!currentEnv?.node_id) return '';
    return nodes.find((n) => n.id === currentEnv.node_id)?.name ?? currentEnv.node_id;
  }, [currentEnv?.node_id, nodes]);

  // Load run detail + stream /ws/v1/runs/{id}/events
  useEffect(() => {
    if (!selectedRunId) {
      setActiveRun(null);
      setBoundEnv(null);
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
    setDiffRepo('');
    setDiffData(null);
    setDiffError(null);
    setInfoOpen(false);
    setDeleteDialogOpen(false);
    lastSeqRef.current = 0;
    diffLoadedKeyRef.current = null;

    void autonomousApi
      .getRun(selectedRunId)
      .then((detail) => {
        if (cancelled) return;
        setActiveRun(detail.run);
        onUpsertRun(detail.run);
        if (detail.environment) {
          setBoundEnv(detail.environment);
          onUpsertEnvironment(detail.environment);
        }
        setArtifacts(detail.artifacts ?? []);
        setPreviews(detail.previews ?? []);
      })
      .catch((err) => {
        if (!cancelled) onApiError(err, true);
      });

    const connectWS = () => {
      if (cancelled) return;
      setWsStatus('connecting');
      const sock = new WebSocket(buildRunEventsWsUrl(selectedRunId, lastSeqRef.current));
      ws = sock;

      sock.onopen = () => {
        if (cancelled) return;
        backoffMs = 800;
        setWsStatus('connected');
      };

      sock.onmessage = (msg: MessageEvent) => {
        if (cancelled || typeof msg.data !== 'string') return;
        try {
          const envelope = JSON.parse(msg.data) as RunWSEnvelope;
          if (envelope.kind === 'run' && envelope.run) {
            setActiveRun(envelope.run);
            onUpsertRun(envelope.run);
          } else if (envelope.kind === 'environment' && envelope.environment) {
            setBoundEnv(envelope.environment);
            onUpsertEnvironment(envelope.environment);
          } else if (envelope.kind === 'event' && envelope.event) {
            const incoming = envelope.event;
            if (incoming.seq > lastSeqRef.current) lastSeqRef.current = incoming.seq;
            setEvents((prev) => {
              if (prev.some((e) => e.seq === incoming.seq)) return prev;
              const appended =
                prev.length === 0 || incoming.seq > prev[prev.length - 1].seq
                  ? [...prev, incoming]
                  : [...prev, incoming].sort((a, b) => a.seq - b.seq);
              return appended.length > 4000 ? appended.slice(-4000) : appended;
            });
          } else if (envelope.kind === 'artifact' && envelope.artifact) {
            const incoming = envelope.artifact;
            setArtifacts((prev) => {
              const idx = prev.findIndex((a) => a.id === incoming.id);
              if (idx >= 0) {
                const next = [...prev];
                next[idx] = incoming;
                return next;
              }
              return [...prev, incoming];
            });
          } else if (envelope.kind === 'preview' && envelope.preview) {
            const incoming = envelope.preview;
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
          // ignore malformed frame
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
  }, [selectedRunId, onUpsertRun, onUpsertEnvironment, onApiError]);

  const handleRefreshDiff = useCallback(
    async (repoOverride?: string) => {
      if (!selectedRunId) return;
      const targetRepo = repoOverride !== undefined ? repoOverride : diffRepo;
      setDiffLoading(true);
      setDiffError(null);
      try {
        const res = await autonomousApi.getRunDiff(selectedRunId, targetRepo || undefined);
        setDiffData(res);
        diffLoadedKeyRef.current = `${selectedRunId}:${targetRepo}`;
      } catch (err) {
        setDiffError(err instanceof Error ? err.message : 'Failed to load file changes.');
      } finally {
        setDiffLoading(false);
      }
    },
    [selectedRunId, diffRepo],
  );

  useEffect(() => {
    const key = `${selectedRunId || ''}:${diffRepo}`;
    if (
      rightTab === 'changes' &&
      selectedRunId &&
      diffLoadedKeyRef.current !== key &&
      !diffLoading
    ) {
      diffLoadedKeyRef.current = key;
      void handleRefreshDiff(diffRepo);
    }
  }, [rightTab, selectedRunId, diffRepo, diffLoading, handleRefreshDiff]);

  const changedFilesCount = useMemo(() => {
    if (!diffData) return 0;
    if (diffData.changed_files && diffData.changed_files.length > 0) {
      return diffData.changed_files.length;
    }
    return parseUnifiedDiff(diffData.diff || '').length;
  }, [diffData]);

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
      setSplitPct(Math.max(MIN_SPLIT_PCT, Math.min(MAX_SPLIT_PCT, rawPct)));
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
        // ignore
      }
    },
    [draggingSplit, splitPct],
  );

  const handleSendMessage = useCallback(
    async (message: string, requestId?: string) => {
      if (!selectedRunId) return;
      await autonomousApi.sendMessage(selectedRunId, { message, request_id: requestId });
    },
    [selectedRunId],
  );

  const handleToggleTakeover = useCallback(
    async (nextActive: boolean) => {
      if (!selectedRunId) return;
      try {
        const res = await autonomousApi.setTakeover(selectedRunId, { active: nextActive });
        if (res && typeof res === 'object' && 'id' in res) {
          const updated = res as AgentRun;
          setActiveRun(updated);
          onUpsertRun(updated);
        } else {
          setActiveRun((prev) => (prev ? { ...prev, takeover_active: nextActive } : prev));
        }
      } catch (err) {
        onApiError(err);
      }
    },
    [selectedRunId, onUpsertRun, onApiError],
  );

  const handleOpenBrowserAndTakeover = useCallback(async () => {
    setRightTab('browser');
    setMobilePane('right');
    if (currentRun && !currentRun.takeover_active) {
      await handleToggleTakeover(true);
    }
  }, [currentRun, handleToggleTakeover]);

  const handleHibernate = async () => {
    if (!currentRun?.environment_id) return;
    setHibernating(true);
    try {
      await onHibernateEnvironment(currentRun.environment_id, false);
    } catch (err) {
      onApiError(err);
    } finally {
      setHibernating(false);
    }
  };

  const handleResume = async () => {
    if (!currentRun?.environment_id) return;
    setResuming(true);
    try {
      await onResumeEnvironment(currentRun.environment_id);
    } catch (err) {
      onApiError(err);
    } finally {
      setResuming(false);
    }
  };

  const handleStopAgent = async () => {
    if (!selectedRunId) return;
    setStopping(true);
    try {
      await autonomousApi.stopRun(selectedRunId);
    } catch (err) {
      onApiError(err);
    } finally {
      setStopping(false);
    }
  };

  const handleCreatePR = async (req: CreatePRRequest) => {
    if (!selectedRunId) return;
    const res = await autonomousApi.createRunPR(selectedRunId, req);
    if (res?.pr_url) {
      setActiveRun((prev) => (prev ? { ...prev, pr_url: res.pr_url } : prev));
      if (currentRun) onUpsertRun({ ...currentRun, pr_url: res.pr_url });
    }
  };

  const handleConfirmDelete = async () => {
    if (!selectedRunId) return;
    setDestroying(true);
    try {
      await onDeleteRun(selectedRunId, destroyEnvOnDelete);
      setDeleteDialogOpen(false);
    } catch (err) {
      onApiError(err);
    } finally {
      setDestroying(false);
    }
  };

  const envHibernated = currentEnv?.state === 'hibernated';
  const envRunning = currentEnv?.state === 'running';
  const canHibernate = Boolean(currentEnv && envRunning);
  const canResume = Boolean(currentEnv && (envHibernated || currentEnv.state === 'error'));
  const canStopAgent = Boolean(currentRun && !isRunTerminal(currentRun.state));
  const hasRepo = Boolean(
    currentRun?.repo_url || (currentEnv?.repos && currentEnv.repos.length > 0),
  );
  const canOpenPR =
    Boolean(currentRun && hasRepo && !currentRun.pr_url) &&
    currentRun!.state !== 'queued' &&
    currentRun!.state !== 'provisioning';

  const primaryAction: 'open_pr' | 'resume' | 'hibernate' | null = useMemo(() => {
    if (!currentRun) return null;
    if (
      canOpenPR &&
      (currentRun.state === 'ready_for_review' || currentRun.state === 'completed')
    ) {
      return 'open_pr';
    }
    if (canResume) return 'resume';
    if (canHibernate && currentRun.state === 'running') return 'hibernate';
    return null;
  }, [currentRun, canOpenPR, canResume, canHibernate]);

  const overflowMenuItems = useMemo<DropdownMenuItem[]>(() => {
    if (!currentRun) return [];
    const items: DropdownMenuItem[] = [];

    if (currentEnv) {
      items.push(
        {
          id: 'view-env',
          label: 'Inspect Environment in Hub →',
          icon: <Box className="h-3.5 w-3.5" />,
          onSelect: () => onOpenEnvironment(currentEnv.id),
        },
        {
          id: 'connect-env',
          label: 'Connect',
          icon: <Plug className="h-3.5 w-3.5" />,
          onSelect: () => onOpenConnectEnvironment(currentEnv),
        },
      );
    }

    if (canHibernate && primaryAction !== 'hibernate') {
      items.push({
        id: 'hibernate',
        label: hibernating ? 'Hibernating…' : 'Hibernate environment',
        icon: <Pause className="h-3.5 w-3.5" />,
        disabled: hibernating,
        separatorBefore: items.length > 0,
        onSelect: () => void handleHibernate(),
      });
    }

    if (canResume && primaryAction !== 'resume') {
      items.push({
        id: 'resume',
        label: resuming ? 'Resuming…' : 'Resume environment',
        icon: <Play className="h-3.5 w-3.5" />,
        disabled: resuming,
        onSelect: () => void handleResume(),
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

    if (canStopAgent) {
      items.push({
        id: 'stop',
        label: stopping ? 'Stopping agent…' : 'Stop agent (keep environment)',
        icon: <Square className="h-3.5 w-3.5" />,
        disabled: stopping,
        separatorBefore: true,
        onSelect: () => void handleStopAgent(),
      });
    }

    items.push({
      id: 'delete',
      label: 'Delete run',
      icon: <Trash2 className="h-3.5 w-3.5" />,
      danger: true,
      separatorBefore: true,
      onSelect: () => {
        // Default: destroy underlying env ONLY if the run created/owns it
        setDestroyEnvOnDelete(currentRun.owns_environment !== false);
        setDeleteDialogOpen(true);
      },
    });

    return items;
  }, [
    currentRun,
    currentEnv,
    canHibernate,
    canResume,
    canOpenPR,
    canStopAgent,
    primaryAction,
    hibernating,
    resuming,
    stopping,
    onOpenEnvironment,
    onOpenConnectEnvironment,
  ]);

  const rightTabs = useMemo<TabItem<RightTab>[]>(() => {
    const previewArtifactCount = previews.length + artifacts.length;
    return [
      {
        id: 'browser',
        label: 'Browser',
        icon: <Monitor className="h-3.5 w-3.5" />,
        badge: currentRun?.takeover_active ? (
          <StatusDot tone="attention" pulse size="sm" />
        ) : undefined,
      },
      { id: 'terminal', label: 'Terminal', icon: <TerminalIcon className="h-3.5 w-3.5" /> },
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
  }, [currentRun?.takeover_active, changedFilesCount, previews.length, artifacts.length]);

  const budgetUSD = currentRun?.budget_usd ?? 0;
  const spentUSD = currentRun?.spent_usd ?? 0;
  const budgetPct = budgetUSD > 0 ? Math.min(100, Math.round((spentUSD / budgetUSD) * 100)) : 0;
  const primaryBranch = currentRun?.branch_name || currentEnv?.repos?.[0]?.branch || '';
  const agentDetection = useMemo(
    () => detectCodingAgentsFromEvents(events, currentRun?.cli_adapter, currentRun?.state),
    [events, currentRun?.cli_adapter, currentRun?.state],
  );
  const activeAgent = agentDetection.effective;
  const isAgentActivelyRunning =
    currentRun?.state === 'running' || currentRun?.state === 'verifying';

  return (
    <div className="flex h-full min-h-0 flex-1 overflow-hidden bg-canvas text-ink">
      {/* Left 264px ATC Run Queue */}
      <RunQueuePane
        runs={runs}
        environments={environments}
        selectedRunId={selectedRunId}
        selectedRunAdapter={currentRun ? activeAgent.adapter : undefined}
        nowMs={nowMs}
        mobileOpen={mobileQueueOpen}
        onSelectRun={(id) => {
          onSelectRun(id);
          setMobilePane('timeline');
        }}
        onOpenNewRun={onOpenNewRun}
        onCloseMobile={() => setMobileQueueOpen(false)}
      />

      {/* Right Workspace */}
      <div className="flex min-w-0 flex-1 flex-col overflow-hidden bg-canvas">
        {currentRun ? (
          <>
            <header className="flex h-13 shrink-0 items-center justify-between gap-3 border-b border-line-subtle bg-canvas px-4">
              <div className="flex min-w-0 items-center gap-2">
                <Button
                  variant="ghost"
                  size="xs"
                  iconOnly
                  onClick={() => setMobileQueueOpen(true)}
                  aria-label="Open run queue"
                  icon={<Menu className="h-4 w-4" />}
                  className="lg:hidden"
                />

                <h1 className="truncate text-[15px] font-semibold tracking-tight text-ink">
                  {runDisplayTitle(currentRun)}
                </h1>

                <RunStateBadge state={currentRun.state} compact />

                <CodingAgentBadge
                  adapter={activeAgent.adapter}
                  model={activeAgent.model}
                  live={isAgentActivelyRunning}
                />

                {/* Clickable L1 Environment Pill */}
                {currentEnv && (
                  <button
                    type="button"
                    onClick={() => onOpenEnvironment(currentEnv.id)}
                    title="Inspect underlying Environment in Hub"
                    className="hidden max-w-[190px] items-center gap-1 rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink-secondary transition-colors cursor-pointer hover:border-line-strong hover:text-ink md:inline-flex"
                  >
                    <Box className="h-3 w-3 shrink-0 text-ink-muted" />
                    <span className="truncate">{environmentDisplayName(currentEnv)}</span>
                  </button>
                )}

                {primaryBranch && (
                  <span className="hidden max-w-[170px] items-center gap-1 rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink-secondary xl:inline-flex">
                    <GitBranch className="h-3 w-3 shrink-0 text-ink-muted" />
                    <span className="truncate">{primaryBranch}</span>
                  </span>
                )}

                {currentRun.pr_url && (
                  <a
                    href={currentRun.pr_url}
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
                    onClick={() => void handleResume()}
                    icon={<Play className="h-3.5 w-3.5 fill-current" />}
                  >
                    Resume
                  </Button>
                )}

                {primaryAction === 'hibernate' && (
                  <Button
                    variant="secondary"
                    size="sm"
                    loading={hibernating}
                    onClick={() => void handleHibernate()}
                    icon={<Pause className="h-3.5 w-3.5" />}
                  >
                    Hibernate
                  </Button>
                )}

                {/* Run & Environment Details Popover */}
                <div ref={infoPopoverRef} className="relative">
                  <Button
                    variant="ghost"
                    size="sm"
                    iconOnly
                    onClick={() => setInfoOpen((v) => !v)}
                    aria-label="Run and environment details"
                    aria-expanded={infoOpen}
                    icon={<Info className="h-4 w-4" />}
                    className={infoOpen ? 'bg-elevated text-ink' : ''}
                  />

                  {infoOpen && (
                    <div className="absolute right-0 top-full z-40 mt-1.5 w-80 rounded-xl border border-line bg-surface p-4 text-[12px] text-ink shadow-popover">
                      <div className="mb-3 flex items-center justify-between">
                        <span className="text-[12.5px] font-semibold text-ink">
                          Run &amp; Environment
                        </span>
                        <span className="font-mono text-[10.5px] text-ink-muted tabular-nums">
                          {formatElapsed(
                            currentRun.started_at,
                            currentRun.finished_at,
                            currentRun.created_at,
                            nowMs,
                          )}
                        </span>
                      </div>

                      <dl className="space-y-2 text-[12px]">
                        <div className="flex items-center justify-between gap-3">
                          <dt className="text-ink-secondary">Coding Agent</dt>
                          <dd className="truncate font-medium text-ink">{activeAgent.label}</dd>
                        </div>
                        {activeAgent.model && (
                          <div className="flex items-center justify-between gap-3">
                            <dt className="text-ink-secondary">Model</dt>
                            <dd className="truncate font-mono text-[11.5px] text-ink">
                              {activeAgent.model}
                            </dd>
                          </div>
                        )}
                        {agentDetection.historicalAdapters.length > 0 && (
                          <div className="flex items-center justify-between gap-3">
                            <dt className="text-ink-secondary">Earlier Turns</dt>
                            <dd className="truncate text-ink-secondary">
                              {agentDetection.historicalAdapters
                                .map((a) => formatCodingAgentLabel(a))
                                .join(', ')}
                            </dd>
                          </div>
                        )}
                        <div className="flex items-center justify-between gap-3">
                          <dt className="text-ink-secondary">Node</dt>
                          <dd className="truncate font-mono text-[11.5px] text-ink">
                            {currentNodeName || 'Auto'}
                          </dd>
                        </div>
                        {currentEnv && (
                          <>
                            <div className="flex items-center justify-between gap-3">
                              <dt className="text-ink-secondary">Environment</dt>
                              <dd className="truncate font-mono text-[11.5px] text-ink">
                                {environmentDisplayName(currentEnv)} ({currentEnv.state})
                              </dd>
                            </div>
                            <div className="flex items-center justify-between gap-3">
                              <dt className="text-ink-secondary">Resources</dt>
                              <dd className="font-mono text-[11.5px] text-ink tabular-nums">
                                {currentEnv.vcpu} vCPU · {formatMemMB(currentEnv.memory_mb)} ·{' '}
                                {currentEnv.disk_gb} GB
                              </dd>
                            </div>
                          </>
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
                            label="LLM Budget"
                            valueLabel={`${formatUSD(spentUSD)} / ${formatUSD(budgetUSD)}`}
                          />
                        </div>
                      )}

                      {currentEnv && (
                        <div className="mt-3.5 flex items-center gap-2 border-t border-line-subtle pt-3">
                          <Button
                            variant="secondary"
                            size="xs"
                            className="flex-1"
                            onClick={() => {
                              setInfoOpen(false);
                              onOpenEnvironment(currentEnv.id);
                            }}
                            icon={<Box className="h-3.5 w-3.5" />}
                          >
                            View in Hub
                          </Button>
                          <Button
                            variant="ghost"
                            size="xs"
                            className="flex-1"
                            onClick={() => {
                              setInfoOpen(false);
                              onOpenConnectEnvironment(currentEnv);
                            }}
                            icon={<Plug className="h-3.5 w-3.5" />}
                          >
                            Connect
                          </Button>
                        </div>
                      )}
                    </div>
                  )}
                </div>

                <DropdownMenu items={overflowMenuItems} ariaLabel="Run actions" />
              </div>
            </header>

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
                    label: 'Timeline',
                    icon: <MessageSquare className="h-3.5 w-3.5" />,
                  },
                  { id: 'right', label: 'Workspace', icon: <Monitor className="h-3.5 w-3.5" /> },
                ]}
              />
            </div>

            <div
              ref={splitContainerRef}
              className={`flex min-h-0 flex-1 overflow-hidden ${
                draggingSplit ? 'select-none' : ''
              }`}
            >
              <div
                style={{ flexBasis: `${splitPct}%` }}
                className={`${
                  mobilePane === 'timeline' ? 'flex' : 'hidden'
                } h-full min-h-0 w-full flex-col lg:flex lg:shrink-0 lg:grow-0`}
              >
                <Timeline
                  run={currentRun}
                  environmentHibernated={envHibernated}
                  events={events}
                  wsStatus={wsStatus}
                  onSendMessage={handleSendMessage}
                  onOpenBrowserAndTakeover={handleOpenBrowserAndTakeover}
                  onOpenImage={setLightboxImage}
                />
              </div>

              <div
                role="separator"
                aria-orientation="vertical"
                aria-label="Resize panels"
                onPointerDown={handleSplitPointerDown}
                onPointerMove={handleSplitPointerMove}
                onPointerUp={handleSplitPointerUp}
                onPointerCancel={handleSplitPointerUp}
                onDoubleClick={() => setSplitPct(DEFAULT_SPLIT_PCT)}
                className={`hidden w-1 shrink-0 cursor-col-resize transition-colors lg:block ${
                  draggingSplit ? 'bg-accent' : 'bg-line-subtle hover:bg-accent/50'
                }`}
              />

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
                    ariaLabel="Run workspace views"
                    items={rightTabs}
                  />
                </div>

                <div className="relative min-h-0 flex-1 overflow-hidden">
                  <div className={`h-full ${rightTab === 'browser' ? 'block' : 'hidden'}`}>
                    <BrowserPanel
                      runId={currentRun.id}
                      runState={currentRun.state}
                      environmentState={currentEnv?.state}
                      active={rightTab === 'browser'}
                      takeoverActive={currentRun.takeover_active}
                      canResume={canResume}
                      onToggleTakeover={handleToggleTakeover}
                      onResumeEnvironment={handleResume}
                      resuming={resuming}
                    />
                  </div>

                  <div className={`h-full ${rightTab === 'terminal' ? 'block' : 'hidden'}`}>
                    <TerminalPanel
                      environmentId={currentRun.environment_id}
                      environmentState={currentEnv?.state}
                      active={rightTab === 'terminal'}
                      onResume={handleResume}
                      resuming={resuming}
                    />
                  </div>

                  {rightTab === 'changes' && (
                    <DiffPanel
                      branchName={primaryBranch}
                      repos={currentEnv?.repos}
                      selectedRepo={diffRepo}
                      diff={diffData}
                      loading={diffLoading}
                      error={diffError}
                      onSelectRepo={(r) => {
                        setDiffRepo(r);
                        diffLoadedKeyRef.current = null;
                      }}
                      onRefresh={() => void handleRefreshDiff()}
                    />
                  )}

                  {rightTab === 'previews' && (
                    <ArtifactsGrid
                      environmentId={currentRun.environment_id}
                      previews={previews}
                      artifacts={artifacts}
                      publicPreviews={currentEnv?.public_previews}
                      hasAuthToken={hasAuthToken}
                      onOpenImage={setLightboxImage}
                    />
                  )}
                </div>
              </div>
            </div>
          </>
        ) : (
          <div className="flex flex-1 flex-col">
            <div className="flex h-12 shrink-0 items-center justify-between border-b border-line-subtle bg-canvas px-3 lg:hidden">
              <Button
                variant="secondary"
                size="xs"
                onClick={onOpenMobileRail}
                icon={<Menu className="h-4 w-4" />}
              >
                Menu
              </Button>
              <Button variant="ghost" size="xs" onClick={() => setMobileQueueOpen(true)}>
                Runs ({runs.length})
              </Button>
            </div>
            <div className="flex flex-1 items-center justify-center bg-canvas p-6">
              <EmptyState
                icon={<MessageSquare className="h-5 w-5" />}
                title={runs.length === 0 ? 'No autonomous runs yet' : 'Select a run'}
                description={
                  runs.length === 0
                    ? 'Dispatch a headless coding agent with live Playwright browser takeover, diff review, and pull request workflow.'
                    : 'Choose a run from the Control Tower queue or start a new one.'
                }
                action={
                  <Button
                    variant="primary"
                    size="md"
                    onClick={onOpenNewRun}
                    icon={<Plus className="h-4 w-4" />}
                  >
                    New Run
                  </Button>
                }
              />
            </div>
          </div>
        )}
      </div>

      {/* Delete Run Dialog */}
      <Dialog
        open={deleteDialogOpen}
        onClose={() => {
          if (!destroying) setDeleteDialogOpen(false);
        }}
        closeOnBackdrop={!destroying}
        size="sm"
        title="Delete autonomous run"
        description="Removes the agent conversation timeline and artifacts."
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
              onClick={() => void handleConfirmDelete()}
              icon={<Trash2 className="h-3.5 w-3.5" />}
            >
              {destroying ? 'Deleting…' : 'Delete run'}
            </Button>
          </>
        }
      >
        <div className="space-y-3 text-[13px] text-ink-secondary">
          <p>
            Delete{' '}
            <span className="font-medium text-ink">
              {currentRun ? runDisplayTitle(currentRun) : 'this run'}
            </span>
            ?
          </p>
          {currentEnv && (
            <label className="flex cursor-pointer items-start gap-2.5 rounded-lg border border-line bg-rail/60 px-3 py-2.5 text-[12.5px]">
              <input
                type="checkbox"
                checked={destroyEnvOnDelete}
                onChange={(e) => setDestroyEnvOnDelete(e.target.checked)}
                className="mt-0.5 h-4 w-4 shrink-0 accent-accent cursor-pointer"
              />
              <span className="min-w-0">
                <span className="block font-medium text-ink">
                  Also destroy underlying environment ({environmentDisplayName(currentEnv)})
                </span>
                <span className="mt-0.5 block text-[11.5px] text-ink-muted">
                  Leave unchecked to keep the VM intact for SSH inspection.
                </span>
              </span>
            </label>
          )}
        </div>
      </Dialog>

      <CreatePRModal
        open={prModalOpen}
        run={currentRun}
        environment={currentEnv}
        onClose={() => setPrModalOpen(false)}
        onSubmit={handleCreatePR}
      />

      <ArtifactLightbox image={lightboxImage} onClose={() => setLightboxImage(null)} />
    </div>
  );
}
