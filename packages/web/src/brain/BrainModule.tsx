import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import { Radio } from 'lucide-react';
import { APIError } from '../shared/api/client';
import type { SettingsExtensionTab } from '../shared/types/slots';
import { brainApi, buildBrainEventsWsUrl } from './api';
import { BrainInboxView } from './inbox/BrainInboxView';
import { SlackSettingsTab } from './settings/SlackSettingsTab';
import type {
  BrainStreamEnvelope,
  IncomingThread,
  SlackStatusResponse,
  ThreadMessage,
} from './types';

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

function sortThreadsDesc(list: IncomingThread[]): IncomingThread[] {
  return [...list].sort((a, b) => {
    const ta = Date.parse(a.last_event_at) || 0;
    const tb = Date.parse(b.last_event_at) || 0;
    if (tb !== ta) return tb - ta;
    return b.id.localeCompare(a.id);
  });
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
  const [messagesByThreadId, setMessagesByThreadId] = useState<Record<string, ThreadMessage[]>>(
    {},
  );
  const [unreadTotal, setUnreadTotal] = useState(0);
  const [loadingThreads, setLoadingThreads] = useState(true);

  const callbacksRef = useRef(callbacks);
  callbacksRef.current = callbacks;
  const selectedThreadIdRef = useRef(selectedThreadId);
  selectedThreadIdRef.current = selectedThreadId;
  const activeSectionRef = useRef(activeSection);
  activeSectionRef.current = activeSection;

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
      setThreads((prev) => {
        const idx = prev.findIndex((t) => t.id === incoming.id);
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

  const fetchStatus = useCallback(
    async (silent = true) => {
      try {
        const st = await brainApi.getSlackStatus();
        setSlackStatus(st);
        setUnreadTotal(st.unread_total ?? 0);
      } catch (err) {
        handleBrainError(err, silent);
      }
    },
    [handleBrainError],
  );

  const fetchThreads = useCallback(
    async (silent = true) => {
      try {
        const res = await brainApi.listThreads({ limit: 150 });
        const safe = Array.isArray(res.threads) ? sortThreadsDesc(res.threads) : [];
        setThreads(safe);
        setUnreadTotal(res.unread_total ?? 0);
      } catch (err) {
        handleBrainError(err, silent);
      } finally {
        setLoadingThreads(false);
      }
    },
    [handleBrainError],
  );

  // Initial load + live `/ws/v1/brain/events` subscription with automatic reconnect
  useEffect(() => {
    if (authRequired) return;
    void fetchStatus(true);
    void fetchThreads(true);

    let disposed = false;
    let ws: WebSocket | null = null;
    let reconnectTimer: number | null = null;

    const connectWS = () => {
      if (disposed) return;
      try {
        ws = new WebSocket(buildBrainEventsWsUrl());
      } catch {
        reconnectTimer = window.setTimeout(connectWS, 3000);
        return;
      }

      ws.onmessage = (ev) => {
        if (disposed) return;
        try {
          const env = JSON.parse(String(ev.data)) as BrainStreamEnvelope;
          if (typeof env.unread_total === 'number') {
            setUnreadTotal(env.unread_total);
          }
          if (env.kind === 'slack_status' && env.status) {
            setSlackStatus(env.status);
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
              setThreads((prev) => prev.map((t) => ({ ...t, unread_count: 0 })));
            }
          } else if (env.kind === 'threads_cleared') {
            void fetchThreads(true);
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
  }, [authRequired, fetchStatus, fetchThreads, upsertThread]);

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

  // Inject Settings -> Slack tab into HubSettingsView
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
            nowMs={nowMs}
            onStatusUpdated={(next) => {
              setSlackStatus(next);
              setUnreadTotal(next.unread_total ?? 0);
            }}
            onOpenBrainInbox={onNavigateBrainInbox}
          />
        ),
      },
    ]);
  }, [slackStatus, followedWorkspacesCount, nowMs, onNavigateBrainInbox]);

  if (activeSection !== 'brain') {
    return null;
  }

  return (
    <BrainInboxView
      status={slackStatus}
      threads={threads}
      messagesByThreadId={messagesByThreadId}
      selectedThreadId={selectedThreadId}
      unreadTotal={unreadTotal}
      loadingThreads={loadingThreads}
      nowMs={nowMs}
      onSelectThread={onNavigateThread}
      onOpenSlackSettings={onNavigateSlackSettings}
      onThreadHydrated={(thread, messages) => upsertThread(thread, messages)}
      onThreadMarkedRead={(thread, nextUnread) => {
        upsertThread(thread);
        setUnreadTotal(nextUnread);
      }}
      onAllMarkedRead={() => {
        setThreads((prev) => prev.map((t) => ({ ...t, unread_count: 0 })));
        setUnreadTotal(0);
      }}
      onThreadsCleared={() => {
        onNavigateThread(null);
        void fetchThreads(true);
      }}
      onRefreshThreads={() => fetchThreads(false)}
    />
  );
}

export default BrainModule;
