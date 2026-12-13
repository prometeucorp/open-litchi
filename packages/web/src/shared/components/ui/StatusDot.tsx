export type StatusTone = 'neutral' | 'success' | 'attention' | 'danger' | 'info' | 'paused';

export interface StatusDotProps {
  tone?: StatusTone;
  /** Only use pulse={true} for attention / needs_human states. */
  pulse?: boolean;
  size?: 'sm' | 'md';
  label?: string;
  className?: string;
}

const TONE_DOT_CLASSES: Record<StatusTone, string> = {
  neutral: 'bg-ink-muted',
  success: 'bg-status-success',
  attention: 'bg-status-attention',
  danger: 'bg-status-danger',
  info: 'bg-status-info',
  paused: 'bg-status-paused',
};

const SIZE_CLASSES: Record<'sm' | 'md', string> = {
  sm: 'h-1.5 w-1.5',
  md: 'h-2 w-2',
};

export function StatusDot({
  tone = 'neutral',
  pulse = false,
  size = 'sm',
  label,
  className = '',
}: StatusDotProps) {
  const dotColor = TONE_DOT_CLASSES[tone];
  const dim = SIZE_CLASSES[size];

  return (
    <span
      className={`relative inline-flex shrink-0 items-center justify-center ${dim} ${className}`}
      role={label ? 'status' : undefined}
      aria-label={label}
      title={label}
    >
      {pulse && (
        <span
          className={`animate-attention-pulse absolute inline-flex h-full w-full rounded-full ${dotColor}`}
          aria-hidden="true"
        />
      )}
      <span className={`relative inline-flex rounded-full ${dim} ${dotColor}`} />
    </span>
  );
}
