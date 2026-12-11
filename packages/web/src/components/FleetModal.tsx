import {
  Activity,
  ArrowUpRight,
  Box,
  Cpu,
  HardDrive,
  MemoryStick,
  Plus,
  RefreshCw,
  Server,
  Tag,
  Terminal,
} from 'lucide-react';
import type { Node, Session } from '../types/api';
import {
  formatElapsed,
  formatMemMB,
  formatRelativeTime,
  sessionDisplayTitle,
  sortSessionsATC,
} from '../lib/format';
import { StateBadge } from './StateBadge';

interface FleetModalProps {
  nodes: Node[];
  sessions: Session[];
  nowMs: number;
  refreshing: boolean;
  onRefresh: () => void;
  onOpenNewSession: () => void;
  onSelectSession?: (id: string) => void;
}

export function FleetModal({
  nodes,
  sessions,
  nowMs,
  refreshing,
  onRefresh,
  onOpenNewSession,
  onSelectSession,
}: FleetModalProps) {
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

        <div className="flex items-center gap-2">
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
              Inicie um daemon <code className="font-mono text-emerald-400">litchi-node</code> no seu
              homelab, VPS ou localmente com o driver mock para provisionar sessões.
            </p>
            <div className="mt-4 rounded-lg border border-zinc-800 bg-zinc-950 px-3.5 py-2.5 text-left font-mono text-[11px] text-zinc-300">
              <div className="flex items-center gap-1.5 text-zinc-500 mb-1">
                <Terminal className="h-3 w-3" />
                Quickstart local (driver mock)
              </div>
              <code>make dev-mock</code>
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

              return (
                <div
                  key={node.id}
                  className={`rounded-xl border p-4 transition ${
                    online
                      ? 'border-zinc-800 bg-[#0d0e12]'
                      : 'border-zinc-800/60 bg-zinc-950/60 opacity-75'
                  }`}
                >
                  {/* Node header */}
                  <div className="flex items-start justify-between gap-3">
                    <div className="min-w-0">
                      <div className="flex items-center gap-2">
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
                      </div>
                      <div className="mt-1 flex flex-wrap items-center gap-2 font-mono text-[11px] text-zinc-500">
                        <span>{node.id}</span>
                        {(caps?.os || caps?.arch) && (
                          <>
                            <span>•</span>
                            <span>
                              {caps.os}/{caps.arch}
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

                  {/* Tags */}
                  {node.tags && node.tags.length > 0 && (
                    <div className="mt-3 flex flex-wrap items-center gap-1.5">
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
