import { useEffect } from 'react';
import { Download, ExternalLink, X } from 'lucide-react';
import { formatBytes, formatClock } from '../../shared/lib/format';
import { Button } from '../../shared/components/ui';

export interface LightboxImage {
  url: string;
  name: string;
  mimeType?: string;
  sizeBytes?: number;
  createdAt?: string;
}

export interface ArtifactLightboxProps {
  image: LightboxImage | null;
  onClose: () => void;
}

export function ArtifactLightbox({ image, onClose }: ArtifactLightboxProps) {
  useEffect(() => {
    if (!image) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [image, onClose]);

  if (!image) return null;

  return (
    <div
      className="fixed inset-0 z-50 flex flex-col bg-backdrop backdrop-blur-sm"
      onClick={onClose}
      role="dialog"
      aria-modal="true"
      aria-label={image.name}
    >
      <div
        className="flex items-center justify-between gap-4 border-b border-line bg-surface px-4 py-3"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="min-w-0">
          <div className="truncate font-mono text-[13px] font-medium text-ink">{image.name}</div>
          <div className="mt-0.5 flex items-center gap-3 text-[11.5px] text-ink-secondary">
            {image.mimeType && <span>{image.mimeType}</span>}
            {typeof image.sizeBytes === 'number' && image.sizeBytes > 0 && (
              <span className="tabular-nums">{formatBytes(image.sizeBytes)}</span>
            )}
            {image.createdAt && <span className="tabular-nums">{formatClock(image.createdAt)}</span>}
          </div>
        </div>

        <div className="flex items-center gap-2">
          <a
            href={image.url}
            target="_blank"
            rel="noopener noreferrer"
            className="inline-flex h-8 items-center gap-1.5 rounded-md border border-line bg-surface px-2.5 text-[12.5px] font-medium text-ink transition-colors hover:border-line-strong hover:bg-elevated focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
          >
            <ExternalLink className="h-3.5 w-3.5" />
            Open
          </a>
          <a
            href={image.url}
            download={image.name}
            className="inline-flex h-8 items-center gap-1.5 rounded-md border border-line bg-surface px-2.5 text-[12.5px] font-medium text-ink transition-colors hover:border-line-strong hover:bg-elevated focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
          >
            <Download className="h-3.5 w-3.5" />
            Download
          </a>
          <Button
            variant="ghost"
            size="sm"
            iconOnly
            onClick={onClose}
            aria-label="Close"
            icon={<X className="h-4 w-4" />}
          />
        </div>
      </div>

      <div className="flex flex-1 items-center justify-center overflow-auto p-6">
        <img
          src={image.url}
          alt={image.name}
          onClick={(e) => e.stopPropagation()}
          className="max-h-full max-w-full rounded-lg border border-line shadow-elevated"
        />
      </div>
    </div>
  );
}
