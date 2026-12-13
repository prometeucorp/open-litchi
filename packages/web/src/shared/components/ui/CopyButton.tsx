import { useEffect, useRef, useState } from 'react';
import { Check, Copy } from 'lucide-react';
import { copyToClipboard } from '../../lib/clipboard';
import { Button, type ButtonSize } from './Button';

export interface CopyButtonProps {
  value: string;
  label?: string;
  copiedLabel?: string;
  size?: ButtonSize;
  variant?: 'secondary' | 'ghost';
  title?: string;
  className?: string;
}

export function CopyButton({
  value,
  label,
  copiedLabel = 'Copied',
  size = 'xs',
  variant = 'ghost',
  title = 'Copy to clipboard',
  className = '',
}: CopyButtonProps) {
  const [copied, setCopied] = useState(false);
  const timerRef = useRef<number | null>(null);

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
    };
  }, []);

  const handleCopy = async () => {
    const ok = await copyToClipboard(value);
    if (!ok) return;
    setCopied(true);
    if (timerRef.current !== null) {
      window.clearTimeout(timerRef.current);
    }
    timerRef.current = window.setTimeout(() => {
      setCopied(false);
    }, 1800);
  };

  const iconSize = size === 'xs' ? 'h-3.5 w-3.5' : 'h-4 w-4';
  const iconOnly = !label;

  return (
    <Button
      variant={variant}
      size={size}
      iconOnly={iconOnly}
      onClick={handleCopy}
      title={copied ? copiedLabel : title}
      aria-label={copied ? copiedLabel : label || title}
      icon={
        copied ? (
          <Check className={`${iconSize} text-status-success`} />
        ) : (
          <Copy className={iconSize} />
        )
      }
      className={className}
    >
      {label ? (copied ? copiedLabel : label) : null}
    </Button>
  );
}
