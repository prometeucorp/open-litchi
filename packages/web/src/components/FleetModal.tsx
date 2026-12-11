import { useEffect, useRef, useState } from 'react';
import {
  Activity,
  AlertTriangle,
  ArrowUpCircle,
  ArrowUpRight,
  Box,
  CheckCircle2,
  Cpu,
  HardDrive,
  Layers,
  Loader2,
  MemoryStick,
  Plus,
  RefreshCw,
  Server,
  Tag,
  Terminal,
  Trash2,
  X,
} from 'lucide-react';
import type { Node, ServerInfo, Session } from '../types/api';
import { APIError, api } from '../lib/api';
import {
  formatElapsed,
  formatMemMB,
  formatRelativeTime,
  sessionDisplayTitle,
  sortSessionsATC,
} from '../lib/format';
import { StateBadge } from './StateBadge';

interface NodeFeedback {
  kind: 'success' | 'error' | 'conflict';
  message: string;
}

function isReleaseVersion(v?: string): boolean {
  if (!v) return false;
  const clean = v.trim().toLowerCase();
  return clean.length > 0 && clean !== 'dev' && clean !== 'unknown' && clean !== 'none';
}

function normalizeVersion(v: string): string {
  return v.trim().replace(/^v/i, '');
}

interface FleetModalProps {
  nodes: Node[];
  sessions: Session[];
  serverInfo: ServerInfo | null;
  nowMs: number;
  refreshing: boolean;
  onRefresh: () => void;
  onOpenNewSession: () => void;
  onOpenAddNode: () => void;
  onSelectSession?: (id: string) => void;
}

export function FleetModal({
  nodes,
  sessions,
  serverInfo,
  nowMs,
  refreshing,
  onRefresh,
  onOpenNewSession,
  onOpenAddNode,
  onSelectSession,
}: FleetModalProps) {
  const [updatingNode, setUpdatingNode] = useState<Record<string, boolean>>({});
  const [updatingBaseImage, setUpdatingBaseImage] = useState<Record<string, boolean>>({});
  const [deletingNode, setDeletingNode] = useState<Record<string, boolean>>({});
  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null);
  const [feedbackByNode, setFeedbackByNode] = useState<Record<string, NodeFeedback>>({});
  const confirmTimerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
      }
    };
  }, []);

  const setNodeFeedback = (nodeId: string, fb: NodeFeedback) => {
    setFeedbackByNode((prev) => ({ ...prev, [nodeId]: fb }));
  };

  const clearNodeFeedback = (nodeId: string) => {
    setFeedbackByNode((prev) => {
      const next = { ...prev };
      delete next[nodeId];
      return next;
    });
  };

  const handleUpdateNode = async (node: Node) => {
    setUpdatingNode((prev) => ({ ...prev, [node.id]: true }));
    clearNodeFeedback(node.id);
    try {
      const payload = isReleaseVersion(serverInfo?.version)
        ? { version: serverInfo!.version }
        : {};
      const res = await api.updateNode(node.id, payload);
      setNodeFeedback(node.id, {
        kind: 'success',
        message: res?.message || 'Atualização do daemon iniciada. O node reconectará em instantes.',
      });
      window.setTimeout(() => onRefresh(), 1500);
    } catch (err) {
      setNodeFeedback(node.id, {
        kind: 'error',
        message: err instanceof Error ? err.message : 'Falha ao solicitar atualização do node.',
      });
    } finally {
      setUpdatingNode((prev) => ({ ...prev, [node.id]: false }));
    }
  };

  const handleUpdateBaseImage = async (node: Node) => {
    setUpdatingBaseImage((prev) => ({ ...prev, [node.id]: true }));
    clearNodeFeedback(node.id);
    try {
      const payload = isReleaseVersion(serverInfo?.version)
        ? { version: serverInfo!.version }
        : {};
      const res = await api.updateNodeBaseImage(node.id, payload);
      setNodeFeedback(node.id, {
        kind: 'success',
        message:
          res?.message || 'Atualização da imagem base VM iniciada em segundo plano no node.',
      });
    } catch (err) {
      setNodeFeedback(node.id, {
        kind: 'error',
        message:
          err instanceof Error ? err.message : 'Falha ao atualizar a imagem base VM do node.',
      });
    } finally {
      setUpdatingBaseImage((prev) => ({ ...prev, [node.id]: false }));
    }
  };

  const handleDeleteNode = async (node: Node, force = false) => {
    if (!force && confirmDeleteId !== node.id) {
      setConfirmDeleteId(node.id);
      if (confirmTimerRef.current !== null) {
        window.clearTimeout(confirmTimerRef.current);
      }
      confirmTimerRef.current = window.setTimeout(() => {
        setConfirmDeleteId(null);
        confirmTimerRef.current = null;
      }, 5000);
      return;
    }

    if (confirmTimerRef.current !== null) {
      window.clearTimeout(confirmTimerRef.current);
      confirmTimerRef.current = null;
    }
    setConfirmDeleteId(null);
    setDeletingNode((prev) => ({ ...prev, [node.id]: true }));
    clearNodeFeedback(node.id);

    try {
      await api.deleteNode(node.id, force);
      onRefresh();
    } catch (err) {
      if (err instanceof APIError && err.status === 409 && !force) {
        setNodeFeedback(node.id, {
          kind: 'conflict',
          message:
            err.message ||
            'Este node possui sessões ativas. Encerre as sessões ou force a remoção.',
        });
      } else {
        setNodeFeedback(node.id, {
          kind: 'error',
          message: err instanceof Error ? err.message : 'Falha ao remover node da frota.',
        });
      }
    } finally {
      setDeletingNode((prev) => ({ ...prev, [node.id]: false }));
    }
  };

  const onlineNodes = nodes.filter((n) => n.status === 'online');
  const totalCores = onlineNodes.reduce((acc, n) => acc + (n.capabilities?.cpu_cores || 0), 0);
  const totalRamMB = onlineNodes.reduce((acc, n) => acc + (n.capabilities?.memory_total_mb || 0), 0);
  const freeRamMB = onlineNodes.reduce((acc, n) => acc + (n.capabilities?.memory_free_mb || 0), 0);
  const freeDiskGB = onlineNodes.reduce((acc, n) => acc + (n.capabilities?.disk_free_gb || 0), 0);
  const activeSessions = onlineNodes.reduce(
    (acc, n) => acc + (n.capabilities?.active_sessions || 0),
    0,
  );
  const needsHumanCount = sessions.filter((s) => s.state === 'needs_human').length;

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-zinc-950">
      {/* Top Bar */}
      <header className="flex flex-wrap items-center justify-between gap-3 border-b border-zinc-800/80 bg-[#0b0c0f] px-5 py-3.5">
        <div className="flex items-center gap-3">
          <div className="flex h-9 w-9 items-center justify-center rounded-lg border border-zinc-800 bg-zinc-900 text-emerald-400">
            <Server className="h-4.5 w-4.5" />
          </div>
          <div>
            <h2 className="text-sm font-semibold text-zinc-100">Frota de Nodes (Homelabs & VPS)</h2>
            <p className="text-xs text-zinc-400">
              Capacidade em tempo real via túneis outbound Zero-NAT
            </p>
          </div>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <button
            type="button"
            onClick={onRefresh}
            className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${refreshing ? 'animate-spin' : ''}`} />
            Atualizar
          </button>
          <button
            type="button"
            onClick={onOpenAddNode}
            className="inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/50 bg-emerald-500/15 px-3 py-1.5 text-xs font-semibold text-emerald-200 transition hover:bg-emerald-500/25 hover:text-emerald-100"
          >
            <Plus className="h-3.5 w-3.5 stroke-[2.5]" />
            Adicionar Node
          </button>
          <button
            type="button"
            onClick={onOpenNewSession}
            className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
          >
            <Plus className="h-3.5 w-3.5 stroke-[2.5]" />
            Nova Sessão
          </button>
        </div>
      </header>

      <div className="flex-1 overflow-y-auto p-5 space-y-6">
        {/* KPI Strip */}
        <div className="grid grid-cols-2 gap-3 lg:grid-cols-5">
          <div className="rounded-xl border border-zinc-800/80 bg-[#0d0e12] p-3.5">
            <div className="text-[11px] font-medium text-zinc-400">Nodes Online</div>
            <div className="mt-1.5 flex items-baseline gap-1.5 font-mono text-xl font-semibold text-zinc-100 tabular-nums">
              <span className={onlineNodes.length > 0 ? 'text-emerald-400' : 'text-rose-400'}>
                {onlineNodes.length}
              </span>
              <span className="text-xs font-normal text-zinc-500">/ {nodes.length}</span>
            </div>
          </div>

          <div className="rounded-xl border border-zinc-800/80 bg-[#0d0e12] p-3.5">
            <div className="text-[11px] font-medium text-zinc-400">RAM Livre Total</div>
            <div className="mt-1.5 font-mono text-xl font-semibold text-zinc-100 tabular-nums">
              {formatMemMB(freeRamMB)}
              <span className="ml-1 text-xs font-normal text-zinc-500">
                / {formatMemMB(totalRamMB)}
              </span>
            </div>
          </div>

          <div className="rounded-xl border border-zinc-800/80 bg-[#0d0e12] p-3.5">
            <div className="text-[11px] font-medium text-zinc-400">vCPUs Disponíveis</div>
            <div className="mt-1.5 font-mono text-xl font-semibold text-zinc-100 tabular-nums">
              {totalCores}
              <span className="ml-1 text-xs font-normal text-zinc-500">cores</span>
            </div>
          </div>

          <div className="rounded-xl border border-zinc-800/80 bg-[#0d0e12] p-3.5">
            <div className="text-[11px] font-medium text-zinc-400">Disco Livre</div>
            <div className="mt-1.5 font-mono text-xl font-semibold text-zinc-100 tabular-nums">
              {freeDiskGB}
              <span className="ml-1 text-xs font-normal text-zinc-500">GB</span>
            </div>
          </div>

          <div className="rounded-xl border border-zinc-800/80 bg-[#0d0e12] p-3.5">
            <div className="text-[11px] font-medium text-zinc-400">VMs Ativas</div>
            <div className="mt-1.5 flex items-baseline gap-2 font-mono text-xl font-semibold text-zinc-100 tabular-nums">
              <span>{activeSessions}</span>
              {needsHumanCount > 0 && (
                <span className="rounded-full border border-amber-500/40 bg-amber-500/15 px-2 py-0.5 font-sans text-[10px] font-medium text-amber-300">
                  {needsHumanCount} aguardando
                </span>
              )}
            </div>
          </div>
        </div>

        {/* Nodes Grid */}
        {nodes.length === 0 ? (
          <div className="flex flex-col items-center justify-center rounded-xl border border-dashed border-zinc-800 bg-[#0c0d10] px-6 py-14 text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-zinc-800 bg-zinc-900 text-zinc-400">
              <Server className="h-6 w-6" />
            </div>
            <h3 className="mt-4 text-sm font-semibold text-zinc-200">
              Nenhum Node conectado à Torre
            </h3>
            <p className="mt-1.5 max-w-md text-xs leading-relaxed text-zinc-400">
              Conecte um homelab Linux ou VPS em 1 clique via SSH ou comando Zero-NAT{' '}
              <code className="font-mono text-emerald-400">curl | bash</code> para provisionar
              sessões isoladas.
            </p>
            <button
              type="button"
              onClick={onOpenAddNode}
              className="mt-5 inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 shadow-sm transition hover:bg-emerald-400"
            >
              <Plus className="h-4 w-4 stroke-[2.5]" />
              Adicionar Node
            </button>
            <div className="mt-5 rounded-lg border border-zinc-800/80 bg-zinc-950/90 px-3.5 py-2 text-left font-mono text-[11px] text-zinc-400">
              <div className="flex items-center gap-1.5 text-zinc-500 mb-0.5">
                <Terminal className="h-3 w-3" />
                Desenvolvimento local (driver mock)
              </div>
              <code className="text-zinc-300">make dev-mock</code>
            </div>
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-4 xl:grid-cols-2">
            {nodes.map((node) => {
              const online = node.status === 'online';
              const caps = node.capabilities;
              const memTotal = caps?.memory_total_mb || 0;
              const memFree = caps?.memory_free_mb || 0;
              const memUsed = Math.max(0, memTotal - memFree);
              const memPct = memTotal > 0 ? Math.min(100, Math.round((memUsed / memTotal) * 100)) : 0;

              const nodeVersion = caps?.version?.trim() || '';
              const serverVersion = serverInfo?.version?.trim() || '';
              const updateAvailable =
                isReleaseVersion(serverVersion) &&
                isReleaseVersion(nodeVersion) &&
                normalizeVersion(serverVersion) !== normalizeVersion(nodeVersion);
              const baseImageReady = Boolean(caps?.base_image_ready);
              const isUpdating = Boolean(updatingNode[node.id]);
              const isUpdatingBase = Boolean(updatingBaseImage[node.id]);
              const isDeleting = Boolean(deletingNode[node.id]);
              const isConfirmingDelete = confirmDeleteId === node.id;
              const feedback = feedbackByNode[node.id];

              return (
                <div
                  key={node.id}
                  className={`rounded-xl border p-4 transition ${
                    online
                      ? 'border-zinc-800 bg-[#0d0e12]'
                      : 'border-zinc-800/60 bg-zinc-950/60 opacity-85'
                  }`}
                >
                  {/* Node header */}
                  <div className="flex items-start justify-between gap-3">
                    <div className="min-w-0">
                      <div className="flex flex-wrap items-center gap-1.5">
                        <span className="relative flex h-2.5 w-2.5 shrink-0">
                          {online && (
                            <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-emerald-400 opacity-60" />
                          )}
                          <span
                            className={`relative inline-flex h-2.5 w-2.5 rounded-full ${
                              online ? 'bg-emerald-400' : 'bg-zinc-600'
                            }`}
                          />
                        </span>
                        <h3 className="truncate text-sm font-semibold text-zinc-100">{node.name}</h3>
                        <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.5 font-mono text-[10px] uppercase text-zinc-300">
                          {caps?.driver || 'unknown'}
                        </span>
                        {nodeVersion && (
                          <span
                            className="rounded border border-zinc-800 bg-zinc-900/90 px-1.5 py-0.5 font-mono text-[10px] text-zinc-300"
                            title={`Versão do litchi-node: ${nodeVersion}`}
                          >
                            {nodeVersion}
                          </span>
                        )}
                        {caps?.arch && (
                          <span className="rounded border border-zinc-800/80 bg-zinc-900/70 px-1.5 py-0.5 font-mono text-[10px] text-zinc-400">
                            {caps.arch}
                          </span>
                        )}
                      </div>
                      <div className="mt-1 flex flex-wrap items-center gap-2 font-mono text-[11px] text-zinc-500">
                        <span>{node.id}</span>
                        {(caps?.os || caps?.arch) && (
                          <>
                            <span>•</span>
                            <span>
                              {[caps.os, caps.arch].filter(Boolean).join('/')}
                            </span>
                          </>
                        )}
                      </div>
                    </div>

                    <div className="text-right shrink-0">
                      <span
                        className={`inline-flex items-center rounded-full border px-2 py-0.5 text-[10px] font-medium uppercase tracking-wide ${
                          online
                            ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-300'
                            : 'border-zinc-700 bg-zinc-900 text-zinc-400'
                        }`}
                      >
                        {online ? 'online' : 'offline'}
                      </span>
                      <div className="mt-1 font-mono text-[10px] text-zinc-500">
                        hb {formatRelativeTime(node.last_heartbeat_at, nowMs)}
                      </div>
                    </div>
                  </div>

                  {/* Status badges: Base VM image + Update available */}
                  <div className="mt-3 flex flex-wrap items-center gap-1.5">
                    <span
                      className={`inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10.5px] font-medium ${
                        baseImageReady
                          ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-300'
                          : 'border-amber-500/40 bg-amber-500/12 text-amber-300'
                      }`}
                      title={
                        caps?.base_image_name
                          ? `Alias da imagem base: ${caps.base_image_name}`
                          : 'Imagem base VM Incus'
                      }
                    >
                      {baseImageReady ? (
                        <CheckCircle2 className="h-3 w-3" />
                      ) : (
                        <AlertTriangle className="h-3 w-3" />
                      )}
                      {baseImageReady ? 'Imagem VM pronta' : 'Imagem VM pendente'}
                    </span>

                    {updateAvailable && (
                      <span
                        className="inline-flex items-center gap-1 rounded-full border border-amber-500/40 bg-amber-500/12 px-2 py-0.5 text-[10.5px] font-medium text-amber-300"
                        title={`Torre: ${serverVersion} • Node: ${nodeVersion}`}
                      >
                        <ArrowUpCircle className="h-3 w-3" />
                        Atualização disponível ({serverVersion})
                      </span>
                    )}
                  </div>

                  {/* Tags */}
                  {node.tags && node.tags.length > 0 && (
                    <div className="mt-2.5 flex flex-wrap items-center gap-1.5">
                      {node.tags.map((tag) => (
                        <span
                          key={tag}
                          className="inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900/90 px-2 py-0.5 font-mono text-[10px] text-zinc-300"
                        >
                          <Tag className="h-2.5 w-2.5 text-zinc-500" />
                          {tag}
                        </span>
                      ))}
                    </div>
                  )}

                  {/* Metrics Grid */}
                  <div className="mt-4 grid grid-cols-3 gap-2.5">
                    <div className="rounded-lg border border-zinc-800/70 bg-zinc-950/70 px-3 py-2">
                      <div className="flex items-center gap-1 text-[10px] text-zinc-500">
                        <Cpu className="h-3 w-3" />
                        CPU
                      </div>
                      <div className="mt-1 font-mono text-xs font-semibold text-zinc-100 tabular-nums">
                        {caps?.cpu_cores ?? 0} cores
                      </div>
                    </div>

                    <div className="rounded-lg border border-zinc-800/70 bg-zinc-950/70 px-3 py-2">
                      <div className="flex items-center gap-1 text-[10px] text-zinc-500">
                        <HardDrive className="h-3 w-3" />
                        Disco Livre
                      </div>
                      <div className="mt-1 font-mono text-xs font-semibold text-zinc-100 tabular-nums">
                        {caps?.disk_free_gb ?? 0} GB
                      </div>
                    </div>

                    <div className="rounded-lg border border-zinc-800/70 bg-zinc-950/70 px-3 py-2">
                      <div className="flex items-center gap-1 text-[10px] text-zinc-500">
                        <Activity className="h-3 w-3" />
                        Sessões Ativas
                      </div>
                      <div className="mt-1 font-mono text-xs font-semibold text-zinc-100 tabular-nums">
                        {caps?.active_sessions ?? 0}
                      </div>
                    </div>
                  </div>

                  {/* RAM Bar */}
                  <div className="mt-3.5">
                    <div className="flex items-center justify-between text-[11px]">
                      <span className="flex items-center gap-1 text-zinc-400">
                        <MemoryStick className="h-3 w-3" />
                        Memória RAM
                      </span>
                      <span className="font-mono text-zinc-300 tabular-nums">
                        {formatMemMB(memFree)} livre de {formatMemMB(memTotal)} ({memPct}% em uso)
                      </span>
                    </div>
                    <div className="mt-1.5 h-1.5 w-full overflow-hidden rounded-full bg-zinc-800">
                      <div
                        className={`h-full rounded-full transition-all ${
                          memPct > 85
                            ? 'bg-rose-500'
                            : memPct > 65
                              ? 'bg-amber-400'
                              : 'bg-emerald-500'
                        }`}
                        style={{ width: `${memPct}%` }}
                      />
                    </div>
                  </div>

                  {/* Managed instances / supported types */}
                  {((caps?.supported_types && caps.supported_types.length > 0) ||
                    (caps?.managed_instances && caps.managed_instances.length > 0)) && (
                    <div className="mt-3.5 flex flex-wrap items-center justify-between gap-2 border-t border-zinc-800/70 pt-3 text-[11px] text-zinc-500">
                      <div className="flex items-center gap-1.5">
                        <Box className="h-3 w-3" />
                        <span>Runtimes:</span>
                        {(caps?.supported_types || ['vm']).map((rt) => (
                          <span
                            key={rt}
                            className="rounded bg-zinc-900 px-1.5 py-0.5 font-mono text-[10px] uppercase text-zinc-300"
                          >
                            {rt}
                          </span>
                        ))}
                      </div>
                      {caps?.managed_instances && caps.managed_instances.length > 0 && (
                        <span className="font-mono text-[10px] text-zinc-400">
                          {caps.managed_instances.length} instância(s) gerenciada(s)
                        </span>
                      )}
                    </div>
                  )}

                  {/* Remote Lifecycle Actions: Update / Update Base Image / Remove */}
                  <div className="mt-3.5 flex flex-wrap items-center justify-between gap-2 border-t border-zinc-800/70 pt-3">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <button
                        type="button"
                        disabled={!online || isUpdating}
                        onClick={() => void handleUpdateNode(node)}
                        title={
                          online
                            ? 'Atualizar binário litchi-node remotamente'
                            : 'Node offline — conecte o node para atualizar'
                        }
                        className={`inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-[11px] font-medium transition disabled:cursor-not-allowed disabled:opacity-45 ${
                          updateAvailable && online
                            ? 'border-amber-500/50 bg-amber-500/15 text-amber-200 hover:bg-amber-500/25'
                            : 'border-zinc-800 bg-zinc-900 text-zinc-300 hover:border-zinc-700 hover:text-zinc-100'
                        }`}
                      >
                        {isUpdating ? (
                          <Loader2 className="h-3 w-3 animate-spin" />
                        ) : (
                          <ArrowUpCircle className="h-3 w-3" />
                        )}
                        Atualizar
                      </button>

                      <button
                        type="button"
                        disabled={!online || isUpdatingBase}
                        onClick={() => void handleUpdateBaseImage(node)}
                        title={
                          online
                            ? 'Baixar ou reconstruir imagem base VM (litchi-base-vm)'
                            : 'Node offline — conecte o node para atualizar a imagem'
                        }
                        className={`inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-[11px] font-medium transition disabled:cursor-not-allowed disabled:opacity-45 ${
                          !baseImageReady && online
                            ? 'border-amber-500/45 bg-amber-500/10 text-amber-200 hover:bg-amber-500/20'
                            : 'border-zinc-800 bg-zinc-900 text-zinc-300 hover:border-zinc-700 hover:text-zinc-100'
                        }`}
                      >
                        {isUpdatingBase ? (
                          <Loader2 className="h-3 w-3 animate-spin" />
                        ) : (
                          <Layers className="h-3 w-3" />
                        )}
                        Atualizar Imagem Base
                      </button>
                    </div>

                    <div className="flex items-center gap-1.5">
                      {isConfirmingDelete && (
                        <button
                          type="button"
                          onClick={() => setConfirmDeleteId(null)}
                          className="rounded-md px-2 py-1 text-[11px] text-zinc-400 transition hover:bg-zinc-900 hover:text-zinc-200"
                        >
                          Cancelar
                        </button>
                      )}
                      <button
                        type="button"
                        disabled={isDeleting}
                        onClick={() => void handleDeleteNode(node, false)}
                        className={`inline-flex items-center gap-1 rounded-md border px-2.5 py-1 text-[11px] font-medium transition disabled:opacity-50 ${
                          isConfirmingDelete
                            ? 'border-rose-500 bg-rose-500 font-semibold text-zinc-950 hover:bg-rose-400'
                            : 'border-zinc-800 bg-zinc-900/90 text-zinc-400 hover:border-rose-500/50 hover:text-rose-300'
                        }`}
                        title="Revogar credencial e remover node da frota"
                      >
                        {isDeleting ? (
                          <Loader2 className="h-3 w-3 animate-spin" />
                        ) : (
                          <Trash2 className="h-3 w-3" />
                        )}
                        {isConfirmingDelete ? 'Confirmar remoção?' : 'Remover'}
                      </button>
                    </div>
                  </div>

                  {/* Inline Action Feedback */}
                  {feedback && (
                    <div
                      className={`mt-2.5 flex flex-wrap items-center justify-between gap-2 rounded-lg border px-3 py-2 text-[11px] ${
                        feedback.kind === 'success'
                          ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-200'
                          : feedback.kind === 'conflict'
                            ? 'border-amber-500/40 bg-amber-500/10 text-amber-200'
                            : 'border-rose-500/40 bg-rose-500/10 text-rose-200'
                      }`}
                    >
                      <span className="min-w-0 flex-1 break-words">{feedback.message}</span>
                      <div className="flex items-center gap-1.5 shrink-0">
                        {feedback.kind === 'conflict' && (
                          <button
                            type="button"
                            disabled={isDeleting}
                            onClick={() => void handleDeleteNode(node, true)}
                            className="rounded bg-rose-500 px-2 py-0.5 text-[10.5px] font-semibold text-zinc-950 transition hover:bg-rose-400 disabled:opacity-50"
                          >
                            Forçar remoção
                          </button>
                        )}
                        <button
                          type="button"
                          onClick={() => clearNodeFeedback(node.id)}
                          className="rounded p-0.5 opacity-70 transition hover:opacity-100"
                          aria-label="Fechar aviso"
                        >
                          <X className="h-3 w-3" />
                        </button>
                      </div>
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}

        {/* Quick Sessions Radar */}
        {sessions.length > 0 && onSelectSession && (
          <section className="space-y-3">
            <div className="flex items-center justify-between">
              <h3 className="text-xs font-semibold uppercase tracking-wider text-zinc-400">
                Radar de Sessões ({sessions.length})
              </h3>
            </div>
            <div className="grid grid-cols-1 gap-2.5 md:grid-cols-2 xl:grid-cols-3">
              {sortSessionsATC(sessions)
                .slice(0, 6)
                .map((sess) => (
                  <button
                    key={sess.id}
                    type="button"
                    onClick={() => onSelectSession(sess.id)}
                    className={`group flex flex-col justify-between rounded-xl border p-3.5 text-left transition ${
                      sess.state === 'needs_human'
                        ? 'border-amber-500/45 bg-amber-500/[0.06] hover:border-amber-400/70'
                        : 'border-zinc-800/80 bg-[#0d0e12] hover:border-zinc-700'
                    }`}
                  >
                    <div className="flex items-start justify-between gap-2">
                      <div className="line-clamp-2 text-xs font-semibold text-zinc-100">
                        {sessionDisplayTitle(sess)}
                      </div>
                      <ArrowUpRight className="h-3.5 w-3.5 shrink-0 text-zinc-500 transition group-hover:text-emerald-400" />
                    </div>
                    <div className="mt-3 flex items-center justify-between gap-2">
                      <StateBadge state={sess.state} compact />
                      <span className="font-mono text-[10px] text-zinc-500 tabular-nums">
                        {formatElapsed(sess.started_at, sess.finished_at, sess.created_at, nowMs)}
                      </span>
                    </div>
                  </button>
                ))}
            </div>
          </section>
        )}
      </div>
    </div>
  );
}
