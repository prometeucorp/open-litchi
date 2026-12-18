import type { ReactNode } from 'react';
import { StatusDot } from '../../shared/components/ui';

export interface BrainTopBarProps {
  title: string;
  titleNode?: ReactNode;
  subtitle?: string;
  liveEnabled: boolean;
  togglingLive?: boolean;
  wsConnected?: boolean;
  leftSlot?: ReactNode;
  rightSlot?: ReactNode;
  onToggleLive: (next: boolean) => void;
}

export function BrainTopBar({
  title,
  titleNode,
  subtitle,
  liveEnabled,
  togglingLive = false,
  wsConnected = false,
  leftSlot,
  rightSlot,
  onToggleLive,
}: BrainTopBarProps) {
  return (
    <header className="flex h-11 shrink-0 items-center justify-between gap-3 border-b border-line-subtle bg-rail px-4">
      <div className="flex min-w-0 items-center gap-2.5">
        {titleNode ?? (
          <span className="truncate text-[13.5px] font-semibold tracking-tight text-ink">
            {title}
          </span>
        )}
        {subtitle && (
          <span className="hidden truncate rounded border border-line-subtle bg-surface px-1.5 py-0.5 font-mono text-[10.5px] text-ink-muted sm:inline-block">
            {subtitle}
          </span>
        )}
        {leftSlot}
      </div>

      <div className="flex shrink-0 items-center gap-2">
        {rightSlot}

        <StatusDot
          tone={wsConnected ? 'success' : 'neutral'}
          size="sm"
          label={wsConnected ? 'Slack realtime connected' : 'Brain engine online'}
        />

        <button
          type="button"
          role="switch"
          aria-checked={liveEnabled}
          disabled={togglingLive}
          onClick={() => onToggleLive(!liveEnabled)}
          title={
            liveEnabled
              ? 'Live Brain ON — incoming hydrated Slack threads automatically trigger matching circuits (respecting Oversee).'
              : 'Live Brain OFF — safe Manual / Dry-Run mode.'
          }
          className={`inline-flex h-[30px] items-center gap-2 rounded-full border pl-2 pr-2.5 text-[11.5px] font-semibold transition-all select-none cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 disabled:opacity-55 ${
            liveEnabled
              ? 'border-status-success/35 bg-status-success-soft text-status-success'
              : 'border-line bg-surface text-ink hover:border-line-strong hover:bg-elevated'
          }`}
        >
          <span
            className={`relative h-4 w-7 shrink-0 rounded-full border transition-colors ${
              liveEnabled
                ? 'border-status-success bg-status-success'
                : 'border-line-strong bg-elevated'
            }`}
          >
            <span
              className={`absolute top-[2px] left-[2px] h-2.5 w-2.5 rounded-full transition-transform ${
                liveEnabled
                  ? 'translate-x-3 bg-white'
                  : 'translate-x-0 bg-ink-secondary'
              }`}
            />
          </span>
          <span>{liveEnabled ? 'Live Brain: ON' : 'Live Brain'}</span>
        </button>
      </div>
    </header>
  );
}
