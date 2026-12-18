import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import {
  ArrowLeft,
  BookOpen,
  Box,
  Check,
  CheckCheck,
  Clock,
  Download,
  ExternalLink,
  FileText,
  GitBranch,
  Link2,
  Loader2,
  MessageSquare,
  Play,
  Radio,
  RefreshCw,
  Search,
  Send,
  Settings,
  Trash2,
  X,
} from 'lucide-react';
import { APIError } from '../../shared/api/client';
import {
  Button,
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
  getWSStateMeta,
} from '../format';
import type {
  ActionItem,
  BrainProjectOption,
  CalibrationCase,
  FeedKindFilter,
  FlowRun,
  IncomingThread,
  SlackChannelKind,
  SlackStatusResponse,
  ThreadDetailResponse,
  ThreadMessage,
  ThreadWorkspace,
} from '../types';

function isSafeExternalUrl(raw?: string): boolean {
  if (!raw) return false;
  return /^https?:\/\//i.test(raw.trim());
}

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

function formatCleanChannelLabel(name: string, kind: SlackChannelKind): string {
  const clean = (name || '').trim();
  if (!clean) return 'conversa';
  if (kind === 'dm' || kind === 'mpim') {
    return clean.replace(/^(DM|Group)\s*[:·]\s*/i, '');
  }
  return formatChannelTitle(clean, kind);
}

function stripPreviewNoise(raw: string): string {
  return (raw || '').replace(/`/g, '').replace(/\s+/g, ' ').trim();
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

const REACTION_PALETTE = ['👀', '👍', '🙌', '🛠️', '✅', ''];

export interface BrainInboxViewProps {
  status: SlackStatusResponse | null;
  liveEnabled: boolean;
  togglingLive: boolean;
  pendingOverseeTotal: number;
  threads: IncomingThread[];
  selectedThreadSnapshot: IncomingThread | null;
  messagesByThreadId: Record<string, ThreadMessage[]>;
  latestRunByThreadId: Record<string, FlowRun | null>;
  actionsByThreadId: Record<string, ActionItem[]>;
  workspaceByThreadId: Record<string, ThreadWorkspace | null>;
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
  kindFilter: FeedKindFilter;
  searchQuery: string;
  nowMs: number;
  onToggleLive: (next: boolean) => void;
  onWorkspaceFilterChange: (next: string) => void;
  onKindFilterChange: (next: FeedKindFilter) => void;
  onSearchQueryChange: (next: string) => void;
  onLoadMore: () => void;
  onSelectThread: (threadId: string | null) => void;
  onOpenSlackSettings: () => void;
  onSimulateInCanvas: (threadId: string, flowId?: string | null) => void;
  onOpenEnvironment?: (envId: string) => void;
  onThreadDetailLoaded: (detail: ThreadDetailResponse) => void;
  onThreadProcessed: (
    threadId: string,
    run: FlowRun,
    actions: ActionItem[],
    workspace: ThreadWorkspace | null,
  ) => void;
  onActionUpdated: (
    threadId: string,
    action: ActionItem,
    workspace?: ThreadWorkspace | null,
    calibrationCase?: CalibrationCase | null,
    pendingOverseeTotal?: number,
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
  liveEnabled,
  togglingLive,
  pendingOverseeTotal,
  threads,
  selectedThreadSnapshot,
  messagesByThreadId,
  latestRunByThreadId,
  actionsByThreadId,
  workspaceByThreadId,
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
  kindFilter,
  searchQuery,
  nowMs,
  onToggleLive,
  onWorkspaceFilterChange,
  onKindFilterChange,
  onSearchQueryChange,
  onLoadMore,
  onSelectThread,
  onOpenSlackSettings,
  onSimulateInCanvas,
  onOpenEnvironment,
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
  const [showSignalsDrawer, setShowSignalsDrawer] = useState(false);

  // Oversee Dock interactive state
  const [expandedActionIds, setExpandedActionIds] = useState<Record<string, boolean>>({});
  const [calibratingActionId, setCalibratingActionId] = useState<string | null>(null);
  const [calibrationReason, setCalibrationReason] = useState('');
  const [busyActionId, setBusyActionId] = useState<string | null>(null);
  const [draftEdits, setDraftEdits] = useState<Record<string, Record<string, string>>>({});
  const calibrateInputRef = useRef<HTMLInputElement | null>(null);

  useEffect(() => {
    setShowSignalsDrawer(false);
    setCalibratingActionId(null);
    setCalibrationReason('');
  }, [selectedThreadId]);

  useEffect(() => {
    if (calibratingActionId) {
      calibrateInputRef.current?.focus();
    }
  }, [calibratingActionId]);

  const workspaces = useMemo(() => status?.workspaces ?? [], [status]);
  const followedWorkspaces = useMemo(
    () => workspaces.filter((w) => w.enabled),
    [workspaces],
  );
  const anyWsConnected = useMemo(
    () => followedWorkspaces.some((w) => w.runtime.state === 'connected'),
    [followedWorkspaces],
  );

  const hasActiveFilters =
    workspaceFilter !== 'all' || kindFilter !== 'all' || searchQuery.trim() !== '';

  const filterWorkspaces = useMemo(() => {
    const map = new Map<string, { profile: string; name: string }>();
    for (const ws of workspaces) {
      map.set(ws.profile, {
        profile: ws.profile,
        name: ws.workspace_name || ws.profile,
      });
    }
    for (const th of threads) {
      if (!map.has(th.profile)) {
        map.set(th.profile, {
          profile: th.profile,
          name: th.workspace_name || th.profile,
        });
      }
    }
    return Array.from(map.values());
  }, [workspaces, threads]);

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

  const filteredThreads = useMemo(() => {
    const trimmedQuery = searchQuery.trim();
    const q = trimmedQuery.toLowerCase();
    const queryIsConfirmed = trimmedQuery !== '' && trimmedQuery === serverConfirmedQuery;

    return threads.filter((th) => {
      if (workspaceFilter !== 'all' && th.profile !== workspaceFilter) {
        return false;
      }
      const pendingCnt = getThreadPendingCount(th);
      const failedCnt = getThreadFailedCount(th);
      if (
        kindFilter === 'oversee' &&
        pendingCnt <= 0 &&
        failedCnt <= 0 &&
        th.brain_status !== 'pending_oversee' &&
        th.brain_status !== 'failed'
      ) {
        return false;
      }
      if (kindFilter === 'unread' && th.unread_count <= 0) {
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
      if (q) {
        if (queryIsConfirmed && serverConfirmedIds[th.id]) {
          return true;
        }
        const hay = `${th.channel_name} ${th.workspace_name} ${th.last_author_name} ${
          th.preview_text
        } ${(th.participant_names || []).join(' ')}`.toLowerCase();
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
    kindFilter,
    searchQuery,
    serverConfirmedQuery,
    serverConfirmedIds,
    messagesByThreadId,
    getThreadPendingCount,
    getThreadFailedCount,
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
      const targetProfile = workspaceFilter !== 'all' ? workspaceFilter : undefined;
      const res = await brainApi.syncRecent({ profile: targetProfile, limit: 12 });
      await onRefreshThreads();
      setActionBanner(
        res.threads_synced > 0
          ? `${res.threads_synced} conversa${res.threads_synced === 1 ? '' : 's'} sincronizada${
              res.threads_synced === 1 ? '' : 's'
            }.`
          : 'Nenhuma mensagem recente nos canais seguidos.',
      );
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to fetch recent threads.');
    } finally {
      setSyncingRecent(false);
    }
  }, [workspaceFilter, onRefreshThreads]);

  const handleProcessSelected = async () => {
    if (!selectedThread) return;
    const targetId = selectedThread.id;
    setProcessingThread(true);
    setErrorBanner(null);
    try {
      const res = await brainApi.processThread(targetId);
      onThreadProcessed(targetId, res.run, res.actions, res.workspace ?? null);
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
      setErrorBanner(err instanceof Error ? err.message : 'Failed to refresh thread via slackcli.');
    } finally {
      setHydrating(false);
    }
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
      const scopeProfile = workspaceFilter !== 'all' ? workspaceFilter : undefined;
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
      const scopeProfile = workspaceFilter !== 'all' ? workspaceFilter : undefined;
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

  const filterPills: Array<{ id: FeedKindFilter; label: string }> = [
    { id: 'all', label: 'All' },
    {
      id: 'oversee',
      label:
        pendingOverseeTotal > 0 ? `Oversee · ${pendingOverseeTotal}` : 'Oversee',
    },
    {
      id: 'unread',
      label: unreadTotal > 0 ? `Unread · ${unreadTotal}` : 'Unread',
    },
    { id: 'mentions', label: '@Mentions' },
    { id: 'channels', label: 'Channels' },
    { id: 'dms', label: 'DMs' },
  ];

  const topBarLeftSlot =
    followedWorkspaces.length > 0 ? (
      <div className="hidden items-center gap-1.5 md:flex">
        {followedWorkspaces.slice(0, 2).map((ws) => {
          const wsMeta = getWSStateMeta(ws.runtime.state);
          return (
            <button
              key={ws.profile}
              type="button"
              onClick={onOpenSlackSettings}
              title={`${ws.workspace_name || ws.profile}: ${wsMeta.label}`}
              className="inline-flex h-6 items-center gap-1.5 rounded-full border border-line-subtle bg-surface px-2 text-[11px] text-ink-secondary transition-colors hover:border-line hover:text-ink cursor-pointer"
            >
              <StatusDot tone={wsMeta.tone} size="sm" />
              <span className="max-w-[110px] truncate">{ws.workspace_name || ws.profile}</span>
            </button>
          );
        })}
      </div>
    ) : null;

  const topBarRightSlot = (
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
        title="Sync recent threads from followed channels"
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

      <Button
        variant="ghost"
        size="xs"
        iconOnly
        aria-label="Slack Settings"
        title="Slack Settings"
        icon={<Settings className="h-3.5 w-3.5" />}
        onClick={onOpenSlackSettings}
      />
    </div>
  );

  // Onboarding state when no workspaces are followed yet and no threads exist
  if (
    status &&
    followedWorkspaces.length === 0 &&
    threads.length === 0 &&
    !hasEverHadThreads &&
    !hasActiveFilters &&
    !loadingThreads
  ) {
    return (
      <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
        <BrainTopBar
          title="Threads"
          liveEnabled={liveEnabled}
          togglingLive={togglingLive}
          wsConnected={anyWsConnected}
          rightSlot={
            <Button
              variant="ghost"
              size="xs"
              icon={<Settings className="h-3.5 w-3.5" />}
              onClick={onOpenSlackSettings}
            >
              Slack Settings
            </Button>
          }
          onToggleLive={onToggleLive}
        />

        <div className="flex flex-1 items-center justify-center p-6">
          <div className="w-full max-w-md rounded-xl border border-line bg-surface p-2">
            <EmptyState
              icon={<Radio className="h-5 w-5" />}
              title="No Slack workspace followed yet"
              description={
                workspaces.length > 0
                  ? `You have ${workspaces.length} workspace${
                      workspaces.length === 1 ? '' : 's'
                    } authenticated in slackcli. Choose which workspace(s) Brain should follow.`
                  : 'Connect your Slack workspace via slackcli to observe incoming threads and run neural triage circuits.'
              }
              action={
                <Button
                  variant="primary"
                  size="sm"
                  icon={<Settings className="h-3.5 w-3.5" />}
                  onClick={onOpenSlackSettings}
                >
                  Configure Slack Workspaces
                </Button>
              }
            />
          </div>
        </div>
      </div>
    );
  }

  // Active linked workspace info for selected thread
  const linkedEnvId =
    selectedWorkspace?.environment_id || selectedThread?.linked_environment_id || '';
  const linkedProjectSlug =
    selectedWorkspace?.project_slug || selectedThread?.linked_project_slug || 'workspace';

  // Separate selected thread actions into companion rows vs reply composer
  const replyActions = selectedActions.filter((a) => a.kind === 'slack_reply');
  const pendingReplyAct = replyActions.find((a) => a.status === 'pending_oversee');
  const pairedPendingReaction = pendingReplyAct
    ? selectedActions.find(
        (a) => a.kind === 'slack_reaction' && a.status === 'pending_oversee',
      )
    : undefined;
  const companionActions = selectedActions.filter(
    (a) => a.kind !== 'slack_reply' && a.id !== pairedPendingReaction?.id,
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
  for (const a of companionActions) {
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

      {/* Split Master-Detail Body */}
      <div className="flex min-h-0 flex-1 overflow-hidden">
        {/* Left Flat Hairline Thread List */}
        <aside
          className={`flex w-full shrink-0 flex-col border-r border-line-subtle bg-rail lg:w-[316px] xl:w-[336px] ${
            selectedThread ? 'hidden lg:flex' : 'flex'
          }`}
        >
          {/* Minimal Search & Filter Pills */}
          <div className="shrink-0 border-b border-line-subtle px-3 pt-2.5 pb-2">
            <div className="relative flex items-center">
              <Search className="pointer-events-none absolute left-2.5 h-3.5 w-3.5 text-ink-muted" />
              <input
                type="text"
                value={searchQuery}
                onChange={(e) => onSearchQueryChange(e.target.value)}
                placeholder="Buscar..."
                className="h-[29px] w-full rounded-md border border-line-subtle bg-surface pl-8 pr-2.5 text-[12px] text-ink placeholder:text-ink-muted outline-none transition-colors focus:border-line-strong"
              />
            </div>

            {filterWorkspaces.length > 1 && (
              <div className="mt-2 flex items-center gap-1 overflow-x-auto">
                <button
                  type="button"
                  onClick={() => onWorkspaceFilterChange('all')}
                  className={`rounded px-2 py-0.5 text-[10.5px] font-medium whitespace-nowrap transition-colors cursor-pointer ${
                    workspaceFilter === 'all'
                      ? 'bg-elevated text-ink'
                      : 'text-ink-muted hover:text-ink'
                  }`}
                >
                  All Workspaces
                </button>
                {filterWorkspaces.map((ws) => (
                  <button
                    key={ws.profile}
                    type="button"
                    onClick={() => onWorkspaceFilterChange(ws.profile)}
                    className={`rounded px-2 py-0.5 text-[10.5px] font-medium whitespace-nowrap transition-colors cursor-pointer ${
                      workspaceFilter === ws.profile
                        ? 'bg-elevated text-ink'
                        : 'text-ink-muted hover:text-ink'
                    }`}
                  >
                    {ws.name}
                  </button>
                ))}
              </div>
            )}

            <div className="mt-2 flex items-center gap-0.5 overflow-x-auto">
              {filterPills.map((pill) => {
                const active = kindFilter === pill.id;
                return (
                  <button
                    key={pill.id}
                    type="button"
                    onClick={() => onKindFilterChange(pill.id)}
                    className={`rounded-[5px] px-1.5 py-0.5 text-[11px] whitespace-nowrap transition-colors cursor-pointer ${
                      active
                        ? 'bg-elevated font-semibold text-ink'
                        : 'font-medium text-ink-muted hover:bg-elevated/50 hover:text-ink'
                    }`}
                  >
                    {pill.label}
                  </button>
                );
              })}
            </div>
          </div>

          {/* Flat 2-Line Rows */}
          <div className="flex-1 overflow-y-auto">
            {loadingThreads && threads.length === 0 ? (
              <div className="flex items-center justify-center gap-2 py-14 text-[12px] text-ink-muted">
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
                Carregando conversas…
              </div>
            ) : filteredThreads.length === 0 ? (
              <div className="px-4 py-10 text-center">
                <p className="text-[12px] text-ink-muted">
                  {!hasActiveFilters
                    ? 'Aguardando novas conversas do Slack…'
                    : 'Nenhuma conversa neste filtro.'}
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
                      Buscar recentes
                    </Button>
                  </div>
                ) : hasMore ? (
                  <div className="mt-3">
                    <Button
                      variant="secondary"
                      size="xs"
                      loading={loadingMore}
                      onClick={onLoadMore}
                    >
                      Carregar anteriores
                    </Button>
                  </div>
                ) : null}
              </div>
            ) : (
              <div className="flex flex-col">
                {filteredThreads.map((th) => {
                  const isSelected = th.id === selectedThreadId;
                  const pendingCnt = getThreadPendingCount(th);
                  const failedCnt = getThreadFailedCount(th);
                  const hasFailed = failedCnt > 0 || th.brain_status === 'failed';
                  const hasPending = pendingCnt > 0 || th.brain_status === 'pending_oversee';
                  const hasActiveWs =
                    Boolean(th.linked_environment_id) ||
                    th.brain_status === 'active_workspace';
                  const unread = th.unread_count > 0;
                  const isMuted =
                    !hasPending &&
                    !hasFailed &&
                    !unread &&
                    (th.brain_status === 'ignored' || th.brain_status === 'resolved');

                  let dotTone: StatusTone = 'neutral';
                  let dotPulse = false;
                  if (hasFailed) {
                    dotTone = 'danger';
                    dotPulse = true;
                  } else if (hasPending) {
                    dotTone = 'attention';
                    dotPulse = true;
                  } else if (hasActiveWs) {
                    dotTone = 'success';
                  } else if (unread || th.brain_status === 'watching') {
                    dotTone = 'info';
                  }

                  const cleanChan = formatCleanChannelLabel(th.channel_name, th.channel_kind);
                  const titleText =
                    filterWorkspaces.length > 1 && th.workspace_name
                      ? `${th.workspace_name} · ${cleanChan}`
                      : cleanChan;
                  const cleanAuthor = (th.last_author_name || '').replace(/^@/, '').trim();
                  const cleanPreview = stripPreviewNoise(th.preview_text);
                  const previewLine = cleanAuthor
                    ? `${cleanAuthor}: ${cleanPreview || '...'}`
                    : cleanPreview || '(sem texto)';
                  const effectiveFailedCnt = failedCnt > 0 ? failedCnt : hasFailed ? 1 : 0;

                  return (
                    <button
                      key={th.id}
                      type="button"
                      onClick={() => onSelectThread(th.id)}
                      className={`w-full border-b border-line-subtle px-3.5 py-[11px] text-left transition-colors cursor-pointer ${
                        isSelected
                          ? 'bg-elevated shadow-[inset_2px_0_0_var(--accent)]'
                          : 'bg-transparent hover:bg-elevated/45'
                      } ${isMuted && !isSelected ? 'opacity-70 hover:opacity-100' : ''}`}
                    >
                      {/* Line 1: Status dot + channel + @mention + failed/pending indicator + relative age */}
                      <div className="mb-[3px] flex items-center justify-between gap-2">
                        <div className="flex min-w-0 items-center gap-[7px]">
                          <StatusDot tone={dotTone} pulse={dotPulse} size="sm" />
                          <span
                            className={`truncate text-[12.8px] text-ink ${
                              hasFailed || hasPending || unread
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
                        </div>
                      </div>

                      {/* Line 2: Clean 1-line message preview */}
                      <div className="truncate pl-[13px] text-[12px] text-ink-secondary">
                        {previewLine}
                      </div>
                    </button>
                  );
                })}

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

                  <h2 className="truncate text-[14px] font-semibold tracking-tight text-ink">
                    {formatCleanChannelLabel(
                      selectedThread.channel_name,
                      selectedThread.channel_kind,
                    )}
                  </h2>

                  <span className="shrink-0 text-[12px] text-ink-muted tabular-nums">
                    {(selectedMessages?.length ?? selectedThread.message_count) || 0}{' '}
                    {(selectedMessages?.length ?? selectedThread.message_count) === 1
                      ? 'msg'
                      : 'msgs'}
                  </span>

                  {linkedEnvId &&
                    (onOpenEnvironment ? (
                      <button
                        type="button"
                        onClick={() => onOpenEnvironment(linkedEnvId)}
                        title="Abrir workspace vinculado 1:1"
                        className="inline-flex items-center gap-1.5 rounded-full border border-status-success/30 bg-status-success-soft px-2.5 py-0.5 text-[11px] font-medium text-status-success transition-colors hover:border-status-success/60 cursor-pointer"
                      >
                        <span>● {linkedProjectSlug}</span>
                        <span className="font-mono opacity-85">({linkedEnvId})</span>
                      </button>
                    ) : (
                      <span className="inline-flex items-center gap-1.5 rounded-full border border-status-success/30 bg-status-success-soft px-2.5 py-0.5 text-[11px] font-medium text-status-success">
                        <span>● {linkedProjectSlug}</span>
                        <span className="font-mono opacity-85">({linkedEnvId})</span>
                      </span>
                    ))}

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
                    onClick={() => setShowSignalsDrawer((v) => !v)}
                  >
                    Sinais {showSignalsDrawer ? '▴' : '▾'}
                  </Button>

                  <Button
                    variant="ghost"
                    size="xs"
                    loading={processingThread}
                    icon={<Play className="h-3 w-3" />}
                    onClick={() => void handleProcessSelected()}
                    title="Executar circuito do Brain nesta thread agora"
                  >
                    Processar
                  </Button>

                  <Button
                    variant="ghost"
                    size="xs"
                    icon={<GitBranch className="h-3.5 w-3.5" />}
                    onClick={() =>
                      onSimulateInCanvas(selectedThread.id, selectedLatestRun?.flow_id)
                    }
                    title="Abrir esta thread no Visual Circuit Canvas"
                  >
                    <span className="hidden sm:inline">Simular no Canvas</span>
                    <span className="sm:hidden">Canvas</span>
                  </Button>

                  <Button
                    variant="ghost"
                    size="xs"
                    iconOnly
                    loading={hydrating}
                    aria-label="Atualizar thread do Slack"
                    title="Atualizar mensagens do Slack via slackcli"
                    icon={<RefreshCw className="h-3.5 w-3.5" />}
                    onClick={() => void handleHydrateSelected()}
                  />

                  <Button
                    variant="ghost"
                    size="xs"
                    iconOnly
                    loading={openingSlack}
                    aria-label="Abrir no Slack"
                    title="Abrir no Slack"
                    icon={<ExternalLink className="h-3.5 w-3.5" />}
                    onClick={() => void handleOpenInSlack(selectedThread)}
                  />
                </div>
              </div>

              {/* Breathable Conversation Column */}
              <div className="flex-1 overflow-y-auto px-5 pt-6 pb-12 sm:px-7">
                <div className="mx-auto flex max-w-3xl flex-col">
                  {/* Collapsible Signals Disclosure (Hidden by default!) */}
                  {showSignalsDrawer && (
                    <div className="mb-6 rounded-lg border border-line-subtle bg-surface px-3.5 py-3">
                      <div className="mb-2.5 flex flex-wrap items-center justify-between gap-2 text-[11px] text-ink-muted">
                        {selectedLatestRun ? (
                          <span className="font-mono">
                            Circuito:{' '}
                            <strong className="text-ink">
                              {selectedLatestRun.flow_name || selectedLatestRun.flow_id}
                            </strong>{' '}
                            · {selectedLatestRun.duration_ms}ms
                          </span>
                        ) : (
                          <span>Esta thread ainda não foi avaliada por um circuito.</span>
                        )}
                        <button
                          type="button"
                          disabled={processingThread}
                          onClick={() => void handleProcessSelected()}
                          className="rounded px-2 py-0.5 text-[11.5px] text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
                        >
                          ↻ Reprocessar
                        </button>
                      </div>

                      <JevSignalGrid signals={selectedLatestRun?.signals ?? {}} />
                    </div>
                  )}

                  {/* Flat Messages Directly on Canvas */}
                  {detailLoading && !selectedMessages ? (
                    <div className="flex items-center justify-center gap-2 py-12 text-[12.5px] text-ink-muted">
                      <Loader2 className="h-4 w-4 animate-spin" />
                      Carregando mensagens…
                    </div>
                  ) : (selectedMessages ?? []).length === 0 ? (
                    <div className="py-10 text-center text-[12.5px] text-ink-muted">
                      Nenhuma mensagem hidratada ainda. Clique no ícone de atualizar para buscar do
                      Slack.
                    </div>
                  ) : (
                    <div className="flex flex-col gap-5">
                      {(selectedMessages ?? []).map((msg) => (
                        <FlatMessageRow
                          key={`${msg.message_ts}-${msg.id}`}
                          message={msg}
                          onOpenMessageInSlack={() =>
                            void handleOpenInSlack(selectedThread, msg.message_ts)
                          }
                        />
                      ))}
                    </div>
                  )}

                  {/* Unified Minimalist Oversee Dock */}
                  {visibleDockItemsCount > 0 && (
                    <div className="mt-7 overflow-hidden rounded-xl border border-line bg-surface">
                      {/* 1. Companion 1-Line Rows */}
                      {companionActions.map((act) => {
                        const isCalibrating = calibratingActionId === act.id;
                        const isExpanded = Boolean(expandedActionIds[act.id]);
                        const edits = draftEdits[act.id] || {};
                        const isFailed = act.status === 'failed';
                        const seedPayload = act.final_payload ?? act.payload;
                        const failedErrorText = isFailed
                          ? getPayloadString(
                              act.result,
                              ['error'],
                              'Falha ao executar ação',
                            )
                          : '';

                        if (act.status === 'pending_oversee' || isFailed) {
                          if (isCalibrating) {
                            return renderInlineCalibrateBar(act);
                          }

                          if (act.kind === 'litchi_workspace') {
                            const projSlug =
                              edits.project_slug ??
                              getPayloadString(
                                seedPayload,
                                ['project_slug', 'project'],
                                'auto',
                              );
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
                                      <strong className="font-medium text-ink">{projSlug}</strong>{' '}
                                      <span className="text-ink-muted">({cliAdapter})</span>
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
                                          setActionFieldDraft(
                                            act.id,
                                            'project_slug',
                                            e.target.value,
                                          )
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
                                          setActionFieldDraft(
                                            act.id,
                                            'cli_adapter',
                                            e.target.value,
                                          )
                                        }
                                        className="h-7 rounded-md border border-line bg-surface px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
                                      >
                                        <option value="claude">claude</option>
                                        <option value="codex">codex</option>
                                        <option value="antigravity">antigravity</option>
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
                              getPayloadString(
                                seedPayload,
                                ['text', 'message'],
                                act.title,
                              );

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
                                      <strong className="font-medium text-ink">{targetChan}</strong>
                                      : {msgText}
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
                            getPayloadString(
                              seedPayload,
                              ['due_at'],
                              act.due_at || '',
                            );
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
                                          setActionFieldDraft(
                                            act.id,
                                            'due_at',
                                            e.target.value,
                                          )
                                        }
                                        placeholder="Prazo (ISO RFC3339)"
                                        className="h-7 rounded-md border border-line bg-surface px-2.5 font-mono text-[11.5px] text-ink outline-none focus:border-accent"
                                      />
                                      <input
                                        type="text"
                                        value={watchReactionVal}
                                        onChange={(e) =>
                                          setActionFieldDraft(
                                            act.id,
                                            'reaction',
                                            e.target.value,
                                          )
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
                          if (act.kind === 'litchi_workspace') {
                            const envId =
                              getPayloadString(act.result, ['environment_id']) || linkedEnvId;
                            const proj =
                              getPayloadString(
                                act.final_payload ?? act.payload,
                                ['project_slug'],
                                linkedProjectSlug,
                              );
                            return (
                              <div
                                key={act.id}
                                className="flex min-h-[38px] items-center justify-between gap-2 border-b border-line-subtle px-3.5 py-1.5 text-[12.2px] last:border-b-0"
                              >
                                <span className="truncate text-status-success">
                                  ✓ Workspace <strong>{proj}</strong> ativo
                                  {envId ? ` (${envId})` : ''}
                                </span>
                                {envId && onOpenEnvironment && (
                                  <button
                                    type="button"
                                    onClick={() => onOpenEnvironment(envId)}
                                    className="shrink-0 rounded px-1.5 py-0.5 text-[11.5px] text-ink-secondary hover:bg-elevated hover:text-ink cursor-pointer"
                                  >
                                    Abrir →
                                  </button>
                                )}
                              </div>
                            );
                          }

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

                      {/* 2. Natural Borderless Reply Composer */}
                      {replyActions.map((act) => {
                        const isFailed = act.status === 'failed';
                        const replyPairedReaction =
                          !isFailed && act.id === pendingReplyAct?.id
                            ? pairedPendingReaction
                            : undefined;
                        if (act.status === 'pending_oversee' || isFailed) {
                          if (calibratingActionId === act.id) {
                            return renderInlineCalibrateBar(act, replyPairedReaction);
                          }

                          const seedPayload = act.final_payload ?? act.payload;
                          const failedErrorText = isFailed
                            ? getPayloadString(
                                act.result,
                                ['error'],
                                'Falha ao executar ação',
                              )
                            : '';
                          const edits = draftEdits[act.id] || {};
                          const replyText =
                            edits.text ??
                            getPayloadString(
                              seedPayload,
                              ['text', 'draft_text', 'reply_text', 'message'],
                              '',
                            );
                          const currentReaction =
                            edits.reaction !== undefined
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
                            const next =
                              REACTION_PALETTE[(idx + 1) % REACTION_PALETTE.length];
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
                                onChange={(e) =>
                                  setActionFieldDraft(act.id, 'text', e.target.value)
                                }
                                placeholder="Escreva uma resposta..."
                                className="min-h-[68px] w-full resize-y border-0 bg-transparent px-4 pt-3.5 pb-1.5 text-[13.2px] leading-[1.52] text-ink placeholder:text-ink-muted outline-none"
                              />
                              <div className="flex items-center justify-between gap-2 px-3 pt-1.5 pb-2.5">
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
                                    onClick={() =>
                                      void handleDismissAction(act, replyPairedReaction)
                                    }
                                    className="inline-flex h-6 w-6 items-center justify-center rounded text-ink-muted transition-colors hover:bg-status-danger-soft hover:text-status-danger cursor-pointer disabled:opacity-50"
                                  >
                                    <X className="h-3.5 w-3.5" />
                                  </button>
                                  <Button
                                    variant="primary"
                                    size="xs"
                                    loading={busyActionId === act.id}
                                    disabled={!replyText.trim() && !currentReaction}
                                    onClick={() =>
                                      void handleApproveAction(
                                        act,
                                        isFailed ? undefined : pairedPendingReaction,
                                      )
                                    }
                                  >
                                    {isFailed ? 'Tentar novamente' : 'Enviar no Slack'}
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
                              ✕ Resposta dispensada
                              {hasSavedCalibrationRule(act) ? ' · regra salva' : ''}
                            </div>
                          );
                        }

                        return null;
                      })}
                    </div>
                  )}

                  {/* Quiet 1-Line Status Banners when thread is watching, resolved, or ignored */}
                  {visibleDockItemsCount === 0 &&
                    selectedThread.brain_status === 'watching' && (
                      <div className="mt-6 flex min-h-[38px] items-center justify-between gap-2.5 rounded-lg border border-line-subtle bg-surface px-3.5 py-1.5 text-[12.3px] text-ink-secondary">
                        <div className="flex items-center gap-2">
                          <span>⏱</span>
                          <span>Monitorando retorno / follow-up nesta conversa</span>
                        </div>
                      </div>
                    )}

                  {visibleDockItemsCount === 0 &&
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

                  {visibleDockItemsCount === 0 &&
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
    </div>
  );
}

function FlatMessageRow({
  message,
  onOpenMessageInSlack,
}: {
  message: ThreadMessage;
  onOpenMessageInSlack: () => void;
}) {
  const displayText = message.rendered_text || message.raw_text || '';
  const cleanAuthor = (message.author_name || message.author_id || 'Unknown').replace(
    /^@/,
    '',
  );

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
            onClick={onOpenMessageInSlack}
            title="Abrir mensagem no Slack"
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

        {displayText && (
          <div className="whitespace-pre-wrap break-words text-[13.5px] leading-[1.56] text-ink">
            {renderRichSlackText(displayText)}
          </div>
        )}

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
        {message.attachments && message.attachments.length > 0 && (
          <div className="mt-2 space-y-1.5">
            {message.attachments.map((att, idx) => (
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
