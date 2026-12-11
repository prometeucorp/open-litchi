import { useMemo, useState } from 'react';
import {
  AlertTriangle,
  Box,
  Cpu,
  Infinity as InfinityIcon,
  KeyRound,
  Layers,
  MessageSquare,
  Plus,
  Radio,
  Server,
  Shield,
  ShieldCheck,
  X,
  Zap,
} from 'lucide-react';
import type { Automation, Node, Project, ServerInfo, Session } from '../types/api';
import {
  formatElapsed,
  formatMemMB,
  isSessionActive,
  sessionDisplayTitle,
  sortSessionsATC,
} from '../lib/format';
import { StateBadge } from './StateBadge';

export type ActiveView = 'sessions' | 'fleet' | 'projects' | 'automations' | 'settings';
type FilterMode = 'all' | 'needs_human' | 'active' | 'review';

interface SidebarProps {
  activeView: ActiveView;
  nodes: Node[];
  projects: Project[];
  automations: Automation[];
  sessions: Session[];
  selectedSessionId: string | null;
  serverInfo?: ServerInfo | null;
  nowMs: number;
  mobileOpen: boolean;
  hasAuthToken: boolean;
  onChangeView: (view: ActiveView) => void;
  onSelectSession: (id: string) => void;
  onOpenNewSession: () => void;
  onOpenAuth: () => void;
  onCloseMobile: () => void;
}

export function Sidebar({
  activeView,
  nodes,
  projects,
  automations,
  sessions,
  selectedSessionId,
  serverInfo,
  nowMs,
  mobileOpen,
  hasAuthToken,
  onChangeView,
  onSelectSession,
  onOpenNewSession,
  onOpenAuth,
  onCloseMobile,
}: SidebarProps) {
  const [filter, setFilter] = useState<FilterMode>('all');

  const nodeMap = useMemo(() => {
    const map = new Map<string, Node>();
    for (const n of nodes) map.set(n.id, n);
    return map;
  }, [nodes]);

  const fleetSummary = useMemo(() => {
    const online = nodes.filter((n) => n.status === 'online');
    const freeMemMB = online.reduce((sum, n) => sum + (n.capabilities?.memory_free_mb || 0), 0);
    const totalCores = online.reduce((sum, n) => sum + (n.capabilities?.cpu_cores || 0), 0);
    return {
      onlineCount: online.length,
      totalCount: nodes.length,
      freeMemMB,
      totalCores,
    };
  }, [nodes]);

  const counts = useMemo(() => {
    let needsHuman = 0;
    let active = 0;
    let review = 0;
    for (const s of sessions) {
      if (s.state === 'needs_human') needsHuman++;
      if (isSessionActive(s.state)) active++;
      if (s.state === 'ready_for_review') review++;
    }
    const enabledAutomations = automations.filter((a) => a.enabled).length;
    return { needsHuman, active, review, enabledAutomations };
  }, [sessions, automations]);

  const sortedFiltered = useMemo(() => {
    const sorted = sortSessionsATC(sessions);
    if (filter === 'needs_human') return sorted.filter((s) => s.state === 'needs_human');
    if (filter === 'active') return sorted.filter((s) => isSessionActive(s.state));
    if (filter === 'review') return sorted.filter((s) => s.state === 'ready_for_review');
    return sorted;
  }, [sessions, filter]);

  const navItems: {
    id: ActiveView;
    label: string;
    icon: typeof Server;
    badge?: string;
    alert?: boolean;
  }[] = [
    {
      id: 'sessions',
      label: 'Sessões',
      icon: MessageSquare,
      badge: String(sessions.length),
      alert: counts.needsHuman > 0,
    },
    {
      id: 'fleet',
      label: 'Frota',
      icon: Server,
      badge: `${fleetSummary.onlineCount}/${fleetSummary.totalCount}`,
    },
    {
      id: 'projects',
      label: 'Projetos & Snapshots',
      icon: Layers,
      badge: projects.length > 0 ? String(projects.length) : undefined,
    },
    {
      id: 'automations',
      label: 'Automações',
      icon: Zap,
      badge: counts.enabledAutomations > 0 ? String(counts.enabledAutomations) : undefined,
    },
    {
      id: 'settings',
      label: 'Segredos & Alertas',
      icon: ShieldCheck,
    },
  ];

  const sidebarContent = (
    <aside className="flex h-full w-72 shrink-0 flex-col border-r border-zinc-800/80 bg-[#0b0c0f]">
      {/* Brand + Fleet Capacity Summary */}
      <div className="border-b border-zinc-800/80 p-3.5">
        <div className="flex items-center justify-between gap-2">
          <div className="flex items-center gap-2.5">
            <div className="relative flex h-8 w-8 items-center justify-center rounded-lg border border-emerald-500/35 bg-emerald-500/10 text-emerald-400 shadow-inner">
              <Radio className="h-4 w-4" />
            </div>
            <div>
              <div className="flex items-center gap-1.5">
                <h1 className="text-sm font-semibold tracking-tight text-zinc-100">Open Litchi</h1>
                <span className="rounded border border-zinc-800 bg-zinc-900 px-1.5 py-0.2 font-mono text-[9px] font-medium uppercase tracking-wider text-zinc-400">
                  ATC
                </span>
              </div>
              <div className="flex items-center gap-1.5 font-mono text-[10px] text-zinc-500 tabular-nums">
                <span
                  className={`inline-block h-1.5 w-1.5 rounded-full ${
                    fleetSummary.onlineCount > 0 ? 'bg-emerald-400' : 'bg-rose-400'
                  }`}
                />
                <span>{formatMemMB(fleetSummary.freeMemMB)} livre</span>
                <span>•</span>
                <span>{fleetSummary.totalCores} vCPU</span>
              </div>
            </div>
          </div>

          <button
            type="button"
            onClick={onCloseMobile}
            className="rounded-md p-1 text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200 lg:hidden"
            aria-label="Fechar menu"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Navigation Switcher */}
        <nav className="mt-3 space-y-0.5" aria-label="Navegação principal">
          {navItems.map((item) => {
            const Icon = item.icon;
            const isActive = activeView === item.id;
            return (
              <button
                key={item.id}
                type="button"
                onClick={() => {
                  onChangeView(item.id);
                  onCloseMobile();
                }}
                className={`flex w-full items-center justify-between gap-2 rounded-lg px-2.5 py-1.5 text-xs font-medium transition ${
                  isActive
                    ? 'bg-zinc-800/90 text-zinc-100 ring-1 ring-zinc-700/80'
                    : 'text-zinc-400 hover:bg-zinc-900/70 hover:text-zinc-200'
                }`}
              >
                <span className="flex items-center gap-2 truncate">
                  <Icon
                    className={`h-3.5 w-3.5 shrink-0 ${
                      isActive ? 'text-emerald-400' : 'text-zinc-500'
                    }`}
                  />
                  <span className="truncate">{item.label}</span>
                </span>
                <span className="flex items-center gap-1.5 shrink-0">
                  {item.alert && (
                    <span className="h-2 w-2 rounded-full bg-amber-400 animate-pulse" />
                  )}
                  {item.badge && (
                    <span
                      className={`rounded px-1.5 py-0.2 font-mono text-[10px] tabular-nums ${
                        isActive ? 'bg-zinc-950/70 text-zinc-200' : 'bg-zinc-900 text-zinc-500'
                      }`}
                    >
                      {item.badge}
                    </span>
                  )}
                </span>
              </button>
            );
          })}
        </nav>

        {/* Primary CTA */}
        <button
          type="button"
          onClick={() => {
            onOpenNewSession();
            onCloseMobile();
          }}
          className="mt-3 flex w-full items-center justify-center gap-1.5 rounded-lg bg-emerald-500 px-3 py-2 text-xs font-semibold text-zinc-950 shadow-sm transition hover:bg-emerald-400 active:scale-[0.99]"
        >
          <Plus className="h-4 w-4 stroke-[2.5]" />
          Nova Sessão
        </button>
      </div>

      {/* Filter Bar */}
      <div className="flex items-center justify-between gap-0.5 border-b border-zinc-800/70 px-2 py-2">
        {(
          [
            { id: 'all', label: 'Todas', count: sessions.length },
            { id: 'needs_human', label: 'Atenção', count: counts.needsHuman, highlight: true },
            { id: 'active', label: 'Ativas', count: counts.active },
            { id: 'review', label: 'Review', count: counts.review },
          ] as const
        ).map((tab) => {
          const active = filter === tab.id;
          const warn = 'highlight' in tab && tab.highlight && tab.count > 0;
          return (
            <button
              key={tab.id}
              type="button"
              onClick={() => setFilter(tab.id)}
              className={`flex items-center justify-center gap-1 rounded-md px-1.5 py-1 text-[10.5px] font-medium whitespace-nowrap transition ${
                active
                  ? warn
                    ? 'bg-amber-500/20 text-amber-200 ring-1 ring-amber-500/40'
                    : 'bg-zinc-800 text-zinc-100'
                  : warn
                    ? 'text-amber-300 hover:bg-amber-500/10'
                    : 'text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200'
              }`}
            >
              <span>{tab.label}</span>
              {tab.count > 0 && (
                <span
                  className={`shrink-0 rounded-full px-1 font-mono text-[9px] tabular-nums ${
                    warn
                      ? 'bg-amber-400/25 text-amber-200'
                      : active
                        ? 'bg-zinc-700 text-zinc-200'
                        : 'bg-zinc-900 text-zinc-500'
                  }`}
                >
                  {tab.count}
                </span>
              )}
            </button>
          );
        })}
      </div>

      {/* Sessions List */}
      <div className="flex-1 overflow-y-auto p-2 space-y-1.5">
        {sortedFiltered.length === 0 ? (
          <div className="rounded-lg border border-dashed border-zinc-800/80 p-5 text-center">
            <p className="text-xs font-medium text-zinc-400">
              {sessions.length === 0 ? 'Nenhuma sessão criada' : 'Nenhuma sessão neste filtro'}
            </p>
            <p className="mt-1 text-[11px] text-zinc-500">
              {sessions.length === 0
                ? 'Clique em "+ Nova Sessão" para lançar um agente isolado.'
                : 'Altere o filtro acima para ver todas as sessões.'}
            </p>
          </div>
        ) : (
          sortedFiltered.map((session) => {
            const isSelected = activeView === 'sessions' && session.id === selectedSessionId;
            const isNeedsHuman = session.state === 'needs_human';
            const nodeName = session.node_id ? nodeMap.get(session.node_id)?.name : undefined;

            return (
              <button
                key={session.id}
                type="button"
                onClick={() => {
                  onSelectSession(session.id);
                  onCloseMobile();
                }}
                className={`group relative w-full rounded-lg border p-2.5 text-left transition ${
                  isSelected
                    ? isNeedsHuman
                      ? 'border-amber-500/60 bg-amber-500/10 shadow-sm'
                      : 'border-zinc-700 bg-zinc-900/95 shadow-sm'
                    : isNeedsHuman
                      ? 'border-amber-500/40 bg-amber-500/[0.06] hover:border-amber-400/60 hover:bg-amber-500/10'
                      : 'border-zinc-800/70 bg-zinc-950/40 hover:border-zinc-800 hover:bg-zinc-900/60'
                }`}
              >
                {isNeedsHuman && (
                  <span className="absolute inset-y-2 left-0 w-0.5 rounded-r bg-amber-400" />
                )}

                <div className="flex items-start justify-between gap-2">
                  <div className="line-clamp-2 text-xs font-medium leading-snug text-zinc-100">
                    {isNeedsHuman && (
                      <AlertTriangle className="mr-1 inline h-3.5 w-3.5 -translate-y-0.5 text-amber-400" />
                    )}
                    {sessionDisplayTitle(session)}
                  </div>
                  {session.persistent && (
                    <span title="Ambiente persistente">
                      <InfinityIcon className="h-3.5 w-3.5 shrink-0 text-violet-400" />
                    </span>
                  )}
                </div>

                {session.title && session.prompt && (
                  <p className="mt-1 line-clamp-1 text-[11px] text-zinc-500">{session.prompt}</p>
                )}

                <div className="mt-2 flex items-center justify-between gap-1.5">
                  <StateBadge state={session.state} compact />
                  <span className="font-mono text-[10px] text-zinc-400 tabular-nums">
                    {formatElapsed(session.started_at, session.finished_at, session.created_at, nowMs)}
                  </span>
                </div>

                <div className="mt-2 flex items-center justify-between gap-2 border-t border-zinc-800/60 pt-1.5 font-mono text-[10px] text-zinc-500">
                  <span className="inline-flex items-center gap-1 uppercase">
                    {session.runtime_type === 'container' ? (
                      <Box className="h-2.5 w-2.5 text-sky-400" />
                    ) : (
                      <Shield className="h-2.5 w-2.5 text-emerald-400" />
                    )}
                    {session.runtime_type || 'vm'}
                  </span>
                  <span className="truncate">{nodeName || session.cli_adapter || 'claude-code'}</span>
                </div>
              </button>
            );
          })
        )}
      </div>

      {/* Footer */}
      <div className="flex items-center justify-between gap-2 border-t border-zinc-800/80 px-3 py-2 text-[11px] text-zinc-500">
        <div className="flex min-w-0 items-center gap-2">
          <span className="inline-flex items-center gap-1.5 whitespace-nowrap font-mono text-[10px]">
            <Cpu className="h-3 w-3 text-zinc-500" />
            {sessions.length} {sessions.length === 1 ? 'sessão' : 'sessões'}
          </span>
          {serverInfo?.version && (
            <span
              className="truncate rounded border border-zinc-800/80 bg-zinc-900/70 px-1.5 py-0.2 font-mono text-[9.5px] text-zinc-500"
              title={[
                `Control Tower ${serverInfo.version}`,
                serverInfo.commit && serverInfo.commit !== 'none'
                  ? `commit ${serverInfo.commit.slice(0, 7)}`
                  : '',
                serverInfo.build_date && serverInfo.build_date !== 'unknown'
                  ? serverInfo.build_date
                  : '',
              ]
                .filter(Boolean)
                .join(' • ')}
            >
              {serverInfo.version}
            </span>
          )}
        </div>
        <button
          type="button"
          onClick={onOpenAuth}
          className={`inline-flex shrink-0 items-center gap-1.5 rounded-md border px-1.5 py-0.5 text-[10px] font-medium transition ${
            hasAuthToken
              ? 'border-emerald-500/25 bg-emerald-500/10 text-emerald-300 hover:border-emerald-500/45 hover:bg-emerald-500/15'
              : 'border-transparent text-zinc-500 hover:bg-zinc-900 hover:text-zinc-300'
          }`}
          title="Acesso / copiar link de login"
          aria-label="Acesso / copiar link de login"
        >
          <KeyRound className={`h-3 w-3 ${hasAuthToken ? 'text-emerald-400' : ''}`} />
          {hasAuthToken ? 'Acesso ativo' : 'Auth'}
        </button>
      </div>
    </aside>
  );

  return (
    <>
      {/* Desktop persistent sidebar */}
      <div className="hidden h-full lg:block">{sidebarContent}</div>

      {/* Mobile slide-over drawer */}
      {mobileOpen && (
        <div className="fixed inset-0 z-40 flex lg:hidden">
          <div className="fixed inset-0 bg-black/70 backdrop-blur-xs" onClick={onCloseMobile} />
          <div className="relative z-10 h-full">{sidebarContent}</div>
        </div>
      )}
    </>
  );
}
