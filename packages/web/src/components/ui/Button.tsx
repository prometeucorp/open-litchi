import { forwardRef, type ButtonHTMLAttributes, type ReactNode } from 'react';
import { Loader2 } from 'lucide-react';

export type ButtonVariant = 'primary' | 'secondary' | 'ghost' | 'danger';
export type ButtonSize = 'xs' | 'sm' | 'md';

export interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: ButtonVariant;
  size?: ButtonSize;
  loading?: boolean;
  icon?: ReactNode;
  iconOnly?: boolean;
}

const VARIANT_CLASSES: Record<ButtonVariant, string> = {
  primary:
    'bg-accent text-accent-fg border border-transparent hover:bg-accent-hover shadow-xs',
  secondary:
    'bg-surface text-ink border border-line hover:bg-elevated hover:border-line-strong',
  ghost:
    'bg-transparent text-ink-secondary border border-transparent hover:bg-elevated hover:text-ink',
  danger:
    'bg-status-danger-soft text-status-danger border border-status-danger/30 hover:bg-status-danger hover:text-white hover:border-status-danger',
};

const SIZE_CLASSES: Record<ButtonSize, { standard: string; iconOnly: string; spinner: string }> = {
  xs: {
    standard: 'h-7 px-2 text-[11.5px] gap-1.5 rounded-md',
    iconOnly: 'h-7 w-7 p-0 rounded-md',
    spinner: 'h-3 w-3',
  },
  sm: {
    standard: 'h-8 px-2.5 text-[12.5px] gap-1.5 rounded-md',
    iconOnly: 'h-8 w-8 p-0 rounded-md',
    spinner: 'h-3.5 w-3.5',
  },
  md: {
    standard: 'h-9 px-3.5 text-[13px] gap-2 rounded-lg',
    iconOnly: 'h-9 w-9 p-0 rounded-lg',
    spinner: 'h-4 w-4',
  },
};

export const Button = forwardRef<HTMLButtonElement, ButtonProps>(function Button(
  {
    variant = 'secondary',
    size = 'md',
    loading = false,
    icon,
    iconOnly = false,
    disabled,
    type = 'button',
    className = '',
    children,
    ...rest
  },
  ref,
) {
  const sizeSpec = SIZE_CLASSES[size];
  const isDisabled = disabled || loading;

  return (
    <button
      ref={ref}
      type={type}
      disabled={isDisabled}
      className={`inline-flex shrink-0 items-center justify-center font-medium leading-none whitespace-nowrap transition-colors select-none cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 focus-visible:ring-offset-1 focus-visible:ring-offset-canvas disabled:pointer-events-none disabled:opacity-50 ${VARIANT_CLASSES[variant]} ${
        iconOnly ? sizeSpec.iconOnly : sizeSpec.standard
      } ${className}`}
      {...rest}
    >
      {loading ? (
        <Loader2 className={`${sizeSpec.spinner} shrink-0 animate-spin`} aria-hidden="true" />
      ) : (
        icon && <span className="inline-flex shrink-0 items-center">{icon}</span>
      )}
      {!iconOnly && children}
      {iconOnly && !icon && !loading && children}
    </button>
  );
});
