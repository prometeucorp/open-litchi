import { useEffect, useState } from 'react';
import {
  AlertTriangle,
  ArrowUpCircle,
  CheckCircle2,
  Cpu,
  HardDrive,
  Layers,
  Plus,
  RefreshCw,
  RotateCcw,
  Server,
  Trash2,
  X,
} from 'lucide-react';
import type { Node, NodeCapabilities, ServerInfo, Session } from '../types/api';
import { APIError, api } from '../lib/api';
import { formatBytes, formatMemMB, formatRelativeTime } from '../lib/format';
import {
  Button,
  Dialog,
  DropdownMenu,
  EmptyState,
  ProgressBar,
  StatusDot,
  type DropdownMenuItem,
} from './ui';

interface NodeFeedback {
  kind: 'info' | 'error';
  message: string;
  targetVersion?: string;
}

interface PendingImageTrigger {
  mode: 'download' | 'rebuild';
  startedAt: number;
}

interface RemoveDialogState {
  node: Node;
  conflictMessage: string | null;
  errorMessage: string | null;
}

function isReleaseVersion(v?: string): boolean {
  const clean = (v || '').trim().toLowerCase();
  return clean.length > 0 && clean !== 'dev' && clean !== 'unknown' && clean !== 'none';
}

function normalizeVersion(v: string): string {
  return v.trim().replace(/^v/i, '');
}

function formatVersion(v: string): string {
  const clean = v.trim();
  return clean && /^\d/.test(clean) ? `v${clean}` : clean;
}

function isVersionNewer(target?: string, current?: string): boolean {
  if (!isReleaseVersion(target) || !isReleaseVersion(current)) return false;
  const t = normalizeVersion(target!);
  const c = normalizeVersion(current!);
  if (t === c) return false;
  const re = /^(\d+)\.(\d+)\.(\d+)(?:-(.+))?$/;
  const tm = t.match(re);
  const cm = c.match(re);
  if (tm && cm) {
    for (let i = 1; i <= 3; i++) {
      if (Number(tm[i]) !== Number(cm[i])) return Number(tm[i]) > Number(cm[i]);
    }
    if (!tm[4] && cm[4]) return true;
    if (tm[4] && !cm[4]) return false;
    return tm[4] !== cm[4];
  }
  return true;
}

function describeImageProgress(
  caps: NodeCapabilities | undefined,
  pendingMode?: 'download' | 'rebuild',
): { label: string; value?: number; valueLabel?: string; indeterminate: boolean } {
  const phase = (caps?.base_image_phase || '').trim().toLowerCase();
  const downloaded = caps?.base_image_downloaded_bytes ?? 0;
  const total = caps?.base_image_total_bytes ?? 0;
  const rawPct = caps?.base_image_progress_pct;

  if (phase === 'downloading') {
    if (total > 0) {
      const pct = Math.max(
        0,
        Math.min(
          100,
          Math.round(
            typeof rawPct === 'number' && Number.isFinite(rawPct)
              ? rawPct
              : (downloaded / total) * 100,
          ),
        ),
      );
      return {
        label: 'Downloading VM image…',
        value: pct,
        valueLabel: `${formatBytes(downloaded)} / ${formatBytes(total)} · ${pct}%`,
        indeterminate: false,
      };
    }
    if (typeof rawPct === 'number' && Number.isFinite(rawPct) && rawPct > 0) {
      const pct = Math.max(0, Math.min(100, Math.round(rawPct)));
      return { label: 'Downloading VM image…', value: pct, valueLabel: `${pct}%`, indeterminate: false };
    }
    return {
      label: 'Downloading VM image…',
      valueLabel: downloaded > 0 ? formatBytes(downloaded) : undefined,
      indeterminate: true,
    };
  }
  if (phase === 'verifying') return { label: 'Verifying SHA-256 checksum…', indeterminate: true };
  if (phase === 'importing') return { label: 'Importing VM image…', indeterminate: true };
  if (phase === 'building') return { label: 'Building VM image locally…', indeterminate: true };
  return {
    label: pendingMode === 'rebuild' ? 'Building VM image locally…' : 'Starting VM image download…',
    indeterminate: true,
  };
}

interface MachineCardProps {
  node: Node;
  serverVersion: string;
  nowMs: number;
  isUpdatingDaemon: boolean;
  pendingImage?: PendingImageTrigger;
  feedback?: NodeFeedback;
  onUpdateDaemon: (node: Node) => void;
  onUpdateBaseImage: (node: Node, rebuildLocally: boolean) => void;
  onRequestRemove: (node: Node) => void;
  onDismissFeedback: (nodeId: string) => void;
}

function MachineCard({
  node,
  serverVersion,
  nowMs,
  isUpdatingDaemon,
  pendingImage,
  feedback,
  onUpdateDaemon,
  onUpdateBaseImage,
  onRequestRemove,
  onDismissFeedback,
}: MachineCardProps) {
  const online = node.status === 'online';
  const caps = node.capabilities;
  const memTotal = caps?.memory_total_mb || 0;
  const memFree = caps?.memory_free_mb || 0;
  const memPct = memTotal > 0 ? Math.min(100, Math.round(((memTotal - memFree) / memTotal) * 100)) : 0;

  const nodeVersion = caps?.version?.trim() || '';
  const daemonUpdateAvailable = isVersionNewer(serverVersion, nodeVersion);
  const baseImageReady = Boolean(caps?.base_image_ready);
  const baseImageVersion = caps?.base_image_version?.trim() || '';
  const imageVersionMismatch =
    baseImageReady &&
    isReleaseVersion(serverVersion) &&
    (!isReleaseVersion(baseImageVersion) ||
      normalizeVersion(baseImageVersion) !== normalizeVersion(serverVersion));
  const imageNeedsUpdate = !baseImageReady || imageVersionMismatch;

  const isImageUpdating = Boolean(caps?.base_image_updating) || Boolean(pendingImage);
  const hasImageError =
    !isImageUpdating && (caps?.base_image_phase === 'error' || Boolean(caps?.base_image_error));
  const imageProgress = isImageUpdating ? describeImageProgress(caps, pendingImage?.mode) : null;

  const metaParts: string[] = [];
  const platform = [caps?.os, caps?.arch].filter(Boolean).join('/');
  if (platform) metaParts.push(platform);
  if (nodeVersion) metaParts.push(formatVersion(nodeVersion));
  if (!online) {
    metaParts.push(
      node.last_heartbeat_at
        ? `Offline · last seen ${formatRelativeTime(node.last_heartbeat_at, nowMs)}`
        : 'Offline',
    );
  }

  const menuItems: DropdownMenuItem[] = [
    {
      id: 'update-daemon',
      label: 'Update daemon',
      icon: <ArrowUpCircle className="h-3.5 w-3.5" />,
      shortcut: isImageUpdating
        ? 'Wait for VM image update to finish'
        : daemonUpdateAvailable
          ? formatVersion(serverVersion)
          : undefined,
      disabled: !online || isUpdatingDaemon || isImageUpdating,
      onSelect: () => onUpdateDaemon(node),
    },
    {
      id: 'update-image',
      label: 'Update VM image',
      icon: <Layers className="h-3.5 w-3.5" />,
      disabled: !online || isImageUpdating || isUpdatingDaemon,
      onSelect: () => onUpdateBaseImage(node, false),
    },
    {
      id: 'rebuild-image',
      label: 'Rebuild VM image locally',
      icon: <RotateCcw className="h-3.5 w-3.5" />,
      disabled: !online || isImageUpdating || isUpdatingDaemon,
      onSelect: () => onUpdateBaseImage(node, true),
    },
    {
      id: 'remove',
      label: 'Remove machine',
      icon: <Trash2 className="h-3.5 w-3.5" />,
      danger: true,
      separatorBefore: true,
      onSelect: () => onRequestRemove(node),
    },
  ];

  return (
    <article
      className={`flex flex-col rounded-xl border p-4 transition-colors ${
        online ? 'border-line bg-surface' : 'border-line-subtle bg-surface/65 opacity-80'
      }`}
    >
      {/* Top Row */}
      <div className="flex items-start justify-between gap-3">
        <div className="min-w-0">
          <div className="flex items-center gap-2">
            <StatusDot tone={online ? 'success' : 'neutral'} size="md" label={online ? 'Online' : 'Offline'} />
            <h2 className="truncate text-[14px] font-semibold tracking-tight text-ink">{node.name}</h2>
          </div>
          {metaParts.length > 0 && (
            <p className="mt-1 truncate pl-4 font-mono text-[11.5px] text-ink-muted">
              {metaParts.join(' · ')}
            </p>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          {online && !isImageUpdating && (daemonUpdateAvailable || imageNeedsUpdate) && (
            daemonUpdateAvailable ? (
              <Button
                variant="secondary"
                size="xs"
                loading={isUpdatingDaemon}
                icon={<ArrowUpCircle className="h-3.5 w-3.5" />}
                title={`Update daemon to ${formatVersion(serverVersion)}`}
                onClick={() => onUpdateDaemon(node)}
              >
                Update
              </Button>
            ) : (
              <Button
                variant="secondary"
                size="xs"
                icon={<Layers className="h-3.5 w-3.5" />}
                onClick={() => onUpdateBaseImage(node, false)}
              >
                Update VM image
              </Button>
            )
          )}
          <DropdownMenu items={menuItems} ariaLabel={`Actions for ${node.name}`} />
        </div>
      </div>

      {/* Resource Bar & Inline CPU / Disk */}
      <div className="mt-4">
        <ProgressBar
          label="Memory"
          valueLabel={`${formatMemMB(memFree)} free of ${formatMemMB(memTotal)}`}
          value={memPct}
          size="sm"
          tone={memPct > 85 ? 'danger' : memPct > 65 ? 'attention' : 'neutral'}
        />
        <div className="mt-2.5 flex flex-wrap items-center gap-x-4 gap-y-1 text-[12px] text-ink-secondary tabular-nums">
          <span className="inline-flex items-center gap-1.5">
            <Cpu className="h-3.5 w-3.5 text-ink-muted" />
            {caps?.cpu_cores ?? 0} vCPU
          </span>
          <span className="inline-flex items-center gap-1.5">
            <HardDrive className="h-3.5 w-3.5 text-ink-muted" />
            {caps?.disk_free_gb ?? 0} GB free
          </span>
          {(caps?.active_sessions ?? 0) > 0 && (
            <span className="text-ink-muted">
              {caps.active_sessions} {caps.active_sessions === 1 ? 'active VM' : 'active VMs'}
            </span>
          )}
        </div>
      </div>

      {/* VM Image Status & Live Progress */}
      <div className="mt-3.5 border-t border-line-subtle pt-3">
        {imageProgress ? (
          <div className="rounded-lg border border-line bg-rail/70 px-3 py-2.5">
            <ProgressBar
              label={imageProgress.label}
              valueLabel={imageProgress.valueLabel}
              value={imageProgress.value}
              indeterminate={imageProgress.indeterminate}
              tone="info"
              size="sm"
            />
          </div>
        ) : hasImageError ? (
          <div className="flex items-start justify-between gap-3 rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2.5 text-[12px] text-status-danger">
            <div className="flex min-w-0 items-start gap-2">
              <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
              <span className="break-words leading-snug">
                {caps?.base_image_error || 'VM image update failed.'}
              </span>
            </div>
            <Button variant="secondary" size="xs" disabled={!online} onClick={() => onUpdateBaseImage(node, false)}>
              Retry
            </Button>
          </div>
        ) : (
          <div className="flex flex-wrap items-center justify-between gap-2 text-[12px]">
            {baseImageReady ? (
              <span className="inline-flex items-center gap-1.5 text-ink-secondary">
                <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-status-success" />
                <span>VM image ready</span>
                {baseImageVersion && (
                  <span className="font-mono text-[11.5px] text-ink-muted">
                    {formatVersion(baseImageVersion)}
                  </span>
                )}
              </span>
            ) : (
              <span className="inline-flex items-center gap-1.5 text-status-attention">
                <AlertTriangle className="h-3.5 w-3.5 shrink-0" />
                <span>VM image not installed</span>
              </span>
            )}
            {imageVersionMismatch && isReleaseVersion(serverVersion) && (
              <span className="text-[11.5px] font-medium text-status-attention">
                Update available → {formatVersion(serverVersion)}
              </span>
            )}
          </div>
        )}
      </div>

      {/* Inline Feedback */}
      {feedback && (
        <div
          className={`mt-3 flex items-start justify-between gap-2 rounded-lg border px-3 py-2 text-[12px] ${
            feedback.kind === 'error'
              ? 'border-status-danger/30 bg-status-danger-soft text-status-danger'
              : 'border-status-info/25 bg-status-info-soft text-status-info'
          }`}
        >
          <span className="min-w-0 flex-1 break-words leading-snug">{feedback.message}</span>
          <button
            type="button"
            onClick={() => onDismissFeedback(node.id)}
            className="shrink-0 rounded p-0.5 opacity-75 transition-opacity hover:opacity-100 cursor-pointer"
            aria-label="Dismiss notice"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      )}
    </article>
  );
}

export interface FleetModalProps {
  nodes: Node[];
  sessions?: Session[];
  serverInfo: ServerInfo | null;
  nowMs: number;
  refreshing: boolean;
  onRefresh: () => void;
  onOpenNewSession?: () => void;
  onOpenAddNode: () => void;
  onSelectSession?: (id: string) => void;
}

export function FleetModal({
  nodes,
  serverInfo,
  nowMs,
  refreshing,
  onRefresh,
  onOpenAddNode,
}: FleetModalProps) {
  const [updatingDaemon, setUpdatingDaemon] = useState<Record<string, boolean>>({});
  const [pendingImageStart, setPendingImageStart] = useState<Record<string, PendingImageTrigger>>({});
  const [feedbackByNode, setFeedbackByNode] = useState<Record<string, NodeFeedback>>({});
  const [removeDialog, setRemoveDialog] = useState<RemoveDialogState | null>(null);
  const [removingNode, setRemovingNode] = useState(false);

  // Sync optimistic state with live heartbeat telemetry
  useEffect(() => {
    setPendingImageStart((prev) => {
      const ids = Object.keys(prev);
      if (ids.length === 0) return prev;
      let changed = false;
      const next = { ...prev };
      const now = Date.now();
      for (const id of ids) {
        const caps = nodes.find((n) => n.id === id)?.capabilities;
        if (!caps || caps.base_image_updating || caps.base_image_phase === 'error' || now - prev[id].startedAt > 20_000) {
          delete next[id];
          changed = true;
        }
      }
      return changed ? next : prev;
    });

    setFeedbackByNode((prev) => {
      const ids = Object.keys(prev);
      if (ids.length === 0) return prev;
      let changed = false;
      const next = { ...prev };
      for (const id of ids) {
        const fb = prev[id];
        if (!fb.targetVersion) continue;
        const node = nodes.find((n) => n.id === id);
        if (
          node?.status === 'online' &&
          node.capabilities?.version &&
          normalizeVersion(node.capabilities.version) === normalizeVersion(fb.targetVersion)
        ) {
          delete next[id];
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  }, [nodes, nowMs]);

  const clearFeedback = (nodeId: string) => {
    setFeedbackByNode((prev) => {
      if (!(nodeId in prev)) return prev;
      const next = { ...prev };
      delete next[nodeId];
      return next;
    });
  };

  const handleUpdateDaemon = async (node: Node) => {
    setUpdatingDaemon((prev) => ({ ...prev, [node.id]: true }));
    clearFeedback(node.id);
    try {
      const ver = serverInfo?.version?.trim() || '';
      const hasRelease = isReleaseVersion(ver);
      await api.updateNode(node.id, hasRelease ? { version: ver } : {});
      setFeedbackByNode((prev) => ({
        ...prev,
        [node.id]: {
          kind: 'info',
          message: hasRelease
            ? `Updating daemon to ${formatVersion(ver)}… reconnecting`
            : 'Updating daemon… reconnecting',
          targetVersion: hasRelease ? ver : undefined,
        },
      }));
      window.setTimeout(() => onRefresh(), 1500);
    } catch (err) {
      setFeedbackByNode((prev) => ({
        ...prev,
        [node.id]: {
          kind: 'error',
          message: err instanceof Error ? err.message : 'Failed to start daemon update.',
        },
      }));
    } finally {
      setUpdatingDaemon((prev) => ({ ...prev, [node.id]: false }));
    }
  };

  const handleUpdateBaseImage = async (node: Node, rebuildLocally: boolean) => {
    clearFeedback(node.id);
    setPendingImageStart((prev) => ({
      ...prev,
      [node.id]: { mode: rebuildLocally ? 'rebuild' : 'download', startedAt: Date.now() },
    }));
    try {
      const ver = serverInfo?.version?.trim() || '';
      const payload = rebuildLocally
        ? { rebuild_locally: true }
        : isReleaseVersion(ver)
          ? { version: ver }
          : {};
      await api.updateNodeBaseImage(node.id, payload);
      window.setTimeout(() => onRefresh(), 1500);
    } catch (err) {
      setPendingImageStart((prev) => {
        const next = { ...prev };
        delete next[node.id];
        return next;
      });
      setFeedbackByNode((prev) => ({
        ...prev,
        [node.id]: {
          kind: 'error',
          message: err instanceof Error ? err.message : 'Failed to start VM image update.',
        },
      }));
    }
  };

  const handleConfirmRemove = async (force = false) => {
    if (!removeDialog) return;
    const target = removeDialog.node;
    setRemovingNode(true);
    setRemoveDialog((prev) => (prev ? { ...prev, errorMessage: null } : prev));
    try {
      await api.deleteNode(target.id, force);
      setRemoveDialog(null);
      clearFeedback(target.id);
      onRefresh();
    } catch (err) {
      if (err instanceof APIError && err.status === 409 && !force) {
        setRemoveDialog((prev) =>
          prev
            ? {
                ...prev,
                conflictMessage:
                  err.message || 'This machine has active sessions. Stop them first or force remove.',
              }
            : prev,
        );
      } else {
        setRemoveDialog((prev) =>
          prev
            ? { ...prev, errorMessage: err instanceof Error ? err.message : 'Failed to remove machine.' }
            : prev,
        );
      }
    } finally {
      setRemovingNode(false);
    }
  };

  const onlineNodes = nodes.filter((n) => n.status === 'online');
  const totalCores = onlineNodes.reduce((acc, n) => acc + (n.capabilities?.cpu_cores || 0), 0);
  const totalRamMB = onlineNodes.reduce((acc, n) => acc + (n.capabilities?.memory_total_mb || 0), 0);
  const freeRamMB = onlineNodes.reduce((acc, n) => acc + (n.capabilities?.memory_free_mb || 0), 0);
  const activeVMs = onlineNodes.reduce((acc, n) => acc + (n.capabilities?.active_sessions || 0), 0);
  const serverVersion = serverInfo?.version?.trim() || '';

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      <header className="flex flex-wrap items-center justify-between gap-4 border-b border-line-subtle bg-canvas px-6 py-4">
        <div className="min-w-0">
          <h1 className="text-[17px] font-semibold tracking-tight text-ink">Machines</h1>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Connect any Linux machine — cloud VM, workstation, or home server.
          </p>
        </div>

        <div className="flex items-center gap-2">
          <Button
            variant="ghost"
            size="sm"
            iconOnly
            onClick={onRefresh}
            aria-label="Refresh machines"
            title="Refresh"
            icon={<RefreshCw className={`h-4 w-4 ${refreshing ? 'animate-spin' : ''}`} />}
          />
          <Button variant="primary" size="sm" onClick={onOpenAddNode} icon={<Plus className="h-3.5 w-3.5" />}>
            Add Machine
          </Button>
        </div>
      </header>

      <div className="flex-1 overflow-y-auto px-6 py-5">
        <div className="mx-auto max-w-6xl space-y-5">
          {/* Compact Summary Strip */}
          <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
            <div className="rounded-xl border border-line-subtle bg-surface px-4 py-3">
              <div className="text-[11.5px] font-medium text-ink-secondary">Online</div>
              <div className="mt-1 flex items-baseline gap-1.5 font-mono text-[19px] font-semibold tabular-nums">
                <span className={onlineNodes.length > 0 ? 'text-status-success' : 'text-ink-muted'}>
                  {onlineNodes.length}
                </span>
                <span className="text-[12.5px] font-normal text-ink-muted">/ {nodes.length}</span>
              </div>
            </div>

            <div className="rounded-xl border border-line-subtle bg-surface px-4 py-3">
              <div className="text-[11.5px] font-medium text-ink-secondary">Memory available</div>
              <div className="mt-1 flex items-baseline gap-1.5 font-mono text-[19px] font-semibold text-ink tabular-nums">
                <span>{formatMemMB(freeRamMB)}</span>
                {totalRamMB > 0 && (
                  <span className="text-[12px] font-normal text-ink-muted">/ {formatMemMB(totalRamMB)}</span>
                )}
              </div>
            </div>

            <div className="rounded-xl border border-line-subtle bg-surface px-4 py-3">
              <div className="text-[11.5px] font-medium text-ink-secondary">CPU cores</div>
              <div className="mt-1 font-mono text-[19px] font-semibold text-ink tabular-nums">{totalCores}</div>
            </div>

            <div className="rounded-xl border border-line-subtle bg-surface px-4 py-3">
              <div className="text-[11.5px] font-medium text-ink-secondary">Active VMs</div>
              <div className="mt-1 font-mono text-[19px] font-semibold text-ink tabular-nums">{activeVMs}</div>
            </div>
          </div>

          {/* Machine Grid / Empty State */}
          {nodes.length === 0 ? (
            <div className="rounded-xl border border-dashed border-line bg-surface/60">
              <EmptyState
                icon={<Server className="h-5 w-5" />}
                title="No machines connected"
                description="Connect a Linux machine to run isolated agent environments."
                action={
                  <Button variant="primary" size="sm" onClick={onOpenAddNode} icon={<Plus className="h-3.5 w-3.5" />}>
                    Add Machine
                  </Button>
                }
              />
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
              {nodes.map((node) => (
                <MachineCard
                  key={node.id}
                  node={node}
                  serverVersion={serverVersion}
                  nowMs={nowMs}
                  isUpdatingDaemon={Boolean(updatingDaemon[node.id])}
                  pendingImage={pendingImageStart[node.id]}
                  feedback={feedbackByNode[node.id]}
                  onUpdateDaemon={(n) => void handleUpdateDaemon(n)}
                  onUpdateBaseImage={(n, rebuild) => void handleUpdateBaseImage(n, rebuild)}
                  onRequestRemove={(n) =>
                    setRemoveDialog({ node: n, conflictMessage: null, errorMessage: null })
                  }
                  onDismissFeedback={clearFeedback}
                />
              ))}
            </div>
          )}
        </div>
      </div>

      {/* Remove Machine Confirmation Dialog */}
      <Dialog
        open={Boolean(removeDialog)}
        onClose={() => {
          if (!removingNode) setRemoveDialog(null);
        }}
        title={removeDialog ? `Remove ${removeDialog.node.name}?` : 'Remove machine'}
        description="This revokes the machine's credentials and removes it from your workspace."
        size="sm"
        closeOnBackdrop={!removingNode}
        footer={
          <>
            <Button variant="secondary" size="sm" disabled={removingNode} onClick={() => setRemoveDialog(null)}>
              Cancel
            </Button>
            <Button
              variant="danger"
              size="sm"
              loading={removingNode}
              onClick={() => void handleConfirmRemove(Boolean(removeDialog?.conflictMessage))}
            >
              {removeDialog?.conflictMessage ? 'Force remove' : 'Remove machine'}
            </Button>
          </>
        }
      >
        <div className="space-y-3 text-[13px] text-ink-secondary">
          <p>
            Existing data on the host is not deleted, and you can reconnect the machine at any time.
          </p>
          {removeDialog?.conflictMessage && (
            <div className="flex items-start gap-2 rounded-lg border border-status-attention/35 bg-status-attention-soft px-3 py-2.5 text-[12px] text-status-attention">
              <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
              <span className="leading-snug">{removeDialog.conflictMessage}</span>
            </div>
          )}
          {removeDialog?.errorMessage && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2.5 text-[12px] text-status-danger">
              {removeDialog.errorMessage}
            </div>
          )}
        </div>
      </Dialog>
    </div>
  );
}
