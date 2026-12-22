import { useMemo, useState } from 'react';
import { Plus, Search, X } from 'lucide-react';
import type { Environment } from '../../hub/types';
import { environmentDisplayName } from '../../hub/format';
import { formatRelativeTime, shortRepoLabel } from '../../shared/lib/format';
import { Button, StatusDot } from '../../shared/components/ui';
import { getCodingAgentMeta, isRunActive, runDisplayTitle, sortRunsATC } from '../format';
import type { AgentRun } from '../types';
import { CodingAgentBadge } from './CodingAgentBadge';
import { getRunStateMeta } from './RunStateBadge';

type FilterMode = 'all' | 'needs_human' | 'active' | 'review';

export interface RunQueuePaneProps {
  runs: AgentRun[];
  environments: Environment[];
  selectedRunId: string | null;
  selectedRunAdapter?: string;
  nowMs: number;
  mobileOpen?: boolean;
  onSelectRun: (runId: string) => void;
  onOpenNewRun: () => void;
  onCloseMobile?: () => void;
}

export function RunQueuePane({
  runs,
  environments,
  selectedRunId,
  selectedRunAdapter,
  nowMs,
  mobileOpen = false,
  onSelectRun,
  onOpenNewRun,
  onCloseMobile,
}: RunQueuePaneProps) {
  const [filter, setFilter] = useState<FilterMode>('all');
  const [query, setQuery] = useState('');

  const envMap = useMemo(() => new Map(environments.map((e) => [e.id, e])), [environments]);

  const hasNeedsHuman = useMemo(() => runs.some((r) => r.state === 'needs_human'), [runs]);

  const filteredRuns = useMemo(() => {
    let list = sortRunsATC(runs);
    if (filter === 'needs_human') {
      list = list.filter((r) => r.state === 'needs_human');
    } else if (filter === 'active') {
      list = list.filter((r) => isRunActive(r.state));
    } else if (filter === 'review') {
      list = list.filter((r) => r.state === 'ready_for_review');
    }

    const q = query.trim().toLowerCase();
    if (!q) return list;

    return list.filter((r) => {
      const env = envMap.get(r.environment_id);
      const title = runDisplayTitle(r).toLowerCase();
      const repo = (r.repo_url || '').toLowerCase();
      const branch = (r.branch_name || '').toLowerCase();
      const envName = env ? environmentDisplayName(env).toLowerCase() : '';
      const rawAdapter = (r.cli_adapter || '').toLowerCase();
      const agentMeta = getCodingAgentMeta(r.cli_adapter);
      const agentFull = agentMeta.label.toLowerCase();
      const agentShort = agentMeta.shortLabel.toLowerCase();
      return (
        title.includes(q) ||
        repo.includes(q) ||
        branch.includes(q) ||
        envName.includes(q) ||
        rawAdapter.includes(q) ||
        agentFull.includes(q) ||
        agentShort.includes(q)
      );
    });
  }, [runs, filter, query, envMap]);

  const pane = (
    <div className="flex h-full w-[264px] shrink-0 flex-col border-r border-line-subtle bg-rail/60">
      <div className="flex h-13 shrink-0 items-center justify-between gap-2 border-b border-line-subtle px-3.5">
        <span className="text-[14px] font-semibold tracking-tight text-ink">Agent Runs</span>

        <div className="flex items-center gap-1">
          <Button
            variant="primary"
            size="xs"
            onClick={() => {
              onOpenNewRun();
              onCloseMobile?.();
            }}
            icon={<Plus className="h-3.5 w-3.5" />}
            title="New run (⌘N)"
          >
            New
          </Button>
          {onCloseMobile && (
            <Button
              variant="ghost"
              size="xs"
              iconOnly
              onClick={onCloseMobile}
              aria-label="Close run queue"
              icon={<X className="h-4 w-4" />}
              className="lg:hidden"
            />
          )}
        </div>
      </div>

      <div className="shrink-0 space-y-2 border-b border-line-subtle px-3 py-2.5">
        <div className="relative flex items-center">
          <Search className="pointer-events-none absolute left-2.5 h-3.5 w-3.5 text-ink-muted" />
          <input
            type="text"
            value={query}
            onChange={(e) => setQuery(e.target.value)}
            placeholder="Search runs…"
            aria-label="Search runs"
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

        <div className="flex items-center gap-0.5" role="tablist" aria-label="Filter runs">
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

      <div className="flex-1 space-y-0.5 overflow-y-auto p-2">
        {filteredRuns.length === 0 ? (
          <div className="px-3 py-8 text-center">
            <p className="text-[12.5px] font-medium text-ink-secondary">
              {runs.length === 0 ? 'No autonomous runs yet' : 'No matching runs'}
            </p>
            <p className="mt-1 text-[11.5px] text-ink-muted">
              {runs.length === 0
                ? 'Launch an agent run or attach one to an existing environment.'
                : 'Try adjusting your search or filter.'}
            </p>
          </div>
        ) : (
          filteredRuns.map((run) => {
            const isSelected = run.id === selectedRunId;
            const isNeedsHuman = run.state === 'needs_human';
            const meta = getRunStateMeta(run.state);
            const env = envMap.get(run.environment_id);
            const repo = shortRepoLabel(run.repo_url || env?.repos?.[0]?.url);
            const envLabel = env ? environmentDisplayName(env) : '';
            const contextLeft =
              [envLabel || repo, run.branch_name || env?.repos?.[0]?.branch]
                .filter(Boolean)
                .join(' · ') || meta.label;
            const timeAgo = formatRelativeTime(
              run.finished_at || run.started_at || run.created_at,
              nowMs,
            );

            return (
              <button
                key={run.id}
                type="button"
                onClick={() => {
                  onSelectRun(run.id);
                  onCloseMobile?.();
                }}
                className={`group relative w-full rounded-lg px-2.5 py-2 text-left transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
                  isSelected ? 'bg-elevated text-ink' : 'text-ink hover:bg-elevated/55'
                }`}
              >
                {isNeedsHuman && (
                  <span
                    className="absolute inset-y-1.5 left-0 w-[2.5px] rounded-r-full bg-status-attention"
                    aria-hidden="true"
                  />
                )}

                <div className="flex items-center gap-2">
                  <StatusDot tone={meta.tone} pulse={Boolean(meta.pulse)} size="sm" />
                  <span className="min-w-0 flex-1 truncate text-[13px] font-medium leading-snug text-ink">
                    {runDisplayTitle(run)}
                  </span>
                </div>

                <div className="mt-1 flex items-center justify-between gap-1.5 pl-3.5 text-[11.5px] text-ink-muted">
                  <div className="flex min-w-0 flex-1 items-center gap-1.5">
                    <CodingAgentBadge
                      adapter={
                        isSelected && selectedRunAdapter ? selectedRunAdapter : run.cli_adapter
                      }
                      size="xs"
                    />
                    <span className="min-w-0 truncate">{contextLeft}</span>
                  </div>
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
      <div className="hidden h-full shrink-0 lg:flex">{pane}</div>
      {mobileOpen && onCloseMobile && (
        <div className="fixed inset-0 z-40 flex lg:hidden">
          <div
            className="fixed inset-0 bg-backdrop backdrop-blur-[2px]"
            onClick={onCloseMobile}
          />
          <div className="relative z-10 flex h-full shadow-elevated">{pane}</div>
        </div>
      )}
    </>
  );
}
