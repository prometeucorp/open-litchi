import type { HTMLAttributes } from 'react';
import { StatusDot, type StatusTone } from './StatusDot';

export type BadgeTone = StatusTone | 'accent';

export interface BadgeProps extends HTMLAttributes<HTMLSpanElement> {
  tone?: BadgeTone;
  size?: 'sm' | 'md';
  dot?: boolean;
  /** Only set pulse={true} for attention / needs_human states. */
  pulse?: boolean;
  mono?: boolean;
}

const TONE_CLASSES: Record<BadgeTone, string> = {
  neutral: 'bg-elevated text-ink-secondary border-line',
  success: 'bg-status-success-soft text-status-success border-status-success/25',
  attention: 'bg-status-attention-soft text-status-attention border-status-attention/35',
  danger: 'bg-status-danger-soft text-status-danger border-status-danger/30',
  info: 'bg-status-info-soft text-status-info border-status-info/25',
  paused: 'bg-status-paused-soft text-status-paused border-status-paused/30',
  accent: 'bg-accent-soft text-accent border-accent/30',
};

const SIZE_CLASSES: Record<'sm' | 'md', string> = {
  sm: 'px-1.5 py-0.5 text-[10.5px] gap-1',
  md: 'px-2 py-0.5 text-[11px] gap-1.5',
};

export function Badge({
  tone = 'neutral',
  size = 'md',
  dot = false,
  pulse = false,
  mono = false,
  className = '',
  children,
  ...rest
}: BadgeProps) {
  const dotTone: StatusTone = tone === 'accent' ? 'danger' : tone;

  return (
    <span
      className={`inline-flex shrink-0 items-center rounded-full border font-medium leading-tight tracking-tight whitespace-nowrap ${SIZE_CLASSES[size]} ${TONE_CLASSES[tone]} ${
        mono ? 'font-mono tabular-nums' : ''
      } ${className}`}
      {...rest}
    >
      {dot && <StatusDot tone={dotTone} pulse={pulse} size="sm" />}
      {children}
    </span>
  );
}
