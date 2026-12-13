import { useState } from 'react';
import {
  AlertTriangle,
  Layers,
  Loader2,
  RefreshCw,
  Server,
  ShieldCheck,
  Trash2,
} from 'lucide-react';
import { formatBytes, formatRelativeTime } from '../../shared/lib/format';
import { Badge, Button, EmptyState, Select } from '../../shared/components/ui';
import { nodeDriverLabel } from '../format';
import type { BuildSnapshotRequest, Node, Project, Snapshot } from '../types';

export interface GoldenSnapshotsTabProps {
  project: Project;
  snapshots: Snapshot[];
  nodes: Node[];
  nowMs: number;
  loading: boolean;
  error: string | null;
  onBuildSnapshot: (req: BuildSnapshotRequest) => Promise<void>;
  onDeleteSnapshot: (snapshotId: string) => Promise<void>;
}

export function GoldenSnapshotsTab({
  project,
  snapshots,
  nodes,
  nowMs,
  loading,
  error,
  onBuildSnapshot,
  onDeleteSnapshot,
}: GoldenSnapshotsTabProps) {
  const [targetNodeId, setTargetNodeId] = useState('');
  const [building, setBuilding] = useState(false);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [localError, setLocalError] = useState<string | null>(null);

  const onlineNodes = nodes.filter((n) => n.status === 'online');
  const nodeMap = new Map(nodes.map((n) => [n.id, n]));

  const hasStale = snapshots.some(
    (s) =>
      s.status === 'ready' &&
      (Boolean(s.stale) ||
        Boolean(project.blueprint_hash && s.blueprint_hash && s.blueprint_hash !== project.blueprint_hash)),
  );

  const handleBuild = async () => {
    setBuilding(true);
    setLocalError(null);
    try {
      const req: BuildSnapshotRequest = {};
      if (targetNodeId) req.node_id = targetNodeId;
      await onBuildSnapshot(req);
    } catch (err) {
      setLocalError(err instanceof Error ? err.message : 'Failed to start Golden Snapshot build.');
    } finally {
      setBuilding(false);
    }
  };

  const handleDelete = async (snapId: string) => {
    setDeletingId(snapId);
    setLocalError(null);
    try {
      await onDeleteSnapshot(snapId);
    } catch (err) {
      setLocalError(err instanceof Error ? err.message : 'Failed to delete snapshot.');
    } finally {
      setDeletingId(null);
    }
  };

  const displayError = localError || error;

  return (
    <div className="max-w-3xl space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div>
          <h3 className="text-[13.5px] font-semibold text-ink">Golden Snapshots</h3>
          <p className="mt-0.5 text-[12px] text-ink-secondary">
            Pre-clone repositories and run <code className="font-mono text-ink">build.commands</code>{' '}
            so new environments boot in seconds.
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {onlineNodes.length > 1 && (
            <Select
              value={targetNodeId}
              onChange={(e) => setTargetNodeId(e.target.value)}
              aria-label="Target node"
              className="w-48"
            >
              <option value="">Auto node</option>
              {onlineNodes.map((n) => (
                <option key={n.id} value={n.id}>
                  {n.name} ({nodeDriverLabel(n)})
                </option>
              ))}
            </Select>
          )}
          <Button
            variant="secondary"
            size="sm"
            loading={building}
            disabled={onlineNodes.length === 0}
            icon={<RefreshCw className="h-3.5 w-3.5" />}
            onClick={() => void handleBuild()}
          >
            {snapshots.length > 0 ? 'Rebuild snapshot' : 'Build snapshot'}
          </Button>
        </div>
      </div>

      {/* Zero-secrets guarantee note */}
      <div className="flex items-start gap-2.5 rounded-lg border border-line-subtle bg-rail/55 px-3.5 py-2.5 text-[12px] text-ink-secondary">
        <ShieldCheck className="mt-0.5 h-4 w-4 shrink-0 text-status-success" />
        <span>
          Vault secrets, SSH keys, and runtime credentials are never baked into Golden Snapshots —
          they are injected into RAM-only tmpfs when each environment boots.
        </span>
      </div>

      {hasStale && (
        <div className="flex items-start justify-between gap-3 rounded-lg border border-status-attention/35 bg-status-attention-soft px-3.5 py-2.5 text-[12px] text-status-attention">
          <div className="flex items-start gap-2">
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
            <span>
              Blueprint changed since the latest Golden Snapshot was built. Rebuild to pick up new
              repositories or build commands.
            </span>
          </div>
          <Button
            variant="secondary"
            size="xs"
            loading={building}
            disabled={onlineNodes.length === 0}
            onClick={() => void handleBuild()}
          >
            Rebuild now
          </Button>
        </div>
      )}

      {onlineNodes.length === 0 && (
        <div className="rounded-lg border border-status-attention/30 bg-status-attention-soft px-3.5 py-2.5 text-[12.5px] text-status-attention">
          Connect an online node in Fleet to build a Golden Snapshot.
        </div>
      )}

      {displayError && (
        <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
          {displayError}
        </div>
      )}

      {loading && snapshots.length === 0 ? (
        <div className="flex items-center justify-center gap-2 py-12 text-[12.5px] text-ink-muted">
          <Loader2 className="h-4 w-4 animate-spin" />
          Loading Golden Snapshots…
        </div>
      ) : snapshots.length === 0 ? (
        <div className="rounded-xl border border-dashed border-line bg-surface/50">
          <EmptyState
            compact
            icon={<Layers className="h-4.5 w-4.5" />}
            title="No Golden Snapshots yet"
            description="Build a Golden Snapshot to pre-warm dependencies across all repositories in this project."
            action={
              <Button
                variant="secondary"
                size="sm"
                loading={building}
                disabled={onlineNodes.length === 0}
                onClick={() => void handleBuild()}
              >
                Build Golden Snapshot
              </Button>
            }
          />
        </div>
      ) : (
        <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
          {snapshots.map((snap) => {
            const node = nodeMap.get(snap.node_id);
            const isReady = snap.status === 'ready';
            const isBuilding = snap.status === 'building';
            const isFailed = snap.status === 'failed';
            const isStale =
              isReady &&
              (Boolean(snap.stale) ||
                Boolean(
                  project.blueprint_hash &&
                    snap.blueprint_hash &&
                    snap.blueprint_hash !== project.blueprint_hash,
                ));
            const commitEntries = snap.repo_commits ? Object.entries(snap.repo_commits) : [];

            return (
              <div
                key={snap.id}
                className="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5"
              >
                <div className="min-w-0 space-y-1.5">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="inline-flex items-center gap-1.5 text-[13px] font-medium text-ink">
                      <Server className="h-3.5 w-3.5 text-ink-muted" />
                      {node?.name || snap.node_id}
                    </span>

                    {(snap.driver || node) && (
                      <Badge tone="neutral" size="sm" mono>
                        {snap.driver || (node ? nodeDriverLabel(node) : 'incus')}
                      </Badge>
                    )}

                    {isStale ? (
                      <Badge tone="attention" size="sm" dot>
                        Stale blueprint
                      </Badge>
                    ) : isReady ? (
                      <Badge tone="success" size="sm" dot>
                        Ready · fast start
                      </Badge>
                    ) : isBuilding ? (
                      <Badge tone="info" size="sm">
                        <Loader2 className="h-3 w-3 animate-spin" />
                        Building
                      </Badge>
                    ) : isFailed ? (
                      <Badge tone="danger" size="sm" dot>
                        Failed
                      </Badge>
                    ) : (
                      <Badge tone="neutral" size="sm">
                        {snap.status}
                      </Badge>
                    )}
                  </div>

                  <div className="flex flex-wrap items-center gap-x-3 gap-y-1 font-mono text-[11px] text-ink-muted tabular-nums">
                    <span>
                      {snap.built_at
                        ? `Built ${formatRelativeTime(snap.built_at, nowMs)}`
                        : `Started ${formatRelativeTime(snap.created_at, nowMs)}`}
                    </span>
                    {commitEntries.length > 0 ? (
                      commitEntries.map(([repoName, sha]) => (
                        <span key={repoName}>
                          {repoName}@{sha.slice(0, 7)}
                        </span>
                      ))
                    ) : snap.base_commit_sha ? (
                      <span>commit {snap.base_commit_sha.slice(0, 7)}</span>
                    ) : null}
                    {snap.size_bytes > 0 && <span>{formatBytes(snap.size_bytes)}</span>}
                  </div>

                  {snap.error_message && (
                    <p className="text-[12px] text-status-danger">{snap.error_message}</p>
                  )}
                </div>

                <Button
                  variant="ghost"
                  size="xs"
                  iconOnly
                  loading={deletingId === snap.id}
                  onClick={() => void handleDelete(snap.id)}
                  aria-label="Delete Golden Snapshot"
                  title="Delete"
                  className="hover:text-status-danger"
                  icon={<Trash2 className="h-3.5 w-3.5" />}
                />
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}
