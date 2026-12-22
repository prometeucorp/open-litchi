import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Radio } from 'lucide-react';
import { APIError } from '../shared/api/client';
import type { SettingsExtensionTab } from '../shared/types/slots';
import { brainApi, buildBrainEventsWsUrl, normalizeActionItem } from './api';
import { BrainCircuitsView } from './circuits/BrainCircuitsView';
import { BrainInboxView } from './inbox/BrainInboxView';
import { ThreadSourcesTab } from './settings/ThreadSourcesTab';
import { BrainStudioView } from './studio/BrainStudioView';
import type {
  ActionItem,
  BrainChatStreamEvent,
  BrainConfig,
  BrainProjectOption,
  BrainStreamEnvelope,
  BrainWorkspaceLiveStatus,
  CalibrationCase,
  FeedKindFilter,
  FlowRun,
  GitHubStatusResponse,
  IncomingThread,
  SlackStatusResponse,
  ThreadDetailResponse,
  ThreadMessage,
  ThreadWorkspace,
  TriageFilter,
} from './types';

const PAGE_SIZE = 100;
const MAX_CACHED_TRANSCRIPTS = 60;
const MAX_LIVE_THREADS_CEILING = 1000;

function putBoundedTranscript(
  prev: Record<string, ThreadMessage[]>,
  threadId: string,
  messages: ThreadMessage[],
  pinnedThreadId: string | null,
): Record<string, ThreadMessage[]> {
  const next: Record<string, ThreadMessage[]> = {};
  for (const [k, v] of Object.entries(prev)) {
    if (k !== threadId) {
      next[k] = v;
    }
  }
  next[threadId] = messages;

  const keys = Object.keys(next);
  if (keys.length <= MAX_CACHED_TRANSCRIPTS) {
    return next;
  }

  let excess = keys.length - MAX_CACHED_TRANSCRIPTS;
  for (const k of keys) {
    if (excess <= 0) break;
    if (k === threadId || (pinnedThreadId && k === pinnedThreadId)) continue;
    delete next[k];
    excess -= 1;
  }
  return next;
}

export interface BrainHostCallbacks {
  onSettingsTabsChange: (tabs: SettingsExtensionTab[]) => void;
  onUnreadCountChange: (count: number) => void;
  onPendingOverseeCountChange?: (count: number) => void;
  onLiveConnectedChange: (connected: boolean) => void;
  onBrainDisabledDetected: () => void;
}

export interface BrainModuleProps {
  activeSection: 'brain' | 'brain_circuits' | 'brain_studio' | 'background';
  selectedThreadId: string | null;
  selectedFlowId?: string | null;
  simulateThreadId?: string | null;
  simulateCaseId?: string | null;
  studioTab?: string;
  projects?: BrainProjectOption[];
  authRequired: boolean;
  nowMs: number;
  callbacks: BrainHostCallbacks;
  onNavigateThread: (threadId: string | null) => void;
  onNavigateCircuits?: (opts?: {
    flowId?: string | null;
    threadId?: string | null;
    calibrationCaseId?: string | null;
  }) => void;
  onNavigateStudio?: (tab?: string) => void;
  onNavigateEnvironment?: (envId: string) => void;
  onNavigateRun?: (runId: string | null, tab?: string) => void;
  onNavigateSlackSettings: () => void;
  onNavigateGitHubSettings?: () => void;
  onNavigateCredentialsSettings?: () => void;
  onNavigateBrainInbox: () => void;
  onApiError: (err: unknown, silent?: boolean) => void;
}

interface ServerConfirmedMatches {
  query: string;
  ids: Record<string, boolean>;
}

interface ActiveThreadFilters {
  workspaceFilter: string;
  triageFilter?: TriageFilter;
  kindFilter: FeedKindFilter;
  query: string;
}

interface InFlightLiveOverlay {
  seq: number;
  upserted: Map<string, IncomingThread>;
  workspaceUpdates: Map<string, BrainWorkspaceLiveStatus | null>;
  removed: Set<string>;
  markAllReadScopes: Set<string>;
}

function parseCursorUnixNs(cursor?: string): bigint | null {
  if (!cursor) return null;
  const sep = cursor.indexOf(':');
  if (sep <= 0) return null;
  try {
    return BigInt(cursor.slice(0, sep));
  } catch {
    return null;
  }
}

function resolveThreadCursor(th: IncomingThread | undefined): string | null {
  if (!th || !th.id) return null;
  if (th.cursor && th.cursor.includes(':')) return th.cursor;
  const ms = Date.parse(th.last_event_at);
  if (!Number.isFinite(ms) || ms <= 0) return null;
  return `${(BigInt(Math.trunc(ms)) * 1000000n).toString()}:${th.id}`;
}

function compareThreadsDesc(a: IncomingThread, b: IncomingThread): number {
  const nsA = parseCursorUnixNs(a.cursor);
  const nsB = parseCursorUnixNs(b.cursor);
  if (nsA !== null && nsB !== null) {
    if (nsB !== nsA) return nsB > nsA ? 1 : -1;
    return b.id > a.id ? 1 : b.id < a.id ? -1 : 0;
  }
  const ta = Date.parse(a.last_event_at) || 0;
  const tb = Date.parse(b.last_event_at) || 0;
  if (tb !== ta) return tb - ta;
  return b.id > a.id ? 1 : b.id < a.id ? -1 : 0;
}

function sortThreadsDesc(list: IncomingThread[]): IncomingThread[] {
  return [...list].sort(compareThreadsDesc);
}

function deduplicateAndSortThreads(list: IncomingThread[]): IncomingThread[] {
  const byId = new Map<string, IncomingThread>();
  for (const item of list) {
    byId.set(item.id, item);
  }
  return sortThreadsDesc(Array.from(byId.values()));
}

function isGitHubThread(th: IncomingThread): boolean {
  return (
    th.source === 'github' ||
    th.channel_kind === 'github_pr' ||
    th.channel_kind === 'github_issue' ||
    th.channel_kind === 'github_branch'
  );
}

function threadMatchesClearOrReadScope(
  th: IncomingThread,
  cleanScope: string,
): boolean {
  if (!cleanScope || cleanScope === 'all') return true;
  if (cleanScope === 'source:slack') return !isGitHubThread(th);
  if (cleanScope === 'source:github') return isGitHubThread(th);
  return th.profile === cleanScope;
}

export function isThreadWorkspaceActive(th: IncomingThread): boolean {
  if (th.workspace_status != null) {
    return Boolean(th.workspace_status.is_active);
  }
  return th.brain_status === 'active_workspace';
}

export function threadMatchesScopeAndKind(
  th: IncomingThread,
  filters: Pick<ActiveThreadFilters, 'workspaceFilter' | 'kindFilter'> & {
    triageFilter?: TriageFilter;
  },
): boolean {
  if (filters.workspaceFilter === 'source:slack') {
    if (isGitHubThread(th)) return false;
  } else if (filters.workspaceFilter === 'source:github') {
    if (!isGitHubThread(th)) return false;
  } else if (
    filters.workspaceFilter !== 'all' &&
    th.profile !== filters.workspaceFilter
  ) {
    return false;
  }

  const triage = filters.triageFilter ?? 'all';
  if (triage === 'active' && !isThreadWorkspaceActive(th)) {
    return false;
  }
  if (
    (triage === 'oversee' || filters.kindFilter === 'oversee') &&
    (th.pending_oversee_count ?? 0) <= 0 &&
    (th.failed_action_count ?? 0) <= 0 &&
    th.brain_status !== 'pending_oversee' &&
    th.brain_status !== 'failed'
  ) {
    return false;
  }
  if (
    (triage === 'unread' || filters.kindFilter === 'unread') &&
    th.unread_count <= 0
  ) {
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
  if (filters.kindFilter === 'github' && !isGitHubThread(th)) {
    return false;
  }
  if (filters.kindFilter === 'prs' && th.channel_kind !== 'github_pr') {
    return false;
  }
  if (filters.kindFilter === 'issues' && th.channel_kind !== 'github_issue') {
    return false;
  }
  if (filters.kindFilter === 'branches' && th.channel_kind !== 'github_branch') {
    return false;
  }
  if (
    filters.kindFilter === 'ci' &&
    !(isGitHubThread(th) && th.github?.ci_status === 'failure')
  ) {
    return false;
  }
  return true;
}

export function threadMatchesQuery(
  th: IncomingThread,
  rawQuery: string,
  knownMessages?: ThreadMessage[],
  serverConfirmed?: boolean,
): boolean {
  const q = rawQuery.trim().toLowerCase();
  if (!q) return true;
  if (serverConfirmed) return true;
  const ghMeta = th.github
    ? `${th.github.repo_full_name || ''} ${th.github.title || ''} ${
        th.github.head_branch || ''
      } ${th.github.author_login || ''} ${
        th.github.number ? `#${th.github.number}` : ''
      }`
    : '';
  const wsMeta = th.workspace_status
    ? `${th.workspace_status.project_slug || ''} ${th.workspace_status.branch || ''} ${
        th.workspace_status.activity_summary || ''
      }`
    : '';
  const headerHay = `${th.channel_name} ${th.workspace_name} ${th.last_author_name} ${
    th.preview_text
  } ${(th.participant_names || []).join(' ')} ${ghMeta} ${wsMeta}`.toLowerCase();
  if (headerHay.includes(q)) return true;
  if (knownMessages && knownMessages.length > 0) {
    for (const m of knownMessages) {
      const msgHay = `${m.author_name} ${m.rendered_text} ${m.raw_text}`.toLowerCase();
      if (msgHay.includes(q)) return true;
    }
  }
  return false;
}

function buildServerQueryParams(
  filters: ActiveThreadFilters,
  limit: number,
  cursor?: string | null,
) {
  const isSourceSlack = filters.workspaceFilter === 'source:slack';
  const isSourceGitHub = filters.workspaceFilter === 'source:github';
  const triage = filters.triageFilter ?? 'all';

  const serverKind =
    filters.kindFilter === 'mentions' ||
    filters.kindFilter === 'channels' ||
    filters.kindFilter === 'dms' ||
    filters.kindFilter === 'github' ||
    filters.kindFilter === 'prs' ||
    filters.kindFilter === 'issues' ||
    filters.kindFilter === 'branches' ||
    filters.kindFilter === 'ci'
      ? filters.kindFilter
      : undefined;

  return {
    source: isSourceSlack ? 'slack' : isSourceGitHub ? 'github' : undefined,
    profile:
      filters.workspaceFilter !== 'all' && !isSourceSlack && !isSourceGitHub
        ? filters.workspaceFilter
        : undefined,
    kind: serverKind,
    unread_only:
      triage === 'unread' || filters.kindFilter === 'unread' ? true : undefined,
    active_only: triage === 'active' ? true : undefined,
    oversee_only:
      triage === 'oversee' || filters.kindFilter === 'oversee' ? true : undefined,
    q: filters.query.trim() || undefined,
    cursor: cursor || undefined,
    limit,
  };
}

export function BrainModule({
  activeSection,
  selectedThreadId,
  selectedFlowId = null,
  simulateThreadId = null,
  simulateCaseId = null,
  studioTab,
  projects = [],
  authRequired,
  nowMs,
  callbacks,
  onNavigateThread,
  onNavigateCircuits,
  onNavigateStudio,
  onNavigateEnvironment,
  onNavigateRun,
  onNavigateSlackSettings,
  onNavigateGitHubSettings,
  onNavigateCredentialsSettings,
  onNavigateBrainInbox,
  onApiError,
}: BrainModuleProps) {
  const [slackStatus, setSlackStatus] = useState<SlackStatusResponse | null>(null);
  const [githubStatus, setGithubStatus] = useState<GitHubStatusResponse | null>(null);
  const [brainConfig, setBrainConfig] = useState<BrainConfig | null>(null);
  const [togglingLive, setTogglingLive] = useState(false);
  const [pendingOverseeTotal, setPendingOverseeTotal] = useState(0);
  const [activeWorkspacesTotal, setActiveWorkspacesTotal] = useState(0);

  const [threads, setThreads] = useState<IncomingThread[]>([]);
  const [nextCursor, setNextCursor] = useState<string | null>(null);
  const [hasMore, setHasMore] = useState(false);
  const [loadingThreads, setLoadingThreads] = useState(true);
  const [loadingMore, setLoadingMore] = useState(false);
  const [hasEverHadThreads, setHasEverHadThreads] = useState(false);

  const [workspaceFilter, setWorkspaceFilter] = useState<string>('all');
  const [triageFilter, setTriageFilter] = useState<TriageFilter>('all');
  const [kindFilter, setKindFilter] = useState<FeedKindFilter>('all');
  const [searchQuery, setSearchQuery] = useState('');
  const [debouncedQuery, setDebouncedQuery] = useState('');

  const [selectedThreadSnapshot, setSelectedThreadSnapshot] =
    useState<IncomingThread | null>(null);
  const [messagesByThreadId, setMessagesByThreadId] = useState<Record<string, ThreadMessage[]>>(
    {},
  );
  const [latestRunByThreadId, setLatestRunByThreadId] = useState<
    Record<string, FlowRun | null>
  >({});
  const [actionsByThreadId, setActionsByThreadId] = useState<Record<string, ActionItem[]>>({});
  const [workspaceByThreadId, setWorkspaceByThreadId] = useState<
    Record<string, ThreadWorkspace | null>
  >({});
  const [workspaceStatusByThreadId, setWorkspaceStatusByThreadId] = useState<
    Record<string, BrainWorkspaceLiveStatus | null>
  >({});

  const [serverConfirmed, setServerConfirmed] = useState<ServerConfirmedMatches>({
    query: '',
    ids: {},
  });
  const [unreadTotal, setUnreadTotal] = useState(0);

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
      triageFilter,
      kindFilter,
      query: debouncedQuery,
    }),
    [workspaceFilter, triageFilter, kindFilter, debouncedQuery],
  );

  const callbacksRef = useRef(callbacks);
  callbacksRef.current = callbacks;
  const onNavigateBrainInboxRef = useRef(onNavigateBrainInbox);
  onNavigateBrainInboxRef.current = onNavigateBrainInbox;
  const onNavigateCredentialsSettingsRef = useRef(onNavigateCredentialsSettings);
  onNavigateCredentialsSettingsRef.current = onNavigateCredentialsSettings;
  const onNavigateThreadRef = useRef(onNavigateThread);
  onNavigateThreadRef.current = onNavigateThread;

  const handleOpenSourcesSettings = useCallback(() => {
    if (typeof window !== 'undefined') {
      const url = '/settings?tab=sources';
      if (`${window.location.pathname}${window.location.search}` !== url) {
        window.history.pushState(null, '', url);
      }
      window.dispatchEvent(new PopStateEvent('popstate'));
    } else if (onNavigateGitHubSettings) {
      onNavigateGitHubSettings();
    } else {
      onNavigateSlackSettings();
    }
  }, [onNavigateGitHubSettings, onNavigateSlackSettings]);

  const searchQueryRef = useRef(searchQuery);
  searchQueryRef.current = searchQuery;
  const selectedThreadIdRef = useRef(selectedThreadId);
  selectedThreadIdRef.current = selectedThreadId;
  const selectedSnapshotRef = useRef(selectedThreadSnapshot);
  selectedSnapshotRef.current = selectedThreadSnapshot;
  const activeSectionRef = useRef(activeSection);
  activeSectionRef.current = activeSection;
  const activeFiltersRef = useRef<ActiveThreadFilters>(activeServerFilters);
  activeFiltersRef.current = activeServerFilters;
  const messagesByThreadIdRef = useRef(messagesByThreadId);
  messagesByThreadIdRef.current = messagesByThreadId;
  const actionsByThreadIdRef = useRef(actionsByThreadId);
  actionsByThreadIdRef.current = actionsByThreadId;
  const workspaceStatusByThreadIdRef = useRef(workspaceStatusByThreadId);
  workspaceStatusByThreadIdRef.current = workspaceStatusByThreadId;
  const serverConfirmedRef = useRef(serverConfirmed);
  serverConfirmedRef.current = serverConfirmed;
  const threadsRef = useRef<IncomingThread[]>(threads);
  const hasMoreRef = useRef(hasMore);
  hasMoreRef.current = hasMore;
  const loadingMoreRef = useRef(loadingMore);
  const nextCursorRef = useRef<string | null>(nextCursor);
  nextCursorRef.current = nextCursor;
  const loadedPageCountRef = useRef(1);
  const fetchSeqRef = useRef(0);
  const inFlightOverlayRef = useRef<InFlightLiveOverlay | null>(null);
  const chatEventListenersRef = useRef<Set<(ev: BrainChatStreamEvent) => void>>(new Set());

  const subscribeChatEvents = useCallback(
    (cb: (ev: BrainChatStreamEvent) => void) => {
      chatEventListenersRef.current.add(cb);
      return () => {
        chatEventListenersRef.current.delete(cb);
      };
    },
    [],
  );

  const commitThreads = useCallback((next: IncomingThread[]) => {
    threadsRef.current = next;
    setThreads(next);
  }, []);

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

  const fetchBrainConfig = useCallback(
    async (silent = true) => {
      try {
        const cfg = await brainApi.getConfig();
        setBrainConfig(cfg);
        setPendingOverseeTotal(cfg.pending_oversee_total ?? 0);
      } catch (err) {
        handleBrainError(err, silent);
      }
    },
    [handleBrainError],
  );

  const handleToggleLive = useCallback(
    async (next: boolean) => {
      setTogglingLive(true);
      try {
        const cfg = await brainApi.updateConfig({ live_enabled: next });
        setBrainConfig(cfg);
        setPendingOverseeTotal(cfg.pending_oversee_total ?? 0);
      } catch (err) {
        handleBrainError(err, false);
      } finally {
        setTogglingLive(false);
      }
    },
    [handleBrainError],
  );

  const handleUpdateJevBaseUrl = useCallback(async (nextUrl: string) => {
    const cfg = await brainApi.updateConfig({ jev_base_url: nextUrl });
    setBrainConfig(cfg);
  }, []);

  const evictDeletedThreads = useCallback(
    (deletedIds: string[], redirectTo?: IncomingThread) => {
      const removedSet = new Set(
        deletedIds.filter((id) => Boolean(id) && id !== redirectTo?.id),
      );
      if (removedSet.size === 0) return;

      const overlay = inFlightOverlayRef.current;
      if (overlay) {
        for (const id of removedSet) {
          overlay.removed.add(id);
          overlay.upserted.delete(id);
          overlay.workspaceUpdates.delete(id);
        }
      }

      commitThreads(threadsRef.current.filter((t) => !removedSet.has(t.id)));
      setServerConfirmed((prev) => {
        let changed = false;
        const nextIds = { ...prev.ids };
        for (const id of removedSet) {
          if (id in nextIds) {
            delete nextIds[id];
            changed = true;
          }
        }
        return changed ? { query: prev.query, ids: nextIds } : prev;
      });
      setMessagesByThreadId((prev) => {
        let changed = false;
        const next = { ...prev };
        for (const id of removedSet) {
          if (id in next) {
            delete next[id];
            changed = true;
          }
        }
        return changed ? next : prev;
      });
      setActionsByThreadId((prev) => {
        let changed = false;
        const next = { ...prev };
        for (const id of removedSet) {
          if (id in next) {
            delete next[id];
            changed = true;
          }
        }
        if (changed) {
          actionsByThreadIdRef.current = next;
        }
        return changed ? next : prev;
      });
      setLatestRunByThreadId((prev) => {
        let changed = false;
        const next = { ...prev };
        for (const id of removedSet) {
          if (id in next) {
            delete next[id];
            changed = true;
          }
        }
        return changed ? next : prev;
      });
      setWorkspaceByThreadId((prev) => {
        let changed = false;
        const next = { ...prev };
        for (const id of removedSet) {
          if (id in next) {
            delete next[id];
            changed = true;
          }
        }
        return changed ? next : prev;
      });
      setWorkspaceStatusByThreadId((prev) => {
        let changed = false;
        const next = { ...prev };
        for (const id of removedSet) {
          if (id in next) {
            delete next[id];
            changed = true;
          }
        }
        if (changed) {
          workspaceStatusByThreadIdRef.current = next;
        }
        return changed ? next : prev;
      });

      const curOpen = selectedThreadIdRef.current;
      if (curOpen && removedSet.has(curOpen)) {
        if (redirectTo) {
          selectedThreadIdRef.current = redirectTo.id;
          setSelectedThreadSnapshot(redirectTo);
          onNavigateThreadRef.current(redirectTo.id);
        } else {
          selectedThreadIdRef.current = null;
          setSelectedThreadSnapshot(null);
          onNavigateThreadRef.current(null);
        }
      } else if (selectedSnapshotRef.current && removedSet.has(selectedSnapshotRef.current.id)) {
        setSelectedThreadSnapshot(redirectTo ?? null);
      }
    },
    [commitThreads],
  );

  const upsertThread = useCallback(
    (
      rawIncoming: IncomingThread,
      incomingMsgs?: ThreadMessage[],
      removedThreadIds?: string[],
      insertIntoFeed = true,
    ) => {
      setHasEverHadThreads(true);
      if (removedThreadIds && removedThreadIds.length > 0) {
        evictDeletedThreads(removedThreadIds, rawIncoming);
      }

      const prev = threadsRef.current;
      const idx = prev.findIndex((t) => t.id === rawIncoming.id);
      const existingInList = idx !== -1 ? prev[idx] : undefined;
      const cachedWs =
        workspaceStatusByThreadIdRef.current[rawIncoming.id] !== undefined
          ? workspaceStatusByThreadIdRef.current[rawIncoming.id]
          : existingInList?.workspace_status;

      const incoming: IncomingThread =
        rawIncoming.workspace_status !== undefined
          ? rawIncoming
          : cachedWs !== undefined
            ? { ...rawIncoming, workspace_status: cachedWs }
            : rawIncoming;

      if (rawIncoming.workspace_status !== undefined) {
        workspaceStatusByThreadIdRef.current = {
          ...workspaceStatusByThreadIdRef.current,
          [rawIncoming.id]: rawIncoming.workspace_status,
        };
        setWorkspaceStatusByThreadId(workspaceStatusByThreadIdRef.current);
      }

      if (selectedThreadIdRef.current === incoming.id) {
        setSelectedThreadSnapshot((prevSnap) =>
          prevSnap && prevSnap.id === incoming.id
            ? { ...prevSnap, ...incoming }
            : incoming,
        );
      }

      const overlay = inFlightOverlayRef.current;
      if (overlay && insertIntoFeed) {
        overlay.removed.delete(incoming.id);
        overlay.upserted.set(incoming.id, incoming);
      }

      const filters = activeFiltersRef.current;
      const knownMsgs = incomingMsgs ?? messagesByThreadIdRef.current[incoming.id];
      const confirmed = serverConfirmedRef.current;
      const isConfirmed =
        Boolean(filters.query.trim()) &&
        confirmed.query === filters.query.trim() &&
        Boolean(confirmed.ids[incoming.id]);
      const matches =
        threadMatchesScopeAndKind(incoming, filters) &&
        threadMatchesQuery(incoming, filters.query, knownMsgs, isConfirmed);

      if (!matches) {
        if (idx !== -1) {
          commitThreads(prev.filter((t) => t.id !== incoming.id));
        }
      } else if (idx === -1) {
        const oldestLoaded = prev.length > 0 ? prev[prev.length - 1] : undefined;
        const isOlderThanLoadedWindow =
          hasMoreRef.current &&
          oldestLoaded !== undefined &&
          compareThreadsDesc(incoming, oldestLoaded) > 0;

        if (insertIntoFeed && !isOlderThanLoadedWindow) {
          const nextList = sortThreadsDesc([incoming, ...prev]);
          const maxCap = Math.max(
            MAX_LIVE_THREADS_CEILING,
            PAGE_SIZE * Math.max(1, loadedPageCountRef.current),
          );
          if (!loadingMoreRef.current && nextList.length > maxCap) {
            const trimmed = nextList.slice(0, maxCap);
            const tailCursor = resolveThreadCursor(trimmed[trimmed.length - 1]);
            if (tailCursor) {
              commitThreads(trimmed);
              hasMoreRef.current = true;
              nextCursorRef.current = tailCursor;
              setHasMore(true);
              setNextCursor(tailCursor);
            } else {
              commitThreads(nextList);
            }
          } else {
            commitThreads(nextList);
          }
        }
      } else {
        const next = [...prev];
        next[idx] = { ...prev[idx], ...incoming };
        commitThreads(sortThreadsDesc(next));
      }

      if (incomingMsgs && incomingMsgs.length > 0) {
        setMessagesByThreadId((prevMsgs) =>
          putBoundedTranscript(prevMsgs, incoming.id, incomingMsgs, selectedThreadIdRef.current),
        );
      }
    },
    [commitThreads, evictDeletedThreads],
  );

  const applyWorkspaceLiveStatusUpdate = useCallback(
    (
      threadId: string,
      wsStatus: BrainWorkspaceLiveStatus | null,
      serverActiveTotal?: number,
      explicitWorkspace?: ThreadWorkspace | null,
    ) => {
      if (!threadId) return;

      const prevCached = workspaceStatusByThreadIdRef.current[threadId];
      const existingIdx = threadsRef.current.findIndex((t) => t.id === threadId);
      const existingThread =
        existingIdx !== -1
          ? threadsRef.current[existingIdx]
          : selectedSnapshotRef.current?.id === threadId
            ? selectedSnapshotRef.current
            : undefined;
      const wasActive =
        prevCached !== undefined
          ? Boolean(prevCached?.is_active)
          : existingThread
            ? isThreadWorkspaceActive(existingThread)
            : false;
      const isNowActive = Boolean(wsStatus?.is_active);

      workspaceStatusByThreadIdRef.current = {
        ...workspaceStatusByThreadIdRef.current,
        [threadId]: wsStatus,
      };
      setWorkspaceStatusByThreadId(workspaceStatusByThreadIdRef.current);

      const isCleared = !wsStatus || wsStatus.phase === 'inactive';

      if (isCleared) {
        setWorkspaceByThreadId((prev) => ({
          ...prev,
          [threadId]: null,
        }));
      } else if (explicitWorkspace) {
        setWorkspaceByThreadId((prev) => ({
          ...prev,
          [threadId]: {
            ...(prev[threadId] ?? {}),
            ...explicitWorkspace,
            thread_id: explicitWorkspace.thread_id || threadId,
            project_id:
              explicitWorkspace.project_id ??
              wsStatus?.project_id ??
              prev[threadId]?.project_id,
            project_slug:
              explicitWorkspace.project_slug ||
              wsStatus?.project_slug ||
              prev[threadId]?.project_slug ||
              '',
            environment_id:
              explicitWorkspace.environment_id ||
              wsStatus?.environment_id ||
              prev[threadId]?.environment_id ||
              '',
            last_run_id:
              explicitWorkspace.last_run_id ??
              wsStatus?.run_id ??
              prev[threadId]?.last_run_id,
          },
        }));
      } else if (
        wsStatus &&
        (wsStatus.environment_id || wsStatus.run_id || wsStatus.is_active)
      ) {
        setWorkspaceByThreadId((prev) => ({
          ...prev,
          [threadId]: {
            ...(prev[threadId] ?? {}),
            thread_id: threadId,
            project_id: wsStatus.project_id ?? prev[threadId]?.project_id,
            project_slug: wsStatus.project_slug || prev[threadId]?.project_slug || '',
            environment_id:
              wsStatus.environment_id || prev[threadId]?.environment_id || '',
            last_run_id: wsStatus.run_id ?? prev[threadId]?.last_run_id,
            updated_at: wsStatus.updated_at ?? prev[threadId]?.updated_at,
          },
        }));
      }

      const resolvedEnvId =
        wsStatus?.environment_id || explicitWorkspace?.environment_id || '';
      const resolvedProjSlug =
        wsStatus?.project_slug || explicitWorkspace?.project_slug || '';
      const resolvedRunId =
        wsStatus?.run_id || explicitWorkspace?.last_run_id || '';

      const overlay = inFlightOverlayRef.current;
      if (overlay) {
        overlay.workspaceUpdates.set(threadId, wsStatus);
        const upsertedTh = overlay.upserted.get(threadId);
        if (upsertedTh) {
          overlay.upserted.set(threadId, {
            ...upsertedTh,
            workspace_status: wsStatus,
            linked_environment_id: isCleared
              ? ''
              : resolvedEnvId || upsertedTh.linked_environment_id,
            linked_project_slug: isCleared
              ? ''
              : resolvedProjSlug || upsertedTh.linked_project_slug,
            linked_run_id: isCleared
              ? ''
              : resolvedRunId || upsertedTh.linked_run_id,
          });
        }
      }

      if (
        selectedThreadIdRef.current === threadId ||
        selectedSnapshotRef.current?.id === threadId
      ) {
        setSelectedThreadSnapshot((prevSnap) => {
          if (!prevSnap || prevSnap.id !== threadId) return prevSnap;
          return {
            ...prevSnap,
            workspace_status: wsStatus,
            linked_environment_id: isCleared
              ? ''
              : resolvedEnvId || prevSnap.linked_environment_id,
            linked_project_slug: isCleared
              ? ''
              : resolvedProjSlug || prevSnap.linked_project_slug,
            linked_run_id: isCleared
              ? ''
              : resolvedRunId || prevSnap.linked_run_id,
          };
        });
      }

      if (existingIdx !== -1) {
        const cur = threadsRef.current[existingIdx];
        const nextBrainStatus =
          (cur.pending_oversee_count ?? 0) > 0
            ? 'pending_oversee'
            : (cur.failed_action_count ?? 0) > 0
              ? 'failed'
              : isNowActive
                ? 'active_workspace'
                : cur.brain_status === 'active_workspace'
                  ? ''
                  : cur.brain_status;
        const updatedThread: IncomingThread = {
          ...cur,
          brain_status: nextBrainStatus,
          workspace_status: wsStatus,
          linked_environment_id: isCleared
            ? ''
            : resolvedEnvId || cur.linked_environment_id,
          linked_project_slug: isCleared
            ? ''
            : resolvedProjSlug || cur.linked_project_slug,
          linked_run_id: isCleared
            ? ''
            : resolvedRunId || cur.linked_run_id,
        };
        const filters = activeFiltersRef.current;
        const knownMsgs = messagesByThreadIdRef.current[threadId];
        const confirmed = serverConfirmedRef.current;
        const isConfirmed =
          Boolean(filters.query.trim()) &&
          confirmed.query === filters.query.trim() &&
          Boolean(confirmed.ids[threadId]);
        const matches =
          threadMatchesScopeAndKind(updatedThread, filters) &&
          threadMatchesQuery(updatedThread, filters.query, knownMsgs, isConfirmed);

        if (!matches) {
          commitThreads(threadsRef.current.filter((t) => t.id !== threadId));
        } else {
          const next = [...threadsRef.current];
          next[existingIdx] = updatedThread;
          commitThreads(next);
        }
      } else if (
        isNowActive &&
        activeFiltersRef.current.triageFilter === 'active'
      ) {
        void brainApi
          .getThread(threadId)
          .then((detail) => {
            const hydrated: IncomingThread = {
              ...detail.thread,
              workspace_status:
                detail.workspace_status ??
                detail.thread.workspace_status ??
                wsStatus,
            };
            upsertThread(hydrated, detail.messages || [], detail.removed_thread_ids, true);
          })
          .catch(() => {});
      }

      if (typeof serverActiveTotal === 'number') {
        setActiveWorkspacesTotal(serverActiveTotal);
      } else if (wasActive !== isNowActive) {
        setActiveWorkspacesTotal((prev) =>
          Math.max(0, prev + (isNowActive ? 1 : -1)),
        );
      }
    },
    [commitThreads, upsertThread],
  );

  const upsertActionForThread = useCallback(
    (threadId: string, incomingAct: ActionItem) => {
      if (!threadId || !incomingAct.id) return;
      const current = actionsByThreadIdRef.current[threadId] || [];
      const exists = current.some((a) => a.id === incomingAct.id);
      const nextList = exists
        ? current.map((a) => (a.id === incomingAct.id ? incomingAct : a))
        : [...current, incomingAct];

      actionsByThreadIdRef.current = {
        ...actionsByThreadIdRef.current,
        [threadId]: nextList,
      };
      setActionsByThreadId(actionsByThreadIdRef.current);

      const pendingCnt = nextList.filter((a) => a.status === 'pending_oversee').length;
      const failedCnt = nextList.filter((a) => a.status === 'failed').length;
      const cachedWs = workspaceStatusByThreadIdRef.current[threadId];

      const computeUpdatedThread = (base: IncomingThread): IncomingThread => {
        const wsActive =
          cachedWs !== undefined
            ? Boolean(cachedWs?.is_active)
            : isThreadWorkspaceActive(base) || Boolean(base.linked_environment_id);
        const nextStatus =
          pendingCnt > 0
            ? 'pending_oversee'
            : failedCnt > 0
              ? 'failed'
              : wsActive
                ? 'active_workspace'
                : base.brain_status === 'pending_oversee' ||
                    base.brain_status === 'failed'
                  ? ''
                  : base.brain_status;
        return {
          ...base,
          pending_oversee_count: pendingCnt,
          failed_action_count: failedCnt,
          brain_status: nextStatus,
        };
      };

      const existingThread = threadsRef.current.find((t) => t.id === threadId);
      if (existingThread) {
        const updatedThread = computeUpdatedThread(existingThread);
        const nextThreads = threadsRef.current.map((t) =>
          t.id === threadId ? updatedThread : t,
        );
        commitThreads(
          activeFiltersRef.current.triageFilter === 'oversee' ||
            activeFiltersRef.current.kindFilter === 'oversee'
            ? nextThreads.filter((t) =>
                threadMatchesScopeAndKind(t, activeFiltersRef.current),
              )
            : nextThreads,
        );
        if (
          selectedThreadIdRef.current === threadId ||
          selectedSnapshotRef.current?.id === threadId
        ) {
          selectedSnapshotRef.current = updatedThread;
          setSelectedThreadSnapshot(updatedThread);
        }
      } else if (
        selectedSnapshotRef.current &&
        selectedSnapshotRef.current.id === threadId
      ) {
        const updatedSnap = computeUpdatedThread(selectedSnapshotRef.current);
        selectedSnapshotRef.current = updatedSnap;
        setSelectedThreadSnapshot(updatedSnap);
      }
    },
    [commitThreads],
  );

  const pruneThreadCachesForScope = useCallback((cleanScope: string) => {
    if (!cleanScope) {
      setMessagesByThreadId({});
      actionsByThreadIdRef.current = {};
      setActionsByThreadId({});
      setLatestRunByThreadId({});
      setWorkspaceByThreadId({});
      workspaceStatusByThreadIdRef.current = {};
      setWorkspaceStatusByThreadId({});
      return;
    }

    const clearedIds = new Set<string>();
    for (const t of threadsRef.current) {
      if (threadMatchesClearOrReadScope(t, cleanScope)) clearedIds.add(t.id);
    }
    if (
      selectedSnapshotRef.current &&
      threadMatchesClearOrReadScope(selectedSnapshotRef.current, cleanScope)
    ) {
      clearedIds.add(selectedSnapshotRef.current.id);
    }
    if (clearedIds.size === 0) return;

    const dropKeys = <T,>(rec: Record<string, T>): Record<string, T> => {
      let changed = false;
      const next = { ...rec };
      for (const id of clearedIds) {
        if (id in next) {
          delete next[id];
          changed = true;
        }
      }
      return changed ? next : rec;
    };

    setMessagesByThreadId(dropKeys);
    setActionsByThreadId((prev) => {
      const next = dropKeys(prev);
      actionsByThreadIdRef.current = next;
      return next;
    });
    setLatestRunByThreadId(dropKeys);
    setWorkspaceByThreadId(dropKeys);
    setWorkspaceStatusByThreadId((prev) => {
      const next = dropKeys(prev);
      workspaceStatusByThreadIdRef.current = next;
      return next;
    });
  }, []);

  const applyScopedMarkAllRead = useCallback(
    (scopeProfile?: string) => {
      const cleanScope = scopeProfile && scopeProfile !== 'all' ? scopeProfile : '';
      const overlay = inFlightOverlayRef.current;
      if (overlay) {
        overlay.markAllReadScopes.add(cleanScope);
        for (const [id, th] of overlay.upserted.entries()) {
          if (threadMatchesClearOrReadScope(th, cleanScope)) {
            overlay.upserted.set(id, { ...th, unread_count: 0 });
          }
        }
      }

      setSelectedThreadSnapshot((prev) => {
        if (!prev) return prev;
        if (!threadMatchesClearOrReadScope(prev, cleanScope)) return prev;
        return { ...prev, unread_count: 0 };
      });
      const updated = threadsRef.current.map((t) => {
        if (!threadMatchesClearOrReadScope(t, cleanScope)) return t;
        return t.unread_count === 0 ? t : { ...t, unread_count: 0 };
      });
      commitThreads(
        activeFiltersRef.current.triageFilter === 'unread' ||
          activeFiltersRef.current.kindFilter === 'unread'
          ? updated.filter((t) => t.unread_count > 0)
          : updated,
      );
    },
    [commitThreads],
  );

  const fetchStatus = useCallback(
    async (silent = true, forceRefresh = false) => {
      try {
        const st = await brainApi.getSlackStatus(forceRefresh);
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

  const fetchGitHubStatus = useCallback(
    async (silent = true, forceRefresh = false) => {
      try {
        const gh = await brainApi.getGitHubStatus(forceRefresh);
        setGithubStatus(gh);
        if (typeof gh.unread_total === 'number') {
          setUnreadTotal(gh.unread_total);
          if (gh.unread_total > 0) {
            setHasEverHadThreads(true);
          }
        }
      } catch (err) {
        handleBrainError(err, silent);
      }
    },
    [handleBrainError],
  );

  const fetchThreads = useCallback(
    async (opts?: { silent?: boolean; preservePages?: boolean }) => {
      const silent = opts?.silent ?? true;
      const targetPages = opts?.preservePages
        ? Math.max(1, loadedPageCountRef.current)
        : 1;
      const seq = ++fetchSeqRef.current;
      const filters = activeFiltersRef.current;
      const overlay: InFlightLiveOverlay = {
        seq,
        upserted: new Map(),
        workspaceUpdates: new Map(),
        removed: new Set(),
        markAllReadScopes: new Set(),
      };
      inFlightOverlayRef.current = overlay;
      setLoadingThreads(true);

      try {
        const accumulated: IncomingThread[] = [];
        let cursor: string | null = null;
        let more = false;
        let pagesFetched = 0;
        let latestUnreadTotal = 0;
        let latestPendingTotal: number | undefined;
        let latestActiveTotal: number | undefined;

        for (let pageIdx = 0; pageIdx < targetPages; pageIdx++) {
          const res = await brainApi.listThreads(
            buildServerQueryParams(filters, PAGE_SIZE, cursor),
          );
          if (seq !== fetchSeqRef.current) return;

          const rows = Array.isArray(res.threads) ? res.threads : [];
          accumulated.push(...rows);
          pagesFetched += 1;
          latestUnreadTotal = res.unread_total ?? 0;
          if (typeof res.pending_oversee_total === 'number') {
            latestPendingTotal = res.pending_oversee_total;
          }
          if (typeof res.active_workspaces_total === 'number') {
            latestActiveTotal = res.active_workspaces_total;
          }
          more = Boolean(res.has_more) && Boolean(res.next_cursor);
          cursor = more ? res.next_cursor ?? null : null;
          if (!more) {
            break;
          }
        }

        if (seq !== fetchSeqRef.current) return;

        const confirmedMap: Record<string, boolean> = {};
        for (const srvRow of accumulated) {
          if (!overlay.removed.has(srvRow.id)) {
            confirmedMap[srvRow.id] = true;
          }
        }

        let merged = accumulated.filter((t) => !overlay.removed.has(t.id));
        if (overlay.markAllReadScopes.size > 0) {
          const scopes = Array.from(overlay.markAllReadScopes);
          merged = merged.map((t) => {
            if (scopes.some((sc) => threadMatchesClearOrReadScope(t, sc))) {
              return t.unread_count === 0 ? t : { ...t, unread_count: 0 };
            }
            return t;
          });
        }
        if (overlay.workspaceUpdates.size > 0) {
          merged = merged.map((t) =>
            overlay.workspaceUpdates.has(t.id)
              ? { ...t, workspace_status: overlay.workspaceUpdates.get(t.id) ?? null }
              : t,
          );
        }
        for (const liveThread of overlay.upserted.values()) {
          const knownMsgs = messagesByThreadIdRef.current[liveThread.id];
          if (
            threadMatchesQuery(
              liveThread,
              filters.query,
              knownMsgs,
              Boolean(confirmedMap[liveThread.id]),
            )
          ) {
            merged.push(liveThread);
          }
        }
        merged = deduplicateAndSortThreads(merged).filter((t) =>
          threadMatchesScopeAndKind(t, filters),
        );

        const nextWsMap = { ...workspaceStatusByThreadIdRef.current };
        let wsMapChanged = false;
        for (const row of merged) {
          if (row.workspace_status !== undefined && nextWsMap[row.id] !== row.workspace_status) {
            nextWsMap[row.id] = row.workspace_status;
            wsMapChanged = true;
          }
        }
        if (wsMapChanged) {
          workspaceStatusByThreadIdRef.current = nextWsMap;
          setWorkspaceStatusByThreadId(nextWsMap);
        }

        const maxCap = Math.max(
          MAX_LIVE_THREADS_CEILING,
          PAGE_SIZE * Math.max(1, pagesFetched),
        );
        if (merged.length > maxCap) {
          const trimmed = merged.slice(0, maxCap);
          const tailCursor = resolveThreadCursor(trimmed[trimmed.length - 1]);
          if (tailCursor) {
            merged = trimmed;
            more = true;
            cursor = tailCursor;
          }
        }

        loadedPageCountRef.current = Math.max(1, pagesFetched);
        setServerConfirmed({ query: filters.query.trim(), ids: confirmedMap });
        commitThreads(merged);
        hasMoreRef.current = more;
        nextCursorRef.current = cursor;
        setHasMore(more);
        setNextCursor(cursor);
        setUnreadTotal(latestUnreadTotal);
        if (latestPendingTotal !== undefined) {
          setPendingOverseeTotal(latestPendingTotal);
        }
        if (latestActiveTotal !== undefined) {
          setActiveWorkspacesTotal(latestActiveTotal);
        }
        if (merged.length > 0 || latestUnreadTotal > 0) {
          setHasEverHadThreads(true);
        }
      } catch (err) {
        if (seq === fetchSeqRef.current) {
          setServerConfirmed((prev) =>
            prev.query === filters.query.trim() ? prev : { query: '', ids: {} },
          );
          handleBrainError(err, silent);
        }
      } finally {
        if (inFlightOverlayRef.current?.seq === seq) {
          inFlightOverlayRef.current = null;
        }
        if (seq === fetchSeqRef.current) {
          setLoadingThreads(false);
        }
      }
    },
    [commitThreads, handleBrainError],
  );

  const loadMoreThreads = useCallback(async () => {
    const cursor = nextCursorRef.current;
    if (loadingMoreRef.current || !hasMoreRef.current || !cursor) return;
    const seq = fetchSeqRef.current;
    const filters = activeFiltersRef.current;
    loadingMoreRef.current = true;
    setLoadingMore(true);
    try {
      const res = await brainApi.listThreads(
        buildServerQueryParams(filters, PAGE_SIZE, cursor),
      );
      if (seq !== fetchSeqRef.current) return;
      const page = Array.isArray(res.threads) ? res.threads : [];
      const more = Boolean(res.has_more) && Boolean(res.next_cursor);
      loadedPageCountRef.current += 1;
      if (page.length > 0) {
        const confirmedQuery = filters.query.trim();
        setServerConfirmed((prev) => {
          const baseIds = prev.query === confirmedQuery ? prev.ids : {};
          const nextIds = { ...baseIds };
          for (const row of page) {
            nextIds[row.id] = true;
          }
          return { query: confirmedQuery, ids: nextIds };
        });
        const nextWsMap = { ...workspaceStatusByThreadIdRef.current };
        let wsMapChanged = false;
        for (const row of page) {
          if (row.workspace_status !== undefined && nextWsMap[row.id] !== row.workspace_status) {
            nextWsMap[row.id] = row.workspace_status;
            wsMapChanged = true;
          }
        }
        if (wsMapChanged) {
          workspaceStatusByThreadIdRef.current = nextWsMap;
          setWorkspaceStatusByThreadId(nextWsMap);
        }
      }
      commitThreads(
        deduplicateAndSortThreads([...threadsRef.current, ...page]).filter((t) =>
          threadMatchesScopeAndKind(t, filters),
        ),
      );
      const resolvedNextCursor = more ? res.next_cursor ?? null : null;
      hasMoreRef.current = more;
      nextCursorRef.current = resolvedNextCursor;
      setHasMore(more);
      setNextCursor(resolvedNextCursor);
      setUnreadTotal(res.unread_total ?? 0);
      if (typeof res.pending_oversee_total === 'number') {
        setPendingOverseeTotal(res.pending_oversee_total);
      }
      if (typeof res.active_workspaces_total === 'number') {
        setActiveWorkspacesTotal(res.active_workspaces_total);
      }
      if (page.length > 0) {
        setHasEverHadThreads(true);
      }
    } catch (err) {
      if (seq === fetchSeqRef.current) {
        handleBrainError(err, false);
      }
    } finally {
      loadingMoreRef.current = false;
      setLoadingMore(false);
    }
  }, [commitThreads, handleBrainError]);

  const pickNextAdjacentVisibleThread = useCallback(
    (removedIds: string[]): IncomingThread | undefined => {
      const openId = selectedThreadIdRef.current;
      if (!openId || !removedIds.includes(openId)) return undefined;
      const removedSet = new Set(removedIds);
      const rawQ = searchQueryRef.current.trim();
      const confirmed = serverConfirmedRef.current;
      const visibleList = rawQ
        ? threadsRef.current.filter((t) =>
            threadMatchesQuery(
              t,
              rawQ,
              messagesByThreadIdRef.current[t.id],
              confirmed.query === rawQ && Boolean(confirmed.ids[t.id]),
            ),
          )
        : threadsRef.current;
      const idx = visibleList.findIndex((t) => t.id === openId);
      if (idx >= 0) {
        for (let i = idx + 1; i < visibleList.length; i++) {
          if (!removedSet.has(visibleList[i].id)) return visibleList[i];
        }
        for (let i = idx - 1; i >= 0; i--) {
          if (!removedSet.has(visibleList[i].id)) return visibleList[i];
        }
      }
      return visibleList.find((t) => !removedSet.has(t.id));
    },
    [],
  );

  const handleDeleteThread = useCallback(
    async (threadId: string) => {
      if (!threadId) return;
      const targetThread = threadsRef.current.find((t) => t.id === threadId);
      const nextAdjacent = pickNextAdjacentVisibleThread([threadId]);
      evictDeletedThreads([threadId], nextAdjacent);

      if (targetThread) {
        if (targetThread.unread_count > 0) {
          setUnreadTotal((prev) =>
            Math.max(0, prev - targetThread.unread_count),
          );
        }
        const pendingCnt = targetThread.pending_oversee_count ?? 0;
        if (pendingCnt > 0) {
          setPendingOverseeTotal((prev) => Math.max(0, prev - pendingCnt));
        }
        if (isThreadWorkspaceActive(targetThread)) {
          setActiveWorkspacesTotal((prev) => Math.max(0, prev - 1));
        }
      }

      try {
        const res = await brainApi.deleteThread(threadId);
        if (typeof res.unread_total === 'number') {
          setUnreadTotal(res.unread_total);
        }
        if (typeof res.pending_oversee_total === 'number') {
          setPendingOverseeTotal(res.pending_oversee_total);
        }
        if (typeof res.active_workspaces_total === 'number') {
          setActiveWorkspacesTotal(res.active_workspaces_total);
        }
      } catch (err) {
        if (err instanceof APIError && err.status === 404) {
          return;
        }
        handleBrainError(err, false);
        void fetchThreadsRef.current({ silent: true, preservePages: true });
        void fetchBrainConfigRef.current(true);
      }
    },
    [evictDeletedThreads, handleBrainError, pickNextAdjacentVisibleThread],
  );

  const handleSlackStatusUpdated = useCallback((next: SlackStatusResponse) => {
    setSlackStatus(next);
    setUnreadTotal(next.unread_total ?? 0);
  }, []);

  const handleGitHubStatusUpdated = useCallback((next: GitHubStatusResponse) => {
    setGithubStatus(next);
    if (typeof next.unread_total === 'number') {
      setUnreadTotal(next.unread_total);
    }
  }, []);

  const fetchThreadsRef = useRef(fetchThreads);
  fetchThreadsRef.current = fetchThreads;
  const fetchStatusRef = useRef(fetchStatus);
  fetchStatusRef.current = fetchStatus;
  const fetchGitHubStatusRef = useRef(fetchGitHubStatus);
  fetchGitHubStatusRef.current = fetchGitHubStatus;
  const fetchBrainConfigRef = useRef(fetchBrainConfig);
  fetchBrainConfigRef.current = fetchBrainConfig;

  const applyThreadDetailResponse = useCallback(
    (detail: ThreadDetailResponse) => {
      const resolvedWsStatus =
        detail.workspace_status !== undefined
          ? detail.workspace_status
          : detail.thread.workspace_status;
      const threadWithWs: IncomingThread =
        resolvedWsStatus !== undefined
          ? { ...detail.thread, workspace_status: resolvedWsStatus }
          : detail.thread;
      upsertThread(threadWithWs, detail.messages || [], detail.removed_thread_ids, false);
      if (resolvedWsStatus !== undefined) {
        workspaceStatusByThreadIdRef.current = {
          ...workspaceStatusByThreadIdRef.current,
          [detail.thread.id]: resolvedWsStatus,
        };
        setWorkspaceStatusByThreadId(workspaceStatusByThreadIdRef.current);
      }
      if (detail.latest_run !== undefined) {
        setLatestRunByThreadId((prev) => ({
          ...prev,
          [detail.thread.id]: detail.latest_run ?? null,
        }));
      }
      if (detail.actions !== undefined) {
        actionsByThreadIdRef.current = {
          ...actionsByThreadIdRef.current,
          [detail.thread.id]: detail.actions ?? [],
        };
        setActionsByThreadId(actionsByThreadIdRef.current);
      }
      if (detail.workspace !== undefined) {
        setWorkspaceByThreadId((prev) => ({
          ...prev,
          [detail.thread.id]: detail.workspace ?? null,
        }));
      }
    },
    [upsertThread],
  );

  useEffect(() => {
    if (authRequired) return;
    loadedPageCountRef.current = 1;
    hasMoreRef.current = false;
    nextCursorRef.current = null;
    setHasMore(false);
    setNextCursor(null);
    void fetchThreads({ silent: true, preservePages: false });
  }, [authRequired, activeServerFilters, fetchThreads]);

  // Live `/ws/v1/brain/events` subscription
  useEffect(() => {
    if (authRequired) return;
    void fetchStatus(true);
    void fetchGitHubStatus(true);
    void fetchBrainConfig(true);

    let disposed = false;
    let ws: WebSocket | null = null;
    let reconnectTimer: number | null = null;
    let hasSubscribedOnce = false;

    const resyncAfterSubscribe = (isReconnect: boolean) => {
      if (disposed) return;
      if (isReconnect) {
        setMessagesByThreadId({});
        void fetchStatusRef.current(true);
        void fetchGitHubStatusRef.current(true);
        void fetchBrainConfigRef.current(true);
      }
      void fetchThreadsRef.current({
        silent: true,
        preservePages: isReconnect,
      });

      const openId = selectedThreadIdRef.current;
      if (openId) {
        void brainApi
          .getThread(openId)
          .then((detail) => {
            if (!disposed) {
              applyThreadDetailResponse(detail);
            }
          })
          .catch((err) => {
            if (!disposed && err instanceof APIError && err.status === 404) {
              evictDeletedThreads([openId]);
            }
          });
      }
    };

    const connectWS = () => {
      if (disposed) return;
      try {
        ws = new WebSocket(buildBrainEventsWsUrl());
      } catch {
        reconnectTimer = window.setTimeout(connectWS, 3000);
        return;
      }

      let syncedThisSocket = false;

      ws.onmessage = (ev) => {
        if (disposed) return;
        try {
          const env = JSON.parse(String(ev.data)) as BrainStreamEnvelope;
          if (env.kind === 'chat_event' && env.chat_event) {
            for (const listener of chatEventListenersRef.current) {
              try {
                listener(env.chat_event);
              } catch {
                // Isolate listener errors
              }
            }
            return;
          }
          if (typeof env.unread_total === 'number') {
            setUnreadTotal(env.unread_total);
            if (env.unread_total > 0) {
              setHasEverHadThreads(true);
            }
          }
          if (typeof env.pending_oversee_total === 'number') {
            setPendingOverseeTotal(env.pending_oversee_total);
          }
          if (typeof env.active_workspaces_total === 'number') {
            setActiveWorkspacesTotal(env.active_workspaces_total);
          }

          if (
            env.kind !== 'thread_upsert' &&
            env.kind !== 'thread_updated' &&
            env.removed_thread_ids &&
            env.removed_thread_ids.length > 0
          ) {
            const nextAdj = pickNextAdjacentVisibleThread(env.removed_thread_ids);
            evictDeletedThreads(env.removed_thread_ids, nextAdj);
          }

          if (env.kind === 'subscribed') {
            if (!syncedThisSocket) {
              syncedThisSocket = true;
              const isReconnect = hasSubscribedOnce;
              hasSubscribedOnce = true;
              resyncAfterSubscribe(isReconnect);
            }
            return;
          }

          if (env.kind === 'thread_deleted') {
            return;
          }

          if (env.kind === 'slack_status' && env.status) {
            setSlackStatus(env.status);
            if (!syncedThisSocket) {
              syncedThisSocket = true;
              const isReconnect = hasSubscribedOnce;
              hasSubscribedOnce = true;
              resyncAfterSubscribe(isReconnect);
            }
          } else if (env.kind === 'github_status' && env.github_status) {
            setGithubStatus(env.github_status);
            if (!syncedThisSocket) {
              syncedThisSocket = true;
              const isReconnect = hasSubscribedOnce;
              hasSubscribedOnce = true;
              resyncAfterSubscribe(isReconnect);
            }
          } else if (
            (env.kind === 'thread_upsert' || env.kind === 'thread_updated') &&
            env.thread
          ) {
            const th = env.thread;
            upsertThread(th, env.messages, env.removed_thread_ids, true);
            if (
              activeSectionRef.current === 'brain' &&
              selectedThreadIdRef.current === th.id &&
              th.unread_count > 0
            ) {
              void brainApi.markThreadRead(th.id).then((res) => {
                upsertThread(res.thread, undefined, undefined, true);
                setUnreadTotal(res.unread_total);
              });
            }
          } else if (env.kind === 'threads_read') {
            if (env.thread) {
              upsertThread(env.thread, undefined, undefined, true);
            } else {
              applyScopedMarkAllRead(env.profile);
            }
          } else if (env.kind === 'threads_cleared') {
            const clearedScope = env.profile && env.profile !== 'all' ? env.profile : '';
            const curSnap = selectedSnapshotRef.current;
            if (!clearedScope || (curSnap && threadMatchesClearOrReadScope(curSnap, clearedScope))) {
              setSelectedThreadSnapshot(null);
              if (selectedThreadIdRef.current) {
                onNavigateThreadRef.current(null);
              }
            }
            pruneThreadCachesForScope(clearedScope);
            if (typeof env.pending_oversee_total !== 'number') {
              if (!clearedScope) {
                setPendingOverseeTotal(0);
              }
              void fetchBrainConfigRef.current(true);
            }
            void fetchThreadsRef.current({ silent: true, preservePages: false });
          } else if (env.kind === 'flow_run' && env.flow_run) {
            const run = env.flow_run;
            if (run.thread_id && run.mode !== 'dry_run') {
              setLatestRunByThreadId((prev) => ({
                ...prev,
                [run.thread_id]: run,
              }));
              if (selectedThreadIdRef.current === run.thread_id) {
                void brainApi
                  .getThread(run.thread_id)
                  .then((detail) => {
                    if (!disposed) applyThreadDetailResponse(detail);
                  })
                  .catch(() => {});
              }
            }
          } else if (env.kind === 'action_item_upsert' && env.action_item) {
            const act = normalizeActionItem(env.action_item);
            upsertActionForThread(act.thread_id, act);
          } else if (env.kind === 'workspace_updated') {
            const targetThreadId =
              env.thread_id || env.workspace_status?.thread_id || env.thread?.id;
            if (env.thread) {
              const mergedThread: IncomingThread =
                env.workspace_status !== undefined
                  ? { ...env.thread, workspace_status: env.workspace_status }
                  : env.thread;
              upsertThread(mergedThread, env.messages, env.removed_thread_ids, true);
            }
            if (targetThreadId) {
              applyWorkspaceLiveStatusUpdate(
                targetThreadId,
                env.workspace_status ?? env.thread?.workspace_status ?? null,
                env.active_workspaces_total,
                env.workspace,
              );
            }
          } else if (env.kind === 'brain_config' && env.brain_config) {
            setBrainConfig(env.brain_config);
            if (typeof env.brain_config.pending_oversee_total === 'number') {
              setPendingOverseeTotal(env.brain_config.pending_oversee_total);
            }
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
  }, [
    authRequired,
    fetchStatus,
    fetchGitHubStatus,
    fetchBrainConfig,
    upsertThread,
    upsertActionForThread,
    applyWorkspaceLiveStatusUpdate,
    applyThreadDetailResponse,
    applyScopedMarkAllRead,
    evictDeletedThreads,
    pickNextAdjacentVisibleThread,
    pruneThreadCachesForScope,
  ]);

  // Report unread count, pending oversee count & live WS state to AppShell rail
  useEffect(() => {
    callbacksRef.current.onUnreadCountChange(unreadTotal);
  }, [unreadTotal]);

  useEffect(() => {
    callbacksRef.current.onPendingOverseeCountChange?.(pendingOverseeTotal);
  }, [pendingOverseeTotal]);

  const anyLiveConnected = useMemo(
    () =>
      Boolean(
        slackStatus?.workspaces.some(
          (w) => w.enabled && w.runtime.state === 'connected',
        ) ||
          githubStatus?.accounts.some(
            (a) =>
              a.enabled &&
              (a.runtime.state === 'connected' || a.runtime.state === 'polling'),
          ),
      ),
    [slackStatus, githubStatus],
  );

  useEffect(() => {
    callbacksRef.current.onLiveConnectedChange(anyLiveConnected);
  }, [anyLiveConnected]);

  const followedWorkspacesCount = useMemo(
    () => slackStatus?.workspaces.filter((w) => w.enabled).length ?? 0,
    [slackStatus],
  );

  const enabledGitHubCount = useMemo(
    () => githubStatus?.accounts.filter((a) => a.enabled).length ?? 0,
    [githubStatus],
  );

  const activeSourcesCount = followedWorkspacesCount + enabledGitHubCount;

  // Inject unified Settings -> Thread Sources tab into HubSettingsView
  useEffect(() => {
    callbacksRef.current.onSettingsTabsChange([
      {
        id: 'sources',
        label: 'Thread Sources',
        icon: <Radio className="h-3.5 w-3.5" />,
        count: activeSourcesCount || undefined,
        onRefresh: () => {
          void fetchStatusRef.current(false, true);
          void fetchGitHubStatusRef.current(false, true);
        },
        render: () => (
          <ThreadSourcesTab
            slackStatus={slackStatus}
            githubStatus={githubStatus}
            onSlackStatusUpdated={handleSlackStatusUpdated}
            onGitHubStatusUpdated={handleGitHubStatusUpdated}
            onOpenBrainInbox={() => onNavigateBrainInboxRef.current()}
            onOpenCredentialsSettings={
              onNavigateCredentialsSettingsRef.current
                ? () => onNavigateCredentialsSettingsRef.current?.()
                : undefined
            }
          />
        ),
      },
    ]);
  }, [
    slackStatus,
    githubStatus,
    activeSourcesCount,
    handleSlackStatusUpdated,
    handleGitHubStatusUpdated,
  ]);

  const handleLoadMore = useCallback(() => {
    void loadMoreThreads();
  }, [loadMoreThreads]);

  const handleThreadHydrated = useCallback(
    (thread: IncomingThread, messages: ThreadMessage[], removedIds?: string[]) => {
      upsertThread(thread, messages, removedIds, true);
    },
    [upsertThread],
  );

  const handleThreadMissing = useCallback(
    (missingId: string) => {
      evictDeletedThreads([missingId]);
    },
    [evictDeletedThreads],
  );

  const handleThreadMarkedRead = useCallback(
    (thread: IncomingThread, nextUnread: number) => {
      upsertThread(thread, undefined, undefined, false);
      setUnreadTotal(nextUnread);
    },
    [upsertThread],
  );

  const handleAllMarkedRead = useCallback(
    (scopeProfile: string | undefined, nextUnread: number) => {
      applyScopedMarkAllRead(scopeProfile);
      setUnreadTotal(nextUnread);
    },
    [applyScopedMarkAllRead],
  );

  const handleThreadsCleared = useCallback(
    (
      scopeProfile: string | undefined,
      nextUnread: number,
      nextPendingTotal?: number,
    ) => {
      const cleanScope = scopeProfile && scopeProfile !== 'all' ? scopeProfile : '';
      if (
        !cleanScope ||
        (selectedSnapshotRef.current &&
          threadMatchesClearOrReadScope(selectedSnapshotRef.current, cleanScope))
      ) {
        setSelectedThreadSnapshot(null);
        onNavigateThreadRef.current(null);
      }
      pruneThreadCachesForScope(cleanScope);
      setUnreadTotal(nextUnread);
      if (typeof nextPendingTotal === 'number') {
        setPendingOverseeTotal(nextPendingTotal);
      } else {
        if (!cleanScope) {
          setPendingOverseeTotal(0);
        }
        void fetchBrainConfigRef.current(true);
      }
      loadedPageCountRef.current = 1;
      hasMoreRef.current = false;
      nextCursorRef.current = null;
      setHasMore(false);
      setNextCursor(null);
      void fetchThreadsRef.current({ silent: true, preservePages: false });
    },
    [pruneThreadCachesForScope],
  );

  const handleRefreshThreads = useCallback(
    () => fetchThreadsRef.current({ silent: false, preservePages: true }),
    [],
  );

  const handleThreadProcessed = useCallback(
    (
      threadId: string,
      run: FlowRun,
      actions: ActionItem[],
      workspace: ThreadWorkspace | null,
      workspaceStatus?: BrainWorkspaceLiveStatus | null,
      nextActiveWorkspacesTotal?: number,
    ) => {
      setLatestRunByThreadId((prev) => ({ ...prev, [threadId]: run }));
      actionsByThreadIdRef.current = {
        ...actionsByThreadIdRef.current,
        [threadId]: actions,
      };
      setActionsByThreadId(actionsByThreadIdRef.current);
      setWorkspaceByThreadId((prev) => ({ ...prev, [threadId]: workspace }));
      if (workspaceStatus !== undefined) {
        applyWorkspaceLiveStatusUpdate(
          threadId,
          workspaceStatus,
          nextActiveWorkspacesTotal,
        );
      } else if (typeof nextActiveWorkspacesTotal === 'number') {
        setActiveWorkspacesTotal(nextActiveWorkspacesTotal);
      }
      void fetchBrainConfigRef.current(true);
    },
    [applyWorkspaceLiveStatusUpdate],
  );

  const handleActionUpdated = useCallback(
    (
      threadId: string,
      action: ActionItem,
      workspace?: ThreadWorkspace | null,
      _calibrationCase?: CalibrationCase | null,
      nextPendingTotal?: number,
      workspaceStatus?: BrainWorkspaceLiveStatus | null,
      nextActiveWorkspacesTotal?: number,
    ) => {
      upsertActionForThread(threadId, action);
      if (workspace) {
        setWorkspaceByThreadId((prev) => ({ ...prev, [threadId]: workspace }));
        const existingThread = threadsRef.current.find((t) => t.id === threadId);
        if (existingThread) {
          upsertThread(
            {
              ...existingThread,
              linked_environment_id: workspace.environment_id,
              linked_project_slug: workspace.project_slug,
              linked_run_id: workspace.last_run_id || existingThread.linked_run_id,
            },
            undefined,
            undefined,
            false,
          );
        }
      }
      if (workspaceStatus !== undefined) {
        applyWorkspaceLiveStatusUpdate(
          threadId,
          workspaceStatus,
          nextActiveWorkspacesTotal,
        );
      } else if (typeof nextActiveWorkspacesTotal === 'number') {
        setActiveWorkspacesTotal(nextActiveWorkspacesTotal);
      }
      if (typeof nextPendingTotal === 'number') {
        setPendingOverseeTotal(nextPendingTotal);
      } else {
        void fetchBrainConfigRef.current(true);
      }
    },
    [applyWorkspaceLiveStatusUpdate, upsertActionForThread, upsertThread],
  );

  const handleWorkspaceStatusUpdated = useCallback(
    (
      threadId: string,
      workspaceStatus: BrainWorkspaceLiveStatus | null,
      nextActiveWorkspacesTotal?: number,
      workspace?: ThreadWorkspace | null,
    ) => {
      applyWorkspaceLiveStatusUpdate(
        threadId,
        workspaceStatus,
        nextActiveWorkspacesTotal,
        workspace,
      );
    },
    [applyWorkspaceLiveStatusUpdate],
  );

  if (activeSection === 'background') {
    return null;
  }

  if (activeSection === 'brain_circuits') {
    return (
      <BrainCircuitsView
        liveEnabled={Boolean(brainConfig?.live_enabled)}
        togglingLive={togglingLive}
        wsConnected={anyLiveConnected}
        brainDir={brainConfig?.brain_dir || ''}
        selectedFlowId={selectedFlowId}
        simulateThreadId={simulateThreadId}
        simulateCaseId={simulateCaseId}
        threads={threads}
        projects={projects}
        harnesses={brainConfig?.harnesses ?? []}
        onRefreshBrainConfig={() => fetchBrainConfig(true)}
        subscribeChatEvents={subscribeChatEvents}
        onToggleLive={(next) => void handleToggleLive(next)}
        onSelectFlowId={(fid) =>
          onNavigateCircuits?.({ flowId: fid, threadId: null, calibrationCaseId: null })
        }
      />
    );
  }

  if (activeSection === 'brain_studio') {
    return (
      <BrainStudioView
        config={brainConfig}
        liveEnabled={Boolean(brainConfig?.live_enabled)}
        togglingLive={togglingLive}
        wsConnected={anyLiveConnected}
        initialTab={studioTab}
        nowMs={nowMs}
        onToggleLive={(next) => void handleToggleLive(next)}
        onRefreshConfig={() => fetchBrainConfig(false)}
        onUpdateJevBaseUrl={handleUpdateJevBaseUrl}
        onTabChange={(tab) => onNavigateStudio?.(tab)}
        onRetestCaseInCanvas={(cc) =>
          onNavigateCircuits?.({
            flowId: cc.flow_id || null,
            calibrationCaseId: cc.id,
          })
        }
        onOpenCredentialsSettings={onNavigateCredentialsSettings}
      />
    );
  }

  return (
    <BrainInboxView
      status={slackStatus}
      githubStatus={githubStatus}
      liveEnabled={Boolean(brainConfig?.live_enabled)}
      togglingLive={togglingLive}
      pendingOverseeTotal={pendingOverseeTotal}
      activeWorkspacesTotal={activeWorkspacesTotal}
      threads={threads}
      selectedThreadSnapshot={selectedThreadSnapshot}
      messagesByThreadId={messagesByThreadId}
      latestRunByThreadId={latestRunByThreadId}
      actionsByThreadId={actionsByThreadId}
      workspaceByThreadId={workspaceByThreadId}
      workspaceStatusByThreadId={workspaceStatusByThreadId}
      projects={projects}
      serverConfirmedQuery={serverConfirmed.query}
      serverConfirmedIds={serverConfirmed.ids}
      selectedThreadId={selectedThreadId}
      unreadTotal={unreadTotal}
      loadingThreads={loadingThreads}
      loadingMore={loadingMore}
      hasMore={hasMore}
      hasEverHadThreads={hasEverHadThreads}
      workspaceFilter={workspaceFilter}
      triageFilter={triageFilter}
      kindFilter={kindFilter}
      searchQuery={searchQuery}
      nowMs={nowMs}
      onToggleLive={(next) => void handleToggleLive(next)}
      onWorkspaceFilterChange={setWorkspaceFilter}
      onTriageFilterChange={setTriageFilter}
      onKindFilterChange={setKindFilter}
      onSearchQueryChange={setSearchQuery}
      onLoadMore={handleLoadMore}
      onSelectThread={onNavigateThread}
      onDeleteThread={handleDeleteThread}
      onSlackStatusUpdated={handleSlackStatusUpdated}
      onGitHubStatusUpdated={handleGitHubStatusUpdated}
      onOpenSlackSettings={handleOpenSourcesSettings}
      onOpenGitHubSettings={handleOpenSourcesSettings}
      onOpenCredentialsSettings={onNavigateCredentialsSettings}
      onSimulateInCanvas={(threadId, flowId) =>
        onNavigateCircuits?.({ flowId: flowId ?? null, threadId })
      }
      onOpenEnvironment={onNavigateEnvironment}
      onOpenRun={onNavigateRun ? (runId) => onNavigateRun(runId) : undefined}
      onWorkspaceStatusUpdated={handleWorkspaceStatusUpdated}
      onThreadDetailLoaded={applyThreadDetailResponse}
      onThreadProcessed={handleThreadProcessed}
      onActionUpdated={handleActionUpdated}
      onThreadHydrated={handleThreadHydrated}
      onThreadMissing={handleThreadMissing}
      onThreadMarkedRead={handleThreadMarkedRead}
      onAllMarkedRead={handleAllMarkedRead}
      onThreadsCleared={handleThreadsCleared}
      onRefreshThreads={handleRefreshThreads}
    />
  );
}

export default BrainModule;
