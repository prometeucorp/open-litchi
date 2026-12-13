import { useState, type ReactNode } from 'react';
import { ChevronRight } from 'lucide-react';

export interface DisclosureProps {
  title: ReactNode;
  summary?: ReactNode;
  defaultOpen?: boolean;
  open?: boolean;
  onOpenChange?: (open: boolean) => void;
  variant?: 'card' | 'subtle' | 'inline';
  className?: string;
  contentClassName?: string;
  children: ReactNode;
}

export function Disclosure({
  title,
  summary,
  defaultOpen = false,
  open: controlledOpen,
  onOpenChange,
  variant = 'subtle',
  className = '',
  contentClassName = '',
  children,
}: DisclosureProps) {
  const [uncontrolledOpen, setUncontrolledOpen] = useState(defaultOpen);
  const isControlled = controlledOpen !== undefined;
  const isOpen = isControlled ? controlledOpen : uncontrolledOpen;

  const toggle = () => {
    const next = !isOpen;
    if (!isControlled) {
      setUncontrolledOpen(next);
    }
    onOpenChange?.(next);
  };

  if (variant === 'inline') {
    return (
      <div className={className}>
        <button
          type="button"
          onClick={toggle}
          aria-expanded={isOpen}
          className="inline-flex items-center gap-1.5 rounded-md py-1 text-[12.5px] font-medium text-ink-secondary transition-colors cursor-pointer hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
        >
          <ChevronRight
            className={`h-3.5 w-3.5 shrink-0 text-ink-muted transition-transform duration-150 ${
              isOpen ? 'rotate-90 text-ink' : ''
            }`}
          />
          <span>{title}</span>
          {summary && <span className="text-[11.5px] font-normal text-ink-muted">{summary}</span>}
        </button>
        {isOpen && <div className={`mt-2 ${contentClassName}`}>{children}</div>}
      </div>
    );
  }

  const containerClasses =
    variant === 'card'
      ? 'rounded-lg border border-line bg-surface'
      : 'rounded-lg border border-line-subtle bg-rail/50';

  return (
    <div className={`${containerClasses} ${className}`}>
      <button
        type="button"
        onClick={toggle}
        aria-expanded={isOpen}
        className="flex w-full items-center justify-between gap-3 rounded-lg px-3 py-2 text-left text-[12.5px] font-medium text-ink-secondary transition-colors cursor-pointer hover:text-ink focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
      >
        <span className="flex min-w-0 items-center gap-2">
          <ChevronRight
            className={`h-3.5 w-3.5 shrink-0 text-ink-muted transition-transform duration-150 ${
              isOpen ? 'rotate-90 text-ink' : ''
            }`}
          />
          <span className="truncate">{title}</span>
        </span>
        {summary && (
          <span className="shrink-0 text-[11.5px] font-normal text-ink-muted">{summary}</span>
        )}
      </button>
      {isOpen && (
        <div className={`border-t border-line-subtle px-3 py-3 ${contentClassName}`}>
          {children}
        </div>
      )}
    </div>
  );
}
