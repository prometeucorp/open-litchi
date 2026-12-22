import { useMemo, useState } from 'react';
import {
  AlertTriangle,
  ArrowRight,
  Bot,
  Box,
  ExternalLink,
  FolderGit2,
  Globe,
  Loader2,
  Moon,
  Pause,
  Play,
  Plug,
  Plus,
  RefreshCw,
  Search,
  Server,
  Square,
  Terminal,
  Trash2,
  X,
} from 'lucide-react';
import { APIError } from '../../shared/api/client';
import { formatMemMB, formatRelativeTime } from '../../shared/lib/format';
import { resolvePreviewUrls } from '../../shared/components/PreviewCard';
import type { EnvironmentRunBridge } from '../../shared/types/slots';
import {
  Badge,
  Button,
  Dialog,
  DropdownMenu,
  EmptyState,
  Select,
  StatusDot,
  type DropdownMenuItem,
} from '../../shared/components/ui';
import { hubApi } from '../api';
import {
  environmentDisplayName,
  isCloudNode,
  nodeDriverLabel,
  sortEnvironments,
} from '../format';
import type { Environment, EnvironmentPreview, Node, Project } from '../types';
import { EnvironmentStateBadge, LeaseBadge } from './EnvironmentStateBadge';

type StateFilter = 'all' | 'running' | 'hibernated' | 'creating' | 'error';

export interface EnvironmentsViewProps {
  environments: Environment[];
  projects: Project[];
  nodes: Node[];
  nowMs: number;
  hasAuthToken: boolean;
  refreshing: boolean;
  runBridge?: EnvironmentRunBridge;
  onRefresh: () => void;
  onOpenCreate: () => void;
  onSelectEnvironment: (envId: string, tab?: string) => void;
  onOpenConnect: (env: Environment) => void;
  onHibernate: (envId: string, force?: boolean) => Promise<void>;
  onResume: (envId: string) => Promise<void>;
  onForceStop: (envId: string) => Promise<void>;
  onDelete: (envId: string, force?: boolean) => Promise<void>;
}

interface DestroyDialogState {
  env: Environment;
  conflictMessage: string | null;
  errorMessage: string | null;
}

export function EnvironmentsView({
  environments,
  projects,
  nodes,
  nowMs,
  hasAuthToken,
  refreshing,
  runBridge,
  onRefresh,
  onOpenCreate,
  onSelectEnvironment,
  onOpenConnect,
  onHibernate,
  onResume,
  onForceStop,
  onDelete,
}: EnvironmentsViewProps) {
  const [query, setQuery] = useState('');
  const [stateFilter, setStateFilter] = useState<StateFilter>('all');
  const [projectFilter, setProjectFilter] = useState('all');
  const [busyById, setBusyById] = useState<Record<string, string>>({});
  const [actionError, setActionError] = useState<string | null>(null);
  const [destroyDialog, setDestroyDialog] = useState<DestroyDialogState | null>(null);
  const [destroying, setDestroying] = useState(false);

  const projectMap = useMemo(() => new Map(projects.map((p) => [p.id, p])), [projects]);
  const nodeMap = useMemo(() => new Map(nodes.map((n) => [n.id, n])), [nodes]);

  const liveEnvs = useMemo(
    () => environments.filter((e) => e.state !== 'destroyed'),
    [environments],
  );

  const summary = useMemo(() => {
    let running = 0;
    let hibernated = 0;
    let livePreviews = 0;
    for (const env of liveEnvs) {
      if (env.state === 'running') {
        running++;
        livePreviews += (env.previews || []).filter((p) => p.active).length;
      } else if (env.state === 'hibernated') {
        hibernated++;
      }
    }
    const onlineLocal = nodes.filter((n) => n.status === 'online' && !isCloudNode(n));
    const freeRamMB = onlineLocal.reduce((acc, n) => acc + (n.capabilities?.memory_free_mb || 0), 0);
    const totalRamMB = onlineLocal.reduce(
      (acc, n) => acc + (n.capabilities?.memory_total_mb || 0),
      0,
    );
    return { running, hibernated, livePreviews, freeRamMB, totalRamMB };
  }, [liveEnvs, nodes]);

  const filtered = useMemo(() => {
    let list = sortEnvironments(liveEnvs);
    if (stateFilter === 'running') {
      list = list.filter((e) => e.state === 'running');
    } else if (stateFilter === 'hibernated') {
      list = list.filter((e) => e.state === 'hibernated' || e.state === 'hibernating');
    } else if (stateFilter === 'creating') {
      list = list.filter((e) => e.state === 'creating' || e.state === 'resuming');
    } else if (stateFilter === 'error') {
      list = list.filter((e) => e.state === 'error');
    }
    if (projectFilter !== 'all') {
      list = list.filter((e) => e.project_id === projectFilter);
    }
    const q = query.trim().toLowerCase();
    if (!q) return list;
    return list.filter((e) => {
      const proj = e.project_id ? projectMap.get(e.project_id)?.name || '' : '';
      const node = e.node_id ? nodeMap.get(e.node_id)?.name || '' : '';
      const repoText = (e.repos || []).map((r) => `${r.name} ${r.branch}`).join(' ');
      return (
        environmentDisplayName(e).toLowerCase().includes(q) ||
        e.slug.toLowerCase().includes(q) ||
        proj.toLowerCase().includes(q) ||
        node.toLowerCase().includes(q) ||
        repoText.toLowerCase().includes(q)
      );
    });
  }, [liveEnvs, stateFilter, projectFilter, query, projectMap, nodeMap]);

  const runEnvAction = async (envId: string, label: string, fn: () => Promise<void>) => {
    setBusyById((prev) => ({ ...prev, [envId]: label }));
    setActionError(null);
    try {
      await fn();
    } catch (err) {
      setActionError(err instanceof Error ? err.message : `Failed to ${label} environment.`);
    } finally {
      setBusyById((prev) => {
        const next = { ...prev };
        delete next[envId];
        return next;
      });
    }
  };

  const handleOpenPreview = async (env: Environment, prev: EnvironmentPreview) => {
    const { primary, isWildcard } = resolvePreviewUrls(prev);
    const needsAuth = isWildcard && hasAuthToken && !env.public_previews;
    if (!needsAuth) {
      window.open(primary, '_blank', 'noopener,noreferrer');
      return;
    }
    try {
      const res = await hubApi.mintPreviewAuthUrl(env.id, prev.id);
      window.open(res.url, '_blank', 'noopener,noreferrer');
    } catch (err) {
      setActionError(err instanceof Error ? err.message : 'Failed to open preview URL.');
    }
  };

  const handleConfirmDestroy = async (force = false) => {
    if (!destroyDialog) return;
    setDestroying(true);
    setDestroyDialog((prev) => (prev ? { ...prev, errorMessage: null } : prev));
    try {
      await onDelete(destroyDialog.env.id, force);
      setDestroyDialog(null);
    } catch (err) {
      if (err instanceof APIError && err.status === 409 && !force) {
        setDestroyDialog((prev) =>
          prev
            ? {
                ...prev,
                conflictMessage:
                  err.message ||
                  'This environment holds an active lease. Force destroy will terminate the lease and remove the VM.',
              }
            : prev,
        );
      } else {
        setDestroyDialog((prev) =>
          prev
            ? {
                ...prev,
                errorMessage: err instanceof Error ? err.message : 'Failed to destroy environment.',
              }
            : prev,
        );
      }
    } finally {
      setDestroying(false);
    }
  };

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      {/* Page Header */}
      <header className="flex flex-wrap items-center justify-between gap-4 border-b border-line-subtle bg-canvas px-6 py-4">
        <div className="min-w-0">
          <h1 className="text-[17px] font-semibold tracking-tight text-ink">Environments</h1>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Isolated VMs and multi-repo workspaces ready for Zero-NAT SSH, remote editors, and live Review Apps.
          </p>
        </div>

        <div className="flex items-center gap-2">
          <Button
            variant="ghost"
            size="sm"
            iconOnly
            onClick={onRefresh}
            aria-label="Refresh environments"
            title="Refresh"
            icon={<RefreshCw className={`h-4 w-4 ${refreshing ? 'animate-spin' : ''}`} />}
          />
          <Button
            variant="primary"
            size="sm"
            onClick={onOpenCreate}
            icon={<Plus className="h-3.5 w-3.5" />}
            title="New environment (⌘N)"
          >
            New Environment
          </Button>
        </div>
      </header>

      <div className="flex-1 overflow-y-auto px-6 py-5">
        <div className="mx-auto max-w-6xl space-y-5">
          {/* 4-Metric Infrastructure Strip */}
          <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
            <div className="rounded-xl border border-line-subtle bg-surface px-4 py-3">
              <div className="text-[11.5px] font-medium text-ink-secondary">Running</div>
              <div className="mt-1 flex items-baseline gap-1.5 font-mono text-[19px] font-semibold tabular-nums">
                <span className={summary.running > 0 ? 'text-status-success' : 'text-ink-muted'}>
                  {summary.running}
                </span>
                <span className="text-[12px] font-normal text-ink-muted">
                  / {liveEnvs.length} total
                </span>
              </div>
            </div>

            <div className="rounded-xl border border-line-subtle bg-surface px-4 py-3">
              <div className="text-[11.5px] font-medium text-ink-secondary">Hibernated</div>
              <div className="mt-1 flex items-baseline gap-1.5 font-mono text-[19px] font-semibold text-ink tabular-nums">
                <span className={summary.hibernated > 0 ? 'text-status-paused' : 'text-ink-muted'}>
                  {summary.hibernated}
                </span>
                <span className="text-[12px] font-normal text-ink-muted">0 MB RAM</span>
              </div>
            </div>

            <div className="rounded-xl border border-line-subtle bg-surface px-4 py-3">
              <div className="text-[11.5px] font-medium text-ink-secondary">Live Previews</div>
              <div className="mt-1 font-mono text-[19px] font-semibold text-ink tabular-nums">
                {summary.livePreviews}
              </div>
            </div>

            <div className="rounded-xl border border-line-subtle bg-surface px-4 py-3">
              <div className="text-[11.5px] font-medium text-ink-secondary">Fleet free RAM</div>
              <div className="mt-1 flex items-baseline gap-1.5 font-mono text-[19px] font-semibold text-ink tabular-nums">
                <span>{formatMemMB(summary.freeRamMB)}</span>
                {summary.totalRamMB > 0 && (
                  <span className="text-[12px] font-normal text-ink-muted">
                    / {formatMemMB(summary.totalRamMB)}
                  </span>
                )}
              </div>
            </div>
          </div>

          {actionError && (
            <div className="flex items-center justify-between gap-2 rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
              <span className="min-w-0 flex-1">{actionError}</span>
              <button
                type="button"
                onClick={() => setActionError(null)}
                className="rounded p-0.5 hover:bg-status-danger/15 cursor-pointer"
                aria-label="Dismiss error"
              >
                <X className="h-3.5 w-3.5" />
              </button>
            </div>
          )}

          {/* Filter & Search Toolbar */}
          {liveEnvs.length > 0 && (
            <div className="flex flex-wrap items-center justify-between gap-3">
              <div className="flex flex-wrap items-center gap-1" role="tablist" aria-label="Filter environments by state">
                {(
                  [
                    { id: 'all', label: 'All' },
                    { id: 'running', label: 'Running' },
                    { id: 'hibernated', label: 'Hibernated' },
                    { id: 'creating', label: 'Creating' },
                    { id: 'error', label: 'Error' },
                  ] as const
                ).map((item) => {
                  const active = stateFilter === item.id;
                  return (
                    <button
                      key={item.id}
                      type="button"
                      role="tab"
                      aria-selected={active}
                      onClick={() => setStateFilter(item.id)}
                      className={`rounded-md px-2.5 py-1 text-[12px] font-medium transition-colors cursor-pointer ${
                        active
                          ? 'bg-elevated text-ink'
                          : 'text-ink-secondary hover:bg-elevated/50 hover:text-ink'
                      }`}
                    >
                      {item.label}
                    </button>
                  );
                })}
              </div>

              <div className="flex flex-wrap items-center gap-2">
                {projects.length > 0 && (
                  <div className="w-44">
                    <Select
                      aria-label="Filter by project"
                      value={projectFilter}
                      onChange={(e) => setProjectFilter(e.target.value)}
                    >
                      <option value="all">All projects</option>
                      {projects.map((p) => (
                        <option key={p.id} value={p.id}>
                          {p.name}
                        </option>
                      ))}
                    </Select>
                  </div>
                )}

                <div className="relative w-56">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-ink-muted" />
                  <input
                    type="text"
                    value={query}
                    onChange={(e) => setQuery(e.target.value)}
                    placeholder="Search environments…"
                    aria-label="Search environments"
                    className="h-9 w-full rounded-lg border border-line bg-surface pl-8 pr-7 text-[12.5px] text-ink placeholder:text-ink-muted focus:border-accent focus:outline-none"
                  />
                  {query && (
                    <button
                      type="button"
                      onClick={() => setQuery('')}
                      aria-label="Clear search"
                      className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-ink-muted hover:text-ink cursor-pointer"
                    >
                      <X className="h-3 w-3" />
                    </button>
                  )}
                </div>
              </div>
            </div>
          )}

          {/* Environments List or Empty State */}
          {liveEnvs.length === 0 ? (
            <div className="rounded-xl border border-dashed border-line bg-surface/60">
              <EmptyState
                icon={<Box className="h-5 w-5" />}
                title="No environments yet"
                description="Spin up an isolated dev environment from a multi-repo blueprint — ready in seconds from a Golden Snapshot."
                action={
                  <Button
                    variant="primary"
                    size="md"
                    onClick={onOpenCreate}
                    icon={<Plus className="h-4 w-4" />}
                  >
                    New Environment
                  </Button>
                }
              />
            </div>
          ) : filtered.length === 0 ? (
            <div className="rounded-xl border border-line bg-surface">
              <EmptyState
                compact
                icon={<Box className="h-4 w-4" />}
                title="No matching environments"
                description="Try adjusting your state, project, or search filter."
              />
            </div>
          ) : (
            <div className="space-y-2.5">
              {filtered.map((env) => {
                const project = env.project_id ? projectMap.get(env.project_id) : undefined;
                const node = env.node_id ? nodeMap.get(env.node_id) : undefined;
                const busy = busyById[env.id];
                const isRunning = env.state === 'running';
                const isHibernated = env.state === 'hibernated';
                const canWake = isHibernated || env.state === 'error';
                const isTransitional =
                  env.state === 'creating' ||
                  env.state === 'resuming' ||
                  env.state === 'hibernating' ||
                  env.state === 'destroying' ||
                  Boolean(busy);
                const linkedRun = runBridge?.activeRunByEnvId?.[env.id];
                const hasExclusiveAutoLease =
                  env.lease?.mode === 'exclusive' &&
                  (env.lease.owner_type === 'autonomous' || env.lease.owner_type === 'automation');
                const linkedRunId =
                  linkedRun?.runId || (hasExclusiveAutoLease ? env.lease?.owner_id : '') || '';
                const hasLinkedRun = Boolean(runBridge && linkedRunId);
                const hasActiveRun = Boolean(linkedRun?.isActive || hasExclusiveAutoLease);
                const runNeedsHuman = Boolean(linkedRun?.needsAttention);
                const activePreviews = (env.previews || []).filter((p) => p.active);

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
                    icon: <Terminal className="h-3.5 w-3.5" />,
                    disabled: env.state === 'destroying',
                    onSelect: () => onSelectEnvironment(env.id, 'terminal'),
                  },
                ];

                if (isRunning || env.state === 'hibernating') {
                  overflowItems.push({
                    id: 'hibernate',
                    label:
                      env.state === 'hibernating' || busy === 'hibernating'
                        ? 'Hibernating…'
                        : 'Hibernate (0 MB RAM)',
                    icon: <Pause className="h-3.5 w-3.5" />,
                    separatorBefore: true,
                    disabled: isTransitional,
                    onSelect: () =>
                      void runEnvAction(env.id, 'hibernating', () => onHibernate(env.id, false)),
                  });
                  if (isRunning) {
                    overflowItems.push({
                      id: 'force-stop',
                      label:
                        busy === 'stopping'
                          ? 'Stopping…'
                          : 'Force Stop (to Hibernated)',
                      icon: <Square className="h-3.5 w-3.5" />,
                      disabled: isTransitional,
                      onSelect: () =>
                        void runEnvAction(env.id, 'stopping', () => onForceStop(env.id)),
                    });
                  }
                } else if (canWake || env.state === 'resuming') {
                  overflowItems.push({
                    id: 'resume',
                    label:
                      env.state === 'resuming' || busy === 'resuming'
                        ? 'Resuming…'
                        : 'Resume environment',
                    icon: <Play className="h-3.5 w-3.5" />,
                    separatorBefore: true,
                    disabled: isTransitional,
                    onSelect: () =>
                      void runEnvAction(env.id, 'resuming', () => onResume(env.id)),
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
                  disabled: env.state === 'destroying' || Boolean(busy),
                  onSelect: () =>
                    setDestroyDialog({ env, conflictMessage: null, errorMessage: null }),
                });

                return (
                  <article
                    key={env.id}
                    className="group rounded-xl border border-line bg-surface px-4 py-3.5 transition-colors hover:border-line-strong"
                  >
                    <div className="flex flex-wrap items-start justify-between gap-3">
                      {/* Left: Title + State + Metadata */}
                      <div className="min-w-0 flex-1 space-y-1.5">
                        <div className="flex flex-wrap items-center gap-2">
                          <button
                            type="button"
                            onClick={() => onSelectEnvironment(env.id)}
                            className="truncate text-left text-[14px] font-semibold tracking-tight text-ink transition-colors cursor-pointer hover:text-accent"
                          >
                            {environmentDisplayName(env)}
                          </button>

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

                          {env.public_previews && (
                            <Badge tone="info" size="sm">
                              <Globe className="h-2.5 w-2.5" />
                              Public preview
                            </Badge>
                          )}
                        </div>

                        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[12px] text-ink-secondary">
                          {project && (
                            <span className="inline-flex items-center gap-1 font-medium text-ink-secondary">
                              <FolderGit2 className="h-3.5 w-3.5 text-ink-muted" />
                              {project.name}
                            </span>
                          )}

                          {env.repos && env.repos.length > 0 && (
                            <span className="truncate font-mono text-[11.5px] text-ink-muted">
                              {env.repos
                                .slice(0, 3)
                                .map((r) => `${r.name}:${r.branch}`)
                                .join(', ')}
                              {env.repos.length > 3 ? ` +${env.repos.length - 3}` : ''}
                            </span>
                          )}

                          <span className="inline-flex items-center gap-1 font-mono text-[11.5px] text-ink-muted">
                            <Server className="h-3 w-3" />
                            {node
                              ? `${node.name} (${nodeDriverLabel(node)})`
                              : env.provider || 'Auto'}
                          </span>

                          <span className="font-mono text-[11.5px] text-ink-muted tabular-nums">
                            {isHibernated
                              ? '0 MB RAM'
                              : `${env.vcpu} vCPU · ${formatMemMB(env.memory_mb)}`}
                          </span>

                          <span className="font-mono text-[11px] text-ink-muted tabular-nums">
                            {formatRelativeTime(
                              env.last_activity_at || env.started_at || env.created_at,
                              nowMs,
                            )}
                          </span>
                        </div>

                        {/* Inline Review App Preview Pills */}
                        {isRunning && activePreviews.length > 0 && (
                          <div className="flex flex-wrap items-center gap-1.5 pt-1">
                            {activePreviews.map((prev) => (
                              <button
                                key={prev.id || `${env.id}-${prev.vm_port}`}
                                type="button"
                                onClick={(e) => {
                                  e.stopPropagation();
                                  void handleOpenPreview(env, prev);
                                }}
                                className="inline-flex items-center gap-1.5 rounded-md border border-line bg-rail/70 px-2 py-0.5 font-mono text-[11px] text-ink transition-colors cursor-pointer hover:border-line-strong hover:bg-elevated"
                                title={prev.url || prev.fallback_url || `Port ${prev.vm_port}`}
                              >
                                <StatusDot
                                  tone={prev.healthy === false ? 'attention' : 'success'}
                                  size="sm"
                                />
                                <span>{prev.name || 'preview'}</span>
                                <span className="text-ink-muted">:{prev.vm_port}</span>
                                <ExternalLink className="h-2.5 w-2.5 text-ink-muted" />
                              </button>
                            ))}
                          </div>
                        )}
                      </div>

                      {/* Right: 1-Click Action Strip */}
                      <div className="flex shrink-0 items-center gap-1.5">
                        {busy && hasLinkedRun && (
                          <span
                            className="inline-flex items-center gap-1 rounded-md px-1.5 py-1 text-[11px] font-medium text-ink-muted"
                            aria-live="polite"
                          >
                            <Loader2 className="h-3 w-3 animate-spin" />
                            <span className="capitalize">{busy}…</span>
                          </span>
                        )}

                        {hasLinkedRun && runBridge ? (
                          <Button
                            variant="primary"
                            size="xs"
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
                            <ArrowRight className="h-3 w-3" />
                          </Button>
                        ) : isRunning ? (
                          <Button
                            variant="primary"
                            size="xs"
                            onClick={(e) => {
                              e.stopPropagation();
                              onOpenConnect(env);
                            }}
                            icon={<Plug className="h-3.5 w-3.5" />}
                          >
                            Connect
                          </Button>
                        ) : canWake ? (
                          <Button
                            variant="primary"
                            size="xs"
                            loading={busy === 'resuming'}
                            disabled={Boolean(busy)}
                            onClick={(e) => {
                              e.stopPropagation();
                              void runEnvAction(env.id, 'resuming', () => onResume(env.id));
                            }}
                            icon={<Play className="h-3 w-3 fill-current" />}
                          >
                            Resume
                          </Button>
                        ) : (
                          <Button
                            variant="secondary"
                            size="xs"
                            onClick={(e) => {
                              e.stopPropagation();
                              onSelectEnvironment(env.id);
                            }}
                          >
                            Inspect
                          </Button>
                        )}

                        <DropdownMenu
                          items={overflowItems}
                          ariaLabel={`Actions for ${environmentDisplayName(env)}`}
                        />
                      </div>
                    </div>
                  </article>
                );
              })}
            </div>
          )}
        </div>
      </div>

      {/* Destroy Environment Confirmation Dialog */}
      <Dialog
        open={Boolean(destroyDialog)}
        onClose={() => {
          if (!destroying) setDestroyDialog(null);
        }}
        closeOnBackdrop={!destroying}
        size="sm"
        title={
          destroyDialog
            ? `Destroy ${environmentDisplayName(destroyDialog.env)}?`
            : 'Destroy environment'
        }
        description="This permanently stops the VM and deletes its local disk."
        footer={
          <>
            <Button
              variant="secondary"
              size="sm"
              disabled={destroying}
              onClick={() => setDestroyDialog(null)}
            >
              Cancel
            </Button>
            <Button
              variant="danger"
              size="sm"
              loading={destroying}
              onClick={() => void handleConfirmDestroy(Boolean(destroyDialog?.conflictMessage))}
              icon={<Trash2 className="h-3.5 w-3.5" />}
            >
              {destroyDialog?.conflictMessage ? 'Force destroy' : 'Destroy'}
            </Button>
          </>
        }
      >
        <div className="space-y-3 text-[13px] text-ink-secondary">
          <p>
            Unpushed commits and uncommitted changes inside{' '}
            <code className="font-mono text-ink">/workspace</code> will be permanently lost.
          </p>
          {destroyDialog?.env.state === 'hibernated' && (
            <div className="flex items-center gap-2 rounded-lg border border-line-subtle bg-rail/60 px-3 py-2 text-[12px]">
              <Moon className="h-3.5 w-3.5 text-status-paused" />
              <span>This environment is currently hibernated using 0 MB RAM.</span>
            </div>
          )}
          {destroyDialog?.conflictMessage && (
            <div className="flex items-start gap-2 rounded-lg border border-status-attention/35 bg-status-attention-soft px-3 py-2.5 text-[12px] text-status-attention">
              <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
              <span className="leading-snug">{destroyDialog.conflictMessage}</span>
            </div>
          )}
          {destroyDialog?.errorMessage && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2.5 text-[12px] text-status-danger">
              {destroyDialog.errorMessage}
            </div>
          )}
        </div>
      </Dialog>
    </div>
  );
}
