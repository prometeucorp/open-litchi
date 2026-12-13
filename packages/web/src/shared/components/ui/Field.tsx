import {
  forwardRef,
  type InputHTMLAttributes,
  type ReactNode,
  type SelectHTMLAttributes,
  type TextareaHTMLAttributes,
} from 'react';
import { ChevronDown } from 'lucide-react';

export interface FieldProps {
  label?: ReactNode;
  htmlFor?: string;
  hint?: ReactNode;
  error?: ReactNode;
  required?: boolean;
  labelRight?: ReactNode;
  className?: string;
  children: ReactNode;
}

export function Field({
  label,
  htmlFor,
  hint,
  error,
  required = false,
  labelRight,
  className = '',
  children,
}: FieldProps) {
  return (
    <div className={`flex flex-col gap-1.5 ${className}`}>
      {(label || labelRight) && (
        <div className="flex items-center justify-between gap-2">
          {label ? (
            <label
              htmlFor={htmlFor}
              className="text-[12.5px] font-medium text-ink"
            >
              {label}
              {required && <span className="ml-0.5 text-accent">*</span>}
            </label>
          ) : (
            <span />
          )}
          {labelRight && <div className="text-[11.5px] text-ink-muted">{labelRight}</div>}
        </div>
      )}
      {children}
      {error ? (
        <p className="text-[11.5px] leading-snug text-status-danger">{error}</p>
      ) : hint ? (
        <p className="text-[11.5px] leading-snug text-ink-muted">{hint}</p>
      ) : null}
    </div>
  );
}

const CONTROL_BASE =
  'w-full rounded-lg border bg-surface text-[13px] text-ink placeholder:text-ink-muted transition-colors focus:outline-none focus:ring-2 disabled:cursor-not-allowed disabled:opacity-50';

function controlBorder(invalid?: boolean): string {
  return invalid
    ? 'border-status-danger focus:border-status-danger focus:ring-status-danger/25'
    : 'border-line hover:border-line-strong focus:border-accent focus:ring-accent/25';
}

export interface InputProps extends InputHTMLAttributes<HTMLInputElement> {
  invalid?: boolean;
  mono?: boolean;
  leadingIcon?: ReactNode;
}

export const Input = forwardRef<HTMLInputElement, InputProps>(function Input(
  { invalid = false, mono = false, leadingIcon, className = '', ...rest },
  ref,
) {
  if (leadingIcon) {
    return (
      <div className="relative flex items-center">
        <span className="pointer-events-none absolute left-3 inline-flex items-center text-ink-muted">
          {leadingIcon}
        </span>
        <input
          ref={ref}
          aria-invalid={invalid || undefined}
          className={`${CONTROL_BASE} ${controlBorder(invalid)} h-9 pl-9 pr-3 ${
            mono ? 'font-mono text-[12.5px]' : ''
          } ${className}`}
          {...rest}
        />
      </div>
    );
  }

  return (
    <input
      ref={ref}
      aria-invalid={invalid || undefined}
      className={`${CONTROL_BASE} ${controlBorder(invalid)} h-9 px-3 ${
        mono ? 'font-mono text-[12.5px]' : ''
      } ${className}`}
      {...rest}
    />
  );
});

export interface TextareaProps extends TextareaHTMLAttributes<HTMLTextAreaElement> {
  invalid?: boolean;
  mono?: boolean;
}

export const Textarea = forwardRef<HTMLTextAreaElement, TextareaProps>(function Textarea(
  { invalid = false, mono = false, className = '', ...rest },
  ref,
) {
  return (
    <textarea
      ref={ref}
      aria-invalid={invalid || undefined}
      className={`${CONTROL_BASE} ${controlBorder(invalid)} min-h-[84px] px-3 py-2 leading-relaxed ${
        mono ? 'font-mono text-[12px]' : ''
      } ${className}`}
      {...rest}
    />
  );
});

export interface SelectProps extends SelectHTMLAttributes<HTMLSelectElement> {
  invalid?: boolean;
}

export const Select = forwardRef<HTMLSelectElement, SelectProps>(function Select(
  { invalid = false, className = '', children, ...rest },
  ref,
) {
  return (
    <div className="relative">
      <select
        ref={ref}
        aria-invalid={invalid || undefined}
        className={`${CONTROL_BASE} ${controlBorder(invalid)} h-9 appearance-none pl-3 pr-8 ${className}`}
        {...rest}
      >
        {children}
      </select>
      <ChevronDown
        className="pointer-events-none absolute right-2.5 top-1/2 h-4 w-4 -translate-y-1/2 text-ink-muted"
        aria-hidden="true"
      />
    </div>
  );
});
