import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import {
  Activity,
  AlertCircle,
  ArrowLeft,
  ArrowUpRight,
  BookOpen,
  Box,
  Check,
  CheckCheck,
  ChevronDown,
  ChevronRight,
  Clock,
  Download,
  ExternalLink,
  FileText,
  GitBranch,
  Github,
  Hash,
  Link2,
  Loader2,
  MessageSquare,
  MoreHorizontal,
  Play,
  Radio,
  RefreshCw,
  Search,
  Send,
  Trash2,
  X,
} from 'lucide-react';
import { APIError } from '../../shared/api/client';
import {
  Button,
  Dialog,
  EmptyState,
  StatusDot,
  type StatusTone,
} from '../../shared/components/ui';
import { brainApi } from '../api';
import { BrainTopBar } from '../components/BrainTopBar';
import { JevSignalGrid } from '../components/JevSignalGrid';
import {
  authorInitials,
  formatChannelTitle,
  formatMessageTimestamp,
  formatReactionEmoji,
  getGitHubStateMeta,
  getWSStateMeta,
} from '../format';
import {
  ThreadSourcesTab,
  type ThreadSourceProviderFilter,
} from '../settings/ThreadSourcesTab';
import { GitHubMarkdown } from './GitHubMarkdown';
import { GitHubThreadView } from './GitHubThreadView';
import {
  BrainAdapterBadge,
  formatAdapterShortLabel,
  getEffectiveWorkspacePhase,
  getWorkspaceActivitySummary,
  isSafeExternalUrl,
  isWorkspaceAwaitingHuman,
  isWorkspaceWorking,
  LiveWorkspaceRunCard,
} from './LiveWorkspaceRunCard';
import type {
  ActionItem,
  BrainProjectOption,
  BrainWorkspaceLiveStatus,
  CalibrationCase,
  FeedKindFilter,
  FlowRun,
  GitHubStatusResponse,
  GitHubThreadMeta,
  IncomingThread,
  SlackStatusResponse,
  ThreadChannelKind,
  ThreadDetailResponse,
  ThreadMessage,
  ThreadWorkspace,
  TriageFilter,
} from '../types';

function isDismissedAction(act: ActionItem): boolean {
  return act.status === 'rejected' && act.result?.dismissed === true;
}

function hasSavedCalibrationRule(act: ActionItem): boolean {
  return act.result?.rule_saved === true;
}

function formatCompactAge(isoOrDate: string | undefined | null, nowMs: number): string {
  if (!isoOrDate) return '';
  const ts = Date.parse(isoOrDate);
  if (Number.isNaN(ts)) return '';
  const diffSec = Math.max(0, Math.floor((nowMs - ts) / 1000));
  if (diffSec < 45) return 'agora';
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin}m`;
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return `${diffHr}h`;
  const diffDays = Math.floor(diffHr / 24);
  if (diffDays < 30) return `${diffDays}d`;
  return new Date(ts).toLocaleDateString([], { month: 'short', day: 'numeric' });
}

function isGitHubThread(th: IncomingThread): boolean {
  return (
    th.source === 'github' ||
    th.channel_kind === 'github_pr' ||
    th.channel_kind === 'github_issue' ||
    th.channel_kind === 'github_branch'
  );
}

function hasGitHubThreadBadges(meta?: GitHubThreadMeta, kind?: ThreadChannelKind): boolean {
  if (!meta) return false;
  const ci = (meta.ci_status || '').toLowerCase();
  if (ci === 'failure' || ci === 'success' || ci === 'pending') return true;
  const state = (meta.state || '').toLowerCase();
  if (state === 'merged' || state === 'closed' || meta.draft) return true;
  const review = (meta.review_decision || '').toUpperCase();
  if (review === 'CHANGES_REQUESTED' || review === 'APPROVED') return true;
  if (meta.head_branch && (kind === 'github_branch' || Boolean(meta.head_branch))) {
    return true;
  }
  return false;
}

function GitHubThreadBadges({
  meta,
  channelKind,
  showBranchAlways = false,
}: {
  meta?: GitHubThreadMeta;
  channelKind: ThreadChannelKind;
  showBranchAlways?: boolean;
}) {
  if (!meta) return null;
  const ci = (meta.ci_status || '').toLowerCase();
  const state = (meta.state || '').toLowerCase();
  const review = (meta.review_decision || '').toUpperCase();

  let stateLabel = '';
  let stateCls = '';
  if (state === 'merged') {
    stateLabel = 'Merged';
    stateCls = 'border-accent/35 bg-accent-soft text-accent';
  } else if (review === 'CHANGES_REQUESTED') {
    stateLabel = 'Changes requested';
    stateCls =
      'border-status-attention/35 bg-status-attention-soft text-status-attention';
  } else if (review === 'APPROVED') {
    stateLabel = 'Approved';
    stateCls = 'border-status-success/35 bg-status-success-soft text-status-success';
  } else if (meta.draft) {
    stateLabel = 'Draft';
    stateCls = 'border-line-subtle bg-elevated text-ink-muted';
  } else if (state === 'closed') {
    stateLabel = 'Closed';
    stateCls = 'border-line-subtle bg-elevated text-ink-muted';
  }

  const showBranch =
    Boolean(meta.head_branch) &&
    (showBranchAlways || channelKind === 'github_branch' || !stateLabel);

  if (
    ci !== 'failure' &&
    ci !== 'success' &&
    ci !== 'pending' &&
    !stateLabel &&
    !showBranch
  ) {
    return null;
  }

  return (
    <>
      {ci === 'failure' && (
        <span className="shrink-0 rounded border border-status-danger/35 bg-status-danger-soft px-1.5 py-0 font-mono text-[10px] font-semibold text-status-danger">
          CI ✕
        </span>
      )}
      {ci === 'success' && (
        <span className="shrink-0 rounded border border-status-success/35 bg-status-success-soft px-1.5 py-0 font-mono text-[10px] font-semibold text-status-success">
          CI ✓
        </span>
      )}
      {ci === 'pending' && (
        <span className="shrink-0 rounded border border-line-subtle bg-elevated px-1.5 py-0 font-mono text-[10px] font-medium text-ink-muted">
          CI …
        </span>
      )}
      {stateLabel && (
        <span
          className={`shrink-0 rounded border px-1.5 py-0 text-[10px] font-semibold whitespace-nowrap ${stateCls}`}
        >
          {stateLabel}
        </span>
      )}
      {showBranch && meta.head_branch && (
        <span className="inline-flex max-w-[130px] shrink-0 items-center gap-1 truncate rounded border border-line-subtle bg-elevated px-1.5 py-0 font-mono text-[10px] text-ink-secondary">
          <GitBranch className="h-2.5 w-2.5 shrink-0" />
          <span className="truncate">{meta.head_branch}</span>
        </span>
      )}
    </>
  );
}

function formatCleanChannelLabel(
  name: string,
  kind: ThreadChannelKind,
  gh?: GitHubThreadMeta,
): string {
  const clean = (name || '').trim();
  if (
    kind === 'github_pr' ||
    kind === 'github_issue' ||
    kind === 'github_branch'
  ) {
    if (clean) return clean;
    if (gh?.repo_full_name && gh?.number) {
      return `${gh.repo_full_name}#${gh.number}`;
    }
    if (gh?.repo_full_name && gh?.head_branch) {
      return `${gh.repo_full_name} · ${gh.head_branch}`;
    }
    return gh?.title || gh?.repo_full_name || 'GitHub';
  }
  if (!clean) return 'conversa';
  if (kind === 'dm' || kind === 'mpim') {
    return clean.replace(/^(DM|Group)\s*[:·]\s*/i, '');
  }
  return formatChannelTitle(clean, kind);
}

function stripPreviewNoise(raw: string): string {
  return (raw || '')
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/<!--[\s\S]*?->/g, '')
    .replace(/&#8203;|&#x200b;|&ZeroWidthSpace;|\u200B|\uFEFF/gi, '')
    .replace(/<\/?(?:details|summary|b|strong|code|sub|sup|p|div|br)\b[^>]*>/gi, ' ')
    .replace(/`/g, '')
    .replace(/\s+/g, ' ')
    .trim();
}

function getPayloadString(
  payload: Record<string, unknown> | undefined,
  keys: string[],
  fallback = '',
): string {
  if (!payload) return fallback;
  for (const k of keys) {
    const val = payload[k];
    if (typeof val === 'string' && val.trim()) return val;
  }
  return fallback;
}

function cleanMemoryPreview(raw: string): string {
  return raw
    .replace(/^-\s*\*\*\[[^\]]+\]\*\*\s*/, '')
    .replace(/^-\s*/, '')
    .replace(/`/g, '')
    .trim();
}

function getHeaderWorkspacePillMeta(ws: BrainWorkspaceLiveStatus): {
  label: string;
  toneCls: string;
  hoverCls: string;
  icon: ReactNode;
} {
  const slug = ws.project_slug || 'workspace';
  const phase = getEffectiveWorkspacePhase(ws);
  switch (phase) {
    case 'provisioning':
      return {
        label: `${slug} · Subindo VM…`,
        toneCls: 'border-status-info/35 bg-status-info-soft text-status-info',
        hoverCls: 'hover:border-status-info/65',
        icon: <Loader2 className="h-3 w-3 shrink-0 animate-spin" />,
      };
    case 'running': {
      const runSuffix = ws.cli_adapter
        ? `${formatAdapterShortLabel(ws.cli_adapter)} corrigindo`
        : 'Em correção';
      return {
        label: `${slug} · ${runSuffix}`,
        toneCls: 'border-status-info/35 bg-status-info-soft text-status-info',
        hoverCls: 'hover:border-status-info/65',
        icon: <Loader2 className="h-3 w-3 shrink-0 animate-spin" />,
      };
    }
    case 'needs_human':
      return {
        label: `${slug} · Aguardando você`,
        toneCls:
          'border-status-attention/40 bg-status-attention-soft text-status-attention',
        hoverCls: 'hover:border-status-attention/70',
        icon: <StatusDot tone="attention" pulse size="sm" />,
      };
    case 'ready_for_review':
      return {
        label: `${slug} · Pronto p/ revisar`,
        toneCls: 'border-status-success/35 bg-status-success-soft text-status-success',
        hoverCls: 'hover:border-status-success/65',
        icon: <Check className="h-3 w-3 shrink-0" />,
      };
    case 'completed':
      return {
        label: `${slug} · Concluído`,
        toneCls:
          'border-status-success/25 bg-status-success-soft/75 text-status-success',
        hoverCls: 'hover:border-status-success/55',
        icon: <Check className="h-3 w-3 shrink-0" />,
      };
    case 'failed':
      return {
        label: `${slug} · Falhou`,
        toneCls: 'border-status-danger/35 bg-status-danger-soft text-status-danger',
        hoverCls: 'hover:border-status-danger/65',
        icon: <AlertCircle className="h-3 w-3 shrink-0" />,
      };
    case 'hibernated':
      return {
        label: slug,
        toneCls: 'border-line bg-elevated text-ink-secondary',
        hoverCls: 'hover:border-line-strong hover:text-ink',
        icon: <StatusDot tone="neutral" size="sm" />,
      };
    case 'environment_ready':
    default:
      return {
        label: slug,
        toneCls: 'border-status-success/30 bg-status-success-soft text-status-success',
        hoverCls: 'hover:border-status-success/60',
        icon: <StatusDot tone="success" size="sm" />,
      };
  }
}

function ThreadWorkspaceCardBadge({ ws }: { ws: BrainWorkspaceLiveStatus }) {
  const phase = getEffectiveWorkspacePhase(ws);
  if (phase === 'inactive') return null;

  if (phase === 'provisioning') {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded border border-status-info/35 bg-status-info-soft px-1.5 py-0 text-[10px] font-semibold whitespace-nowrap text-status-info">
        <Loader2 className="h-2.5 w-2.5 shrink-0 animate-spin" />
        <span>Subindo VM…</span>
      </span>
    );
  }
  if (phase === 'running') {
    const label = ws.cli_adapter
      ? `${formatAdapterShortLabel(ws.cli_adapter)} corrigindo…`
      : 'Em correção…';
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded border border-status-info/35 bg-status-info-soft px-1.5 py-0 text-[10px] font-semibold whitespace-nowrap text-status-info">
        <Loader2 className="h-2.5 w-2.5 shrink-0 animate-spin" />
        <span>{label}</span>
      </span>
    );
  }
  if (phase === 'needs_human' && isWorkspaceAwaitingHuman(ws)) {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded border border-status-attention/40 bg-status-attention-soft px-1.5 py-0 text-[10px] font-semibold whitespace-nowrap text-status-attention">
        <span>Aguardando você</span>
      </span>
    );
  }
  if (phase === 'ready_for_review') {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded border border-status-success/35 bg-status-success-soft px-1.5 py-0 text-[10px] font-semibold whitespace-nowrap text-status-success">
        <span>Pronto p/ revisar</span>
      </span>
    );
  }
  if (phase === 'completed') {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded border border-status-success/25 bg-status-success-soft/65 px-1.5 py-0 text-[10px] font-medium whitespace-nowrap text-status-success">
        <span>Run concluída</span>
      </span>
    );
  }
  if (phase === 'failed') {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded border border-status-danger/35 bg-status-danger-soft px-1.5 py-0 text-[10px] font-semibold whitespace-nowrap text-status-danger">
        <span>Run falhou</span>
      </span>
    );
  }
  if (phase === 'hibernated') {
    return (
      <span className="inline-flex shrink-0 items-center gap-1 rounded border border-line-subtle bg-elevated px-1.5 py-0 text-[10px] font-medium whitespace-nowrap text-ink-muted">
        <span>VM hibernada</span>
      </span>
    );
  }
  return (
    <span className="inline-flex shrink-0 items-center gap-1 rounded border border-status-success/30 bg-status-success-soft px-1.5 py-0 text-[10px] font-semibold whitespace-nowrap text-status-success">
      <span>VM ativa</span>
    </span>
  );
}

const REACTION_PALETTE = ['👀', '👍', '🙌', '🛠️', '✅', ''];

interface TypeChipOption {
  id: FeedKindFilter;
  label: string;
}

function getTypeChipsForSource(source: 'all' | 'slack' | 'github'): TypeChipOption[] {
  if (source === 'github') {
    return [
      { id: 'prs', label: 'PRs' },
      { id: 'ci', label: 'CI Failed' },
      { id: 'issues', label: 'Issues' },
      { id: 'branches', label: 'Branches' },
      { id: 'mentions', label: '@Mentions' },
    ];
  }
  if (source === 'slack') {
    return [
      { id: 'mentions', label: '@Mentions' },
      { id: 'dms', label: 'DMs' },
      { id: 'channels', label: 'Channels' },
    ];
  }
  return [
    { id: 'mentions', label: '@Mentions' },
    { id: 'prs', label: 'PRs' },
    { id: 'ci', label: 'CI Failed' },
    { id: 'dms', label: 'DMs' },
    { id: 'channels', label: 'Channels' },
  ];
}

export interface BrainInboxViewProps {
  status: SlackStatusResponse | null;
  githubStatus?: GitHubStatusResponse | null;
  liveEnabled: boolean;
  togglingLive: boolean;
  pendingOverseeTotal: number;
  activeWorkspacesTotal?: number;
  threads: IncomingThread[];
  selectedThreadSnapshot: IncomingThread | null;
  messagesByThreadId: Record<string, ThreadMessage[]>;
  latestRunByThreadId: Record<string, FlowRun | null>;
  actionsByThreadId: Record<string, ActionItem[]>;
  workspaceByThreadId: Record<string, ThreadWorkspace | null>;
  workspaceStatusByThreadId?: Record<string, BrainWorkspaceLiveStatus | null>;
  projects: BrainProjectOption[];
  serverConfirmedQuery: string;
  serverConfirmedIds: Record<string, boolean>;
  selectedThreadId: string | null;
  unreadTotal: number;
  loadingThreads: boolean;
  loadingMore: boolean;
  hasMore: boolean;
  hasEverHadThreads: boolean;
  workspaceFilter: string;
  triageFilter?: TriageFilter;
  kindFilter: FeedKindFilter;
  searchQuery: string;
  nowMs: number;
  onToggleLive: (next: boolean) => void;
  onWorkspaceFilterChange: (next: string) => void;
  onTriageFilterChange?: (next: TriageFilter) => void;
  onKindFilterChange: (next: FeedKindFilter) => void;
  onSearchQueryChange: (next: string) => void;
  onLoadMore: () => void;
  onSelectThread: (threadId: string | null) => void;
  onDeleteThread?: (threadId: string) => void | Promise<void>;
  onSlackStatusUpdated?: (next: SlackStatusResponse) => void;
  onGitHubStatusUpdated?: (next: GitHubStatusResponse) => void;
  onOpenSlackSettings: () => void;
  onOpenGitHubSettings?: () => void;
  onOpenCredentialsSettings?: () => void;
  onSimulateInCanvas: (threadId: string, flowId?: string | null) => void;
  onOpenEnvironment?: (envId: string) => void;
  onOpenRun?: (runId: string) => void;
  onWorkspaceStatusUpdated?: (
    threadId: string,
    workspaceStatus: BrainWorkspaceLiveStatus | null,
    activeWorkspacesTotal?: number,
    workspace?: ThreadWorkspace | null,
  ) => void;
  onThreadDetailLoaded: (detail: ThreadDetailResponse) => void;
  onThreadProcessed: (
    threadId: string,
    run: FlowRun,
    actions: ActionItem[],
    workspace: ThreadWorkspace | null,
    workspaceStatus?: BrainWorkspaceLiveStatus | null,
    activeWorkspacesTotal?: number,
  ) => void;
  onActionUpdated: (
    threadId: string,
    action: ActionItem,
    workspace?: ThreadWorkspace | null,
    calibrationCase?: CalibrationCase | null,
    pendingOverseeTotal?: number,
    workspaceStatus?: BrainWorkspaceLiveStatus | null,
    activeWorkspacesTotal?: number,
  ) => void;
  onThreadHydrated: (
    thread: IncomingThread,
    messages: ThreadMessage[],
    removedThreadIds?: string[],
  ) => void;
  onThreadMissing: (threadId: string) => void;
  onThreadMarkedRead: (thread: IncomingThread, unreadTotal: number) => void;
  onAllMarkedRead: (scopeProfile: string | undefined, unreadTotal: number) => void;
  onThreadsCleared: (
    scopeProfile: string | undefined,
    unreadTotal: number,
    pendingOverseeTotal?: number,
  ) => void;
  onRefreshThreads: () => Promise<void>;
}

export function BrainInboxView({
  status,
  githubStatus = null,
  liveEnabled,
  togglingLive,
  pendingOverseeTotal,
  activeWorkspacesTotal = 0,
  threads,
  selectedThreadSnapshot,
  messagesByThreadId,
  latestRunByThreadId,
  actionsByThreadId,
  workspaceByThreadId,
  workspaceStatusByThreadId = {},
  projects,
  serverConfirmedQuery,
  serverConfirmedIds,
  selectedThreadId,
  unreadTotal,
  loadingThreads,
  loadingMore,
  hasMore,
  hasEverHadThreads,
  workspaceFilter,
  triageFilter = 'all',
  kindFilter,
  searchQuery,
  nowMs,
  onToggleLive,
  onWorkspaceFilterChange,
  onTriageFilterChange,
  onKindFilterChange,
  onSearchQueryChange,
  onLoadMore,
  onSelectThread,
  onDeleteThread,
  onSlackStatusUpdated,
  onGitHubStatusUpdated,
  onOpenSlackSettings,
  onOpenCredentialsSettings,
  onSimulateInCanvas,
  onOpenEnvironment,
  onOpenRun,
  onWorkspaceStatusUpdated,
  onThreadDetailLoaded,
  onThreadProcessed,
  onActionUpdated,
  onThreadHydrated,
  onThreadMissing,
  onThreadMarkedRead,
  onAllMarkedRead,
  onThreadsCleared,
  onRefreshThreads,
}: BrainInboxViewProps) {
  const [syncingRecent, setSyncingRecent] = useState(false);
  const [markingAllRead, setMarkingAllRead] = useState(false);
  const [clearingConfirm, setClearingConfirm] = useState(false);
  const [clearing, setClearing] = useState(false);
  const [actionBanner, setActionBanner] = useState<string | null>(null);
  const [errorBanner, setErrorBanner] = useState<string | null>(null);

  const [detailLoading, setDetailLoading] = useState(false);
  const [hydrating, setHydrating] = useState(false);
  const [processingThread, setProcessingThread] = useState(false);
  const [openingSlack, setOpeningSlack] = useState(false);
  const [moreMenuOpen, setMoreMenuOpen] = useState(false);
  const [moreSignalsExpanded, setMoreSignalsExpanded] = useState(false);
  const moreMenuRef = useRef<HTMLDivElement | null>(null);

  // Oversee Dock interactive state
  const [expandedActionIds, setExpandedActionIds] = useState<Record<string, boolean>>({});
  const [calibratingActionId, setCalibratingActionId] = useState<string | null>(null);
  const [calibrationReason, setCalibrationReason] = useState('');
  const [busyActionId, setBusyActionId] = useState<string | null>(null);
  const [draftEdits, setDraftEdits] = useState<Record<string, Record<string, string>>>({});
  const calibrateInputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    setMoreMenuOpen(false);
    setMoreSignalsExpanded(false);
    setCalibratingActionId(null);
    setCalibrationReason('');
  }, [selectedThreadId]);

  useEffect(() => {
    if (!moreMenuOpen) return;

    const handlePointerDown = (e: MouseEvent) => {
      if (moreMenuRef.current && !moreMenuRef.current.contains(e.target as Node)) {
        setMoreMenuOpen(false);
      }
    };

    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.stopPropagation();
        setMoreMenuOpen(false);
      }
    };

    document.addEventListener('mousedown', handlePointerDown);
    window.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('mousedown', handlePointerDown);
      window.removeEventListener('keydown', handleKeyDown);
    };
  }, [moreMenuOpen]);

  useEffect(() => {
    if (calibratingActionId) {
      calibrateInputRef.current?.focus();
    }
  }, [calibratingActionId]);

  const [sourcesModal, setSourcesModal] = useState<{
    open: boolean;
    initialProvider: ThreadSourceProviderFilter;
  }>({ open: false, initialProvider: 'all' });

  const openSourcesModal = useCallback(
    (provider: ThreadSourceProviderFilter = 'all') => {
      setSourcesModal({ open: true, initialProvider: provider });
    },
    [],
  );

  const closeSourcesModal = useCallback(() => {
    setSourcesModal((prev) => ({ ...prev, open: false }));
  }, []);

  const workspaces = useMemo(() => status?.workspaces ?? [], [status]);
  const followedWorkspaces = useMemo(
    () => workspaces.filter((w) => w.enabled),
    [workspaces],
  );
  const githubAccounts = useMemo(() => githubStatus?.accounts ?? [], [githubStatus]);
  const followedGitHubAccounts = useMemo(
    () => githubAccounts.filter((a) => a.enabled),
    [githubAccounts],
  );
  const activeSourcesCount = followedWorkspaces.length + followedGitHubAccounts.length;
  const anyWsConnected = useMemo(
    () =>
      followedWorkspaces.some((w) => w.runtime.state === 'connected') ||
      followedGitHubAccounts.some(
        (a) => a.runtime.state === 'connected' || a.runtime.state === 'polling',
      ),
    [followedWorkspaces, followedGitHubAccounts],
  );

  const effectiveTriage: TriageFilter =
    triageFilter !== 'all'
      ? triageFilter
      : kindFilter === 'unread'
        ? 'unread'
        : kindFilter === 'oversee'
          ? 'oversee'
          : 'all';

  const hasActiveFilters =
    workspaceFilter !== 'all' ||
    effectiveTriage !== 'all' ||
    kindFilter !== 'all' ||
    searchQuery.trim() !== '';

  const filterWorkspaces = useMemo(() => {
    const map = new Map<
      string,
      { profile: string; name: string; source: 'slack' | 'github' }
    >();
    for (const ws of workspaces) {
      map.set(ws.profile, {
        profile: ws.profile,
        name: ws.workspace_name || ws.profile,
        source: 'slack',
      });
    }
    for (const acc of githubAccounts) {
      if (!map.has(acc.profile)) {
        map.set(acc.profile, {
          profile: acc.profile,
          name: acc.login ? `@${acc.login}` : acc.name || acc.profile,
          source: 'github',
        });
      }
    }
    for (const th of threads) {
      if (!map.has(th.profile)) {
        const gh = isGitHubThread(th) || th.profile.startsWith('github:');
        map.set(th.profile, {
          profile: th.profile,
          name:
            gh && th.workspace_name && !th.workspace_name.startsWith('@')
              ? `@${th.workspace_name}`
              : th.workspace_name || th.profile,
          source: gh ? 'github' : 'slack',
        });
      }
    }
    return Array.from(map.values());
  }, [workspaces, githubAccounts, threads]);

  const slackWorkspaceItems = useMemo(
    () => filterWorkspaces.filter((w) => w.source === 'slack'),
    [filterWorkspaces],
  );
  const githubWorkspaceItems = useMemo(
    () => filterWorkspaces.filter((w) => w.source === 'github'),
    [filterWorkspaces],
  );

  const resolveSourceForWorkspaceFilter = useCallback(
    (wf: string): 'all' | 'slack' | 'github' => {
      if (!wf || wf === 'all') {
        if (status !== null && githubStatus !== null) {
          if (githubWorkspaceItems.length > 0 && slackWorkspaceItems.length === 0) {
            return 'github';
          }
          if (slackWorkspaceItems.length > 0 && githubWorkspaceItems.length === 0) {
            return 'slack';
          }
        }
        return 'all';
      }
      if (wf === 'source:github' || wf.startsWith('github:')) return 'github';
      if (wf === 'source:slack') return 'slack';
      const found = filterWorkspaces.find((item) => item.profile === wf);
      return found ? found.source : 'slack';
    },
    [
      filterWorkspaces,
      githubStatus,
      githubWorkspaceItems.length,
      slackWorkspaceItems.length,
      status,
    ],
  );

  const selectedSource = useMemo(
    () => resolveSourceForWorkspaceFilter(workspaceFilter),
    [resolveSourceForWorkspaceFilter, workspaceFilter],
  );

  const visibleTypeChips = useMemo(
    () => getTypeChipsForSource(selectedSource),
    [selectedSource],
  );

  useEffect(() => {
    if (kindFilter === 'all') return;
    if (kindFilter === 'unread' && onTriageFilterChange) {
      onTriageFilterChange('unread');
      onKindFilterChange('all');
      return;
    }
    if (kindFilter === 'oversee' && onTriageFilterChange) {
      onTriageFilterChange('oversee');
      onKindFilterChange('all');
      return;
    }
    if (!visibleTypeChips.some((c) => c.id === kindFilter)) {
      onKindFilterChange('all');
    }
  }, [kindFilter, visibleTypeChips, onKindFilterChange, onTriageFilterChange]);

  const handleSelectWorkspaceFilter = useCallback(
    (nextWf: string) => {
      const resolved =
        nextWf !== 'all' && workspaceFilter === nextWf ? 'all' : nextWf;
      const nextSrc = resolveSourceForWorkspaceFilter(resolved);
      const allowed = getTypeChipsForSource(nextSrc);
      if (kindFilter !== 'all' && !allowed.some((c) => c.id === kindFilter)) {
        onKindFilterChange('all');
      }
      onWorkspaceFilterChange(resolved);
    },
    [
      workspaceFilter,
      resolveSourceForWorkspaceFilter,
      kindFilter,
      onKindFilterChange,
      onWorkspaceFilterChange,
    ],
  );

  const handleSelectTriage = useCallback(
    (nextTriage: TriageFilter) => {
      if (onTriageFilterChange) {
        onTriageFilterChange(nextTriage);
        if (kindFilter === 'unread' || kindFilter === 'oversee') {
          onKindFilterChange('all');
        }
      } else if (nextTriage !== 'active') {
        onKindFilterChange(nextTriage);
      }
    },
    [onTriageFilterChange, kindFilter, onKindFilterChange],
  );

  const handleResetFilters = useCallback(() => {
    onWorkspaceFilterChange('all');
    onTriageFilterChange?.('all');
    onKindFilterChange('all');
    onSearchQueryChange('');
  }, [
    onWorkspaceFilterChange,
    onTriageFilterChange,
    onKindFilterChange,
    onSearchQueryChange,
  ]);

  const getThreadPendingCount = useCallback(
    (th: IncomingThread): number => {
      const cachedActs = actionsByThreadId[th.id];
      if (cachedActs) {
        return cachedActs.filter((a) => a.status === 'pending_oversee').length;
      }
      return th.pending_oversee_count ?? 0;
    },
    [actionsByThreadId],
  );

  const getThreadFailedCount = useCallback(
    (th: IncomingThread): number => {
      const cachedActs = actionsByThreadId[th.id];
      if (cachedActs) {
        return cachedActs.filter((a) => a.status === 'failed').length;
      }
      return th.failed_action_count ?? 0;
    },
    [actionsByThreadId],
  );

  const deriveExecutingWorkspaceStatus = useCallback(
    (th: IncomingThread): BrainWorkspaceLiveStatus | null => {
      const acts = actionsByThreadId[th.id];
      if (!acts || acts.length === 0) return null;
      const execAct = acts.find(
        (a) =>
          a.kind === 'litchi_workspace' &&
          (a.status === 'executing' ||
            (a.id === busyActionId &&
              (a.status === 'pending_oversee' || a.status === 'failed'))),
      );
      if (!execAct) return null;
      const seed = execAct.final_payload ?? execAct.payload;
      const rawSlug = getPayloadString(
        seed,
        ['project_slug', 'project'],
        th.linked_project_slug || 'workspace',
      );
      const cleanSlug =
        rawSlug && rawSlug.toLowerCase() !== 'auto'
          ? rawSlug
          : th.linked_project_slug || 'workspace';
      const adapter = getPayloadString(seed, [
        'cli_adapter',
        'cli_harness',
        'harness',
      ]);
      return {
        thread_id: th.id,
        project_slug: cleanSlug,
        environment_id: th.linked_environment_id || '',
        run_id: th.linked_run_id || undefined,
        cli_adapter: adapter || undefined,
        phase: 'provisioning',
        is_active: true,
        is_working: true,
        activity_summary: 'Provisioning VM & preparing repository...',
      };
    },
    [actionsByThreadId, busyActionId],
  );

  const getThreadLiveStatus = useCallback(
    (th: IncomingThread): BrainWorkspaceLiveStatus | null => {
      const cached = workspaceStatusByThreadId[th.id];
      const raw = cached !== undefined ? cached : th.workspace_status;
      if (raw && getEffectiveWorkspacePhase(raw) !== 'inactive') return raw;
      return deriveExecutingWorkspaceStatus(th);
    },
    [workspaceStatusByThreadId, deriveExecutingWorkspaceStatus],
  );

  const isThreadWorkspaceActive = useCallback(
    (th: IncomingThread): boolean => {
      const cached = workspaceStatusByThreadId[th.id];
      const raw = cached !== undefined ? cached : th.workspace_status;
      if (raw != null) {
        const phase = getEffectiveWorkspacePhase(raw);
        if (phase !== 'inactive') {
          if (phase === 'hibernated') return false;
          return Boolean(raw.is_active);
        }
      }
      const provisional = deriveExecutingWorkspaceStatus(th);
      if (provisional) return true;
      if (raw != null) return false;
      return th.brain_status === 'active_workspace';
    },
    [workspaceStatusByThreadId, deriveExecutingWorkspaceStatus],
  );

  const anyThreadWorking = useMemo(
    () => threads.some((th) => isWorkspaceWorking(getThreadLiveStatus(th))),
    [threads, getThreadLiveStatus],
  );

  const displayActiveTotal = useMemo(() => {
    if (activeWorkspacesTotal > 0) return activeWorkspacesTotal;
    return threads.filter((th) => isThreadWorkspaceActive(th)).length;
  }, [activeWorkspacesTotal, threads, isThreadWorkspaceActive]);

  const filteredThreads = useMemo(() => {
    const trimmedQuery = searchQuery.trim();
    const q = trimmedQuery.toLowerCase();
    const queryIsConfirmed = trimmedQuery !== '' && trimmedQuery === serverConfirmedQuery;

    return threads.filter((th) => {
      if (workspaceFilter === 'source:slack') {
        if (isGitHubThread(th)) return false;
      } else if (workspaceFilter === 'source:github') {
        if (!isGitHubThread(th)) return false;
      } else if (workspaceFilter !== 'all' && th.profile !== workspaceFilter) {
        return false;
      }
      if (effectiveTriage === 'active' && !isThreadWorkspaceActive(th)) {
        return false;
      }
      const pendingCnt = getThreadPendingCount(th);
      const failedCnt = getThreadFailedCount(th);
      if (
        (effectiveTriage === 'oversee' || kindFilter === 'oversee') &&
        pendingCnt <= 0 &&
        failedCnt <= 0 &&
        th.brain_status !== 'pending_oversee' &&
        th.brain_status !== 'failed'
      ) {
        return false;
      }
      if (
        (effectiveTriage === 'unread' || kindFilter === 'unread') &&
        th.unread_count <= 0
      ) {
        return false;
      }
      if (
        kindFilter === 'mentions' &&
        !th.mentions_self &&
        th.capture_reason !== 'mention'
      ) {
        return false;
      }
      if (
        kindFilter === 'channels' &&
        th.channel_kind !== 'public_channel' &&
        th.channel_kind !== 'private_channel'
      ) {
        return false;
      }
      if (kindFilter === 'dms' && th.channel_kind !== 'dm' && th.channel_kind !== 'mpim') {
        return false;
      }
      if (kindFilter === 'github' && !isGitHubThread(th)) {
        return false;
      }
      if (kindFilter === 'prs' && th.channel_kind !== 'github_pr') {
        return false;
      }
      if (kindFilter === 'issues' && th.channel_kind !== 'github_issue') {
        return false;
      }
      if (kindFilter === 'branches' && th.channel_kind !== 'github_branch') {
        return false;
      }
      if (
        kindFilter === 'ci' &&
        !(isGitHubThread(th) && th.github?.ci_status === 'failure')
      ) {
        return false;
      }
      if (q) {
        if (queryIsConfirmed && serverConfirmedIds[th.id]) {
          return true;
        }
        const liveWs = getThreadLiveStatus(th);
        const wsMeta = liveWs
          ? `${liveWs.project_slug || ''} ${liveWs.branch || ''} ${getWorkspaceActivitySummary(
              liveWs,
            )}`
          : '';
        const ghMeta = th.github
          ? `${th.github.repo_full_name || ''} ${th.github.title || ''} ${
              th.github.head_branch || ''
            } ${th.github.author_login || ''} ${
              th.github.number ? `#${th.github.number}` : ''
            }`
          : '';
        const hay = `${th.channel_name} ${th.workspace_name} ${th.last_author_name} ${
          th.preview_text
        } ${(th.participant_names || []).join(' ')} ${ghMeta} ${wsMeta}`.toLowerCase();
        if (hay.includes(q)) return true;
        const msgs = messagesByThreadId[th.id];
        if (msgs && msgs.length > 0) {
          return msgs.some((m) =>
            `${m.author_name} ${m.rendered_text} ${m.raw_text}`
              .toLowerCase()
              .includes(q),
          );
        }
        return false;
      }
      return true;
    });
  }, [
    threads,
    workspaceFilter,
    effectiveTriage,
    kindFilter,
    searchQuery,
    serverConfirmedQuery,
    serverConfirmedIds,
    messagesByThreadId,
    getThreadPendingCount,
    getThreadFailedCount,
    isThreadWorkspaceActive,
    getThreadLiveStatus,
  ]);

  const selectedThread = useMemo(() => {
    if (!selectedThreadId) return null;
    const inList = threads.find((t) => t.id === selectedThreadId);
    if (inList) return inList;
    if (selectedThreadSnapshot?.id === selectedThreadId) {
      return selectedThreadSnapshot;
    }
    return null;
  }, [threads, selectedThreadId, selectedThreadSnapshot]);

  const selectedMessages = selectedThreadId
    ? messagesByThreadId[selectedThreadId] ?? null
    : null;
  const selectedLatestRun = selectedThreadId
    ? latestRunByThreadId[selectedThreadId] ?? null
    : null;
  const selectedActions = useMemo(
    () => (selectedThreadId ? actionsByThreadId[selectedThreadId] ?? [] : []),
    [selectedThreadId, actionsByThreadId],
  );
  const selectedWorkspace = selectedThreadId
    ? workspaceByThreadId[selectedThreadId] ?? null
    : null;

  const reloadThreadDetail = useCallback(
    async (threadId: string, markReadIfUnread = false) => {
      const res = await brainApi.getThread(threadId);
      onThreadDetailLoaded(res);
      if (markReadIfUnread && res.thread.unread_count > 0) {
        const readRes = await brainApi.markThreadRead(threadId);
        onThreadMarkedRead(readRes.thread, readRes.unread_total);
      }
    },
    [onThreadDetailLoaded, onThreadMarkedRead],
  );

  // Fetch full messages + latest_run + actions + workspace when a thread is selected
  useEffect(() => {
    if (!selectedThreadId) return;
    let cancelled = false;

    const loadDetail = async () => {
      if (!messagesByThreadId[selectedThreadId]) {
        setDetailLoading(true);
      }
      try {
        const res = await brainApi.getThread(selectedThreadId);
        if (cancelled) return;
        onThreadDetailLoaded(res);
        if (res.thread.unread_count > 0) {
          const readRes = await brainApi.markThreadRead(selectedThreadId);
          if (!cancelled) {
            onThreadMarkedRead(readRes.thread, readRes.unread_total);
          }
        }
      } catch (err) {
        if (!cancelled) {
          if (err instanceof APIError && err.status === 404) {
            onThreadMissing(selectedThreadId);
            return;
          }
          setErrorBanner(err instanceof Error ? err.message : 'Failed to load thread detail.');
        }
      } finally {
        if (!cancelled) setDetailLoading(false);
      }
    };

    void loadDetail();
    return () => {
      cancelled = true;
    };
  }, [selectedThreadId]); // eslint-disable-line react-hooks/exhaustive-deps

  const handleFetchRecent = useCallback(async () => {
    setSyncingRecent(true);
    setErrorBanner(null);
    setActionBanner(null);
    try {
      const isSourceSlack = workspaceFilter === 'source:slack';
      const isSourceGh = workspaceFilter === 'source:github';
      const targetProfile =
        workspaceFilter !== 'all' && !isSourceSlack && !isSourceGh
          ? workspaceFilter
          : undefined;
      const isGhFilter =
        isSourceGh ||
        kindFilter === 'github' ||
        kindFilter === 'prs' ||
        kindFilter === 'ci' ||
        kindFilter === 'issues' ||
        kindFilter === 'branches';
      const isSlackFilter =
        isSourceSlack || kindFilter === 'channels' || kindFilter === 'dms';
      const profileIsGh =
        Boolean(targetProfile) &&
        (targetProfile!.startsWith('github:') ||
          githubAccounts.some((a) => a.profile === targetProfile));
      const profileIsSlack =
        Boolean(targetProfile) && workspaces.some((w) => w.profile === targetProfile);

      const shouldSyncGitHub =
        !isSlackFilter &&
        (profileIsGh ||
          (!profileIsSlack &&
            (isGhFilter || followedGitHubAccounts.length > 0)));
      const shouldSyncSlack =
        !isGhFilter &&
        (profileIsSlack ||
          (!profileIsGh &&
            (followedWorkspaces.length > 0 || !shouldSyncGitHub)));

      const tasks: Array<Promise<{ ok: boolean; threads_synced: number }>> = [];
      if (shouldSyncSlack) {
        tasks.push(brainApi.syncRecent({ profile: targetProfile, limit: 12 }));
      }
      if (shouldSyncGitHub) {
        tasks.push(brainApi.syncGitHubRecent({ profile: targetProfile, limit: 12 }));
      }

      const settled = await Promise.allSettled(tasks);
      let totalSynced = 0;
      let firstErr: unknown = null;
      let anySucceeded = false;
      for (const item of settled) {
        if (item.status === 'fulfilled') {
          anySucceeded = true;
          totalSynced += item.value.threads_synced ?? 0;
        } else if (!firstErr) {
          firstErr = item.reason;
        }
      }
      if (!anySucceeded && firstErr) {
        throw firstErr;
      }

      await onRefreshThreads();
      setActionBanner(
        totalSynced > 0
          ? `${totalSynced} conversa${totalSynced === 1 ? '' : 's'} sincronizada${
              totalSynced === 1 ? '' : 's'
            }.`
          : 'Nenhuma atualização recente encontrada.',
      );
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to fetch recent threads.');
    } finally {
      setSyncingRecent(false);
    }
  }, [
    workspaceFilter,
    kindFilter,
    githubAccounts,
    workspaces,
    followedGitHubAccounts.length,
    followedWorkspaces.length,
    onRefreshThreads,
  ]);

  const handleProcessSelected = async () => {
    if (!selectedThread) return;
    const targetId = selectedThread.id;
    setProcessingThread(true);
    setErrorBanner(null);
    try {
      const res = await brainApi.processThread(targetId);
      onThreadProcessed(
        targetId,
        res.run,
        res.actions,
        res.workspace ?? null,
        res.workspace_status,
        res.active_workspaces_total,
      );
      await reloadThreadDetail(targetId, false);
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Falha ao processar thread no Brain.');
    } finally {
      setProcessingThread(false);
    }
  };

  const handleHydrateSelected = async () => {
    if (!selectedThread) return;
    const targetId = selectedThread.id;
    const isGh = isGitHubThread(selectedThread);
    setHydrating(true);
    setErrorBanner(null);
    try {
      const res = await brainApi.hydrateThread(targetId);
      onThreadHydrated(res.thread, res.messages || [], res.removed_thread_ids);
    } catch (err) {
      if (err instanceof APIError && err.status === 404) {
        onThreadMissing(targetId);
        return;
      }
      setErrorBanner(
        err instanceof Error
          ? err.message
          : isGh
            ? 'Falha ao atualizar thread do GitHub.'
            : 'Failed to refresh thread via slackcli.',
      );
    } finally {
      setHydrating(false);
    }
  };

  const handleOpenExternalThread = (thread: IncomingThread, messageTs?: string) => {
    if (isGitHubThread(thread)) {
      if (isSafeExternalUrl(thread.permalink)) {
        window.open(thread.permalink, '_blank', 'noopener,noreferrer');
      }
      return;
    }
    void handleOpenInSlack(thread, messageTs);
  };

  const handleOpenInSlack = async (thread: IncomingThread, messageTs?: string) => {
    setOpeningSlack(true);
    try {
      const res = await brainApi.openInSlack({
        workspace_id: thread.workspace_id,
        profile: thread.profile,
        channel_id: thread.channel_id,
        thread_ts: thread.thread_ts,
        message_ts: messageTs || thread.last_message_ts,
        open_native: true,
      });
      if (!res.opened_native && res.deep_link) {
        window.location.href = res.deep_link;
      }
    } catch {
      if (thread.permalink?.startsWith('slack://')) {
        window.location.href = thread.permalink;
      }
    } finally {
      setOpeningSlack(false);
    }
  };

  const handleMarkAllRead = async () => {
    setMarkingAllRead(true);
    try {
      const scopeProfile =
        workspaceFilter !== 'all' ? workspaceFilter : undefined;
      const res = await brainApi.markAllThreadsRead(scopeProfile);
      onAllMarkedRead(scopeProfile, res.unread_total ?? 0);
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to mark threads read.');
    } finally {
      setMarkingAllRead(false);
    }
  };

  const handleClearFeed = async () => {
    setClearing(true);
    try {
      const scopeProfile =
        workspaceFilter !== 'all' ? workspaceFilter : undefined;
      const res = await brainApi.clearThreads(scopeProfile);
      setClearingConfirm(false);
      onThreadsCleared(
        scopeProfile,
        res.unread_total ?? 0,
        res.pending_oversee_total,
      );
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to clear feed.');
    } finally {
      setClearing(false);
    }
  };

  const setActionFieldDraft = (actionId: string, field: string, value: string) => {
    setDraftEdits((prev) => ({
      ...prev,
      [actionId]: {
        ...(prev[actionId] || {}),
        [field]: value,
      },
    }));
  };

  const buildEditedPayload = (act: ActionItem): {
    payload: Record<string, unknown>;
    edited: boolean;
  } => {
    const edits = draftEdits[act.id];
    const base: Record<string, unknown> = { ...(act.final_payload ?? act.payload ?? {}) };
    if (!edits || Object.keys(edits).length === 0) {
      return { payload: base, edited: false };
    }

    let edited = false;
    if (act.kind === 'slack_reply') {
      if (edits.text !== undefined) {
        base.text = edits.text;
        if ('draft_text' in base) base.draft_text = edits.text;
        if ('reply_text' in base) base.reply_text = edits.text;
        if ('message' in base) base.message = edits.text;
        edited = true;
      }
      if (edits.reaction !== undefined) {
        base.reaction = edits.reaction;
        base.emoji = edits.reaction;
        edited = true;
      }
    } else if (act.kind === 'github_comment') {
      if (edits.text !== undefined) {
        base.text = edits.text;
        base.body = edits.text;
        if ('comment' in base) base.comment = edits.text;
        if ('draft_text' in base) base.draft_text = edits.text;
        if ('message' in base) base.message = edits.text;
        edited = true;
      }
    } else if (act.kind === 'slack_reaction') {
      const nextReaction = edits.emoji ?? edits.reaction ?? edits.text;
      if (nextReaction !== undefined) {
        base.emoji = nextReaction;
        base.reaction = nextReaction;
        edited = true;
      }
    } else if (act.kind === 'resolve_items') {
      const nextReason = edits.reason ?? edits.text;
      if (nextReason !== undefined) {
        base.reason = nextReason;
        base.summary = nextReason;
        base.text = nextReason;
        edited = true;
      }
    } else if (act.kind === 'followup_watch') {
      if (edits.text !== undefined) {
        base.summary = edits.text;
        base.note = edits.text;
        base.text = edits.text;
        edited = true;
      }
      if (edits.due_at !== undefined) {
        base.due_at = edits.due_at;
        edited = true;
      }
      if (edits.reaction !== undefined) {
        base.reaction = edits.reaction;
        base.emoji = edits.reaction;
        edited = true;
      }
    } else if (act.kind === 'litchi_workspace') {
      if (edits.project_slug !== undefined) {
        base.project_slug = edits.project_slug;
        if ('project' in base) base.project = edits.project_slug;
        edited = true;
      }
      if (edits.cli_adapter !== undefined) {
        base.cli_adapter = edits.cli_adapter;
        if ('cli_harness' in base) base.cli_harness = edits.cli_adapter;
        if ('harness' in base) base.harness = edits.cli_adapter;
        edited = true;
      }
      if (edits.prompt !== undefined) {
        base.prompt = edits.prompt;
        if ('prompt_text' in base) base.prompt_text = edits.prompt;
        edited = true;
      }
    } else if (act.kind === 'memory_fact') {
      const nextFact = edits.fact ?? edits.text;
      if (nextFact !== undefined) {
        base.fact = nextFact;
        base.text = nextFact;
        if ('content' in base) base.content = nextFact;
        if ('fact_text' in base) base.fact_text = nextFact;
        edited = true;
      }
    } else if (act.kind === 'slack_outreach') {
      if (edits.channel !== undefined) {
        base.channel = edits.channel;
        if ('target_channel' in base) base.target_channel = edits.channel;
        if ('channel_id' in base) base.channel_id = edits.channel;
        edited = true;
      }
      if (edits.text !== undefined) {
        base.text = edits.text;
        if ('message' in base) base.message = edits.text;
        edited = true;
      }
    } else if (edits.text !== undefined) {
      base.summary = edits.text;
      base.note = edits.text;
      base.text = edits.text;
      if ('reason' in base) base.reason = edits.text;
      edited = true;
    }

    return { payload: base, edited };
  };

  const handleApproveAction = async (act: ActionItem, pairedReactionAct?: ActionItem) => {
    if (!selectedThread) return;
    const targetThreadId = selectedThread.id;
    setBusyActionId(act.id);
    setErrorBanner(null);
    try {
      const { payload } = buildEditedPayload(act);
      const res = await brainApi.approveAction(act.id, {
        payload,
      });
      onActionUpdated(
        targetThreadId,
        res.action,
        res.workspace,
        res.calibration_case,
        res.pending_oversee_total,
        res.workspace_status,
        res.active_workspaces_total,
      );
      if (pairedReactionAct && pairedReactionAct.status === 'pending_oversee') {
        const pairedSeed = pairedReactionAct.final_payload ?? pairedReactionAct.payload;
        const chosenReaction =
          draftEdits[act.id]?.reaction ??
          getPayloadString(pairedSeed, ['emoji', 'reaction']);
        if (chosenReaction) {
          const rRes = await brainApi.approveAction(pairedReactionAct.id, {
            payload: {
              ...pairedSeed,
              emoji: chosenReaction,
              reaction: chosenReaction,
            },
          });
          onActionUpdated(
            targetThreadId,
            rRes.action,
            rRes.workspace,
            rRes.calibration_case,
            rRes.pending_oversee_total,
          );
        }
      }
      setExpandedActionIds((prev) => ({ ...prev, [act.id]: false }));
      await reloadThreadDetail(targetThreadId, false);
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Falha ao executar ação.');
      await reloadThreadDetail(targetThreadId, false).catch(() => {});
    } finally {
      setBusyActionId(null);
    }
  };

  const handleDismissAction = async (
    act: ActionItem,
    pairedReactionAct?: ActionItem,
  ) => {
    if (!selectedThread) return;
    const targetThreadId = selectedThread.id;
    setBusyActionId(act.id);
    setErrorBanner(null);
    try {
      const res = await brainApi.rejectAction(act.id, {
        dismiss_only: true,
      });
      onActionUpdated(
        targetThreadId,
        res.action,
        undefined,
        res.calibration_case,
        res.pending_oversee_total,
      );
      if (pairedReactionAct && pairedReactionAct.status === 'pending_oversee') {
        const rRes = await brainApi
          .rejectAction(pairedReactionAct.id, { dismiss_only: true })
          .catch(() => null);
        if (rRes) {
          onActionUpdated(
            targetThreadId,
            rRes.action,
            undefined,
            rRes.calibration_case,
            rRes.pending_oversee_total,
          );
        }
      }
      if (calibratingActionId === act.id) {
        setCalibratingActionId(null);
        setCalibrationReason('');
      }
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Falha ao dispensar ação.');
    } finally {
      setBusyActionId(null);
    }
  };

  const handleRejectAndCalibrate = async (
    act: ActionItem,
    pairedReactionAct?: ActionItem,
  ) => {
    if (!selectedThread) return;
    const cleanReason = calibrationReason.trim();
    if (!cleanReason) {
      await handleDismissAction(act, pairedReactionAct);
      return;
    }
    const targetThreadId = selectedThread.id;
    setBusyActionId(act.id);
    setErrorBanner(null);
    try {
      const res = await brainApi.rejectAction(act.id, {
        reason: cleanReason,
        append_rule: true,
      });
      onActionUpdated(
        targetThreadId,
        res.action,
        undefined,
        res.calibration_case,
        res.pending_oversee_total,
      );
      if (pairedReactionAct && pairedReactionAct.status === 'pending_oversee') {
        const rRes = await brainApi
          .rejectAction(pairedReactionAct.id, { dismiss_only: true })
          .catch(() => null);
        if (rRes) {
          onActionUpdated(
            targetThreadId,
            rRes.action,
            undefined,
            rRes.calibration_case,
            rRes.pending_oversee_total,
          );
        }
      }
      setCalibratingActionId(null);
      setCalibrationReason('');
      setActionBanner('Ação dispensada e regra adicionada em calibration_rules.md.');
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Falha ao rejeitar e calibrar.');
    } finally {
      setBusyActionId(null);
    }
  };

  const isOnboardingEmpty = Boolean(
    status &&
      followedWorkspaces.length === 0 &&
      followedGitHubAccounts.length === 0 &&
      threads.length === 0 &&
      !hasEverHadThreads &&
      !hasActiveFilters &&
      !loadingThreads,
  );

  const topBarLeftSlot =
    followedWorkspaces.length > 0 || followedGitHubAccounts.length > 0 ? (
      <div className="hidden items-center gap-1.5 md:flex">
        {followedWorkspaces.slice(0, 2).map((ws) => {
          const wsMeta = getWSStateMeta(ws.runtime.state);
          return (
            <button
              key={`slack-${ws.profile}`}
              type="button"
              onClick={() => openSourcesModal('slack')}
              title={`Slack ${ws.workspace_name || ws.profile}: ${wsMeta.label} (click to configure)`}
              className="inline-flex h-6 items-center gap-1.5 rounded-full border border-line-subtle bg-surface px-2 text-[11px] text-ink-secondary transition-colors hover:border-line hover:text-ink cursor-pointer"
            >
              <Hash className="h-3 w-3 shrink-0 text-ink-secondary" />
              <StatusDot tone={wsMeta.tone} size="sm" />
              <span className="max-w-[110px] truncate">{ws.workspace_name || ws.profile}</span>
            </button>
          );
        })}
        {followedGitHubAccounts.slice(0, 2).map((acc) => {
          const ghMeta = getGitHubStateMeta(acc.runtime.state);
          const ghLabel = acc.login
            ? `@${acc.login}`
            : acc.runtime.login
              ? `@${acc.runtime.login}`
              : acc.profile;
          return (
            <button
              key={`gh-${acc.profile}`}
              type="button"
              onClick={() => openSourcesModal('github')}
              title={`GitHub ${ghLabel}: ${ghMeta.label} (click to configure)`}
              className="inline-flex h-6 items-center gap-1.5 rounded-full border border-line-subtle bg-surface px-2 text-[11px] text-ink-secondary transition-colors hover:border-line hover:text-ink cursor-pointer"
            >
              <Github className="h-3 w-3 shrink-0 text-ink-secondary" />
              <StatusDot
                tone={ghMeta.tone}
                pulse={acc.runtime.state === 'polling'}
                size="sm"
              />
              <span className="max-w-[110px] truncate">{ghLabel}</span>
            </button>
          );
        })}
      </div>
    ) : null;

  const sourcesButton = (
    <Button
      variant="secondary"
      size="xs"
      icon={<Radio className="h-3.5 w-3.5" />}
      onClick={() => openSourcesModal('all')}
      title="Configure Slack & GitHub thread sources"
    >
      <span>Sources</span>
      {activeSourcesCount > 0 && (
        <span className="rounded-full bg-elevated px-1.5 py-0 text-[10.5px] font-semibold text-ink-secondary tabular-nums">
          {activeSourcesCount}
        </span>
      )}
    </Button>
  );

  const topBarRightSlot = isOnboardingEmpty ? (
    <div className="flex items-center gap-1">{sourcesButton}</div>
  ) : (
    <div className="flex items-center gap-1">
      {unreadTotal > 0 && (
        <Button
          variant="ghost"
          size="xs"
          loading={markingAllRead}
          icon={<CheckCheck className="h-3.5 w-3.5" />}
          onClick={() => void handleMarkAllRead()}
          title="Mark all unread threads as read"
        >
          <span className="hidden sm:inline">Mark read</span>
        </Button>
      )}

      <Button
        variant="ghost"
        size="xs"
        loading={syncingRecent}
        icon={<Download className="h-3.5 w-3.5" />}
        onClick={() => void handleFetchRecent()}
        title="Sync recent threads from followed sources"
      >
        <span className="hidden sm:inline">Sync</span>
      </Button>

      {threads.length > 0 &&
        (clearingConfirm ? (
          <div className="flex items-center gap-1">
            <Button
              variant="ghost"
              size="xs"
              disabled={clearing}
              onClick={() => setClearingConfirm(false)}
            >
              Cancel
            </Button>
            <Button
              variant="danger"
              size="xs"
              loading={clearing}
              onClick={() => void handleClearFeed()}
            >
              Clear
            </Button>
          </div>
        ) : (
          <Button
            variant="ghost"
            size="xs"
            iconOnly
            aria-label="Clear captured threads"
            title="Clear captured threads"
            icon={<Trash2 className="h-3.5 w-3.5" />}
            onClick={() => setClearingConfirm(true)}
          />
        ))}

      {sourcesButton}
    </div>
  );

  // Active linked workspace info for selected thread
  const linkedEnvId =
    selectedWorkspace?.environment_id || selectedThread?.linked_environment_id || '';
  const linkedProjectSlug =
    selectedWorkspace?.project_slug || selectedThread?.linked_project_slug || 'workspace';
  const linkedRunId =
    selectedWorkspace?.last_run_id || selectedThread?.linked_run_id || undefined;

  const selectedLiveWsStatus = useMemo<BrainWorkspaceLiveStatus | null>(() => {
    if (!selectedThread) return null;
    const cached = workspaceStatusByThreadId[selectedThread.id];
    const raw = cached !== undefined ? cached : selectedThread.workspace_status;
    if (raw && getEffectiveWorkspacePhase(raw) !== 'inactive') {
      return raw;
    }
    const provisional = deriveExecutingWorkspaceStatus(selectedThread);
    if (provisional) return provisional;
    if (raw !== undefined) {
      return null;
    }
    if (!linkedEnvId) return null;
    return {
      thread_id: selectedThread.id,
      project_slug: linkedProjectSlug,
      environment_id: linkedEnvId,
      run_id: linkedRunId,
      phase: 'environment_ready',
      is_active: true,
      is_working: false,
    };
  }, [
    selectedThread,
    workspaceStatusByThreadId,
    deriveExecutingWorkspaceStatus,
    linkedEnvId,
    linkedProjectSlug,
    linkedRunId,
  ]);

  // Separate selected thread actions into companion rows vs reply composer (slack_reply & github_comment)
  const replyActions = selectedActions.filter(
    (a) => a.kind === 'slack_reply' || a.kind === 'github_comment',
  );
  const pendingReplyAct = replyActions.find((a) => a.status === 'pending_oversee');
  const pairedPendingReaction =
    pendingReplyAct && pendingReplyAct.kind === 'slack_reply'
      ? selectedActions.find(
          (a) => a.kind === 'slack_reaction' && a.status === 'pending_oversee',
        )
      : undefined;
  const companionActions = selectedActions.filter(
    (a) =>
      a.kind !== 'slack_reply' &&
      a.kind !== 'github_comment' &&
      a.id !== pairedPendingReaction?.id &&
      !(
        a.kind === 'litchi_workspace' &&
        (a.status === 'approved' ||
          a.status === 'executed' ||
          a.status === 'executing')
      ),
  );

  const visibleDockItemsCount =
    companionActions.filter(
      (a) =>
        [
          'pending_oversee',
          'failed',
          'approved',
          'executed',
          'executing',
        ].includes(a.status) ||
        (a.status === 'rejected' && !isDismissedAction(a)),
    ).length +
    replyActions.filter(
      (a) =>
        ['pending_oversee', 'failed'].includes(a.status) ||
        (a.status === 'rejected' && !isDismissedAction(a)),
    ).length;

  const projectSlugSet = new Set<string>(['auto']);
  for (const p of projects) {
    projectSlugSet.add(p.slug || p.name);
  }
  for (const a of selectedActions) {
    if (a.kind === 'litchi_workspace') {
      const s = getPayloadString(a.final_payload ?? a.payload, ['project_slug', 'project']);
      if (s) projectSlugSet.add(s);
    }
  }
  if (projectSlugSet.size === 1) {
    projectSlugSet.add('open-litchi');
  }
  const projectSlugOptions = Array.from(projectSlugSet);

  const renderInlineCalibrateBar = (
    act: ActionItem,
    pairedReactionAct?: ActionItem,
  ) => (
    <div
      key={`calib-${act.id}`}
      className="flex flex-wrap items-center gap-2 border-b border-line-subtle bg-canvas px-3 py-2 last:border-b-0"
    >
      <input
        ref={calibrateInputRef}
        type="text"
        value={calibrationReason}
        disabled={busyActionId === act.id}
        onChange={(e) => setCalibrationReason(e.target.value)}
        onKeyDown={(e) => {
          if (e.key === 'Enter') {
            e.preventDefault();
            if (calibrationReason.trim()) {
              void handleRejectAndCalibrate(act, pairedReactionAct);
            }
          } else if (e.key === 'Escape') {
            e.preventDefault();
            setCalibratingActionId(null);
            setCalibrationReason('');
          }
        }}
        placeholder="O que fazer diferente? (vira regra)"
        className="h-7 min-w-[180px] flex-1 rounded-md border border-line bg-surface px-2.5 text-[12px] text-ink outline-none focus:border-accent"
      />
      <Button
        variant="primary"
        size="xs"
        loading={busyActionId === act.id}
        disabled={!calibrationReason.trim()}
        onClick={() => void handleRejectAndCalibrate(act, pairedReactionAct)}
      >
        Salvar regra
      </Button>
      <button
        type="button"
        disabled={busyActionId === act.id}
        onClick={() => void handleDismissAction(act, pairedReactionAct)}
        className="rounded px-1.5 py-1 text-[11.5px] text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
      >
        Só dispensar
      </button>
      <button
        type="button"
        disabled={busyActionId === act.id}
        onClick={() => {
          setCalibratingActionId(null);
          setCalibrationReason('');
        }}
        className="rounded px-1.5 py-1 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
      >
        Cancelar
      </button>
    </div>
  );

  const renderOverseeDock = (marginTopCls: string) =>
    visibleDockItemsCount > 0 ? (
      <div
        className={`${marginTopCls} overflow-hidden rounded-xl border border-line bg-surface`}
      >
        {/* 1. Companion 1-Line Rows */}
        {companionActions.map((act) => {
          const isCalibrating = calibratingActionId === act.id;
          const isExpanded = Boolean(expandedActionIds[act.id]);
          const edits = draftEdits[act.id] || {};
          const isFailed = act.status === 'failed';
          const seedPayload = act.final_payload ?? act.payload;
          const failedErrorText = isFailed
            ? getPayloadString(act.result, ['error'], 'Falha ao executar ação')
            : '';

          if (act.status === 'pending_oversee' || isFailed) {
            if (isCalibrating) {
              return renderInlineCalibrateBar(act);
            }

            if (act.kind === 'litchi_workspace') {
              const projSlug =
                edits.project_slug ??
                getPayloadString(seedPayload, ['project_slug', 'project'], 'auto');
              const cliAdapter =
                edits.cli_adapter ??
                getPayloadString(
                  seedPayload,
                  ['cli_adapter', 'cli_harness', 'harness'],
                  'claude',
                );
              const promptVal =
                edits.prompt ??
                getPayloadString(
                  seedPayload,
                  ['prompt', 'prompt_text'],
                  act.rationale || act.title,
                );

              return (
                <div
                  key={act.id}
                  className="border-b border-line-subtle last:border-b-0"
                >
                  <div className="flex min-h-[40px] items-center justify-between gap-2.5 px-3.5 py-2 text-[12.5px]">
                    <div className="flex min-w-0 flex-1 items-center gap-2.5">
                      <Box
                        className={`h-3.5 w-3.5 shrink-0 ${
                          isFailed ? 'text-status-danger' : 'text-ink-muted'
                        }`}
                      />
                      <span className="truncate text-ink-secondary">
                        Subir workspace ·{' '}
                        <strong className="font-medium text-ink">{projSlug}</strong>
                      </span>
                      <BrainAdapterBadge adapter={cliAdapter} />
                    </div>
                    <div className="flex shrink-0 items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() =>
                          setExpandedActionIds((p) => ({
                            ...p,
                            [act.id]: !isExpanded,
                          }))
                        }
                        className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                      >
                        {isExpanded ? 'Fechar' : 'Editar'}
                      </button>
                      <button
                        type="button"
                        title="Rejeitar e salvar regra de calibração"
                        disabled={busyActionId === act.id}
                        onClick={() => {
                          setCalibratingActionId(act.id);
                          setCalibrationReason('');
                        }}
                        className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
                      >
                        Calibrar
                      </button>
                      <button
                        type="button"
                        title="Dispensar"
                        disabled={busyActionId === act.id}
                        onClick={() => void handleDismissAction(act)}
                        className="inline-flex h-6 w-6 items-center justify-center rounded text-ink-muted transition-colors hover:bg-status-danger-soft hover:text-status-danger cursor-pointer disabled:opacity-50"
                      >
                        <X className="h-3.5 w-3.5" />
                      </button>
                      <Button
                        variant="secondary"
                        size="xs"
                        loading={busyActionId === act.id}
                        onClick={() => void handleApproveAction(act)}
                      >
                        {isFailed ? 'Tentar novamente' : 'Subir'}
                      </Button>
                    </div>
                  </div>

                  {isFailed && (
                    <div className="px-3.5 pb-2 text-[11.5px] text-status-danger">
                      {failedErrorText}
                    </div>
                  )}

                  {isExpanded && (
                    <div className="flex flex-col gap-2 border-t border-line-subtle bg-canvas px-3.5 py-2.5">
                      <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                        <select
                          value={projSlug}
                          onChange={(e) =>
                            setActionFieldDraft(act.id, 'project_slug', e.target.value)
                          }
                          className="h-7 rounded-md border border-line bg-surface px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
                        >
                          {projectSlugOptions.map((opt) => (
                            <option key={opt} value={opt}>
                              {opt}
                            </option>
                          ))}
                        </select>

                        <select
                          value={cliAdapter}
                          onChange={(e) =>
                            setActionFieldDraft(act.id, 'cli_adapter', e.target.value)
                          }
                          className="h-7 rounded-md border border-line bg-surface px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
                        >
                          <option
                            value={
                              cliAdapter === 'claude-code' ? 'claude-code' : 'claude'
                            }
                          >
                            Claude Code
                          </option>
                          <option value="antigravity">Antigravity</option>
                          <option value="codex">Codex</option>
                          <option value="opencode">OpenCode</option>
                        </select>
                      </div>
                      <textarea
                        rows={2}
                        value={promptVal}
                        onChange={(e) =>
                          setActionFieldDraft(act.id, 'prompt', e.target.value)
                        }
                        className="w-full rounded-md border border-line bg-surface px-2.5 py-1.5 text-[12px] leading-relaxed text-ink outline-none focus:border-accent"
                      />
                    </div>
                  )}
                </div>
              );
            }

            if (act.kind === 'memory_fact') {
              const factVal =
                edits.fact ??
                getPayloadString(
                  seedPayload,
                  ['fact', 'text', 'content', 'fact_text'],
                  act.title,
                );

              return (
                <div
                  key={act.id}
                  className="border-b border-line-subtle last:border-b-0"
                >
                  <div className="flex min-h-[40px] items-center justify-between gap-2.5 px-3.5 py-2 text-[12.5px]">
                    <div
                      onClick={() =>
                        setExpandedActionIds((p) => ({
                          ...p,
                          [act.id]: !isExpanded,
                        }))
                      }
                      className="flex min-w-0 flex-1 items-center gap-2.5 cursor-pointer"
                      title="Clique para editar"
                    >
                      <BookOpen
                        className={`h-3.5 w-3.5 shrink-0 ${
                          isFailed ? 'text-status-danger' : 'text-ink-muted'
                        }`}
                      />
                      <span className="truncate text-ink-secondary">
                        Lembrar:{' '}
                        <strong className="font-medium text-ink">
                          &ldquo;{cleanMemoryPreview(factVal)}&rdquo;
                        </strong>
                      </span>
                    </div>
                    <div className="flex shrink-0 items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() =>
                          setExpandedActionIds((p) => ({
                            ...p,
                            [act.id]: !isExpanded,
                          }))
                        }
                        className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                      >
                        {isExpanded ? 'Fechar' : 'Editar'}
                      </button>
                      <button
                        type="button"
                        title="Rejeitar e salvar regra de calibração"
                        disabled={busyActionId === act.id}
                        onClick={() => {
                          setCalibratingActionId(act.id);
                          setCalibrationReason('');
                        }}
                        className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
                      >
                        Calibrar
                      </button>
                      <button
                        type="button"
                        title="Dispensar"
                        disabled={busyActionId === act.id}
                        onClick={() => void handleDismissAction(act)}
                        className="inline-flex h-6 w-6 items-center justify-center rounded text-ink-muted transition-colors hover:bg-status-danger-soft hover:text-status-danger cursor-pointer disabled:opacity-50"
                      >
                        <X className="h-3.5 w-3.5" />
                      </button>
                      <Button
                        variant="secondary"
                        size="xs"
                        loading={busyActionId === act.id}
                        onClick={() => void handleApproveAction(act)}
                      >
                        {isFailed ? 'Tentar novamente' : 'Salvar'}
                      </Button>
                    </div>
                  </div>

                  {isFailed && (
                    <div className="px-3.5 pb-2 text-[11.5px] text-status-danger">
                      {failedErrorText}
                    </div>
                  )}

                  {isExpanded && (
                    <div className="border-t border-line-subtle bg-canvas px-3.5 py-2.5">
                      <textarea
                        rows={2}
                        value={factVal}
                        onChange={(e) =>
                          setActionFieldDraft(act.id, 'fact', e.target.value)
                        }
                        className="w-full rounded-md border border-line bg-surface px-2.5 py-1.5 text-[12px] leading-relaxed text-ink outline-none focus:border-accent"
                      />
                    </div>
                  )}
                </div>
              );
            }

            if (act.kind === 'slack_outreach') {
              const targetChan =
                edits.channel ??
                getPayloadString(
                  seedPayload,
                  ['channel', 'target_channel', 'channel_id'],
                  '#canal',
                );
              const msgText =
                edits.text ??
                getPayloadString(seedPayload, ['text', 'message'], act.title);

              return (
                <div
                  key={act.id}
                  className="border-b border-line-subtle last:border-b-0"
                >
                  <div className="flex min-h-[40px] items-center justify-between gap-2.5 px-3.5 py-2 text-[12.5px]">
                    <div className="flex min-w-0 flex-1 items-center gap-2.5">
                      <Send
                        className={`h-3.5 w-3.5 shrink-0 ${
                          isFailed ? 'text-status-danger' : 'text-ink-muted'
                        }`}
                      />
                      <span className="truncate text-ink-secondary">
                        Alinhar em{' '}
                        <strong className="font-medium text-ink">{targetChan}</strong>:{' '}
                        {msgText}
                      </span>
                    </div>
                    <div className="flex shrink-0 items-center gap-1.5">
                      <button
                        type="button"
                        onClick={() =>
                          setExpandedActionIds((p) => ({
                            ...p,
                            [act.id]: !isExpanded,
                          }))
                        }
                        className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                      >
                        {isExpanded ? 'Fechar' : 'Editar'}
                      </button>
                      <button
                        type="button"
                        title="Rejeitar e salvar regra de calibração"
                        disabled={busyActionId === act.id}
                        onClick={() => {
                          setCalibratingActionId(act.id);
                          setCalibrationReason('');
                        }}
                        className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
                      >
                        Calibrar
                      </button>
                      <button
                        type="button"
                        title="Dispensar"
                        disabled={busyActionId === act.id}
                        onClick={() => void handleDismissAction(act)}
                        className="inline-flex h-6 w-6 items-center justify-center rounded text-ink-muted transition-colors hover:bg-status-danger-soft hover:text-status-danger cursor-pointer disabled:opacity-50"
                      >
                        <X className="h-3.5 w-3.5" />
                      </button>
                      <Button
                        variant="secondary"
                        size="xs"
                        loading={busyActionId === act.id}
                        onClick={() => void handleApproveAction(act)}
                      >
                        {isFailed ? 'Tentar novamente' : 'Enviar'}
                      </Button>
                    </div>
                  </div>

                  {isFailed && (
                    <div className="px-3.5 pb-2 text-[11.5px] text-status-danger">
                      {failedErrorText}
                    </div>
                  )}

                  {isExpanded && (
                    <div className="flex flex-col gap-2 border-t border-line-subtle bg-canvas px-3.5 py-2.5">
                      <input
                        type="text"
                        value={targetChan}
                        onChange={(e) =>
                          setActionFieldDraft(act.id, 'channel', e.target.value)
                        }
                        placeholder="#canal ou ID"
                        className="h-7 rounded-md border border-line bg-surface px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
                      />
                      <textarea
                        rows={2}
                        value={msgText}
                        onChange={(e) =>
                          setActionFieldDraft(act.id, 'text', e.target.value)
                        }
                        className="w-full rounded-md border border-line bg-surface px-2.5 py-1.5 text-[12px] leading-relaxed text-ink outline-none focus:border-accent"
                      />
                    </div>
                  )}
                </div>
              );
            }

            // Generic companion row (followup_watch, organize, resolve_items, standalone slack_reaction)
            const fieldKeys =
              act.kind === 'slack_reaction'
                ? ['emoji', 'reaction', 'text']
                : act.kind === 'resolve_items'
                  ? ['reason', 'summary', 'text']
                  : ['summary', 'note', 'text', 'reason'];
            const summaryVal =
              edits.text ??
              getPayloadString(
                seedPayload,
                fieldKeys,
                act.title || act.rationale || act.kind,
              );
            const dueAtVal =
              edits.due_at ??
              getPayloadString(seedPayload, ['due_at'], act.due_at || '');
            const watchReactionVal =
              edits.reaction ??
              getPayloadString(seedPayload, ['reaction', 'emoji'], '');
            const rowPrefix =
              act.kind === 'followup_watch'
                ? 'Watch'
                : act.kind === 'organize'
                  ? 'Organizar'
                  : act.kind === 'resolve_items'
                    ? 'Dar baixa'
                    : act.kind === 'slack_reaction'
                      ? 'Reagir'
                      : act.kind;
            const ctaLabel = isFailed
              ? 'Tentar novamente'
              : act.kind === 'followup_watch'
                ? 'Monitorar'
                : act.kind === 'slack_reaction'
                  ? 'Reagir'
                  : 'Salvar';

            return (
              <div
                key={act.id}
                className="border-b border-line-subtle last:border-b-0"
              >
                <div className="flex min-h-[40px] items-center justify-between gap-2.5 px-3.5 py-2 text-[12.5px]">
                  <div className="flex min-w-0 flex-1 items-center gap-2.5">
                    {act.kind === 'followup_watch' ? (
                      <Clock
                        className={`h-3.5 w-3.5 shrink-0 ${
                          isFailed ? 'text-status-danger' : 'text-ink-muted'
                        }`}
                      />
                    ) : act.kind === 'resolve_items' ? (
                      <Check
                        className={`h-3.5 w-3.5 shrink-0 ${
                          isFailed ? 'text-status-danger' : 'text-ink-muted'
                        }`}
                      />
                    ) : (
                      <FileText
                        className={`h-3.5 w-3.5 shrink-0 ${
                          isFailed ? 'text-status-danger' : 'text-ink-muted'
                        }`}
                      />
                    )}
                    <span className="truncate text-ink-secondary">
                      {rowPrefix}:{' '}
                      <strong className="font-medium text-ink">{summaryVal}</strong>
                    </span>
                  </div>
                  <div className="flex shrink-0 items-center gap-1.5">
                    <button
                      type="button"
                      onClick={() =>
                        setExpandedActionIds((p) => ({
                          ...p,
                          [act.id]: !isExpanded,
                        }))
                      }
                      className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                    >
                      {isExpanded ? 'Fechar' : 'Editar'}
                    </button>
                    <button
                      type="button"
                      title="Rejeitar e salvar regra de calibração"
                      disabled={busyActionId === act.id}
                      onClick={() => {
                        setCalibratingActionId(act.id);
                        setCalibrationReason('');
                      }}
                      className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
                    >
                      Calibrar
                    </button>
                    <button
                      type="button"
                      title="Dispensar"
                      disabled={busyActionId === act.id}
                      onClick={() => void handleDismissAction(act)}
                      className="inline-flex h-6 w-6 items-center justify-center rounded text-ink-muted transition-colors hover:bg-status-danger-soft hover:text-status-danger cursor-pointer disabled:opacity-50"
                    >
                      <X className="h-3.5 w-3.5" />
                    </button>
                    <Button
                      variant="secondary"
                      size="xs"
                      loading={busyActionId === act.id}
                      onClick={() => void handleApproveAction(act)}
                    >
                      {ctaLabel}
                    </Button>
                  </div>
                </div>

                {isFailed && (
                  <div className="px-3.5 pb-2 text-[11.5px] text-status-danger">
                    {failedErrorText}
                  </div>
                )}

                {isExpanded && (
                  <div className="flex flex-col gap-2 border-t border-line-subtle bg-canvas px-3.5 py-2.5">
                    {act.kind === 'followup_watch' && (
                      <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
                        <input
                          type="text"
                          value={dueAtVal}
                          onChange={(e) =>
                            setActionFieldDraft(act.id, 'due_at', e.target.value)
                          }
                          placeholder="Prazo (ISO RFC3339)"
                          className="h-7 rounded-md border border-line bg-surface px-2.5 font-mono text-[11.5px] text-ink outline-none focus:border-accent"
                        />
                        <input
                          type="text"
                          value={watchReactionVal}
                          onChange={(e) =>
                            setActionFieldDraft(act.id, 'reaction', e.target.value)
                          }
                          placeholder="Reação opcional (ex: 👀)"
                          className="h-7 rounded-md border border-line bg-surface px-2.5 text-[11.5px] text-ink outline-none focus:border-accent"
                        />
                      </div>
                    )}
                    <textarea
                      rows={act.kind === 'slack_reaction' ? 1 : 2}
                      value={summaryVal}
                      onChange={(e) =>
                        setActionFieldDraft(act.id, 'text', e.target.value)
                      }
                      className="w-full rounded-md border border-line bg-surface px-2.5 py-1.5 text-[12px] leading-relaxed text-ink outline-none focus:border-accent"
                    />
                  </div>
                )}
              </div>
            );
          }

          if (
            act.status === 'approved' ||
            act.status === 'executed' ||
            act.status === 'executing'
          ) {
            return (
              <div
                key={act.id}
                className="flex min-h-[38px] items-center gap-2 border-b border-line-subtle px-3.5 py-1.5 text-[12.2px] text-ink-secondary last:border-b-0"
              >
                <span className="font-semibold text-status-success">✓</span>
                <span className="truncate">
                  {act.kind === 'memory_fact'
                    ? 'Salvo na memória (learned_memory.md)'
                    : `${act.title || act.kind} executado`}
                </span>
              </div>
            );
          }

          if (act.status === 'rejected' && !isDismissedAction(act)) {
            return (
              <div
                key={act.id}
                className="flex min-h-[36px] items-center border-b border-line-subtle px-3.5 py-1.5 text-[12px] text-ink-muted opacity-70 last:border-b-0"
              >
                ✕ {act.title || act.kind} dispensado
                {hasSavedCalibrationRule(act) ? ' · regra salva' : ''}
              </div>
            );
          }

          return null;
        })}

        {/* 2. Natural Borderless Reply Composer (slack_reply & github_comment) */}
        {replyActions.map((act) => {
          const isFailed = act.status === 'failed';
          const isGitHubComment = act.kind === 'github_comment';
          const replyPairedReaction =
            !isFailed && !isGitHubComment && act.id === pendingReplyAct?.id
              ? pairedPendingReaction
              : undefined;
          if (act.status === 'pending_oversee' || isFailed) {
            if (calibratingActionId === act.id) {
              return renderInlineCalibrateBar(act, replyPairedReaction);
            }

            const seedPayload = act.final_payload ?? act.payload;
            const failedErrorText = isFailed
              ? getPayloadString(act.result, ['error'], 'Falha ao executar ação')
              : '';
            const edits = draftEdits[act.id] || {};
            const replyText =
              edits.text ??
              getPayloadString(
                seedPayload,
                ['text', 'body', 'comment', 'draft_text', 'reply_text', 'message'],
                '',
              );
            const currentReaction = isGitHubComment
              ? ''
              : edits.reaction !== undefined
                ? edits.reaction
                : getPayloadString(
                    seedPayload,
                    ['reaction', 'emoji'],
                    pairedPendingReaction && !isFailed
                      ? getPayloadString(
                          pairedPendingReaction.final_payload ??
                            pairedPendingReaction.payload,
                          ['emoji', 'reaction'],
                        )
                      : '👀',
                  );

            const cycleReaction = () => {
              const idx = REACTION_PALETTE.indexOf(currentReaction);
              const next = REACTION_PALETTE[(idx + 1) % REACTION_PALETTE.length];
              setActionFieldDraft(act.id, 'reaction', next);
            };

            return (
              <div
                key={act.id}
                className="flex flex-col border-b border-line-subtle bg-surface last:border-b-0"
              >
                {isFailed && (
                  <div className="border-b border-status-danger/25 bg-status-danger-soft/60 px-3.5 py-1.5 text-[11.5px] text-status-danger">
                    {failedErrorText}
                  </div>
                )}
                <textarea
                  rows={3}
                  value={replyText}
                  onChange={(e) => setActionFieldDraft(act.id, 'text', e.target.value)}
                  placeholder={
                    isGitHubComment
                      ? 'Escreva um comentário para o GitHub...'
                      : 'Escreva uma resposta...'
                  }
                  className="min-h-[68px] w-full resize-y border-0 bg-transparent px-4 pt-3.5 pb-1.5 text-[13.2px] leading-[1.52] text-ink placeholder:text-ink-muted outline-none"
                />
                <div className="flex items-center justify-between gap-2 px-3 pt-1.5 pb-2.5">
                  {isGitHubComment ? (
                    <span className="inline-flex h-[26px] items-center gap-1.5 px-1 text-[11.5px] text-ink-muted select-none">
                      <Github className="h-3.5 w-3.5" />
                      <span>GitHub</span>
                    </span>
                  ) : (
                    <button
                      type="button"
                      onClick={cycleReaction}
                      title="Clique para alternar reação no Slack"
                      className="inline-flex h-[26px] items-center gap-1.5 rounded-full border border-line-subtle bg-canvas px-2.5 text-[12px] text-ink-secondary transition-colors hover:border-line-strong hover:text-ink cursor-pointer"
                    >
                      <span>{currentReaction || '—'}</span>
                      <span className="text-[11px] text-ink-muted">
                        {currentReaction ? 'reagir' : 'sem reação'}
                      </span>
                    </button>
                  )}

                  <div className="flex items-center gap-1.5">
                    <button
                      type="button"
                      title="Rejeitar rascunho e salvar regra de calibração"
                      disabled={busyActionId === act.id}
                      onClick={() => {
                        setCalibratingActionId(act.id);
                        setCalibrationReason('');
                      }}
                      className="rounded px-1.5 py-0.5 text-[11.5px] text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
                    >
                      Calibrar
                    </button>
                    <button
                      type="button"
                      title="Dispensar rascunho"
                      disabled={busyActionId === act.id}
                      onClick={() => void handleDismissAction(act, replyPairedReaction)}
                      className="inline-flex h-6 w-6 items-center justify-center rounded text-ink-muted transition-colors hover:bg-status-danger-soft hover:text-status-danger cursor-pointer disabled:opacity-50"
                    >
                      <X className="h-3.5 w-3.5" />
                    </button>
                    <Button
                      variant="primary"
                      size="xs"
                      loading={busyActionId === act.id}
                      disabled={
                        isGitHubComment
                          ? !replyText.trim()
                          : !replyText.trim() && !currentReaction
                      }
                      onClick={() =>
                        void handleApproveAction(
                          act,
                          isFailed || isGitHubComment
                            ? undefined
                            : pairedPendingReaction,
                        )
                      }
                    >
                      {isFailed
                        ? 'Tentar novamente'
                        : isGitHubComment
                          ? 'Comentar no GitHub'
                          : 'Enviar no Slack'}
                    </Button>
                  </div>
                </div>
              </div>
            );
          }

          if (act.status === 'rejected' && !isDismissedAction(act)) {
            return (
              <div
                key={act.id}
                className="flex min-h-[36px] items-center border-b border-line-subtle px-3.5 py-1.5 text-[12px] text-ink-muted opacity-70 last:border-b-0"
              >
                ✕ {isGitHubComment ? 'Comentário dispensado' : 'Resposta dispensada'}
                {hasSavedCalibrationRule(act) ? ' · regra salva' : ''}
              </div>
            );
          }

          return null;
        })}
      </div>
    ) : null;

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      <BrainTopBar
        title="Threads"
        liveEnabled={liveEnabled}
        togglingLive={togglingLive}
        wsConnected={anyWsConnected}
        leftSlot={topBarLeftSlot}
        rightSlot={topBarRightSlot}
        onToggleLive={onToggleLive}
      />

      {errorBanner && (
        <div className="flex shrink-0 items-center justify-between gap-2 border-b border-status-danger/30 bg-status-danger-soft px-4 py-1.5 text-[12px] text-status-danger">
          <span className="truncate">{errorBanner}</span>
          <button
            type="button"
            onClick={() => setErrorBanner(null)}
            className="underline cursor-pointer"
          >
            Fechar
          </button>
        </div>
      )}

      {actionBanner && (
        <div className="flex shrink-0 items-center justify-between gap-2 border-b border-status-info/30 bg-status-info-soft px-4 py-1.5 text-[12px] text-status-info">
          <span className="truncate">{actionBanner}</span>
          <button
            type="button"
            onClick={() => setActionBanner(null)}
            className="underline cursor-pointer"
          >
            Fechar
          </button>
        </div>
      )}

      {/* Body: Onboarding Empty State OR Split Master-Detail */}
      {isOnboardingEmpty ? (
        <div className="flex flex-1 items-center justify-center p-6">
          <div className="w-full max-w-md rounded-xl border border-line bg-surface p-2">
            <EmptyState
              icon={<Radio className="h-5 w-5" />}
              title="Connect Slack or GitHub to Brain"
              description={
                workspaces.length > 0 || githubStatus?.detected_user?.login
                  ? `Choose a Slack workspace${
                      workspaces.length > 0 ? ` (${workspaces.length} found)` : ''
                    } or enable GitHub${
                      githubStatus?.detected_user?.login
                        ? ` (@${githubStatus.detected_user.login})`
                        : ''
                    } to stream threads, PRs, reviews, and CI events into Brain.`
                  : 'Connect a Slack workspace via slackcli or enable GitHub polling (gh CLI / GITHUB_TOKEN) to triage threads, PRs, reviews, and CI failures.'
              }
              action={
                <div className="flex flex-wrap items-center justify-center gap-2">
                  <Button
                    variant="primary"
                    size="sm"
                    icon={<Hash className="h-3.5 w-3.5" />}
                    onClick={() => openSourcesModal('slack')}
                  >
                    Connect Slack
                  </Button>
                  <Button
                    variant="secondary"
                    size="sm"
                    icon={<Github className="h-3.5 w-3.5" />}
                    onClick={() => openSourcesModal('github')}
                  >
                    Connect GitHub
                  </Button>
                </div>
              }
            />
          </div>
        </div>
      ) : (
      <div className="flex min-h-0 flex-1 overflow-hidden">
        {/* Left Flat Hairline Thread List */}
        <aside
          className={`flex w-full shrink-0 flex-col border-r border-line-subtle bg-rail lg:w-[316px] xl:w-[336px] ${
            selectedThread ? 'hidden lg:flex' : 'flex'
          }`}
        >
          {/* Non-Clipping Contextual Filter Hierarchy */}
          <div className="shrink-0 space-y-2 border-b border-line-subtle px-3 pt-2.5 pb-2.5">
            {/* Search Input with Quick Clear */}
            <div className="relative flex items-center">
              <Search className="pointer-events-none absolute left-2.5 h-3.5 w-3.5 text-ink-muted" />
              <input
                type="text"
                value={searchQuery}
                onChange={(e) => onSearchQueryChange(e.target.value)}
                placeholder="Search threads, PRs, channels..."
                className={`h-[30px] w-full rounded-md border border-line-subtle bg-surface pl-8 text-[12px] text-ink placeholder:text-ink-muted outline-none transition-colors focus:border-line-strong ${
                  searchQuery ? 'pr-7' : 'pr-2.5'
                }`}
              />
              {searchQuery && (
                <button
                  type="button"
                  onClick={() => onSearchQueryChange('')}
                  aria-label="Clear search"
                  title="Clear search"
                  className="absolute right-1.5 inline-flex h-5 w-5 items-center justify-center rounded text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                >
                  <X className="h-3 w-3" />
                </button>
              )}
            </div>

            {/* Row 1: Source / Account Pills (flex-wrap, never clipped) */}
            {filterWorkspaces.length > 0 && (
              <div className="flex flex-wrap items-center gap-1">
                <button
                  type="button"
                  onClick={() => handleSelectWorkspaceFilter('all')}
                  className={`inline-flex h-[22px] items-center rounded-md border px-2 text-[11px] font-medium transition-colors cursor-pointer ${
                    workspaceFilter === 'all'
                      ? 'border-line-strong bg-elevated font-semibold text-ink'
                      : 'border-transparent text-ink-muted hover:bg-elevated/60 hover:text-ink'
                  }`}
                >
                  All
                </button>

                {slackWorkspaceItems.length > 1 && githubWorkspaceItems.length > 0 && (
                  <button
                    type="button"
                    onClick={() => handleSelectWorkspaceFilter('source:slack')}
                    className={`inline-flex h-[22px] items-center gap-1 rounded-md border px-2 text-[11px] font-medium transition-colors cursor-pointer ${
                      workspaceFilter === 'source:slack'
                        ? 'border-line-strong bg-elevated font-semibold text-ink'
                        : 'border-transparent text-ink-muted hover:bg-elevated/60 hover:text-ink'
                    }`}
                  >
                    <Hash className="h-2.5 w-2.5 shrink-0" />
                    <span>Slack</span>
                  </button>
                )}

                {githubWorkspaceItems.length > 1 && slackWorkspaceItems.length > 0 && (
                  <button
                    type="button"
                    onClick={() => handleSelectWorkspaceFilter('source:github')}
                    className={`inline-flex h-[22px] items-center gap-1 rounded-md border px-2 text-[11px] font-medium transition-colors cursor-pointer ${
                      workspaceFilter === 'source:github'
                        ? 'border-line-strong bg-elevated font-semibold text-ink'
                        : 'border-transparent text-ink-muted hover:bg-elevated/60 hover:text-ink'
                    }`}
                  >
                    <Github className="h-2.5 w-2.5 shrink-0" />
                    <span>GitHub</span>
                  </button>
                )}

                {filterWorkspaces.map((ws) => {
                  const active = workspaceFilter === ws.profile;
                  return (
                    <button
                      key={ws.profile}
                      type="button"
                      onClick={() => handleSelectWorkspaceFilter(ws.profile)}
                      title={`${ws.source === 'github' ? 'GitHub' : 'Slack'}: ${ws.name}`}
                      className={`inline-flex h-[22px] max-w-full items-center gap-1 rounded-md border px-2 text-[11px] transition-colors cursor-pointer ${
                        active
                          ? 'border-line-strong bg-elevated font-semibold text-ink'
                          : 'border-transparent font-medium text-ink-muted hover:bg-elevated/60 hover:text-ink'
                      }`}
                    >
                      {ws.source === 'github' ? (
                        <Github className="h-3 w-3 shrink-0 opacity-85" />
                      ) : (
                        <Hash className="h-3 w-3 shrink-0 opacity-75" />
                      )}
                      <span className="max-w-[136px] truncate">{ws.name}</span>
                    </button>
                  );
                })}
              </div>
            )}

            {/* Row 2a: Primary Triage Segmented Bar (100% width, combinable with Type Chips) */}
            <div
              role="tablist"
              aria-label="Thread triage filter"
              className="grid grid-cols-4 gap-0.5 rounded-md border border-line-subtle bg-surface p-0.5"
            >
              <button
                type="button"
                role="tab"
                aria-selected={effectiveTriage === 'all'}
                onClick={() => handleSelectTriage('all')}
                className={`inline-flex h-[24px] items-center justify-center rounded-[5px] px-1 text-[10.8px] whitespace-nowrap transition-colors cursor-pointer ${
                  effectiveTriage === 'all'
                    ? 'bg-elevated font-semibold text-ink shadow-2xs'
                    : 'font-medium text-ink-muted hover:text-ink'
                }`}
              >
                All
              </button>

              <button
                type="button"
                role="tab"
                aria-selected={effectiveTriage === 'unread'}
                onClick={() => handleSelectTriage('unread')}
                className={`inline-flex h-[24px] items-center justify-center gap-1 rounded-[5px] px-1 text-[10.8px] whitespace-nowrap transition-colors cursor-pointer ${
                  effectiveTriage === 'unread'
                    ? 'bg-elevated font-semibold text-ink shadow-2xs'
                    : 'font-medium text-ink-muted hover:text-ink'
                }`}
              >
                <span>Unread</span>
                {unreadTotal > 0 && (
                  <span className="rounded-full bg-status-info-soft px-1.5 py-0 text-[9.5px] font-semibold text-status-info tabular-nums">
                    {unreadTotal}
                  </span>
                )}
              </button>

              <button
                type="button"
                role="tab"
                aria-selected={effectiveTriage === 'active'}
                onClick={() => handleSelectTriage('active')}
                className={`inline-flex h-[24px] items-center justify-center gap-1 rounded-[5px] px-1 text-[10.8px] whitespace-nowrap transition-colors cursor-pointer ${
                  effectiveTriage === 'active'
                    ? 'bg-elevated font-semibold text-ink shadow-2xs'
                    : 'font-medium text-ink-muted hover:text-ink'
                }`}
              >
                {anyThreadWorking && (
                  <span className="relative flex h-1.5 w-1.5 shrink-0" aria-hidden="true">
                    <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-status-info opacity-75" />
                    <span className="relative inline-flex h-1.5 w-1.5 rounded-full bg-status-info" />
                  </span>
                )}
                <span>Active</span>
                {displayActiveTotal > 0 && (
                  <span className="rounded-full bg-status-info-soft px-1.5 py-0 text-[9.5px] font-semibold text-status-info tabular-nums">
                    {displayActiveTotal}
                  </span>
                )}
              </button>

              <button
                type="button"
                role="tab"
                aria-selected={effectiveTriage === 'oversee'}
                onClick={() => handleSelectTriage('oversee')}
                className={`inline-flex h-[24px] items-center justify-center gap-1 rounded-[5px] px-1 text-[10.8px] whitespace-nowrap transition-colors cursor-pointer ${
                  effectiveTriage === 'oversee'
                    ? 'bg-elevated font-semibold text-ink shadow-2xs'
                    : 'font-medium text-ink-muted hover:text-ink'
                }`}
              >
                <span>Oversee</span>
                {pendingOverseeTotal > 0 && (
                  <span className="rounded-full bg-status-attention-soft px-1.5 py-0 text-[9.5px] font-semibold text-status-attention tabular-nums">
                    {pendingOverseeTotal}
                  </span>
                )}
              </button>
            </div>

            {/* Row 2b: Contextual Type Chips (toggleable, flex-wrap, zero clipping) */}
            <div className="flex flex-wrap items-center gap-1">
              {visibleTypeChips.map((chip) => {
                const active = kindFilter === chip.id;
                return (
                  <button
                    key={chip.id}
                    type="button"
                    aria-pressed={active}
                    onClick={() => onKindFilterChange(active ? 'all' : chip.id)}
                    className={`inline-flex h-[22px] items-center rounded-full border px-2 text-[10.8px] transition-colors cursor-pointer ${
                      active
                        ? 'border-accent/45 bg-accent-soft font-semibold text-accent'
                        : 'border-line-subtle bg-surface font-medium text-ink-secondary hover:border-line hover:text-ink'
                    }`}
                  >
                    {chip.label}
                  </button>
                );
              })}

              {hasActiveFilters && (
                <button
                  type="button"
                  onClick={handleResetFilters}
                  title="Reset all filters"
                  className="ml-auto inline-flex h-[22px] items-center gap-0.5 rounded px-1.5 text-[10.5px] font-medium text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                >
                  <X className="h-2.5 w-2.5" />
                  <span>Reset</span>
                </button>
              )}
            </div>
          </div>

          {/* Flat 2-Line Rows */}
          <div className="flex-1 overflow-y-auto">
            {loadingThreads && threads.length === 0 ? (
              <div className="flex items-center justify-center gap-2 py-14 text-[12px] text-ink-muted">
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
                Loading threads…
              </div>
            ) : filteredThreads.length === 0 ? (
              <div className="px-4 py-10 text-center">
                <p className="text-[12px] text-ink-muted">
                  {!hasActiveFilters
                    ? followedGitHubAccounts.length > 0 && followedWorkspaces.length === 0
                      ? 'Waiting for incoming GitHub threads…'
                      : followedGitHubAccounts.length > 0
                        ? 'Waiting for incoming Slack or GitHub threads…'
                        : 'Waiting for incoming Slack threads…'
                    : 'No threads match the active filters.'}
                </p>
                {!hasActiveFilters ? (
                  <div className="mt-3">
                    <Button
                      variant="secondary"
                      size="xs"
                      loading={syncingRecent}
                      icon={<Download className="h-3.5 w-3.5" />}
                      onClick={() => void handleFetchRecent()}
                    >
                      Sync recent
                    </Button>
                  </div>
                ) : (
                  <div className="mt-3 flex flex-wrap items-center justify-center gap-2">
                    <Button
                      variant="secondary"
                      size="xs"
                      onClick={handleResetFilters}
                    >
                      Reset filters
                    </Button>
                    {hasMore && (
                      <Button
                        variant="ghost"
                        size="xs"
                        loading={loadingMore}
                        onClick={onLoadMore}
                      >
                        Load older
                      </Button>
                    )}
                  </div>
                )}
              </div>
            ) : (
              <div className="flex flex-col">
                {(() => {
                  const renderThreadCard = (th: IncomingThread) => {
                    const isSelected = th.id === selectedThreadId;
                    const ws = getThreadLiveStatus(th);
                    const wsPhase = ws ? getEffectiveWorkspacePhase(ws) : null;
                    const wsAwaitingHuman = isWorkspaceAwaitingHuman(ws);
                    const wsWorking = isWorkspaceWorking(ws);
                    const wsActive =
                      ws != null
                        ? wsPhase !== 'hibernated' &&
                          wsPhase !== 'inactive' &&
                          Boolean(ws.is_active)
                        : false;
                    const pendingCnt = getThreadPendingCount(th);
                    const failedCnt = getThreadFailedCount(th);
                    const hasFailed = failedCnt > 0 || th.brain_status === 'failed';
                    const hasPending = pendingCnt > 0 || th.brain_status === 'pending_oversee';
                    const hasActiveWs =
                      ws != null
                        ? wsActive
                        : Boolean(th.linked_environment_id) ||
                          th.brain_status === 'active_workspace';
                    const unread = th.unread_count > 0;
                    const isMuted =
                      !hasPending &&
                      !hasFailed &&
                      !unread &&
                      !wsActive &&
                      (th.brain_status === 'ignored' || th.brain_status === 'resolved');

                    const isGh = isGitHubThread(th);
                    const hasCiFail = isGh && th.github?.ci_status === 'failure';

                    let dotTone: StatusTone = 'neutral';
                    let dotPulse = false;
                    if (hasFailed || wsPhase === 'failed') {
                      dotTone = 'danger';
                      dotPulse = hasFailed;
                    } else if (wsAwaitingHuman || hasPending) {
                      dotTone = 'attention';
                      dotPulse = true;
                    } else if (wsWorking) {
                      dotTone = 'info';
                      dotPulse = true;
                    } else if (hasCiFail) {
                      dotTone = 'danger';
                    } else if (hasActiveWs) {
                      dotTone = 'success';
                    } else if (unread || th.brain_status === 'watching') {
                      dotTone = 'info';
                    }

                    const cleanChan = formatCleanChannelLabel(
                      th.channel_name,
                      th.channel_kind,
                      th.github,
                    );
                    const titleText =
                      filterWorkspaces.length > 1 && th.workspace_name && !isGh
                        ? `${th.workspace_name} · ${cleanChan}`
                        : cleanChan;
                    const cleanAuthor = (th.last_author_name || '')
                      .replace(/^@/, '')
                      .trim();
                    const cleanPreview = stripPreviewNoise(
                      th.preview_text || th.github?.title || '',
                    );
                    const previewLine = cleanAuthor
                      ? `${cleanAuthor}: ${cleanPreview || '...'}`
                      : cleanPreview || '(sem texto)';

                    const rawLiveActivity =
                      ws && (wsWorking || wsAwaitingHuman)
                        ? (wsAwaitingHuman &&
                          ws.pending_human_question?.trim()
                            ? ws.pending_human_question
                            : getWorkspaceActivitySummary(ws)) || ''
                        : '';
                    const liveActivityPreview = stripPreviewNoise(rawLiveActivity);

                    const effectiveFailedCnt =
                      failedCnt > 0 ? failedCnt : hasFailed ? 1 : 0;
                    const showGhRowBadges =
                      isGh && hasGitHubThreadBadges(th.github, th.channel_kind);
                    const showMetaRow = Boolean(ws) || showGhRowBadges;

                    let rowBgAndBorderCls = 'bg-transparent hover:bg-elevated/45';
                    if (isSelected) {
                      rowBgAndBorderCls =
                        'bg-elevated shadow-[inset_2px_0_0_var(--accent)]';
                    } else if (wsAwaitingHuman) {
                      rowBgAndBorderCls =
                        'border-l-2 border-l-status-attention bg-status-attention-soft/20 hover:bg-status-attention-soft/35';
                    } else if (wsWorking) {
                      rowBgAndBorderCls =
                        'border-l-2 border-l-status-info bg-status-info-soft/20 hover:bg-status-info-soft/35';
                    }

                    return (
                      <div
                        key={th.id}
                        role="button"
                        tabIndex={0}
                        onClick={() => onSelectThread(th.id)}
                        onKeyDown={(e) => {
                          if (e.key === 'Enter' || e.key === ' ') {
                            e.preventDefault();
                            onSelectThread(th.id);
                          }
                        }}
                        className={`group w-full border-b border-line-subtle px-3.5 py-[11px] text-left transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent/50 ${rowBgAndBorderCls} ${
                          isMuted && !isSelected
                            ? 'opacity-70 hover:opacity-100'
                            : ''
                        }`}
                      >
                        {/* Line 1: Status dot + source icon + channel + @mention + failed/pending indicator + relative age + delete */}
                        <div className="mb-[3px] flex items-center justify-between gap-2">
                          <div className="flex min-w-0 items-center gap-[6px]">
                            <StatusDot tone={dotTone} pulse={dotPulse} size="sm" />
                            {isGh &&
                              (th.channel_kind === 'github_branch' ? (
                                <GitBranch className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                              ) : (
                                <Github className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                              ))}
                            <span
                              className={`truncate text-[12.8px] text-ink ${
                                hasFailed || hasPending || unread || wsWorking
                                  ? 'font-semibold'
                                  : 'font-medium'
                              }`}
                            >
                              {titleText}
                            </span>
                            {(th.mentions_self || th.capture_reason === 'mention') && (
                              <span className="shrink-0 rounded bg-accent-soft px-1.5 py-0 text-[10px] font-semibold text-accent">
                                @você
                              </span>
                            )}
                          </div>

                          <div className="flex shrink-0 items-center gap-1.5 text-[11px] text-ink-muted tabular-nums">
                            {effectiveFailedCnt > 0 && (
                              <span className="text-[10.8px] font-medium text-status-danger">
                                {effectiveFailedCnt}{' '}
                                {effectiveFailedCnt === 1 ? 'falha' : 'falhas'}
                              </span>
                            )}
                            {pendingCnt > 0 && (
                              <span className="text-[10.8px] font-medium text-status-attention">
                                {pendingCnt} {pendingCnt === 1 ? 'ação' : 'ações'}
                              </span>
                            )}
                            <span>{formatCompactAge(th.last_event_at, nowMs)}</span>
                            {onDeleteThread && (
                              <button
                                type="button"
                                title="Delete thread"
                                aria-label="Delete thread"
                                onClick={(e) => {
                                  e.stopPropagation();
                                  void onDeleteThread(th.id);
                                }}
                                onKeyDown={(e) => e.stopPropagation()}
                                className={`inline-flex h-5 items-center justify-center rounded text-ink-muted transition-all hover:bg-status-danger-soft hover:text-status-danger cursor-pointer ${
                                  isSelected
                                    ? 'w-5 opacity-80 hover:opacity-100'
                                    : 'w-0 overflow-hidden opacity-0 group-hover:w-5 group-hover:opacity-100 focus-visible:w-5 focus-visible:opacity-100'
                                }`}
                              >
                                <Trash2 className="h-3 w-3 shrink-0" />
                              </button>
                            )}
                          </div>
                        </div>

                        {/* Compact Live Workspace Badge + GitHub Badges Sub-Row */}
                        {showMetaRow && (
                          <div className="mb-[3px] flex flex-wrap items-center gap-1 pl-[13px]">
                            {ws && <ThreadWorkspaceCardBadge ws={ws} />}
                            {showGhRowBadges && (
                              <GitHubThreadBadges
                                meta={th.github}
                                channelKind={th.channel_kind}
                              />
                            )}
                          </div>
                        )}

                        {/* Line 2: Live agent activity preview (when working/needs_human) or message preview */}
                        {liveActivityPreview ? (
                          <div
                            className={`flex items-center gap-1.5 truncate pl-[13px] text-[11.8px] ${
                              wsAwaitingHuman
                                ? 'text-status-attention'
                                : 'text-ink-secondary'
                            }`}
                            title={liveActivityPreview}
                          >
                            <span className="shrink-0 font-mono text-[11px] opacity-75">
                              ↳
                            </span>
                            <span className="truncate">{liveActivityPreview}</span>
                          </div>
                        ) : (
                          <div className="truncate pl-[13px] text-[12px] text-ink-secondary">
                            {previewLine}
                          </div>
                        )}
                      </div>
                    );
                  };

                  const shouldPinWorking =
                    effectiveTriage === 'all' && searchQuery.trim() === '';
                  const workingThreads = shouldPinWorking
                    ? filteredThreads.filter((th) =>
                        isWorkspaceWorking(getThreadLiveStatus(th)),
                      )
                    : [];

                  if (workingThreads.length === 0) {
                    return filteredThreads.map(renderThreadCard);
                  }

                  const workingIds = new Set(workingThreads.map((th) => th.id));
                  const recentThreads = filteredThreads.filter(
                    (th) => !workingIds.has(th.id),
                  );

                  return (
                    <>
                      <div className="sticky top-0 z-10 flex items-center gap-1.5 border-b border-line-subtle bg-rail/95 px-3.5 py-1.5 text-[10px] font-semibold tracking-wider text-status-info uppercase backdrop-blur-xs">
                        <span
                          className="relative flex h-1.5 w-1.5 shrink-0"
                          aria-hidden="true"
                        >
                          <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-status-info opacity-75" />
                          <span className="relative inline-flex h-1.5 w-1.5 rounded-full bg-status-info" />
                        </span>
                        <span>EM ANDAMENTO ({workingThreads.length})</span>
                      </div>
                      {workingThreads.map(renderThreadCard)}
                      {recentThreads.length > 0 && (
                        <>
                          <div className="flex items-center border-b border-line-subtle bg-rail/95 px-3.5 py-1.5 text-[10px] font-semibold tracking-wider text-ink-muted uppercase">
                            RECENTES
                          </div>
                          {recentThreads.map(renderThreadCard)}
                        </>
                      )}
                    </>
                  );
                })()}

                {hasMore && (
                  <div className="p-3 text-center">
                    <Button
                      variant="secondary"
                      size="xs"
                      loading={loadingMore}
                      onClick={onLoadMore}
                    >
                      Carregar anteriores
                    </Button>
                  </div>
                )}
              </div>
            )}
          </div>
        </aside>

        {/* Right Detail: Flat Header + Breathable Conversation + Minimalist Oversee Dock */}
        <section
          className={`min-w-0 flex-1 flex-col overflow-hidden bg-canvas ${
            selectedThread ? 'flex' : 'hidden lg:flex'
          }`}
        >
          {!selectedThread ? (
            <div className="flex flex-1 items-center justify-center p-6">
              <EmptyState
                compact
                icon={<MessageSquare className="h-4 w-4" />}
                title="Selecione uma conversa"
                description="Leia a thread limpa, revise ações propostas no dock minimalista ou simule o circuito no Canvas."
              />
            </div>
          ) : isGitHubThread(selectedThread) ? (
            <>
              <GitHubThreadView
                thread={selectedThread}
                messages={selectedMessages}
                detailLoading={detailLoading}
                hydrating={hydrating}
                processingThread={processingThread}
                latestRun={selectedLatestRun}
                workspaceLink={selectedWorkspace}
                liveWorkspaceStatus={selectedLiveWsStatus}
                projects={projects}
                nowMs={nowMs}
                onBack={() => onSelectThread(null)}
                onRefreshThread={handleHydrateSelected}
                onProcessThread={handleProcessSelected}
                onSimulateInCanvas={onSimulateInCanvas}
                onDeleteThread={onDeleteThread}
                onOpenEnvironment={onOpenEnvironment}
                onOpenRun={onOpenRun}
                onWorkspaceStatusUpdated={onWorkspaceStatusUpdated}
                onThreadHydrated={onThreadHydrated}
                onThreadDetailLoaded={onThreadDetailLoaded}
              />

              {visibleDockItemsCount > 0 && (
                <div className="shrink-0 max-h-[45%] overflow-y-auto border-t border-line bg-canvas px-5 py-3 sm:px-7">
                  <div className="mx-auto max-w-3xl">
                    {renderOverseeDock('mt-0')}
                  </div>
                </div>
              )}
            </>
          ) : (
            <>
              {/* Flat Minimal Thread Header */}
              <div className="flex h-[46px] shrink-0 items-center justify-between gap-3 border-b border-line-subtle bg-canvas px-4 sm:px-6">
                <div className="flex min-w-0 items-center gap-2.5">
                  <button
                    type="button"
                    onClick={() => onSelectThread(null)}
                    className="inline-flex h-7 items-center gap-1 rounded-md border border-line bg-surface px-2 text-[11.5px] text-ink-secondary hover:text-ink lg:hidden cursor-pointer"
                  >
                    <ArrowLeft className="h-3.5 w-3.5" />
                  </button>

                  {isGitHubThread(selectedThread) && (
                    <Github className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                  )}
                  {selectedThread.channel_kind === 'github_branch' && (
                    <GitBranch className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                  )}

                  <h2 className="truncate text-[14px] font-semibold tracking-tight text-ink">
                    {formatCleanChannelLabel(
                      selectedThread.channel_name,
                      selectedThread.channel_kind,
                      selectedThread.github,
                    )}
                  </h2>

                  {isGitHubThread(selectedThread) && (
                    <div className="hidden items-center gap-1.5 sm:flex">
                      <GitHubThreadBadges
                        meta={selectedThread.github}
                        channelKind={selectedThread.channel_kind}
                        showBranchAlways
                      />
                    </div>
                  )}

                  <span className="shrink-0 text-[12px] text-ink-muted tabular-nums">
                    {(selectedMessages?.length ?? selectedThread.message_count) || 0}{' '}
                    {(selectedMessages?.length ?? selectedThread.message_count) === 1
                      ? 'msg'
                      : 'msgs'}
                  </span>

                  {selectedLiveWsStatus &&
                    (() => {
                      const pillMeta = getHeaderWorkspacePillMeta(selectedLiveWsStatus);
                      const canOpenRun = Boolean(
                        selectedLiveWsStatus.run_id && onOpenRun,
                      );
                      const canOpenEnv = Boolean(
                        selectedLiveWsStatus.environment_id && onOpenEnvironment,
                      );
                      const handlePillClick = canOpenRun
                        ? () => onOpenRun!(selectedLiveWsStatus.run_id!)
                        : canOpenEnv
                          ? () =>
                              onOpenEnvironment!(selectedLiveWsStatus.environment_id)
                          : undefined;

                      const baseCls = `inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-full border px-2.5 py-0.5 text-[11px] font-medium ${pillMeta.toneCls}`;
                      if (handlePillClick) {
                        return (
                          <button
                            type="button"
                            onClick={handlePillClick}
                            title={
                              canOpenRun
                                ? 'Abrir execução do agente (Run)'
                                : 'Abrir workspace vinculado'
                            }
                            className={`${baseCls} transition-colors ${pillMeta.hoverCls} cursor-pointer`}
                          >
                            {pillMeta.icon}
                            <span>{pillMeta.label}</span>
                            <ArrowUpRight className="h-3 w-3 shrink-0 opacity-80" />
                          </button>
                        );
                      }
                      return (
                        <span className={baseCls}>
                          {pillMeta.icon}
                          <span>{pillMeta.label}</span>
                        </span>
                      );
                    })()}

                  {!selectedThread.hydrated_at && (
                    <span className="hidden items-center gap-1 text-[11px] text-ink-muted sm:inline-flex">
                      <Loader2 className="h-3 w-3 animate-spin" />
                      hidratando…
                    </span>
                  )}
                </div>

                <div className="flex shrink-0 items-center gap-1">
                  <Button
                    variant="ghost"
                    size="xs"
                    iconOnly
                    loading={hydrating}
                    aria-label={
                      isGitHubThread(selectedThread)
                        ? 'Atualizar do GitHub'
                        : 'Atualizar thread do Slack'
                    }
                    title={
                      isGitHubThread(selectedThread)
                        ? 'Atualizar do GitHub'
                        : 'Atualizar mensagens do Slack via slackcli'
                    }
                    icon={<RefreshCw className="h-3.5 w-3.5" />}
                    onClick={() => void handleHydrateSelected()}
                  />

                  <Button
                    variant="ghost"
                    size="xs"
                    iconOnly
                    loading={!isGitHubThread(selectedThread) && openingSlack}
                    disabled={
                      isGitHubThread(selectedThread) &&
                      !isSafeExternalUrl(selectedThread.permalink)
                    }
                    aria-label={
                      isGitHubThread(selectedThread) ? 'Abrir no GitHub' : 'Abrir no Slack'
                    }
                    title={
                      isGitHubThread(selectedThread) ? 'Abrir no GitHub' : 'Abrir no Slack'
                    }
                    icon={<ExternalLink className="h-3.5 w-3.5" />}
                    onClick={() => handleOpenExternalThread(selectedThread)}
                  />

                  {onDeleteThread && (
                    <Button
                      variant="ghost"
                      size="xs"
                      iconOnly
                      aria-label="Delete thread"
                      title="Delete thread"
                      icon={<Trash2 className="h-3.5 w-3.5" />}
                      className="text-ink-muted hover:bg-status-danger-soft hover:text-status-danger"
                      onClick={() => void onDeleteThread(selectedThread.id)}
                    />
                  )}

                  {(() => {
                    const rawSignals = selectedLatestRun?.signals ?? {};
                    const signalsCount = Object.entries(rawSignals).filter(([k, v]) => {
                      if (
                        (k === 'engage_mode' || k === 'action_kind') &&
                        typeof rawSignals[k] === 'string'
                      ) {
                        const parentKey =
                          k === 'engage_mode' ? 'needs_engage' : 'needs_action';
                        if (typeof rawSignals[parentKey] === 'number') return false;
                      }
                      return (
                        typeof v === 'number' ||
                        typeof v === 'string' ||
                        typeof v === 'boolean'
                      );
                    }).length;

                    return (
                      <div ref={moreMenuRef} className="relative inline-flex">
                        <button
                          type="button"
                          onClick={() => setMoreMenuOpen((v) => !v)}
                          aria-haspopup="menu"
                          aria-expanded={moreMenuOpen}
                          aria-label="Mais opções"
                          title="Mais opções"
                          className={`inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md border border-transparent transition-colors select-none cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 focus-visible:ring-offset-1 focus-visible:ring-offset-canvas ${
                            moreMenuOpen
                              ? 'bg-elevated text-ink'
                              : 'bg-transparent text-ink-secondary hover:bg-elevated hover:text-ink'
                          }`}
                        >
                          {processingThread && !moreMenuOpen ? (
                            <Loader2
                              className="h-3.5 w-3.5 animate-spin text-status-info"
                              aria-hidden="true"
                            />
                          ) : (
                            <MoreHorizontal className="h-3.5 w-3.5" />
                          )}
                        </button>

                        {moreMenuOpen && (
                          <div
                            role="menu"
                            aria-label="Mais opções da thread"
                            className={`absolute top-full right-0 z-40 mt-1.5 rounded-lg border border-line bg-surface p-1 text-ink shadow-popover transition-[width] duration-150 ${
                              moreSignalsExpanded
                                ? 'w-[300px] sm:w-[340px]'
                                : 'w-[224px]'
                            }`}
                          >
                            <button
                              type="button"
                              role="menuitem"
                              disabled={processingThread}
                              onClick={() => {
                                if (processingThread) return;
                                setMoreMenuOpen(false);
                                void handleProcessSelected();
                              }}
                              className="flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-[12.5px] font-medium text-ink transition-colors hover:bg-elevated cursor-pointer focus-visible:outline-none focus-visible:bg-elevated disabled:pointer-events-none disabled:opacity-60"
                            >
                              {processingThread ? (
                                <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-status-info" />
                              ) : (
                                <Play className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                              )}
                              <span className="flex-1 truncate">
                                {processingThread ? 'Processando…' : 'Processar'}
                              </span>
                            </button>

                            <button
                              type="button"
                              role="menuitem"
                              onClick={() => {
                                setMoreMenuOpen(false);
                                onSimulateInCanvas(
                                  selectedThread.id,
                                  selectedLatestRun?.flow_id,
                                );
                              }}
                              className="flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-[12.5px] font-medium text-ink transition-colors hover:bg-elevated cursor-pointer focus-visible:outline-none focus-visible:bg-elevated"
                            >
                              <GitBranch className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                              <span className="flex-1 truncate">Simular no Canvas</span>
                            </button>

                            <div
                              role="separator"
                              className="my-1 border-t border-line-subtle"
                            />

                            <button
                              type="button"
                              role="menuitem"
                              aria-expanded={moreSignalsExpanded}
                              onClick={() => setMoreSignalsExpanded((v) => !v)}
                              className={`flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-[12.5px] font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:bg-elevated ${
                                moreSignalsExpanded
                                  ? 'bg-elevated/70 text-ink'
                                  : 'text-ink hover:bg-elevated'
                              }`}
                            >
                              <Activity className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                              <span className="flex-1 truncate">Sinais</span>
                              {signalsCount > 0 && (
                                <span className="rounded-full bg-elevated px-1.5 py-0 text-[10.5px] font-semibold text-ink-secondary tabular-nums">
                                  {signalsCount}
                                </span>
                              )}
                              {moreSignalsExpanded ? (
                                <ChevronDown className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                              ) : (
                                <ChevronRight className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                              )}
                            </button>

                            {moreSignalsExpanded && (
                              <div className="mt-1 rounded-md border border-line-subtle bg-canvas/75 p-2.5">
                                <div className="mb-2 flex flex-wrap items-center justify-between gap-1.5 text-[11px] text-ink-muted">
                                  {selectedLatestRun ? (
                                    <span className="truncate font-mono">
                                      Circuito:{' '}
                                      <strong className="text-ink">
                                        {selectedLatestRun.flow_name ||
                                          selectedLatestRun.flow_id}
                                      </strong>{' '}
                                      · {selectedLatestRun.duration_ms}ms
                                    </span>
                                  ) : (
                                    <span>Ainda não avaliada por um circuito.</span>
                                  )}
                                  <button
                                    type="button"
                                    disabled={processingThread}
                                    onClick={() => {
                                      setMoreMenuOpen(false);
                                      void handleProcessSelected();
                                    }}
                                    className="shrink-0 rounded px-1.5 py-0.5 text-[11px] text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
                                  >
                                    ↻ Reprocessar
                                  </button>
                                </div>

                                <div className="max-h-[280px] overflow-y-auto pr-0.5">
                                  <JevSignalGrid
                                    signals={rawSignals}
                                    compact
                                  />
                                </div>
                              </div>
                            )}
                          </div>
                        )}
                      </div>
                    );
                  })()}
                </div>
              </div>

              {/* Breathable Conversation Column */}
              <div className="flex-1 overflow-y-auto px-5 pt-6 pb-12 sm:px-7">
                <div className="mx-auto flex max-w-3xl flex-col">
                  {/* Flat Messages Directly on Canvas */}
                  {detailLoading && !selectedMessages ? (
                    <div className="flex items-center justify-center gap-2 py-12 text-[12.5px] text-ink-muted">
                      <Loader2 className="h-4 w-4 animate-spin" />
                      Carregando mensagens…
                    </div>
                  ) : (selectedMessages ?? []).length === 0 ? (
                    <div className="py-10 text-center text-[12.5px] text-ink-muted">
                      Nenhuma mensagem hidratada ainda. Clique no ícone de atualizar para buscar do{' '}
                      {isGitHubThread(selectedThread) ? 'GitHub' : 'Slack'}.
                    </div>
                  ) : (
                    <div className="flex flex-col gap-5">
                      {(selectedMessages ?? []).map((msg) => (
                        <FlatMessageRow
                          key={`${msg.message_ts}-${msg.id}`}
                          message={msg}
                          isGitHub={isGitHubThread(selectedThread)}
                          onOpenMessageInSlack={() =>
                            handleOpenExternalThread(selectedThread, msg.message_ts)
                          }
                        />
                      ))}
                    </div>
                  )}

                  {/* Unified Live Workspace & Agent Run Progress Card (1:1 deduplicated) */}
                  {selectedLiveWsStatus && (
                    <LiveWorkspaceRunCard
                      threadId={selectedThread.id}
                      ws={selectedLiveWsStatus}
                      nowMs={nowMs}
                      onOpenRun={onOpenRun}
                      onOpenEnvironment={onOpenEnvironment}
                      onWorkspaceStatusUpdated={onWorkspaceStatusUpdated}
                    />
                  )}

                  {/* Unified Minimalist Oversee Dock */}
                  {renderOverseeDock(selectedLiveWsStatus ? 'mt-3' : 'mt-7')}

                  {/* Quiet 1-Line Status Banners when thread is watching, resolved, or ignored */}
                  {!selectedLiveWsStatus &&
                    visibleDockItemsCount === 0 &&
                    selectedThread.brain_status === 'watching' && (
                      <div className="mt-6 flex min-h-[38px] items-center justify-between gap-2.5 rounded-lg border border-line-subtle bg-surface px-3.5 py-1.5 text-[12.3px] text-ink-secondary">
                        <div className="flex items-center gap-2">
                          <span>⏱</span>
                          <span>Monitorando retorno / follow-up nesta conversa</span>
                        </div>
                      </div>
                    )}

                  {!selectedLiveWsStatus &&
                    visibleDockItemsCount === 0 &&
                    selectedThread.brain_status === 'resolved' && (
                      <div className="mt-6 flex min-h-[38px] items-center justify-between gap-2.5 rounded-lg border border-line-subtle bg-surface px-3.5 py-1.5 text-[12.3px] text-ink-secondary">
                        <div className="flex items-center gap-2">
                          <span className="font-semibold text-status-success">✓</span>
                          <span>
                            Pendência encerrada automaticamente
                            {selectedThread.last_author_name ? (
                              <>
                                {' '}
                                após mensagem de{' '}
                                <strong className="font-medium text-ink">
                                  {selectedThread.last_author_name}
                                </strong>
                              </>
                            ) : null}
                          </span>
                        </div>
                      </div>
                    )}

                  {!selectedLiveWsStatus &&
                    visibleDockItemsCount === 0 &&
                    selectedThread.brain_status === 'ignored' && (
                      <div className="mt-6 flex min-h-[38px] items-center justify-between gap-2.5 rounded-lg border border-line-subtle bg-surface px-3.5 py-1.5 text-[12.3px] text-ink-muted">
                        <span>Silenciado automaticamente (sem ação necessária)</span>
                      </div>
                    )}
                </div>
              </div>
            </>
          )}
        </section>
      </div>
      )}

      <Dialog
        open={sourcesModal.open}
        onClose={closeSourcesModal}
        size="xl"
        className="max-w-[920px]"
        title={
          <div className="flex flex-wrap items-center gap-2.5">
            <span>Thread Sources</span>
            <button
              type="button"
              onClick={() => {
                closeSourcesModal();
                onOpenSlackSettings();
              }}
              className="inline-flex items-center gap-1 rounded-md border border-line-subtle bg-canvas px-2 py-0.5 text-[11px] font-medium text-ink-secondary transition-colors hover:border-line hover:text-ink cursor-pointer"
            >
              <span>Open in Settings</span>
              <ExternalLink className="h-3 w-3" />
            </button>
          </div>
        }
      >
        <ThreadSourcesTab
          key={sourcesModal.initialProvider}
          inModal
          initialProvider={sourcesModal.initialProvider}
          slackStatus={status}
          githubStatus={githubStatus}
          onSlackStatusUpdated={(next) => onSlackStatusUpdated?.(next)}
          onGitHubStatusUpdated={(next) => onGitHubStatusUpdated?.(next)}
          onOpenBrainInbox={closeSourcesModal}
          onOpenCredentialsSettings={
            onOpenCredentialsSettings
              ? () => {
                  closeSourcesModal();
                  onOpenCredentialsSettings();
                }
              : undefined
          }
        />
      </Dialog>
    </div>
  );
}

function FlatMessageRow({
  message,
  isGitHub = false,
  onOpenMessageInSlack,
}: {
  message: ThreadMessage;
  isGitHub?: boolean;
  onOpenMessageInSlack: () => void;
}) {
  const displayText = message.rendered_text || message.raw_text || '';
  const cleanAuthor = (message.author_name || message.author_id || 'Unknown').replace(
    /^@/,
    '',
  );

  const reviewCommentAtt = isGitHub
    ? message.attachments?.find((att) =>
        /^review_comment:\d+$/i.test((att.title || '').trim()),
      )
    : undefined;
  const reviewCommentUrl =
    reviewCommentAtt?.from_url && isSafeExternalUrl(reviewCommentAtt.from_url)
      ? reviewCommentAtt.from_url.trim()
      : undefined;
  const visibleAttachments = isGitHub
    ? (message.attachments || []).filter(
        (att) => !/^review_comment:\d+$/i.test((att.title || '').trim()),
      )
    : message.attachments || [];

  const handleOpenTimestamp = () => {
    if (isGitHub && reviewCommentUrl) {
      window.open(reviewCommentUrl, '_blank', 'noopener,noreferrer');
      return;
    }
    onOpenMessageInSlack();
  };

  return (
    <div className="group flex items-start gap-3">
      <div
        className={`mt-0.5 flex h-[30px] w-[30px] shrink-0 items-center justify-center rounded-[7px] text-[11px] font-semibold select-none ${
          message.is_self
            ? 'bg-accent text-white'
            : 'bg-elevated text-ink-secondary'
        }`}
      >
        {authorInitials(message.author_name || message.author_id)}
      </div>

      <div className="min-w-0 flex-1">
        <div className="mb-[3px] flex items-baseline gap-2">
          <span className="text-[13px] font-semibold text-ink">{cleanAuthor}</span>
          <button
            type="button"
            onClick={handleOpenTimestamp}
            title={isGitHub ? 'Abrir no GitHub' : 'Abrir mensagem no Slack'}
            className="text-[11px] text-ink-muted hover:text-ink cursor-pointer"
          >
            {formatMessageTimestamp(message.message_time)}
            {message.is_self ? ' · enviado' : ''}
          </button>
          {message.is_bot && (
            <span className="rounded bg-elevated px-1 py-0 text-[10px] text-ink-muted">
              bot
            </span>
          )}
        </div>

        {displayText &&
          (isGitHub ? (
            <GitHubMarkdown
              text={displayText}
              messageSource={message.source}
              reviewCommentUrl={reviewCommentUrl}
            />
          ) : (
            <div className="whitespace-pre-wrap break-words text-[13.5px] leading-[1.56] text-ink">
              {renderRichSlackText(displayText)}
            </div>
          ))}

        {/* Attached Files */}
        {message.files && message.files.length > 0 && (
          <div className="mt-2 space-y-1.5">
            {message.files.map((f) => (
              <div
                key={f.id || f.name}
                className="rounded-md border border-line-subtle bg-surface px-3 py-1.5 text-[12px]"
              >
                <div className="flex items-center justify-between gap-2">
                  <div className="flex min-w-0 items-center gap-2">
                    <FileText className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                    <span className="truncate font-medium text-ink">
                      {f.title || f.name}
                    </span>
                  </div>
                  {isSafeExternalUrl(f.permalink) && (
                    <a
                      href={f.permalink}
                      target="_blank"
                      rel="noreferrer"
                      className="inline-flex shrink-0 items-center gap-1 text-[11px] text-ink-secondary hover:text-ink"
                    >
                      Abrir <ExternalLink className="h-3 w-3" />
                    </a>
                  )}
                </div>
              </div>
            ))}
          </div>
        )}

        {/* Shared Messages / Unfurls */}
        {visibleAttachments.length > 0 && (
          <div className="mt-2 space-y-1.5">
            {visibleAttachments.map((att, idx) => (
              <div
                key={idx}
                className="space-y-0.5 border-l-2 border-line-strong pl-3 text-[12px]"
              >
                <div className="flex flex-wrap items-center gap-1.5 text-[11px] text-ink-muted">
                  <Link2 className="h-3 w-3" />
                  {att.author_name && (
                    <span className="font-medium text-ink-secondary">{att.author_name}</span>
                  )}
                  {att.channel_name && <span>em #{att.channel_name}</span>}
                </div>
                {att.title && <div className="font-medium text-ink">{att.title}</div>}
                {att.text && att.text !== att.title && (
                  <div className="whitespace-pre-wrap text-ink-secondary">{att.text}</div>
                )}
              </div>
            ))}
          </div>
        )}

        {/* Reactions */}
        {message.reactions && message.reactions.length > 0 && (
          <div className="mt-2 flex flex-wrap gap-1.5">
            {message.reactions.map((r) => (
              <span
                key={r.name}
                className="inline-flex items-center gap-1 rounded-full border border-line-subtle bg-surface px-2 py-0.5 text-[11.5px] text-ink-secondary"
              >
                <span>{formatReactionEmoji(r.name)}</span>
                <span className="tabular-nums">{r.count}</span>
              </span>
            ))}
          </div>
        )}
      </div>
    </div>
  );
}

function renderRichSlackText(text: string): ReactNode[] {
  // Tokenize inline `code` and @mentions cleanly
  const tokens = text.split(/(`[^`]+`|@[A-Za-zÀ-ÖØ-öø-ÿ0-9._-]+)/g);
  return tokens.map((tok, idx) => {
    if (tok.startsWith('`') && tok.endsWith('`') && tok.length >= 2) {
      return (
        <code
          key={idx}
          className="rounded border border-line-subtle bg-surface px-1.5 py-0.5 font-mono text-[12px] text-ink"
        >
          {tok.slice(1, -1)}
        </code>
      );
    }
    if (tok.startsWith('@') && tok.length > 1) {
      return (
        <span
          key={idx}
          className="rounded bg-accent-soft px-1 py-0.5 font-medium text-accent"
        >
          {tok}
        </span>
      );
    }
    return <span key={idx}>{tok}</span>;
  });
}
