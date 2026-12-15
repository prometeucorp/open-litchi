import { useCallback, useEffect, useMemo, useState, type ReactNode } from 'react';
import {
  ArrowLeft,
  Brain,
  CheckCheck,
  Download,
  ExternalLink,
  FileText,
  Hash,
  Link2,
  Loader2,
  Lock,
  MessageSquare,
  Radio,
  RefreshCw,
  Search,
  Settings,
  Trash2,
  Users,
} from 'lucide-react';
import { APIError } from '../../shared/api/client';
import {
  Badge,
  Button,
  Disclosure,
  EmptyState,
  Input,
  StatusDot,
  Tabs,
  type TabItem,
} from '../../shared/components/ui';
import { brainApi } from '../api';
import {
  authorInitials,
  captureReasonMeta,
  formatChannelTitle,
  formatMessageTimestamp,
  formatReactionEmoji,
  formatRelativeAgo,
  getWSStateMeta,
  workspacePillClass,
} from '../format';
import type {
  FeedKindFilter,
  IncomingThread,
  SlackChannelKind,
  SlackStatusResponse,
  ThreadMessage,
} from '../types';

function isSafeExternalUrl(raw?: string): boolean {
  if (!raw) return false;
  return /^https?:\/\//i.test(raw.trim());
}

export interface BrainInboxViewProps {
  status: SlackStatusResponse | null;
  threads: IncomingThread[];
  selectedThreadSnapshot: IncomingThread | null;
  messagesByThreadId: Record<string, ThreadMessage[]>;
  serverConfirmedIds: Record<string, boolean>;
  debouncedQuery: string;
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
  onWorkspaceFilterChange: (next: string) => void;
  onKindFilterChange: (next: FeedKindFilter) => void;
  onSearchQueryChange: (next: string) => void;
  onLoadMore: () => void;
  onSelectThread: (threadId: string | null) => void;
  onOpenSlackSettings: () => void;
  onThreadLoaded: (thread: IncomingThread, messages: ThreadMessage[]) => void;
  onThreadHydrated: (
    thread: IncomingThread,
    messages: ThreadMessage[],
    removedThreadIds?: string[],
  ) => void;
  onThreadMissing: (threadId: string) => void;
  onThreadMarkedRead: (thread: IncomingThread, unreadTotal: number) => void;
  onAllMarkedRead: (scopeProfile: string | undefined, unreadTotal: number) => void;
  onThreadsCleared: (scopeProfile: string | undefined, unreadTotal: number) => void;
  onRefreshThreads: () => Promise<void>;
}

export function BrainInboxView({
  status,
  threads,
  selectedThreadSnapshot,
  messagesByThreadId,
  serverConfirmedIds,
  debouncedQuery,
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
  onWorkspaceFilterChange,
  onKindFilterChange,
  onSearchQueryChange,
  onLoadMore,
  onSelectThread,
  onOpenSlackSettings,
  onThreadLoaded,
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

  // Selected thread detail loading / hydrating state
  const [detailLoading, setDetailLoading] = useState(false);
  const [hydrating, setHydrating] = useState(false);
  const [openingSlack, setOpeningSlack] = useState(false);

  const workspaces = useMemo(() => status?.workspaces ?? [], [status]);
  const followedWorkspaces = useMemo(
    () => workspaces.filter((w) => w.enabled),
    [workspaces],
  );

  const hasActiveFilters =
    workspaceFilter !== 'all' || kindFilter !== 'all' || searchQuery.trim() !== '';

  // Distinct workspaces available for filtering (union of known workspaces + thread workspaces
  // so selecting one workspace filter never hides other workspace pills)
  const filterWorkspaces = useMemo(() => {
    const map = new Map<string, { profile: string; name: string; workspaceId: string }>();
    for (const ws of workspaces) {
      map.set(ws.profile, {
        profile: ws.profile,
        name: ws.workspace_name || ws.profile,
        workspaceId: ws.workspace_id,
      });
    }
    for (const th of threads) {
      if (!map.has(th.profile)) {
        map.set(th.profile, {
          profile: th.profile,
          name: th.workspace_name || th.profile,
          workspaceId: th.workspace_id,
        });
      }
    }
    return Array.from(map.values());
  }, [workspaces, threads]);

  // Filter loaded rows using the same rules as the server: server-confirmed matches for the
  // active debounced query (including earlier-message hits) are preserved, and cached message
  // transcripts are also searched alongside thread labels.
  const filteredThreads = useMemo(() => {
    const q = searchQuery.trim().toLowerCase();
    const queryMatchesSynced = searchQuery.trim() === debouncedQuery.trim();
    return threads.filter((th) => {
      if (workspaceFilter !== 'all' && th.profile !== workspaceFilter) {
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
        if (queryMatchesSynced && serverConfirmedIds[th.id]) {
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
        // While waiting for the 220ms debounced server search to inspect unhydrated message
        // history in SQLite, keep already-loaded rows visible until the server responds.
        if (!queryMatchesSynced) {
          return true;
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
    debouncedQuery,
    serverConfirmedIds,
    messagesByThreadId,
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

  // Fetch full messages when a thread is selected (and mark read if unread)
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
        onThreadLoaded(res.thread, res.messages || []);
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
          setErrorBanner(err instanceof Error ? err.message : 'Failed to load thread messages.');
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
          ? `Fetched ${res.threads_synced} recent thread${
              res.threads_synced === 1 ? '' : 's'
            } from followed channels.`
          : 'No recent messages found in followed channels (follow channels in Slack Settings first).',
      );
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to fetch recent threads.');
    } finally {
      setSyncingRecent(false);
    }
  }, [workspaceFilter, onRefreshThreads]);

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
      onThreadsCleared(scopeProfile, res.unread_total ?? 0);
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to clear feed.');
    } finally {
      setClearing(false);
    }
  };

  const kindTabs = useMemo<TabItem<FeedKindFilter>[]>(
    () => [
      { id: 'all', label: 'All' },
      { id: 'unread', label: 'Unread', count: unreadTotal > 0 ? unreadTotal : undefined },
      { id: 'mentions', label: '@Mentions' },
      { id: 'channels', label: 'Channels' },
      { id: 'dms', label: 'DMs' },
    ],
    [unreadTotal],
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
        <header className="flex shrink-0 items-center justify-between border-b border-line-subtle px-5 py-3.5">
          <div className="flex items-center gap-2.5">
            <Brain className="h-4 w-4 text-ink-secondary" />
            <h1 className="text-[16px] font-semibold tracking-tight text-ink">
              Brain · Incoming Threads
            </h1>
            <Badge size="sm" tone="info">
              Observation only
            </Badge>
          </div>
          <Button
            variant="secondary"
            size="xs"
            icon={<Settings className="h-3.5 w-3.5" />}
            onClick={onOpenSlackSettings}
          >
            Slack Settings
          </Button>
        </header>

        <div className="flex flex-1 items-center justify-center p-6">
          <div className="w-full max-w-lg rounded-2xl border border-line bg-surface p-2">
            <EmptyState
              icon={<Radio className="h-5 w-5" />}
              title="No Slack workspace followed yet"
              description={
                workspaces.length > 0
                  ? `You have ${workspaces.length} workspace${
                      workspaces.length === 1 ? '' : 's'
                    } authenticated in slackcli. Open Slack Settings to choose which workspace(s) Brain Core should follow.`
                  : 'Connect your Slack workspace(s) via slackcli and enable real-time WebSocket observation to watch incoming threads arrive live.'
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

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      {/* Top Bar */}
      <header className="flex shrink-0 flex-wrap items-center justify-between gap-3 border-b border-line-subtle bg-canvas px-4 py-2.5 sm:px-5">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Brain className="h-4 w-4 shrink-0 text-ink-secondary" />
          <h1 className="text-[15.5px] font-semibold tracking-tight text-ink">
            Brain · Incoming Threads
          </h1>
          <Badge size="sm" tone="info">
            Observation only
          </Badge>

          {/* Live per-workspace WebSocket status chips */}
          <div className="hidden flex-wrap items-center gap-1.5 sm:flex sm:ml-1">
            {followedWorkspaces.map((ws) => {
              const wsMeta = getWSStateMeta(ws.runtime.state);
              return (
                <button
                  key={ws.profile}
                  type="button"
                  onClick={onOpenSlackSettings}
                  title={`${ws.workspace_name}: ${wsMeta.label}${
                    ws.runtime.last_error ? ` (${ws.runtime.last_error})` : ''
                  } — Click to configure`}
                  className="inline-flex items-center gap-1.5 rounded-full border border-line bg-surface px-2.5 py-0.5 text-[11px] font-medium text-ink-secondary transition-colors hover:border-line-strong hover:text-ink cursor-pointer"
                >
                  <StatusDot tone={wsMeta.tone} size="sm" />
                  <span className="max-w-[130px] truncate">
                    {ws.workspace_name || ws.profile}
                  </span>
                  <span className="text-ink-muted">· {wsMeta.label}</span>
                </button>
              );
            })}
          </div>
        </div>

        <div className="flex items-center gap-1.5">
          {unreadTotal > 0 && (
            <Button
              variant="ghost"
              size="xs"
              loading={markingAllRead}
              icon={<CheckCheck className="h-3.5 w-3.5" />}
              onClick={() => void handleMarkAllRead()}
            >
              {workspaceFilter === 'all'
                ? `Mark read (${unreadTotal})`
                : 'Mark workspace read'}
            </Button>
          )}

          <Button
            variant="secondary"
            size="xs"
            loading={syncingRecent}
            icon={<Download className="h-3.5 w-3.5" />}
            onClick={() => void handleFetchRecent()}
            title="Pull recent threads from followed channels via slackcli"
          >
            Fetch Recent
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
                  Clear feed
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
            icon={<Settings className="h-3.5 w-3.5" />}
            onClick={onOpenSlackSettings}
          >
            Slack Settings
          </Button>
        </div>
      </header>

      {errorBanner && (
        <div className="flex shrink-0 items-center justify-between gap-2 border-b border-status-danger/30 bg-status-danger-soft px-4 py-1.5 text-[12px] text-status-danger">
          <span className="truncate">{errorBanner}</span>
          <button
            type="button"
            onClick={() => setErrorBanner(null)}
            className="underline cursor-pointer"
          >
            Dismiss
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
            Dismiss
          </button>
        </div>
      )}

      {/* Split Master-Detail Body */}
      <div className="flex min-h-0 flex-1 overflow-hidden">
        {/* Left Pane: Incoming Thread Stream */}
        <aside
          className={`flex w-full shrink-0 flex-col border-r border-line-subtle bg-surface/40 lg:w-[390px] xl:w-[430px] ${
            selectedThread ? 'hidden lg:flex' : 'flex'
          }`}
        >
          {/* Filters Bar */}
          <div className="shrink-0 space-y-2.5 border-b border-line-subtle p-3">
            {filterWorkspaces.length > 1 && (
              <div className="flex flex-wrap items-center gap-1">
                <button
                  type="button"
                  onClick={() => onWorkspaceFilterChange('all')}
                  className={`rounded-md border px-2 py-0.5 text-[11px] font-medium transition-colors cursor-pointer ${
                    workspaceFilter === 'all'
                      ? 'border-line-strong bg-elevated text-ink'
                      : 'border-transparent text-ink-secondary hover:text-ink'
                  }`}
                >
                  All Workspaces
                </button>
                {filterWorkspaces.map((ws) => (
                  <button
                    key={ws.profile}
                    type="button"
                    onClick={() => onWorkspaceFilterChange(ws.profile)}
                    className={`rounded-md border px-2 py-0.5 text-[11px] font-medium transition-colors cursor-pointer ${
                      workspaceFilter === ws.profile
                        ? workspacePillClass(ws.workspaceId || ws.profile)
                        : 'border-transparent text-ink-secondary hover:text-ink'
                    }`}
                  >
                    {ws.name}
                  </button>
                ))}
              </div>
            )}

            <Tabs<FeedKindFilter>
              variant="pills"
              size="sm"
              ariaLabel="Thread stream filter"
              value={kindFilter}
              onChange={onKindFilterChange}
              className="overflow-x-auto"
              items={kindTabs}
            />

            <div className="relative">
              <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-ink-muted" />
              <Input
                value={searchQuery}
                onChange={(e) => onSearchQueryChange(e.target.value)}
                placeholder="Search threads, channels, people…"
                className="pl-8"
              />
            </div>
          </div>

          {/* Thread Cards List */}
          <div className="flex-1 overflow-y-auto">
            {loadingThreads && threads.length === 0 ? (
              <div className="flex items-center justify-center gap-2 py-14 text-[12.5px] text-ink-muted">
                <Loader2 className="h-4 w-4 animate-spin" />
                Loading incoming threads…
              </div>
            ) : filteredThreads.length === 0 ? (
              <div className="p-5">
                <EmptyState
                  compact
                  icon={<Radio className="h-4 w-4" />}
                  title={
                    !hasActiveFilters
                      ? 'Listening for incoming Slack threads…'
                      : 'No threads match current filters'
                  }
                  description={
                    !hasActiveFilters
                      ? 'New messages in your followed workspaces, channels, DMs, and @mentions will appear here automatically in real time — or pull recent threads now.'
                      : 'Try clearing the search query or switching workspace/category filters.'
                  }
                  action={
                    !hasActiveFilters ? (
                      <Button
                        variant="secondary"
                        size="xs"
                        loading={syncingRecent}
                        icon={<Download className="h-3.5 w-3.5" />}
                        onClick={() => void handleFetchRecent()}
                      >
                        Fetch Recent Threads
                      </Button>
                    ) : hasMore ? (
                      <Button
                        variant="secondary"
                        size="xs"
                        loading={loadingMore}
                        onClick={onLoadMore}
                      >
                        Load older threads
                      </Button>
                    ) : undefined
                  }
                />
              </div>
            ) : (
              <div className="divide-y divide-line-subtle">
                {filteredThreads.map((th) => {
                  const isActive = th.id === selectedThreadId;
                  const reason = captureReasonMeta(th.capture_reason);
                  const unread = th.unread_count > 0;

                  return (
                    <button
                      key={th.id}
                      type="button"
                      onClick={() => onSelectThread(th.id)}
                      className={`flex w-full flex-col gap-1.5 px-3.5 py-3 text-left transition-colors cursor-pointer ${
                        isActive
                          ? 'bg-elevated/85'
                          : unread
                            ? 'bg-status-info-soft/20 hover:bg-elevated/45'
                            : 'hover:bg-elevated/40'
                      }`}
                    >
                      {/* Top row: Workspace badge + Channel + Timestamp */}
                      <div className="flex items-center justify-between gap-2">
                        <div className="flex min-w-0 items-center gap-1.5">
                          {unread && <StatusDot tone="info" size="sm" label="Unread" />}
                          <span
                            className={`shrink-0 rounded border px-1.5 py-0.5 text-[10px] font-semibold ${workspacePillClass(
                              th.workspace_id || th.profile,
                            )}`}
                          >
                            {th.workspace_name || th.profile}
                          </span>
                          <span className="inline-flex min-w-0 items-center gap-1 truncate text-[12.5px] font-semibold text-ink">
                            <ChannelKindIcon kind={th.channel_kind} />
                            <span className="truncate">
                              {formatChannelTitle(th.channel_name, th.channel_kind)}
                            </span>
                          </span>
                        </div>

                        <span className="shrink-0 font-mono text-[10.5px] text-ink-muted">
                          {formatRelativeAgo(th.last_event_at, nowMs)}
                        </span>
                      </div>

                      {/* Middle row: Last author + preview text */}
                      <p className="line-clamp-2 text-[12px] leading-snug text-ink-secondary">
                        {th.last_author_name && (
                          <span className="font-medium text-ink">{th.last_author_name}: </span>
                        )}
                        {th.preview_text || '(no text preview)'}
                      </p>

                      {/* Bottom row: Capture reason + message count + hydration status */}
                      <div className="flex flex-wrap items-center justify-between gap-2 pt-0.5">
                        <div className="flex flex-wrap items-center gap-1.5">
                          <Badge size="sm" tone={reason.tone}>
                            {reason.label}
                          </Badge>
                          {th.mentions_self && th.capture_reason !== 'mention' && (
                            <Badge size="sm" tone="attention">
                              @you
                            </Badge>
                          )}
                          {!th.hydrated_at && (
                            <span className="inline-flex items-center gap-1 text-[10.5px] text-ink-muted">
                              <Loader2 className="h-2.5 w-2.5 animate-spin" />
                              hydrating
                            </span>
                          )}
                        </div>

                        <div className="flex items-center gap-1.5 text-[11px] text-ink-muted">
                          {unread && (
                            <span className="rounded-full bg-status-info px-1.5 py-0.2 font-mono text-[10px] font-semibold text-white">
                              {th.unread_count} new
                            </span>
                          )}
                          <span className="font-mono">
                            {th.message_count} msg{th.message_count === 1 ? '' : 's'}
                          </span>
                        </div>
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
                      Load older threads
                    </Button>
                  </div>
                )}
              </div>
            )}
          </div>
        </aside>

        {/* Right Pane: Thread Conversation Inspector */}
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
                title="Select an incoming thread"
                description="Inspect the full chronological Slack thread, participants, mentions, attachments, and structured Brain signal metadata."
              />
            </div>
          ) : (
            <>
              {/* Thread Detail Header */}
              <div className="shrink-0 border-b border-line-subtle bg-surface/35 px-4 py-3 sm:px-5">
                <div className="flex flex-wrap items-start justify-between gap-3">
                  <div className="min-w-0 space-y-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <button
                        type="button"
                        onClick={() => onSelectThread(null)}
                        className="mr-1 inline-flex items-center gap-1 rounded-md border border-line bg-surface px-2 py-1 text-[11.5px] text-ink-secondary hover:text-ink lg:hidden cursor-pointer"
                      >
                        <ArrowLeft className="h-3.5 w-3.5" />
                        Stream
                      </button>

                      <span
                        className={`rounded-md border px-2 py-0.5 text-[11.5px] font-semibold ${workspacePillClass(
                          selectedThread.workspace_id || selectedThread.profile,
                        )}`}
                      >
                        {selectedThread.workspace_name || selectedThread.profile}
                      </span>

                      <h2 className="truncate text-[15px] font-semibold text-ink">
                        {formatChannelTitle(
                          selectedThread.channel_name,
                          selectedThread.channel_kind,
                        )}
                      </h2>

                      <Badge
                        size="sm"
                        tone={captureReasonMeta(selectedThread.capture_reason).tone}
                      >
                        {captureReasonMeta(selectedThread.capture_reason).label}
                      </Badge>

                      {selectedThread.is_actual_thread ? (
                        <Badge size="sm" tone="neutral">
                          Slack thread
                        </Badge>
                      ) : (
                        <Badge size="sm" tone="neutral">
                          Conversation
                        </Badge>
                      )}
                    </div>

                    <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11.5px] text-ink-secondary">
                      <span>
                        {selectedThread.message_count} message
                        {selectedThread.message_count === 1 ? '' : 's'}
                      </span>
                      {selectedThread.participant_names.length > 0 && (
                        <span className="truncate">
                          Participants: {selectedThread.participant_names.join(', ')}
                        </span>
                      )}
                      {selectedThread.hydrated_at ? (
                        <span className="text-ink-muted">
                          Hydrated {formatRelativeAgo(selectedThread.hydrated_at, nowMs)}
                        </span>
                      ) : (
                        <span className="inline-flex items-center gap-1 text-status-info">
                          <Loader2 className="h-3 w-3 animate-spin" />
                          Hydrating full context via slackcli…
                        </span>
                      )}
                    </div>
                  </div>

                  <div className="flex shrink-0 items-center gap-1.5">
                    <Button
                      variant="secondary"
                      size="xs"
                      loading={hydrating}
                      icon={<RefreshCw className="h-3.5 w-3.5" />}
                      onClick={() => void handleHydrateSelected()}
                      title="Re-read full thread context from Slack via slackcli"
                    >
                      Refresh Thread
                    </Button>

                    <Button
                      variant="secondary"
                      size="xs"
                      loading={openingSlack}
                      icon={<ExternalLink className="h-3.5 w-3.5" />}
                      onClick={() => void handleOpenInSlack(selectedThread)}
                    >
                      Open in Slack
                    </Button>
                  </div>
                </div>
              </div>

              {/* Chronological Transcript + Raw Signal Footer */}
              <div className="flex-1 overflow-y-auto px-4 py-4 sm:px-6">
                <div className="mx-auto max-w-3xl space-y-3">
                  {detailLoading && !selectedMessages ? (
                    <div className="flex items-center justify-center gap-2 py-12 text-[12.5px] text-ink-muted">
                      <Loader2 className="h-4 w-4 animate-spin" />
                      Loading thread messages…
                    </div>
                  ) : (selectedMessages ?? []).length === 0 ? (
                    <div className="rounded-xl border border-line bg-surface p-6 text-center text-[12.5px] text-ink-muted">
                      No messages recorded in this thread yet. Click <strong>Refresh Thread</strong>{' '}
                      to pull from Slack.
                    </div>
                  ) : (
                    (selectedMessages ?? []).map((msg) => (
                      <MessageBubbleCard
                        key={`${msg.message_ts}-${msg.id}`}
                        message={msg}
                        onOpenMessageInSlack={() =>
                          void handleOpenInSlack(selectedThread, msg.message_ts)
                        }
                      />
                    ))
                  )}

                  {/* Structured Brain Core Signal Inspector */}
                  <div className="pt-4">
                    <Disclosure title="Raw Brain Core Signal Metadata">
                      <pre className="overflow-x-auto rounded-lg border border-line bg-rail p-3 font-mono text-[11.5px] leading-relaxed text-ink-secondary">
                        {JSON.stringify(
                          {
                            id: selectedThread.id,
                            profile: selectedThread.profile,
                            workspace_id: selectedThread.workspace_id,
                            workspace_name: selectedThread.workspace_name,
                            channel_id: selectedThread.channel_id,
                            channel_name: selectedThread.channel_name,
                            channel_kind: selectedThread.channel_kind,
                            thread_ts: selectedThread.thread_ts,
                            is_actual_thread: selectedThread.is_actual_thread,
                            capture_reason: selectedThread.capture_reason,
                            mentions_self: selectedThread.mentions_self,
                            participant_names: selectedThread.participant_names,
                            message_count: selectedThread.message_count,
                            first_message_ts: selectedThread.first_message_ts,
                            last_message_ts: selectedThread.last_message_ts,
                            hydrated_at: selectedThread.hydrated_at ?? null,
                          },
                          null,
                          2,
                        )}
                      </pre>
                    </Disclosure>
                  </div>
                </div>
              </div>
            </>
          )}
        </section>
      </div>
    </div>
  );
}

function ChannelKindIcon({ kind }: { kind: SlackChannelKind }) {
  if (kind === 'dm') return <MessageSquare className="h-3 w-3 shrink-0 text-ink-muted" />;
  if (kind === 'mpim') return <Users className="h-3 w-3 shrink-0 text-ink-muted" />;
  if (kind === 'private_channel') return <Lock className="h-3 w-3 shrink-0 text-ink-muted" />;
  return <Hash className="h-3 w-3 shrink-0 text-ink-muted" />;
}

function MessageBubbleCard({
  message,
  onOpenMessageInSlack,
}: {
  message: ThreadMessage;
  onOpenMessageInSlack: () => void;
}) {
  const displayText = message.rendered_text || message.raw_text || '';

  return (
    <article
      className={`rounded-xl border p-3.5 transition-colors ${
        message.is_self
          ? 'border-accent/25 bg-accent-soft/20'
          : 'border-line bg-surface'
      }`}
    >
      <div className="flex items-start gap-3">
        {/* Author Avatar */}
        <div
          className={`flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border text-[11px] font-semibold select-none ${
            message.is_self
              ? 'border-accent/35 bg-accent-soft text-accent'
              : 'border-line bg-elevated text-ink-secondary'
          }`}
        >
          {authorInitials(message.author_name || message.author_id)}
        </div>

        <div className="min-w-0 flex-1 space-y-1.5">
          {/* Author & Timestamp Header */}
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-1.5">
              <span className="text-[13px] font-semibold text-ink">
                {message.author_name || message.author_id || 'Unknown'}
              </span>
              {message.is_self && (
                <Badge size="sm" tone="accent">
                  You
                </Badge>
              )}
              {message.is_bot && (
                <Badge size="sm" tone="neutral">
                  Bot
                </Badge>
              )}
              <span className="font-mono text-[10.5px] text-ink-muted">
                {formatMessageTimestamp(message.message_time)}
              </span>
            </div>

            <button
              type="button"
              onClick={onOpenMessageInSlack}
              title={`Open message (${message.message_ts}) in Slack`}
              className="font-mono text-[10.5px] text-ink-muted hover:text-ink cursor-pointer"
            >
              {message.message_ts}
            </button>
          </div>

          {/* Message Body with highlighted @mentions */}
          {displayText && (
            <div className="whitespace-pre-wrap break-words text-[13px] leading-relaxed text-ink">
              {renderTextWithMentions(displayText)}
            </div>
          )}

          {/* Attached Files */}
          {message.files && message.files.length > 0 && (
            <div className="space-y-1.5 pt-1">
              {message.files.map((f) => (
                <div
                  key={f.id || f.name}
                  className="rounded-lg border border-line-subtle bg-rail px-3 py-2 text-[12px]"
                >
                  <div className="flex items-center justify-between gap-2">
                    <div className="flex min-w-0 items-center gap-2">
                      <FileText className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                      <span className="truncate font-medium text-ink">
                        {f.title || f.name}
                      </span>
                      {f.filetype && (
                        <span className="font-mono text-[10.5px] uppercase text-ink-muted">
                          {f.filetype}
                        </span>
                      )}
                    </div>
                    {isSafeExternalUrl(f.permalink) && (
                      <a
                        href={f.permalink}
                        target="_blank"
                        rel="noreferrer"
                        className="inline-flex shrink-0 items-center gap-1 text-[11px] text-ink-secondary hover:text-ink"
                      >
                        Open <ExternalLink className="h-3 w-3" />
                      </a>
                    )}
                  </div>
                  {f.preview && (
                    <pre className="mt-1.5 max-h-36 overflow-auto whitespace-pre-wrap rounded border border-line-subtle bg-canvas p-2 font-mono text-[11px] text-ink-secondary">
                      {f.preview}
                    </pre>
                  )}
                </div>
              ))}
            </div>
          )}

          {/* Unfurls & Shared Messages */}
          {message.attachments && message.attachments.length > 0 && (
            <div className="space-y-1.5 pt-1">
              {message.attachments.map((att, idx) => (
                <div
                  key={idx}
                  className="rounded-lg border-l-2 border-line-strong bg-rail/80 px-3 py-2 text-[12px] space-y-1"
                >
                  <div className="flex flex-wrap items-center gap-1.5 text-[11px] text-ink-muted">
                    <Link2 className="h-3 w-3" />
                    {att.author_name && (
                      <span className="font-medium text-ink-secondary">{att.author_name}</span>
                    )}
                    {att.channel_name && <span>in #{att.channel_name}</span>}
                    {isSafeExternalUrl(att.from_url) && (
                      <a
                        href={att.from_url}
                        target="_blank"
                        rel="noreferrer"
                        className="underline hover:text-ink"
                      >
                        source
                      </a>
                    )}
                  </div>
                  {att.title && (
                    <div className="font-medium text-ink">{att.title}</div>
                  )}
                  {att.text && att.text !== att.title && (
                    <div className="whitespace-pre-wrap text-ink-secondary">{att.text}</div>
                  )}
                </div>
              ))}
            </div>
          )}

          {/* Reactions */}
          {message.reactions && message.reactions.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5 pt-1">
              {message.reactions.map((r) => (
                <span
                  key={r.name}
                  className="inline-flex items-center gap-1 rounded-full border border-line bg-elevated px-2 py-0.5 text-[11px] text-ink-secondary"
                >
                  <span>{formatReactionEmoji(r.name)}</span>
                  <span className="font-mono text-[10.5px]">{r.count}</span>
                </span>
              ))}
            </div>
          )}
        </div>
      </div>
    </article>
  );
}

function renderTextWithMentions(text: string): ReactNode[] {
  const parts = text.split(/(@[A-Za-zÀ-ÖØ-öø-ÿ0-9._-]+(?:\s+[A-Za-zÀ-ÖØ-öø-ÿ0-9._-]+){0,2})/g);
  return parts.map((part, idx) => {
    if (idx % 2 === 1 && part.startsWith('@')) {
      return (
        <span
          key={idx}
          className="rounded bg-accent-soft px-1 py-0.5 font-medium text-accent"
        >
          {part}
        </span>
      );
    }
    return <span key={idx}>{part}</span>;
  });
}
