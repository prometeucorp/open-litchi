import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Radio } from 'lucide-react';
import { APIError } from '../shared/api/client';
import type { SettingsExtensionTab } from '../shared/types/slots';
import { brainApi, buildBrainEventsWsUrl } from './api';
import { BrainInboxView } from './inbox/BrainInboxView';
import { SlackSettingsTab } from './settings/SlackSettingsTab';
import type {
  BrainStreamEnvelope,
  FeedKindFilter,
  IncomingThread,
  SlackStatusResponse,
  ThreadMessage,
} from './types';

const PAGE_SIZE = 100;

export interface BrainHostCallbacks {
  onSettingsTabsChange: (tabs: SettingsExtensionTab[]) => void;
  onUnreadCountChange: (count: number) => void;
  onLiveConnectedChange: (connected: boolean) => void;
  onBrainDisabledDetected: () => void;
}

export interface BrainModuleProps {
  activeSection: 'brain' | 'background';
  selectedThreadId: string | null;
  authRequired: boolean;
  nowMs: number;
  callbacks: BrainHostCallbacks;
  onNavigateThread: (threadId: string | null) => void;
  onNavigateSlackSettings: () => void;
  onNavigateBrainInbox: () => void;
  onApiError: (err: unknown, silent?: boolean) => void;
}

interface ActiveThreadFilters {
  workspaceFilter: string;
  kindFilter: FeedKindFilter;
  query: string;
}

function sortThreadsDesc(list: IncomingThread[]): IncomingThread[] {
  return [...list].sort((a, b) => {
    const ta = Date.parse(a.last_event_at) || 0;
    const tb = Date.parse(b.last_event_at) || 0;
    if (tb !== ta) return tb - ta;
    return b.id.localeCompare(a.id);
  });
}

function deduplicateAndSortThreads(list: IncomingThread[]): IncomingThread[] {
  const byId = new Map<string, IncomingThread>();
  for (const item of list) {
    byId.set(item.id, item);
  }
  return sortThreadsDesc(Array.from(byId.values()));
}

export function threadMatchesFilter(
  th: IncomingThread,
  filters: ActiveThreadFilters,
): boolean {
  if (filters.workspaceFilter !== 'all' && th.profile !== filters.workspaceFilter) {
    return false;
  }
  if (filters.kindFilter === 'unread' && th.unread_count <= 0) {
    return false;
  }
  if (
    filters.kindFilter === 'mentions' &&
    !th.mentions_self &&
    th.capture_reason !== 'mention'
  ) {
    return false;
  }
  if (
    filters.kindFilter === 'channels' &&
    th.channel_kind !== 'public_channel' &&
    th.channel_kind !== 'private_channel'
  ) {
    return false;
  }
  if (
    filters.kindFilter === 'dms' &&
    th.channel_kind !== 'dm' &&
    th.channel_kind !== 'mpim'
  ) {
    return false;
  }
  const q = filters.query.trim().toLowerCase();
  if (q) {
    const hay = `${th.channel_name} ${th.workspace_name} ${th.last_author_name} ${
      th.preview_text
    } ${(th.participant_names || []).join(' ')}`.toLowerCase();
    if (!hay.includes(q)) return false;
  }
  return true;
}

function buildServerQueryParams(
  filters: ActiveThreadFilters,
  limit: number,
  offset: number,
) {
  return {
    profile: filters.workspaceFilter !== 'all' ? filters.workspaceFilter : undefined,
    kind:
      filters.kindFilter === 'mentions' ||
      filters.kindFilter === 'channels' ||
      filters.kindFilter === 'dms'
        ? filters.kindFilter
        : undefined,
    unread_only: filters.kindFilter === 'unread' ? true : undefined,
    q: filters.query.trim() || undefined,
    limit,
    offset,
  };
}

export function BrainModule({
  activeSection,
  selectedThreadId,
  authRequired,
  nowMs,
  callbacks,
  onNavigateThread,
  onNavigateSlackSettings,
  onNavigateBrainInbox,
  onApiError,
}: BrainModuleProps) {
  const [slackStatus, setSlackStatus] = useState<SlackStatusResponse | null>(null);
  const [threads, setThreads] = useState<IncomingThread[]>([]);
  const [hasMore, setHasMore] = useState(false);
  const [loadingThreads, setLoadingThreads] = useState(true);
  const [loadingMore, setLoadingMore] = useState(false);
  const [hasEverHadThreads, setHasEverHadThreads] = useState(false);

  const [workspaceFilter, setWorkspaceFilter] = useState<string>('all');
  const [kindFilter, setKindFilter] = useState<FeedKindFilter>('all');
  const [searchQuery, setSearchQuery] = useState('');
  const [debouncedQuery, setDebouncedQuery] = useState('');

  const [selectedThreadSnapshot, setSelectedThreadSnapshot] =
    useState<IncomingThread | null>(null);
  const [messagesByThreadId, setMessagesByThreadId] = useState<Record<string, ThreadMessage[]>>(
    {},
  );
  const [unreadTotal, setUnreadTotal] = useState(0);

  // Debounce text search for server queries while clearing immediately when emptied
  useEffect(() => {
    if (!searchQuery.trim()) {
      setDebouncedQuery('');
      return;
    }
    const timer = window.setTimeout(() => {
      setDebouncedQuery(searchQuery.trim());
    }, 220);
    return () => window.clearTimeout(timer);
  }, [searchQuery]);

  const activeServerFilters = useMemo<ActiveThreadFilters>(
    () => ({
      workspaceFilter,
      kindFilter,
      query: debouncedQuery,
    }),
    [workspaceFilter, kindFilter, debouncedQuery],
  );

  const callbacksRef = useRef(callbacks);
  callbacksRef.current = callbacks;
  const onNavigateBrainInboxRef = useRef(onNavigateBrainInbox);
  onNavigateBrainInboxRef.current = onNavigateBrainInbox;
  const onNavigateThreadRef = useRef(onNavigateThread);
  onNavigateThreadRef.current = onNavigateThread;
  const selectedThreadIdRef = useRef(selectedThreadId);
  selectedThreadIdRef.current = selectedThreadId;
  const selectedSnapshotRef = useRef(selectedThreadSnapshot);
  selectedSnapshotRef.current = selectedThreadSnapshot;
  const activeSectionRef = useRef(activeSection);
  activeSectionRef.current = activeSection;
  const activeFiltersRef = useRef<ActiveThreadFilters>(activeServerFilters);
  activeFiltersRef.current = activeServerFilters;
  const threadsCountRef = useRef(0);
  threadsCountRef.current = threads.length;
  const fetchSeqRef = useRef(0);

  useEffect(() => {
    if (!selectedThreadId) {
      setSelectedThreadSnapshot(null);
      return;
    }
    const found = threads.find((t) => t.id === selectedThreadId);
    if (found) {
      setSelectedThreadSnapshot(found);
    }
  }, [selectedThreadId, threads]);

  const handleBrainError = useCallback(
    (err: unknown, silent = false) => {
      if (
        err instanceof APIError &&
        (err.status === 501 || err.code === 'brain_disabled')
      ) {
        callbacksRef.current.onBrainDisabledDetected();
        return;
      }
      onApiError(err, silent);
    },
    [onApiError],
  );

  const upsertThread = useCallback(
    (incoming: IncomingThread, incomingMsgs?: ThreadMessage[]) => {
      setHasEverHadThreads(true);
      if (selectedThreadIdRef.current === incoming.id) {
        setSelectedThreadSnapshot(incoming);
      }
      setThreads((prev) => {
        const matches = threadMatchesFilter(incoming, activeFiltersRef.current);
        const idx = prev.findIndex((t) => t.id === incoming.id);
        if (!matches) {
          if (idx === -1) return prev;
          return prev.filter((t) => t.id !== incoming.id);
        }
        if (idx === -1) return sortThreadsDesc([incoming, ...prev]);
        const next = [...prev];
        next[idx] = incoming;
        return sortThreadsDesc(next);
      });
      if (incomingMsgs && incomingMsgs.length > 0) {
        setMessagesByThreadId((prev) => ({
          ...prev,
          [incoming.id]: incomingMsgs,
        }));
      }
    },
    [],
  );

  const applyScopedMarkAllRead = useCallback((scopeProfile?: string) => {
    const cleanScope = scopeProfile && scopeProfile !== 'all' ? scopeProfile : '';
    setSelectedThreadSnapshot((prev) => {
      if (!prev) return prev;
      if (cleanScope && prev.profile !== cleanScope) return prev;
      return { ...prev, unread_count: 0 };
    });
    setThreads((prev) => {
      const updated = prev.map((t) => {
        if (cleanScope && t.profile !== cleanScope) return t;
        return t.unread_count === 0 ? t : { ...t, unread_count: 0 };
      });
      if (activeFiltersRef.current.kindFilter === 'unread') {
        return updated.filter((t) => t.unread_count > 0);
      }
      return updated;
    });
  }, []);

  const fetchStatus = useCallback(
    async (silent = true) => {
      try {
        const st = await brainApi.getSlackStatus();
        setSlackStatus(st);
        setUnreadTotal(st.unread_total ?? 0);
        if ((st.unread_total ?? 0) > 0) {
          setHasEverHadThreads(true);
        }
      } catch (err) {
        handleBrainError(err, silent);
      }
    },
    [handleBrainError],
  );

  const fetchThreads = useCallback(
    async (opts?: { silent?: boolean; minLimit?: number }) => {
      const silent = opts?.silent ?? true;
      const seq = ++fetchSeqRef.current;
      const filters = activeFiltersRef.current;
      const limit = Math.min(500, Math.max(PAGE_SIZE, opts?.minLimit ?? PAGE_SIZE));
      setLoadingThreads(true);
      try {
        const res = await brainApi.listThreads(buildServerQueryParams(filters, limit, 0));
        if (seq !== fetchSeqRef.current) return;
        const safe = Array.isArray(res.threads) ? deduplicateAndSortThreads(res.threads) : [];
        setThreads(safe);
        setHasMore(Boolean(res.has_more));
        setUnreadTotal(res.unread_total ?? 0);
        if (safe.length > 0 || (res.unread_total ?? 0) > 0) {
          setHasEverHadThreads(true);
        }
      } catch (err) {
        if (seq === fetchSeqRef.current) {
          handleBrainError(err, silent);
        }
      } finally {
        if (seq === fetchSeqRef.current) {
          setLoadingThreads(false);
        }
      }
    },
    [handleBrainError],
  );

  const loadMoreThreads = useCallback(async () => {
    if (loadingMore || !hasMore) return;
    const seq = fetchSeqRef.current;
    const filters = activeFiltersRef.current;
    const offset = threadsCountRef.current;
    setLoadingMore(true);
    try {
      const res = await brainApi.listThreads(
        buildServerQueryParams(filters, PAGE_SIZE, offset),
      );
      if (seq !== fetchSeqRef.current) return;
      const page = Array.isArray(res.threads) ? res.threads : [];
      setThreads((prev) => deduplicateAndSortThreads([...prev, ...page]));
      setHasMore(Boolean(res.has_more));
      setUnreadTotal(res.unread_total ?? 0);
      if (page.length > 0) {
        setHasEverHadThreads(true);
      }
    } catch (err) {
      handleBrainError(err, false);
    } finally {
      setLoadingMore(false);
    }
  }, [loadingMore, hasMore, handleBrainError]);

  const fetchThreadsRef = useRef(fetchThreads);
  fetchThreadsRef.current = fetchThreads;

  // Reload server-filtered threads whenever workspace, kind, or debounced search query changes
  useEffect(() => {
    if (authRequired) return;
    void fetchThreads({ silent: true });
  }, [authRequired, activeServerFilters, fetchThreads]);

  // Initial status load + live `/ws/v1/brain/events` subscription with full snapshot sync on reconnect
  useEffect(() => {
    if (authRequired) return;
    void fetchStatus(true);

    let disposed = false;
    let ws: WebSocket | null = null;
    let reconnectTimer: number | null = null;
    let socketCount = 0;

    const connectWS = () => {
      if (disposed) return;
      try {
        ws = new WebSocket(buildBrainEventsWsUrl());
      } catch {
        reconnectTimer = window.setTimeout(connectWS, 3000);
        return;
      }

      const thisSocketIndex = ++socketCount;
      let syncedOnThisSocket = false;

      ws.onmessage = (ev) => {
        if (disposed) return;
        try {
          const env = JSON.parse(String(ev.data)) as BrainStreamEnvelope;
          if (typeof env.unread_total === 'number') {
            setUnreadTotal(env.unread_total);
            if (env.unread_total > 0) {
              setHasEverHadThreads(true);
            }
          }
          if (env.kind === 'slack_status' && env.status) {
            setSlackStatus(env.status);
            // Server sends `slack_status` immediately AFTER subscribing this WebSocket to
            // BrainBroker. Refreshing threads on reconnect (and open thread detail) here
            // guarantees zero missed arrivals or clears during a disconnect window.
            if (!syncedOnThisSocket) {
              syncedOnThisSocket = true;
              if (thisSocketIndex > 1) {
                void fetchThreadsRef.current({
                  silent: true,
                  minLimit: threadsCountRef.current,
                });
                const openId = selectedThreadIdRef.current;
                if (openId) {
                  void brainApi
                    .getThread(openId)
                    .then((detail) => {
                      if (!disposed) {
                        upsertThread(detail.thread, detail.messages || []);
                      }
                    })
                    .catch(() => {
                      // Thread may have been cleared while offline
                    });
                }
              }
            }
          } else if (env.kind === 'thread_upsert' && env.thread) {
            const th = env.thread;
            upsertThread(th, env.messages);
            // If user is currently viewing this exact thread in Brain Inbox, mark new arrivals read
            if (
              activeSectionRef.current === 'brain' &&
              selectedThreadIdRef.current === th.id &&
              th.unread_count > 0
            ) {
              void brainApi.markThreadRead(th.id).then((res) => {
                upsertThread(res.thread);
                setUnreadTotal(res.unread_total);
              });
            }
          } else if (env.kind === 'threads_read') {
            if (env.thread) {
              upsertThread(env.thread);
            } else {
              applyScopedMarkAllRead(env.profile);
            }
          } else if (env.kind === 'threads_cleared') {
            const clearedScope = env.profile && env.profile !== 'all' ? env.profile : '';
            const curSnap = selectedSnapshotRef.current;
            if (!clearedScope || (curSnap && curSnap.profile === clearedScope)) {
              setSelectedThreadSnapshot(null);
              if (selectedThreadIdRef.current) {
                onNavigateThreadRef.current(null);
              }
            }
            void fetchThreadsRef.current({ silent: true });
          }
        } catch {
          // Ignore malformed WS frames
        }
      };

      ws.onclose = () => {
        ws = null;
        if (!disposed) {
          reconnectTimer = window.setTimeout(connectWS, 3000);
        }
      };

      ws.onerror = () => {
        try {
          ws?.close();
        } catch {
          // ignore
        }
      };
    };

    connectWS();

    return () => {
      disposed = true;
      if (reconnectTimer !== null) {
        window.clearTimeout(reconnectTimer);
      }
      if (ws) {
        try {
          ws.close();
        } catch {
          // ignore
        }
      }
    };
  }, [authRequired, fetchStatus, upsertThread, applyScopedMarkAllRead]);

  // Report unread count & live WS state to AppShell rail
  useEffect(() => {
    callbacksRef.current.onUnreadCountChange(unreadTotal);
  }, [unreadTotal]);

  const anyLiveConnected = useMemo(
    () =>
      Boolean(
        slackStatus?.workspaces.some(
          (w) => w.enabled && w.runtime.state === 'connected',
        ),
      ),
    [slackStatus],
  );

  useEffect(() => {
    callbacksRef.current.onLiveConnectedChange(anyLiveConnected);
  }, [anyLiveConnected]);

  const followedWorkspacesCount = useMemo(
    () => slackStatus?.workspaces.filter((w) => w.enabled).length ?? 0,
    [slackStatus],
  );

  // Inject Settings -> Slack tab into HubSettingsView (depends ONLY on slackStatus,
  // reading navigation through a ref so parent renders never trigger a re-registration loop).
  useEffect(() => {
    callbacksRef.current.onSettingsTabsChange([
      {
        id: 'slack',
        label: 'Slack',
        icon: <Radio className="h-3.5 w-3.5" />,
        count: followedWorkspacesCount > 0 ? followedWorkspacesCount : undefined,
        render: () => (
          <SlackSettingsTab
            status={slackStatus}
            onStatusUpdated={(next) => {
              setSlackStatus(next);
              setUnreadTotal(next.unread_total ?? 0);
            }}
            onOpenBrainInbox={() => onNavigateBrainInboxRef.current()}
          />
        ),
      },
    ]);
  }, [slackStatus, followedWorkspacesCount]);

  if (activeSection !== 'brain') {
    return null;
  }

  return (
    <BrainInboxView
      status={slackStatus}
      threads={threads}
      selectedThreadSnapshot={selectedThreadSnapshot}
      messagesByThreadId={messagesByThreadId}
      selectedThreadId={selectedThreadId}
      unreadTotal={unreadTotal}
      loadingThreads={loadingThreads}
      loadingMore={loadingMore}
      hasMore={hasMore}
      hasEverHadThreads={hasEverHadThreads}
      workspaceFilter={workspaceFilter}
      kindFilter={kindFilter}
      searchQuery={searchQuery}
      nowMs={nowMs}
      onWorkspaceFilterChange={setWorkspaceFilter}
      onKindFilterChange={setKindFilter}
      onSearchQueryChange={setSearchQuery}
      onLoadMore={() => void loadMoreThreads()}
      onSelectThread={onNavigateThread}
      onOpenSlackSettings={onNavigateSlackSettings}
      onThreadHydrated={(thread, messages) => upsertThread(thread, messages)}
      onThreadMarkedRead={(thread, nextUnread) => {
        upsertThread(thread);
        setUnreadTotal(nextUnread);
      }}
      onAllMarkedRead={(scopeProfile, nextUnread) => {
        applyScopedMarkAllRead(scopeProfile);
        setUnreadTotal(nextUnread);
      }}
      onThreadsCleared={(scopeProfile, nextUnread) => {
        const cleanScope = scopeProfile && scopeProfile !== 'all' ? scopeProfile : '';
        if (!cleanScope || selectedThreadSnapshot?.profile === cleanScope) {
          setSelectedThreadSnapshot(null);
          onNavigateThread(null);
        }
        setUnreadTotal(nextUnread);
        void fetchThreads({ silent: true });
      }}
      onRefreshThreads={() => fetchThreads({ silent: false, minLimit: threads.length })}
    />
  );
}

export default BrainModule;
