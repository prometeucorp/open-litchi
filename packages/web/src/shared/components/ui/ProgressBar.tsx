import type { ReactNode } from 'react';

export type ProgressTone = 'neutral' | 'accent' | 'success' | 'attention' | 'danger' | 'info';

export interface ProgressBarProps {
  /** Percentage from 0 to 100. Ignored when indeterminate is true. */
  value?: number;
  indeterminate?: boolean;
  tone?: ProgressTone;
  size?: 'xs' | 'sm' | 'md';
  label?: ReactNode;
  valueLabel?: ReactNode;
  className?: string;
}

const FILL_CLASSES: Record<ProgressTone, string> = {
  neutral: 'bg-ink-secondary',
  accent: 'bg-accent',
  success: 'bg-status-success',
  attention: 'bg-status-attention',
  danger: 'bg-status-danger',
  info: 'bg-status-info',
};

const TRACK_HEIGHT: Record<'xs' | 'sm' | 'md', string> = {
  xs: 'h-1',
  sm: 'h-1.5',
  md: 'h-2',
};

export function ProgressBar({
  value = 0,
  indeterminate = false,
  tone = 'neutral',
  size = 'sm',
  label,
  valueLabel,
  className = '',
}: ProgressBarProps) {
  const clamped = Math.max(0, Math.min(100, Number.isFinite(value) ? value : 0));

  return (
    <div className={`flex flex-col gap-1.5 ${className}`}>
      {(label || valueLabel) && (
        <div className="flex items-center justify-between gap-2 text-[11.5px]">
          <span className="truncate text-ink-secondary">{label}</span>
          {valueLabel && (
            <span className="shrink-0 font-mono text-ink-muted tabular-nums">{valueLabel}</span>
          )}
        </div>
      )}
      <div
        role="progressbar"
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={indeterminate ? undefined : Math.round(clamped)}
        className={`relative w-full overflow-hidden rounded-full bg-elevated ${TRACK_HEIGHT[size]}`}
      >
        {indeterminate ? (
          <div
            className={`animate-progress-indeterminate h-full w-1/3 rounded-full ${FILL_CLASSES[tone]}`}
          />
        ) : (
          <div
            className={`h-full rounded-full transition-[width] duration-300 ease-out ${FILL_CLASSES[tone]}`}
            style={{ width: `${clamped}%` }}
          />
        )}
      </div>
    </div>
  );
}
