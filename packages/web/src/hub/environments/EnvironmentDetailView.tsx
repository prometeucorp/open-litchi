import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  AlertTriangle,
  ArrowLeft,
  ArrowRight,
  Bot,
  Check,
  FileText,
  FolderGit2,
  GitBranch,
  Globe,
  LayoutGrid,
  Loader2,
  Pause,
  Play,
  Plug,
  Server,
  Square,
  Terminal as TerminalIcon,
  Trash2,
} from 'lucide-react';
import { APIError } from '../../shared/api/client';
import {
  formatClock,
  formatElapsed,
  formatMemMB,
  parsePayloadObject,
  pickString,
} from '../../shared/lib/format';
import { TerminalPanel } from '../../shared/components/TerminalPanel';
import type { EnvironmentRunBridge } from '../../shared/types/slots';
import {
  Badge,
  Button,
  CopyButton,
  Dialog,
  DropdownMenu,
  StatusDot,
  Tabs,
  type DropdownMenuItem,
  type TabItem,
} from '../../shared/components/ui';
import { buildEnvironmentEventsWsUrl, hubApi } from '../api';
import { environmentDisplayName, nodeDriverLabel } from '../format';
import type {
  Environment,
  EnvironmentEvent,
  EnvironmentPreview,
  EnvironmentService,
  HubWSEnvelope,
  Node,
  Project,
} from '../types';
import { EnvironmentStateBadge, LeaseBadge } from './EnvironmentStateBadge';
import { PreviewsPanel } from './PreviewsPanel';
import { ServicesHealthCard } from './ServicesHealthCard';

export type EnvironmentDetailTab = 'overview' | 'terminal' | 'previews' | 'logs';

const PROVISION_PHASES = [
  { id: 'allocate', label: 'Allocate VM' },
  { id: 'repos', label: 'Clone repos' },
  { id: 'env', label: 'Vault ENVs & SSH' },
  { id: 'services', label: 'Start services' },
  { id: 'ready', label: 'Ready' },
] as const;

function inferProvisionStep(env: Environment, events: EnvironmentEvent[]): number {
  if (env.state === 'running') return PROVISION_PHASES.length;
  let idx = 0;
  for (const ev of events) {
    const obj = parsePayloadObject(ev.payload);
    const text = (
      pickString(obj, ['phase', 'step', 'line', 'message', 'text']) || ''
    ).toLowerCase();
    if (text.includes('service') || text.includes('preview') || text.includes('start')) {
      idx = Math.max(idx, 3);
    } else if (text.includes('ssh') || text.includes('env') || text.includes('secret')) {
      idx = Math.max(idx, 2);
    } else if (text.includes('clone') || text.includes('git') || text.includes('repo')) {
      idx = Math.max(idx, 1);
    }
  }
  return idx;
}

export interface EnvironmentDetailViewProps {
  environmentId: string;
  initialEnvironment: Environment | null;
  initialTab?: string;
  projects: Project[];
  nodes: Node[];
  nowMs: number;
  hasAuthToken: boolean;
  runBridge?: EnvironmentRunBridge;
  onTabChange: (tab: EnvironmentDetailTab) => void;
  onBack: () => void;
  onOpenConnect: (env: Environment) => void;
  onEnvironmentUpdated: (env: Environment) => void;
  onTogglePublicPreviews?: (envId: string, next: boolean) => Promise<Environment>;
  onHibernate: (envId: string, force?: boolean) => Promise<void>;
  onResume: (envId: string) => Promise<void>;
  onForceStop: (envId: string) => Promise<void>;
  onDelete: (envId: string, force?: boolean) => Promise<void>;
}

export function EnvironmentDetailView({
  environmentId,
  initialEnvironment,
  initialTab,
  projects,
  nodes,
  nowMs,
  hasAuthToken,
  runBridge,
  onTabChange,
  onBack,
  onOpenConnect,
  onEnvironmentUpdated,
  onTogglePublicPreviews,
  onHibernate,
  onResume,
  onForceStop,
  onDelete,
}: EnvironmentDetailViewProps) {
  const normalizedTab: EnvironmentDetailTab =
    initialTab === 'terminal' || initialTab === 'previews' || initialTab === 'logs'
      ? initialTab
      : 'overview';

  const [env, setEnv] = useState<Environment | null>(initialEnvironment);
  const [services, setServices] = useState<EnvironmentService[]>(
    initialEnvironment?.services ?? [],
  );
  const [previews, setPreviews] = useState<EnvironmentPreview[]>(
    initialEnvironment?.previews ?? [],
  );
  const [events, setEvents] = useState<EnvironmentEvent[]>([]);
  const [wsStatus, setWsStatus] = useState<'connecting' | 'connected' | 'disconnected'>(
    'disconnected',
  );
  const [loading, setLoading] = useState(!initialEnvironment);
  const [loadError, setLoadError] = useState<string | null>(null);

  const [busyAction, setBusyAction] = useState<string | null>(null);
  const [actionError, setActionError] = useState<string | null>(null);
  const [destroyOpen, setDestroyOpen] = useState(false);
  const [destroyConflict, setDestroyConflict] = useState<string | null>(null);
  const [destroying, setDestroying] = useState(false);

  const lastSeqRef = useRef(0);
  const logEndRef = useRef<HTMLDivElement | null>(null);

  // Sync updated summary from Hub polling if newer
  useEffect(() => {
    if (initialEnvironment && initialEnvironment.id === environmentId) {
      setEnv((prev) => (prev ? { ...prev, ...initialEnvironment } : initialEnvironment));
    }
  }, [initialEnvironment, environmentId]);

  // Fetch full detail + stream live /ws/v1/environments/{id}/events
  useEffect(() => {
    let cancelled = false;
    let ws: WebSocket | null = null;
    let reconnectTimer: number | null = null;
    let backoffMs = 800;

    setEvents([]);
    setLoadError(null);
    lastSeqRef.current = 0;

    void hubApi
      .getEnvironment(environmentId)
      .then((detail) => {
        if (cancelled) return;
        setEnv(detail.environment);
        onEnvironmentUpdated(detail.environment);
        setServices(detail.services ?? detail.environment.services ?? []);
        setPreviews(detail.previews ?? detail.environment.previews ?? []);
      })
      .catch((err) => {
        if (!cancelled) {
          setLoadError(err instanceof Error ? err.message : 'Failed to load environment.');
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });

    void hubApi
      .listEnvironmentEvents(environmentId, 0)
      .then((list) => {
        if (cancelled || !Array.isArray(list)) return;
        for (const item of list) {
          if (item.seq > lastSeqRef.current) lastSeqRef.current = item.seq;
        }
        setEvents(list.length > 2000 ? list.slice(-2000) : list);
      })
      .catch(() => undefined);

    const connectWS = () => {
      if (cancelled) return;
      setWsStatus('connecting');
      const sock = new WebSocket(buildEnvironmentEventsWsUrl(environmentId, lastSeqRef.current));
      ws = sock;

      sock.onopen = () => {
        if (cancelled) return;
        backoffMs = 800;
        setWsStatus('connected');
      };

      sock.onmessage = (msg: MessageEvent) => {
        if (cancelled || typeof msg.data !== 'string') return;
        try {
          const envelope = JSON.parse(msg.data) as HubWSEnvelope;
          if (envelope.kind === 'environment' && envelope.environment) {
            setEnv(envelope.environment);
            onEnvironmentUpdated(envelope.environment);
            if (envelope.environment.services) setServices(envelope.environment.services);
            if (envelope.environment.previews) setPreviews(envelope.environment.previews);
          } else if (envelope.kind === 'service' && envelope.service) {
            const incoming = envelope.service;
            setServices((prev) => {
              const idx = prev.findIndex((s) => s.name === incoming.name);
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
          } else if (envelope.kind === 'event' && envelope.event) {
            const ev = envelope.event;
            if (ev.seq > lastSeqRef.current) lastSeqRef.current = ev.seq;
            setEvents((prev) => {
              if (prev.some((x) => x.seq === ev.seq)) return prev;
              const appended =
                prev.length === 0 || ev.seq > prev[prev.length - 1].seq
                  ? [...prev, ev]
                  : [...prev, ev].sort((a, b) => a.seq - b.seq);
              return appended.length > 2000 ? appended.slice(-2000) : appended;
            });
          } else if (envelope.kind === 'log') {
            const ev: EnvironmentEvent = envelope.event ?? {
              id: Date.now(),
              environment_id: environmentId,
              seq: envelope.log?.seq ?? ++lastSeqRef.current,
              type: 'log',
              payload: envelope.log ?? {},
              created_at: envelope.log?.created_at ?? new Date().toISOString(),
            };
            if (ev.seq > lastSeqRef.current) lastSeqRef.current = ev.seq;
            setEvents((prev) => {
              if (prev.some((x) => x.seq === ev.seq)) return prev;
              const appended =
                prev.length === 0 || ev.seq > prev[prev.length - 1].seq
                  ? [...prev, ev]
                  : [...prev, ev].sort((a, b) => a.seq - b.seq);
              return appended.length > 2000 ? appended.slice(-2000) : appended;
            });
          }
        } catch {
          // Ignore malformed WS frame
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
  }, [environmentId, onEnvironmentUpdated]);

  const logLines = useMemo(() => {
    return events.map((ev) => {
      const obj = parsePayloadObject(ev.payload);
      const source = pickString(obj, ['source', 'service', 'phase']) || ev.type;
      const line =
        pickString(obj, ['line', 'message', 'text', 'reason', 'error']) ||
        JSON.stringify(obj);
      return {
        key: `${ev.seq}-${ev.id}`,
        time: formatClock(ev.created_at),
        source,
        line,
        isError: ev.type === 'error' || line.toLowerCase().includes('error'),
      };
    });
  }, [events]);

  useEffect(() => {
    if (normalizedTab === 'logs') {
      logEndRef.current?.scrollIntoView({ behavior: 'smooth' });
    }
  }, [logLines, normalizedTab]);

  const project = useMemo(
    () => (env?.project_id ? projects.find((p) => p.id === env.project_id) ?? null : null),
    [env?.project_id, projects],
  );
  const node = useMemo(
    () => (env?.node_id ? nodes.find((n) => n.id === env.node_id) ?? null : null),
    [env?.node_id, nodes],
  );

  const runAction = useCallback(async (label: string, fn: () => Promise<void>) => {
    setBusyAction(label);
    setActionError(null);
    try {
      await fn();
    } catch (err) {
      setActionError(err instanceof Error ? err.message : `Failed to ${label}.`);
    } finally {
      setBusyAction(null);
    }
  }, []);

  const handleRestartService = async (serviceName: string) => {
    await hubApi.restartEnvironmentService(environmentId, serviceName);
  };

  const handleTogglePublicPreviews = onTogglePublicPreviews
    ? async (next: boolean) => {
        const updated = await onTogglePublicPreviews(environmentId, next);
        if (updated && updated.id) {
          setEnv((prev) => (prev ? { ...prev, ...updated } : updated));
          onEnvironmentUpdated(updated);
        } else {
          setEnv((prev) => (prev ? { ...prev, public_previews: next } : prev));
        }
      }
    : undefined;

  const handleConfirmDestroy = async (force = false) => {
    setDestroying(true);
    setActionError(null);
    try {
      await onDelete(environmentId, force);
      setDestroyOpen(false);
      onBack();
    } catch (err) {
      if (err instanceof APIError && err.status === 409 && !force) {
        setDestroyConflict(
          err.message ||
            'An active lease is held on this environment. Force destroy will terminate it.',
        );
      } else {
        setActionError(err instanceof Error ? err.message : 'Failed to destroy environment.');
        setDestroyOpen(false);
      }
    } finally {
      setDestroying(false);
    }
  };

  if (loading && !env) {
    return (
      <div className="flex flex-1 items-center justify-center gap-2 text-[13px] text-ink-muted">
        <Loader2 className="h-4 w-4 animate-spin" />
        Loading environment…
      </div>
    );
  }

  if (!env) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-3 p-6 text-center">
        <p className="text-[14px] font-semibold text-ink">
          {loadError || 'Environment not found'}
        </p>
        <Button variant="secondary" size="sm" onClick={onBack} icon={<ArrowLeft className="h-3.5 w-3.5" />}>
          Back to Environments
        </Button>
      </div>
    );
  }

  const isRunning = env.state === 'running';
  const isHibernated = env.state === 'hibernated';
  const canWake = isHibernated || env.state === 'error';
  const isCreating = env.state === 'creating' || env.state === 'resuming';
  const isTransitional =
    env.state === 'creating' ||
    env.state === 'resuming' ||
    env.state === 'hibernating' ||
    env.state === 'destroying' ||
    Boolean(busyAction);
  const provisionStep = inferProvisionStep(env, events);

  const linkedRun = runBridge?.activeRunByEnvId?.[env.id];
  const hasExclusiveAutoLease =
    env.lease?.mode === 'exclusive' &&
    (env.lease.owner_type === 'autonomous' || env.lease.owner_type === 'automation');
  const linkedRunId =
    linkedRun?.runId || (hasExclusiveAutoLease ? env.lease?.owner_id : '') || '';
  const hasLinkedRun = Boolean(runBridge && linkedRunId);
  const hasActiveRun = Boolean(linkedRun?.isActive || hasExclusiveAutoLease);
  const runNeedsHuman = Boolean(linkedRun?.needsAttention);

  const overflowItems: DropdownMenuItem[] = [
    {
      id: 'connect',
      label: 'Connect',
      icon: <Plug className="h-3.5 w-3.5" />,
      disabled: env.state === 'destroying',
      onSelect: () => onOpenConnect(env),
    },
    {
      id: 'terminal',
      label: 'Web Terminal',
      icon: <TerminalIcon className="h-3.5 w-3.5" />,
      disabled: env.state === 'destroying' || normalizedTab === 'terminal',
      onSelect: () => onTabChange('terminal'),
    },
  ];

  if (isRunning || env.state === 'hibernating') {
    overflowItems.push({
      id: 'hibernate',
      label:
        env.state === 'hibernating' || busyAction === 'hibernate'
          ? 'Hibernating…'
          : 'Hibernate (0 MB RAM)',
      icon: <Pause className="h-3.5 w-3.5" />,
      separatorBefore: true,
      disabled: isTransitional,
      onSelect: () => void runAction('hibernate', () => onHibernate(env.id, false)),
    });
    if (isRunning) {
      overflowItems.push({
        id: 'force-stop',
        label: busyAction === 'stop' ? 'Stopping…' : 'Force Stop (to Hibernated)',
        icon: <Square className="h-3.5 w-3.5" />,
        disabled: isTransitional,
        onSelect: () => void runAction('stop', () => onForceStop(env.id)),
      });
    }
  } else if (canWake || env.state === 'resuming') {
    overflowItems.push({
      id: 'resume',
      label:
        env.state === 'resuming' || busyAction === 'resume'
          ? 'Resuming…'
          : 'Resume environment',
      icon: <Play className="h-3.5 w-3.5" />,
      separatorBefore: true,
      disabled: isTransitional,
      onSelect: () => void runAction('resume', () => onResume(env.id)),
    });
  } else if (env.state === 'creating') {
    overflowItems.push({
      id: 'provisioning',
      label: 'Provisioning…',
      icon: <Loader2 className="h-3.5 w-3.5 animate-spin" />,
      separatorBefore: true,
      disabled: true,
      onSelect: () => undefined,
    });
  }

  if (runBridge && !hasActiveRun) {
    overflowItems.push({
      id: 'launch-run',
      label: hasLinkedRun ? 'New Autonomous Run…' : 'Launch Autonomous Run…',
      icon: <Bot className="h-3.5 w-3.5" />,
      separatorBefore: true,
      disabled: env.state === 'destroying',
      onSelect: () => runBridge.onLaunchRun(env.id),
    });
  }

  overflowItems.push({
    id: 'destroy',
    label: 'Destroy environment',
    icon: <Trash2 className="h-3.5 w-3.5" />,
    danger: true,
    separatorBefore: true,
    disabled: env.state === 'destroying' || Boolean(busyAction),
    onSelect: () => {
      setDestroyConflict(null);
      setDestroyOpen(true);
    },
  });

  const tabs: TabItem<EnvironmentDetailTab>[] = [
    { id: 'overview', label: 'Overview', icon: <LayoutGrid className="h-3.5 w-3.5" /> },
    { id: 'terminal', label: 'Terminal', icon: <TerminalIcon className="h-3.5 w-3.5" /> },
    {
      id: 'previews',
      label: 'Previews',
      icon: <Globe className="h-3.5 w-3.5" />,
      count: previews.length > 0 ? previews.length : undefined,
    },
    {
      id: 'logs',
      label: 'Logs',
      icon: <FileText className="h-3.5 w-3.5" />,
      count: logLines.length > 0 ? logLines.length : undefined,
    },
  ];

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      {/* Header */}
      <header className="shrink-0 border-b border-line-subtle bg-canvas px-5 pt-3.5 pb-0">
        <div className="flex flex-wrap items-center justify-between gap-3 pb-3">
          <div className="flex min-w-0 items-center gap-2.5">
            <Button
              variant="ghost"
              size="xs"
              iconOnly
              onClick={onBack}
              aria-label="Back to environments"
              icon={<ArrowLeft className="h-4 w-4" />}
            />
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <h1 className="truncate text-[15px] font-semibold tracking-tight text-ink">
                {environmentDisplayName(env)}
              </h1>
              <EnvironmentStateBadge state={env.state} compact />
              <LeaseBadge
                lease={env.lease}
                onClick={
                  hasLinkedRun && runBridge
                    ? () => runBridge.onInspectRun(linkedRunId)
                    : undefined
                }
              />
              {linkedRun && runBridge && (
                <button
                  type="button"
                  onClick={(e) => {
                    e.stopPropagation();
                    runBridge.onInspectRun(linkedRun.runId);
                  }}
                  title={
                    runNeedsHuman
                      ? `Respond in Run (${linkedRun.label})`
                      : `Open Run (${linkedRun.label})`
                  }
                  className="inline-flex rounded-full transition-all cursor-pointer hover:opacity-90 hover:ring-2 hover:ring-accent/35 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
                >
                  <Badge
                    tone={linkedRun.tone}
                    size="sm"
                    dot
                    pulse={Boolean(linkedRun.needsAttention)}
                    className="transition-colors hover:border-line-strong"
                  >
                    Run · {linkedRun.label}
                  </Badge>
                </button>
              )}
              {node && (
                <Badge tone="neutral" size="sm" mono>
                  <Server className="h-3 w-3" />
                  {node.name} · {nodeDriverLabel(node)}
                </Badge>
              )}
            </div>
          </div>

          <div className="flex shrink-0 items-center gap-1.5">
            {busyAction && hasLinkedRun && (
              <span
                className="inline-flex items-center gap-1 rounded-md px-1.5 py-1 text-[11.5px] font-medium text-ink-muted"
                aria-live="polite"
              >
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
                <span>
                  {busyAction === 'hibernate'
                    ? 'Hibernating…'
                    : busyAction === 'resume'
                      ? 'Resuming…'
                      : 'Stopping…'}
                </span>
              </span>
            )}

            {hasLinkedRun && runBridge ? (
              <Button
                variant="primary"
                size="sm"
                onClick={(e) => {
                  e.stopPropagation();
                  runBridge.onInspectRun(linkedRunId);
                }}
                icon={<Bot className="h-3.5 w-3.5" />}
                title={
                  linkedRun
                    ? `${runNeedsHuman ? 'Respond in Run' : 'Open Run'} (${linkedRun.label})`
                    : 'Open Run'
                }
              >
                <span>{runNeedsHuman ? 'Respond in Run' : 'Open Run'}</span>
                <ArrowRight className="h-3.5 w-3.5" />
              </Button>
            ) : isRunning ? (
              <Button
                variant="primary"
                size="sm"
                onClick={() => onOpenConnect(env)}
                icon={<Plug className="h-3.5 w-3.5" />}
              >
                Connect
              </Button>
            ) : canWake ? (
              <Button
                variant="primary"
                size="sm"
                loading={busyAction === 'resume'}
                disabled={Boolean(busyAction)}
                onClick={() => void runAction('resume', () => onResume(env.id))}
                icon={<Play className="h-3.5 w-3.5 fill-current" />}
              >
                Resume
              </Button>
            ) : null}

            <DropdownMenu items={overflowItems} ariaLabel="Environment actions" />
          </div>
        </div>

        <Tabs
          items={tabs}
          value={normalizedTab}
          onChange={onTabChange}
          variant="underline"
          size="sm"
          ariaLabel="Environment sections"
          className="border-b-0"
        />
      </header>

      {actionError && (
        <div className="shrink-0 border-b border-status-danger/30 bg-status-danger-soft px-5 py-2 text-[12.5px] text-status-danger">
          {actionError}
        </div>
      )}

      {/* Body */}
      <div className="relative min-h-0 flex-1 overflow-hidden">
        {/* TAB 1: OVERVIEW */}
        {normalizedTab === 'overview' && (
          <div className="h-full overflow-y-auto px-6 py-5">
            <div className="mx-auto max-w-5xl space-y-5">
              {/* Live Provisioning Stepper */}
              {isCreating && (
                <div className="rounded-xl border border-status-info/30 bg-rail/60 p-4">
                  <div className="mb-3 flex items-center justify-between gap-2">
                    <div className="flex items-center gap-2 text-[13px] font-semibold text-ink">
                      <Loader2 className="h-4 w-4 animate-spin text-status-info" />
                      <span>
                        {env.state === 'resuming'
                          ? 'Resuming environment…'
                          : 'Provisioning environment…'}
                      </span>
                    </div>
                    <span className="font-mono text-[11px] text-ink-muted">
                      {wsStatus === 'connected' ? 'Live stream' : 'Connecting…'}
                    </span>
                  </div>

                  <div className="grid grid-cols-5 gap-2">
                    {PROVISION_PHASES.map((step, idx) => {
                      const done = provisionStep > idx;
                      const active = provisionStep === idx;
                      return (
                        <div
                          key={step.id}
                          className={`flex flex-col items-center rounded-lg border px-2 py-2 text-center ${
                            active
                              ? 'border-status-info/40 bg-status-info-soft'
                              : done
                                ? 'border-status-success/30 bg-status-success-soft'
                                : 'border-line-subtle bg-surface/60'
                          }`}
                        >
                          <div
                            className={`flex h-5 w-5 items-center justify-center text-[10.5px] font-semibold ${
                              done
                                ? 'text-status-success'
                                : active
                                  ? 'text-status-info'
                                  : 'text-ink-muted'
                            }`}
                          >
                            {done ? (
                              <Check className="h-3.5 w-3.5" />
                            ) : active ? (
                              <Loader2 className="h-3.5 w-3.5 animate-spin" />
                            ) : (
                              idx + 1
                            )}
                          </div>
                          <span className="mt-1 text-[11px] font-medium text-ink">
                            {step.label}
                          </span>
                        </div>
                      );
                    })}
                  </div>
                </div>
              )}

              {env.error_message && (
                <div className="flex items-start gap-2.5 rounded-xl border border-status-danger/35 bg-status-danger-soft px-4 py-3 text-[12.5px] text-status-danger">
                  <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
                  <div className="min-w-0">
                    <div className="font-semibold">Environment error</div>
                    <p className="mt-0.5 break-words">{env.error_message}</p>
                  </div>
                </div>
              )}

              {/* Review App Previews */}
              <PreviewsPanel
                environmentId={env.id}
                previews={previews}
                publicPreviews={env.public_previews}
                hasAuthToken={hasAuthToken}
                canManage={isRunning}
                onTogglePublicPreviews={handleTogglePublicPreviews}
                onPreviewCreated={(p) =>
                  setPreviews((prev) =>
                    [...prev.filter((x) => x.id !== p.id), p].sort(
                      (a, b) => a.vm_port - b.vm_port,
                    ),
                  )
                }
                onPreviewDeleted={(pid) =>
                  setPreviews((prev) => prev.filter((x) => x.id !== pid))
                }
              />

              <div className="grid grid-cols-1 gap-5 lg:grid-cols-2">
                {/* Services Health */}
                <ServicesHealthCard
                  services={services}
                  canRestart={isRunning}
                  onRestartService={handleRestartService}
                />

                {/* Workspace Repositories */}
                <section className="rounded-xl border border-line bg-surface">
                  <div className="flex items-center justify-between gap-2 border-b border-line-subtle px-4 py-3">
                    <div className="flex items-center gap-2">
                      <FolderGit2 className="h-3.5 w-3.5 text-ink-muted" />
                      <h3 className="text-[13px] font-semibold tracking-tight text-ink">
                        Workspace Repositories
                      </h3>
                    </div>
                    <span className="font-mono text-[11px] text-ink-muted tabular-nums">
                      {env.repos?.length ?? 0}
                    </span>
                  </div>

                  {!env.repos || env.repos.length === 0 ? (
                    <div className="px-4 py-6 text-center text-[12.5px] text-ink-muted">
                      Blank workspace at <code className="font-mono text-ink-secondary">/workspace</code>.
                    </div>
                  ) : (
                    <div className="divide-y divide-line-subtle">
                      {env.repos.map((repo) => (
                        <div key={repo.name} className="px-4 py-3 space-y-1">
                          <div className="flex flex-wrap items-center justify-between gap-2">
                            <div className="flex items-center gap-2">
                              <span className="font-mono text-[12.5px] font-medium text-ink">
                                {repo.path || `/workspace/${repo.name}`}
                              </span>
                              {repo.primary && (
                                <Badge tone="neutral" size="sm">
                                  Primary
                                </Badge>
                              )}
                              {repo.dirty && (
                                <Badge tone="attention" size="sm">
                                  Modified
                                </Badge>
                              )}
                            </div>
                            <Badge tone="neutral" size="sm" mono>
                              <GitBranch className="h-3 w-3" />
                              {repo.branch}
                            </Badge>
                          </div>
                          <div className="flex items-center justify-between gap-2 font-mono text-[11px] text-ink-muted">
                            <span className="truncate">{repo.url}</span>
                            {repo.commit_sha && (
                              <span className="shrink-0">{repo.commit_sha.slice(0, 7)}</span>
                            )}
                          </div>
                        </div>
                      ))}
                    </div>
                  )}
                </section>
              </div>

              {/* Runtime & Metadata Card */}
              <section className="rounded-xl border border-line bg-surface p-4">
                <h3 className="mb-3 text-[13px] font-semibold tracking-tight text-ink">
                  Runtime &amp; Metadata
                </h3>
                <dl className="grid grid-cols-2 gap-x-6 gap-y-3 text-[12.5px] sm:grid-cols-4">
                  <div>
                    <dt className="text-[11.5px] text-ink-muted">Project</dt>
                    <dd className="mt-0.5 font-medium text-ink">{project?.name || 'Ad-hoc'}</dd>
                  </div>
                  <div>
                    <dt className="text-[11.5px] text-ink-muted">Resources</dt>
                    <dd className="mt-0.5 font-mono text-[12px] text-ink tabular-nums">
                      {env.vcpu} vCPU · {formatMemMB(env.memory_mb)} · {env.disk_gb} GB
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11.5px] text-ink-muted">Runtime</dt>
                    <dd className="mt-0.5 text-ink">
                      {env.runtime_type === 'microvm'
                        ? 'MicroVM'
                        : env.runtime_type === 'container'
                          ? 'Container'
                          : 'Virtual Machine'}
                      {env.persistent ? ' · Stay awake' : ''}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11.5px] text-ink-muted">Uptime / Age</dt>
                    <dd className="mt-0.5 font-mono text-[12px] text-ink tabular-nums">
                      {formatElapsed(env.started_at, env.hibernated_at, env.created_at, nowMs)}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11.5px] text-ink-muted">Slug</dt>
                    <dd className="mt-0.5 truncate font-mono text-[12px] text-ink">{env.slug}</dd>
                  </div>
                  <div>
                    <dt className="text-[11.5px] text-ink-muted">Instance</dt>
                    <dd className="mt-0.5 truncate font-mono text-[12px] text-ink">
                      {env.vm_instance_name || '—'}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11.5px] text-ink-muted">Preview Auth</dt>
                    <dd className="mt-0.5 text-ink">
                      {env.public_previews ? 'Public (unauthenticated)' : 'Operator-authenticated'}
                    </dd>
                  </div>
                  <div>
                    <dt className="text-[11.5px] text-ink-muted">SSH Access</dt>
                    <dd className="mt-0.5 font-mono text-[12px] text-ink">
                      {env.ssh_enabled !== false ? `127.0.0.1:${env.ssh_port || 22}` : 'Disabled'}
                    </dd>
                  </div>
                </dl>
              </section>
            </div>
          </div>
        )}

        {/* TAB 2: WEB TERMINAL (mounted hidden while inactive to keep PTY alive) */}
        <div className={`h-full ${normalizedTab === 'terminal' ? 'block' : 'hidden'}`}>
          <TerminalPanel
            environmentId={env.id}
            environmentState={env.state}
            active={normalizedTab === 'terminal'}
            onResume={() => runAction('resume', () => onResume(env.id))}
            resuming={busyAction === 'resume'}
          />
        </div>

        {/* TAB 3: PREVIEWS */}
        {normalizedTab === 'previews' && (
          <div className="h-full overflow-y-auto px-6 py-5">
            <div className="mx-auto max-w-5xl">
              <PreviewsPanel
                environmentId={env.id}
                previews={previews}
                publicPreviews={env.public_previews}
                hasAuthToken={hasAuthToken}
                canManage={isRunning}
                onTogglePublicPreviews={handleTogglePublicPreviews}
                onPreviewCreated={(p) =>
                  setPreviews((prev) =>
                    [...prev.filter((x) => x.id !== p.id), p].sort(
                      (a, b) => a.vm_port - b.vm_port,
                    ),
                  )
                }
                onPreviewDeleted={(pid) =>
                  setPreviews((prev) => prev.filter((x) => x.id !== pid))
                }
              />
            </div>
          </div>
        )}

        {/* TAB 4: LOGS */}
        {normalizedTab === 'logs' && (
          <div className="flex h-full flex-col bg-canvas p-5">
            <div
              data-theme="dark"
              className="mx-auto flex h-full w-full max-w-5xl flex-col overflow-hidden rounded-xl border border-line bg-canvas text-ink"
            >
              <div className="flex items-center justify-between border-b border-line-subtle bg-rail px-3.5 py-2">
                <div className="flex items-center gap-2 font-mono text-[11.5px] text-ink-secondary">
                  <StatusDot
                    tone={wsStatus === 'connected' ? 'success' : 'attention'}
                    size="sm"
                  />
                  <span>Environment events &amp; logs ({logLines.length})</span>
                </div>
                <CopyButton
                  value={logLines.map((l) => `[${l.time}] [${l.source}] ${l.line}`).join('\n')}
                  label="Copy logs"
                  copiedLabel="Copied"
                  size="xs"
                  variant="ghost"
                />
              </div>

              <div className="flex-1 overflow-y-auto px-3.5 py-3 font-mono text-[11.5px] leading-relaxed">
                {logLines.length === 0 ? (
                  <div className="text-ink-muted">No lifecycle logs recorded yet.</div>
                ) : (
                  logLines.map((item) => (
                    <div
                      key={item.key}
                      className={`whitespace-pre-wrap break-words ${
                        item.isError ? 'text-status-danger' : 'text-ink-secondary'
                      }`}
                    >
                      <span className="mr-2 text-ink-muted tabular-nums">{item.time}</span>
                      <span className="mr-2 text-ink">[{item.source}]</span>
                      <span>{item.line}</span>
                    </div>
                  ))
                )}
                <div ref={logEndRef} />
              </div>
            </div>
          </div>
        )}
      </div>

      {/* Destroy Confirmation */}
      <Dialog
        open={destroyOpen}
        onClose={() => {
          if (!destroying) setDestroyOpen(false);
        }}
        closeOnBackdrop={!destroying}
        size="sm"
        title={`Destroy ${environmentDisplayName(env)}?`}
        description="This permanently removes the environment VM and its local workspace."
        footer={
          <>
            <Button
              variant="secondary"
              size="sm"
              disabled={destroying}
              onClick={() => setDestroyOpen(false)}
            >
              Cancel
            </Button>
            <Button
              variant="danger"
              size="sm"
              loading={destroying}
              onClick={() => void handleConfirmDestroy(Boolean(destroyConflict))}
              icon={<Trash2 className="h-3.5 w-3.5" />}
            >
              {destroyConflict ? 'Force destroy' : 'Destroy'}
            </Button>
          </>
        }
      >
        <div className="space-y-3 text-[13px] text-ink-secondary">
          <p>
            All unpushed changes inside <code className="font-mono text-ink">/workspace</code> will
            be lost.
          </p>
          {destroyConflict && (
            <div className="flex items-start gap-2 rounded-lg border border-status-attention/35 bg-status-attention-soft px-3 py-2.5 text-[12px] text-status-attention">
              <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
              <span>{destroyConflict}</span>
            </div>
          )}
        </div>
      </Dialog>
    </div>
  );
}
