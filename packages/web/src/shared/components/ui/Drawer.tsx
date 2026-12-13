import { useEffect, useId, type ReactNode } from 'react';
import { X } from 'lucide-react';
import { Button } from './Button';

export type DrawerSize = 'sm' | 'md' | 'lg' | 'xl';

export interface DrawerProps {
  open: boolean;
  onClose: () => void;
  title?: ReactNode;
  description?: ReactNode;
  side?: 'right' | 'left';
  size?: DrawerSize;
  footer?: ReactNode;
  closeOnBackdrop?: boolean;
  className?: string;
  children: ReactNode;
}

const SIZE_CLASSES: Record<DrawerSize, string> = {
  sm: 'max-w-[380px]',
  md: 'max-w-[480px]',
  lg: 'max-w-[600px]',
  xl: 'max-w-[740px]',
};

export function Drawer({
  open,
  onClose,
  title,
  description,
  side = 'right',
  size = 'md',
  footer,
  closeOnBackdrop = true,
  className = '',
  children,
}: DrawerProps) {
  const titleId = useId();
  const descriptionId = useId();

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.stopPropagation();
        onClose();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [open, onClose]);

  if (!open) return null;

  const isLeft = side === 'left';

  return (
    <div
      className={`fixed inset-0 z-50 flex bg-backdrop backdrop-blur-[2px] ${
        isLeft ? 'justify-start' : 'justify-end'
      }`}
      onMouseDown={(e) => {
        if (closeOnBackdrop && e.target === e.currentTarget) {
          onClose();
        }
      }}
    >
      <div
        role="dialog"
        aria-modal="true"
        aria-labelledby={title ? titleId : undefined}
        aria-describedby={description ? descriptionId : undefined}
        className={`flex h-full w-full flex-col bg-surface text-ink shadow-elevated ${
          isLeft ? 'border-r border-line' : 'border-l border-line'
        } ${SIZE_CLASSES[size]} ${className}`}
      >
        <div className="flex items-start justify-between gap-4 border-b border-line-subtle px-5 py-4">
          <div className="min-w-0">
            {title && (
              <h2 id={titleId} className="text-[15px] font-semibold tracking-tight text-ink">
                {title}
              </h2>
            )}
            {description && (
              <p id={descriptionId} className="mt-0.5 text-[12.5px] leading-snug text-ink-secondary">
                {description}
              </p>
            )}
          </div>
          <Button
            variant="ghost"
            size="xs"
            iconOnly
            onClick={onClose}
            aria-label="Close panel"
            icon={<X className="h-4 w-4" />}
          />
        </div>

        <div className="flex-1 overflow-y-auto px-5 py-4">{children}</div>

        {footer && (
          <div className="flex items-center justify-end gap-2 border-t border-line-subtle bg-rail/60 px-5 py-3">
            {footer}
          </div>
        )}
      </div>
    </div>
  );
}
