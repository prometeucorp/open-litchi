import { useMemo, useState } from 'react';
import {
  FolderGit2,
  KeyRound,
  MessageSquare,
  Moon,
  Plus,
  Search,
  Server,
  Settings,
  Sun,
  X,
  Zap,
} from 'lucide-react';
import type { Automation, Node, Project, ServerInfo, Session } from '../types/api';
import {
  formatRelativeTime,
  isSessionActive,
  sessionDisplayTitle,
  sortSessionsATC,
} from '../lib/format';
import { useTheme } from '../lib/theme';
import { getSessionStateMeta } from './StateBadge';
import { Button, StatusDot } from './ui';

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

function shortRepoLabel(repoUrl?: string): string {
  if (!repoUrl) return '';
  const trimmed = repoUrl.trim().replace(/\.git$/i, '').replace(/\/+$/, '');
  const parts = trimmed.split(/[/:]/).filter(Boolean);
  if (parts.length >= 2) {
    return `${parts[parts.length - 2]}/${parts[parts.length - 1]}`;
  }
  return parts[parts.length - 1] || '';
}

function LitchiMark() {
  return (
    <svg
      viewBox="0 0 24 24"
      fill="none"
      className="h-4 w-4"
      aria-hidden="true"
    >
      <path
        d="M12 3.2L19.2 8.2V15.8L12 20.8L4.8 15.8V8.2L12 3.2Z"
        stroke="currentColor"
        strokeWidth="1.9"
        strokeLinejoin="round"
      />
      <circle cx="12" cy="12" r="2.75" fill="currentColor" />
    </svg>
  );
}

export function Sidebar({
  activeView,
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
  const { theme, toggleTheme } = useTheme();
  const [filter, setFilter] = useState<FilterMode>('all');
  const [query, setQuery] = useState('');

  const hasNeedsHuman = useMemo(
    () => sessions.some((s) => s.state === 'needs_human'),
    [sessions],
  );

  const filteredSessions = useMemo(() => {
    const sorted = sortSessionsATC(sessions);
    let list = sorted;
    if (filter === 'needs_human') {
      list = list.filter((s) => s.state === 'needs_human');
    } else if (filter === 'active') {
      list = list.filter((s) => isSessionActive(s.state));
    } else if (filter === 'review') {
      list = list.filter((s) => s.state === 'ready_for_review');
    }

    const q = query.trim().toLowerCase();
    if (!q) return list;

    return list.filter((s) => {
      const title = sessionDisplayTitle(s).toLowerCase();
      const repo = (s.repo_url || '').toLowerCase();
      const branch = (s.branch_name || '').toLowerCase();
      return title.includes(q) || repo.includes(q) || branch.includes(q);
    });
  }, [sessions, filter, query]);

  const navItems: {
    id: ActiveView;
    label: string;
    icon: typeof MessageSquare;
    attention?: boolean;
  }[] = [
    {
      id: 'sessions',
      label: 'Sessions',
      icon: MessageSquare,
      attention: hasNeedsHuman,
    },
    {
      id: 'projects',
      label: 'Projects',
      icon: FolderGit2,
    },
    {
      id: 'fleet',
      label: 'Machines',
      icon: Server,
    },
    {
      id: 'automations',
      label: 'Automations',
      icon: Zap,
    },
    {
      id: 'settings',
      label: 'Settings',
      icon: Settings,
    },
  ];

  const versionLabel = serverInfo?.version || 'v0.2.0';
  const versionTitle = [
    `Open Litchi ${versionLabel}`,
    serverInfo?.commit && serverInfo.commit !== 'none'
      ? `commit ${serverInfo.commit.slice(0, 7)}`
      : '',
    serverInfo?.build_date && serverInfo.build_date !== 'unknown'
      ? serverInfo.build_date
      : '',
  ]
    .filter(Boolean)
    .join(' · ');

  const slimRail = (
    <div className="flex h-full w-14 shrink-0 flex-col items-center border-r border-line-subtle bg-rail py-3">
      {/* Brand Mark */}
      <button
        type="button"
        onClick={() => {
          onChangeView('sessions');
          onCloseMobile();
        }}
        title="Open Litchi"
        aria-label="Open Litchi"
        className="flex h-8 w-8 items-center justify-center rounded-lg bg-accent text-accent-fg shadow-xs transition-colors cursor-pointer hover:bg-accent-hover focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 focus-visible:ring-offset-2 focus-visible:ring-offset-rail"
      >
        <LitchiMark />
      </button>

      {/* Primary Navigation */}
      <nav
        className="mt-4 flex flex-1 flex-col items-center gap-1"
        aria-label="Primary navigation"
      >
        {navItems.map((item) => {
          const Icon = item.icon;
          const isActive = activeView === item.id;
          return (
            <div key={item.id} className="group/nav relative">
              <button
                type="button"
                onClick={() => {
                  onChangeView(item.id);
                  if (item.id !== 'sessions') {
                    onCloseMobile();
                  }
                }}
                aria-label={item.label}
                aria-current={isActive ? 'page' : undefined}
                className={`relative flex h-9 w-9 items-center justify-center rounded-lg transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
                  isActive
                    ? 'bg-elevated text-ink'
                    : 'text-ink-muted hover:bg-elevated/60 hover:text-ink'
                }`}
              >
                <Icon className="h-[18px] w-[18px]" strokeWidth={isActive ? 2 : 1.75} />
                {item.attention && (
                  <span className="absolute right-1.5 top-1.5">
                    <StatusDot tone="attention" pulse size="sm" />
                  </span>
                )}
              </button>

              {/* Hover Tooltip */}
              <span
                role="tooltip"
                className="pointer-events-none absolute left-full top-1/2 z-50 ml-2.5 -translate-y-1/2 whitespace-nowrap rounded-md border border-line bg-surface px-2 py-1 text-[11.5px] font-medium text-ink opacity-0 shadow-popover transition-opacity duration-100 group-hover/nav:opacity-100"
              >
                {item.label}
              </span>
            </div>
          );
        })}
      </nav>

      {/* Footer Controls */}
      <div className="flex flex-col items-center gap-1.5 pt-2">
        {/* Theme Toggle */}
        <div className="group/tip relative">
          <button
            type="button"
            onClick={toggleTheme}
            aria-label={theme === 'dark' ? 'Switch to light theme' : 'Switch to dark theme'}
            className="flex h-8 w-8 items-center justify-center rounded-lg text-ink-muted transition-colors cursor-pointer hover:bg-elevated hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
          >
            {theme === 'dark' ? <Sun className="h-4 w-4" /> : <Moon className="h-4 w-4" />}
          </button>
          <span
            role="tooltip"
            className="pointer-events-none absolute left-full top-1/2 z-50 ml-2.5 -translate-y-1/2 whitespace-nowrap rounded-md border border-line bg-surface px-2 py-1 text-[11.5px] font-medium text-ink opacity-0 shadow-popover transition-opacity duration-100 group-hover/tip:opacity-100"
          >
            {theme === 'dark' ? 'Light theme' : 'Dark theme'}
          </span>
        </div>

        {/* Access / Token */}
        <div className="group/tip relative">
          <button
            type="button"
            onClick={() => {
              onOpenAuth();
              onCloseMobile();
            }}
            aria-label="Access settings"
            className="relative flex h-8 w-8 items-center justify-center rounded-lg text-ink-muted transition-colors cursor-pointer hover:bg-elevated hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
          >
            <KeyRound className="h-4 w-4" />
            {hasAuthToken && (
              <span className="absolute right-1.5 top-1.5">
                <StatusDot tone="success" size="sm" />
              </span>
            )}
          </button>
          <span
            role="tooltip"
            className="pointer-events-none absolute left-full top-1/2 z-50 ml-2.5 -translate-y-1/2 whitespace-nowrap rounded-md border border-line bg-surface px-2 py-1 text-[11.5px] font-medium text-ink opacity-0 shadow-popover transition-opacity duration-100 group-hover/tip:opacity-100"
          >
            Access
          </span>
        </div>

        {/* Tiny muted version */}
        <span
          title={versionTitle}
          className="mt-0.5 max-w-[48px] truncate font-mono text-[9.5px] text-ink-muted select-none"
        >
          {versionLabel}
        </span>
      </div>
    </div>
  );

  const sessionListPane = (
    <div className="flex h-full w-[264px] shrink-0 flex-col border-r border-line-subtle bg-rail/60">
      {/* Pane Header */}
      <div className="flex h-13 shrink-0 items-center justify-between gap-2 border-b border-line-subtle px-3.5">
        <span className="text-[14px] font-semibold tracking-tight text-ink">Sessions</span>

        <div className="flex items-center gap-1">
          <Button
            variant="primary"
            size="xs"
            onClick={() => {
              onOpenNewSession();
              onCloseMobile();
            }}
            icon={<Plus className="h-3.5 w-3.5" />}
            title="New session (⌘N)"
          >
            New
          </Button>
          <Button
            variant="ghost"
            size="xs"
            iconOnly
            onClick={onCloseMobile}
            aria-label="Close sidebar"
            icon={<X className="h-4 w-4" />}
            className="lg:hidden"
          />
        </div>
      </div>

      {/* Search & Subtle Filter Pills */}
      <div className="shrink-0 space-y-2 border-b border-line-subtle px-3 py-2.5">
        <div className="relative flex items-center">
          <Search className="pointer-events-none absolute left-2.5 h-3.5 w-3.5 text-ink-muted" />
          <input
            type="text"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="Search sessions…"
            aria-label="Search sessions"
            className="h-8 w-full rounded-lg border border-line-subtle bg-surface pl-8 pr-7 text-[12.5px] text-ink placeholder:text-ink-muted transition-colors focus:border-accent focus:outline-none"
          />
          {query && (
            <button
              type="button"
              onClick={() => setQuery('')}
              aria-label="Clear search"
              className="absolute right-2 rounded p-0.5 text-ink-muted hover:text-ink cursor-pointer"
            >
              <X className="h-3 w-3" />
            </button>
          )}
        </div>

        <div className="flex items-center gap-0.5" role="tablist" aria-label="Filter sessions">
          {(
            [
              { id: 'all', label: 'All' },
              { id: 'needs_human', label: 'Needs input', dot: hasNeedsHuman },
              { id: 'active', label: 'Active' },
              { id: 'review', label: 'Ready' },
            ] as const
          ).map((tab) => {
            const active = filter === tab.id;
            return (
              <button
                key={tab.id}
                type="button"
                role="tab"
                aria-selected={active}
                onClick={() => setFilter(tab.id)}
                className={`inline-flex items-center gap-1 rounded-md px-2 py-1 text-[11.5px] font-medium whitespace-nowrap transition-colors cursor-pointer ${
                  active
                    ? 'bg-elevated text-ink'
                    : 'text-ink-secondary hover:bg-elevated/50 hover:text-ink'
                }`}
              >
                {'dot' in tab && tab.dot && <StatusDot tone="attention" size="sm" />}
                <span>{tab.label}</span>
              </button>
            );
          })}
        </div>
      </div>

      {/* 2-Line Calm Session Rows */}
      <div className="flex-1 overflow-y-auto p-2 space-y-0.5">
        {filteredSessions.length === 0 ? (
          <div className="px-3 py-8 text-center">
            <p className="text-[12.5px] font-medium text-ink-secondary">
              {sessions.length === 0 ? 'No sessions yet' : 'No matching sessions'}
            </p>
            <p className="mt-1 text-[11.5px] text-ink-muted">
              {sessions.length === 0
                ? 'Start a new session to launch an agent.'
                : 'Try adjusting your search or filter.'}
            </p>
          </div>
        ) : (
          filteredSessions.map((session) => {
            const isSelected = activeView === 'sessions' && session.id === selectedSessionId;
            const isNeedsHuman = session.state === 'needs_human';
            const meta = getSessionStateMeta(session.state);
            const repo = shortRepoLabel(session.repo_url);
            const contextLeft = [repo, session.branch_name].filter(Boolean).join(' · ') || meta.label;
            const timeAgo = formatRelativeTime(
              session.finished_at || session.started_at || session.created_at,
              nowMs,
            );

            return (
              <button
                key={session.id}
                type="button"
                onClick={() => {
                  onSelectSession(session.id);
                  onCloseMobile();
                }}
                className={`group relative w-full rounded-lg px-2.5 py-2 text-left transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
                  isSelected
                    ? 'bg-elevated text-ink'
                    : 'text-ink hover:bg-elevated/55'
                }`}
              >
                {isNeedsHuman && (
                  <span
                    className="absolute inset-y-1.5 left-0 w-[2.5px] rounded-r-full bg-status-attention"
                    aria-hidden="true"
                  />
                )}

                {/* Line 1: StatusDot + concise title */}
                <div className="flex items-center gap-2">
                  <StatusDot tone={meta.tone} pulse={Boolean(meta.pulse)} size="sm" />
                  <span className="min-w-0 flex-1 truncate text-[13px] font-medium leading-snug text-ink">
                    {sessionDisplayTitle(session)}
                  </span>
                </div>

                {/* Line 2: repo · branch on left + relative time on right */}
                <div className="mt-0.5 flex items-center justify-between gap-2 pl-3.5 text-[11.5px] text-ink-muted">
                  <span className="min-w-0 truncate">{contextLeft}</span>
                  <span className="shrink-0 font-mono text-[10.5px] tabular-nums">{timeAgo}</span>
                </div>
              </button>
            );
          })
        )}
      </div>
    </div>
  );

  return (
    <>
      {/* Desktop Two-Layer Navigation */}
      <aside className="hidden h-full shrink-0 lg:flex">
        {slimRail}
        {activeView === 'sessions' && sessionListPane}
      </aside>

      {/* Mobile Slide-Over Drawer */}
      {mobileOpen && (
        <div className="fixed inset-0 z-40 flex lg:hidden">
          <div className="fixed inset-0 bg-backdrop backdrop-blur-[2px]" onClick={onCloseMobile} />
          <aside className="relative z-10 flex h-full shadow-elevated">
            {slimRail}
            {activeView === 'sessions' && sessionListPane}
          </aside>
        </div>
      )}
    </>
  );
}
