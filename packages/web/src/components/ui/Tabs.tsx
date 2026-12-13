import type { ReactNode } from 'react';

export interface TabItem<T extends string = string> {
  id: T;
  label: string;
  icon?: ReactNode;
  count?: number;
  badge?: ReactNode;
  disabled?: boolean;
}

export interface TabsProps<T extends string = string> {
  items: TabItem<T>[];
  value: T;
  onChange: (value: T) => void;
  variant?: 'underline' | 'segmented' | 'pills';
  size?: 'sm' | 'md';
  ariaLabel?: string;
  className?: string;
}

export function Tabs<T extends string = string>({
  items,
  value,
  onChange,
  variant = 'underline',
  size = 'sm',
  ariaLabel,
  className = '',
}: TabsProps<T>) {
  const isSm = size === 'sm';

  if (variant === 'segmented') {
    return (
      <div
        role="tablist"
        aria-label={ariaLabel}
        className={`inline-flex items-center gap-0.5 rounded-lg border border-line bg-rail p-0.5 ${className}`}
      >
        {items.map((item) => {
          const active = item.id === value;
          return (
            <button
              key={item.id}
              type="button"
              role="tab"
              aria-selected={active}
              disabled={item.disabled}
              onClick={() => onChange(item.id)}
              className={`inline-flex items-center gap-1.5 rounded-md font-medium whitespace-nowrap transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 disabled:pointer-events-none disabled:opacity-40 ${
                isSm ? 'px-2.5 py-1 text-[12px]' : 'px-3 py-1.5 text-[12.5px]'
              } ${
                active
                  ? 'bg-elevated text-ink shadow-2xs'
                  : 'text-ink-secondary hover:text-ink'
              }`}
            >
              {item.icon && <span className="inline-flex shrink-0 items-center">{item.icon}</span>}
              <span>{item.label}</span>
              {typeof item.count === 'number' && (
                <span
                  className={`rounded-full px-1.5 py-px font-mono text-[10.5px] tabular-nums ${
                    active ? 'bg-surface text-ink' : 'bg-elevated/70 text-ink-muted'
                  }`}
                >
                  {item.count}
                </span>
              )}
              {item.badge}
            </button>
          );
        })}
      </div>
    );
  }

  if (variant === 'pills') {
    return (
      <div
        role="tablist"
        aria-label={ariaLabel}
        className={`inline-flex items-center gap-1 ${className}`}
      >
        {items.map((item) => {
          const active = item.id === value;
          return (
            <button
              key={item.id}
              type="button"
              role="tab"
              aria-selected={active}
              disabled={item.disabled}
              onClick={() => onChange(item.id)}
              className={`inline-flex items-center gap-1.5 rounded-md font-medium whitespace-nowrap transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 disabled:pointer-events-none disabled:opacity-40 ${
                isSm ? 'px-2.5 py-1 text-[12px]' : 'px-3 py-1.5 text-[12.5px]'
              } ${
                active
                  ? 'bg-elevated text-ink'
                  : 'text-ink-secondary hover:bg-elevated/50 hover:text-ink'
              }`}
            >
              {item.icon && <span className="inline-flex shrink-0 items-center">{item.icon}</span>}
              <span>{item.label}</span>
              {typeof item.count === 'number' && (
                <span
                  className={`rounded-full px-1.5 py-px font-mono text-[10.5px] tabular-nums ${
                    active ? 'bg-surface text-ink' : 'bg-elevated text-ink-muted'
                  }`}
                >
                  {item.count}
                </span>
              )}
              {item.badge}
            </button>
          );
        })}
      </div>
    );
  }

  // Default: 'underline' (GitHub / Orca style neutral high-contrast ink)
  return (
    <div
      role="tablist"
      aria-label={ariaLabel}
      className={`flex items-center gap-1 border-b border-line-subtle ${className}`}
    >
      {items.map((item) => {
        const active = item.id === value;
        return (
          <button
            key={item.id}
            type="button"
            role="tab"
            aria-selected={active}
            disabled={item.disabled}
            onClick={() => onChange(item.id)}
            className={`relative inline-flex items-center gap-1.5 font-medium whitespace-nowrap transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 disabled:pointer-events-none disabled:opacity-40 ${
              isSm ? 'px-2.5 py-2 text-[12.5px]' : 'px-3 py-2.5 text-[13px]'
            } ${active ? 'text-ink' : 'text-ink-secondary hover:text-ink'}`}
          >
            {item.icon && <span className="inline-flex shrink-0 items-center">{item.icon}</span>}
            <span>{item.label}</span>
            {typeof item.count === 'number' && (
              <span
                className={`rounded-full px-1.5 py-px font-mono text-[10.5px] tabular-nums ${
                  active ? 'bg-elevated text-ink' : 'bg-elevated/60 text-ink-muted'
                }`}
              >
                {item.count}
              </span>
            )}
            {item.badge}
            {active && (
              <span
                className="absolute inset-x-1.5 -bottom-px h-[2px] rounded-full bg-ink"
                aria-hidden="true"
              />
            )}
          </button>
        );
      })}
    </div>
  );
}
