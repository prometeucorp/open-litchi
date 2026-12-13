import type { ReactNode } from 'react';

export interface EmptyStateProps {
  icon?: ReactNode;
  title: string;
  description?: ReactNode;
  action?: ReactNode;
  compact?: boolean;
  className?: string;
}

export function EmptyState({
  icon,
  title,
  description,
  action,
  compact = false,
  className = '',
}: EmptyStateProps) {
  return (
    <div
      className={`flex flex-col items-center justify-center text-center ${
        compact ? 'px-4 py-8' : 'px-6 py-14'
      } ${className}`}
    >
      {icon && (
        <div
          className={`mb-3 inline-flex items-center justify-center rounded-xl border border-line bg-surface text-ink-secondary ${
            compact ? 'h-9 w-9' : 'h-11 w-11'
          }`}
        >
          {icon}
        </div>
      )}
      <h3
        className={`font-semibold tracking-tight text-ink ${
          compact ? 'text-[13px]' : 'text-[14.5px]'
        }`}
      >
        {title}
      </h3>
      {description && (
        <p
          className={`mt-1 max-w-[38ch] leading-relaxed text-ink-secondary ${
            compact ? 'text-[12px]' : 'text-[13px]'
          }`}
        >
          {description}
        </p>
      )}
      {action && <div className="mt-4 flex items-center gap-2">{action}</div>}
    </div>
  );
}
