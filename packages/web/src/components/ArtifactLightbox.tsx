import { useEffect } from 'react';
import { Download, ExternalLink, X } from 'lucide-react';
import { formatBytes, formatClock } from '../lib/format';

export interface LightboxImage {
  url: string;
  name: string;
  mimeType?: string;
  sizeBytes?: number;
  createdAt?: string;
}

interface ArtifactLightboxProps {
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
      className="fixed inset-0 z-50 flex flex-col bg-black/90 backdrop-blur-sm"
      onClick={onClose}
      role="dialog"
      aria-modal="true"
      aria-label={image.name}
    >
      <div
        className="flex items-center justify-between border-b border-zinc-800 bg-zinc-950/90 px-4 py-3"
        onClick={(e) => e.stopPropagation()}
      >
        <div className="min-w-0">
          <div className="truncate font-mono text-sm font-medium text-zinc-100">{image.name}</div>
          <div className="flex items-center gap-3 text-xs text-zinc-400">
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
            className="inline-flex items-center gap-1.5 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 text-xs font-medium text-zinc-200 transition hover:border-zinc-700 hover:bg-zinc-800"
          >
            <ExternalLink className="h-3.5 w-3.5" />
            Abrir
          </a>
          <a
            href={image.url}
            download={image.name}
            className="inline-flex items-center gap-1.5 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 text-xs font-medium text-zinc-200 transition hover:border-zinc-700 hover:bg-zinc-800"
          >
            <Download className="h-3.5 w-3.5" />
            Baixar
          </a>
          <button
            type="button"
            onClick={onClose}
            className="rounded-md border border-zinc-800 bg-zinc-900 p-1.5 text-zinc-400 transition hover:border-zinc-700 hover:text-zinc-100"
            aria-label="Fechar"
          >
            <X className="h-4 w-4" />
          </button>
        </div>
      </div>

      <div className="flex flex-1 items-center justify-center overflow-auto p-6">
        <img
          src={image.url}
          alt={image.name}
          onClick={(e) => e.stopPropagation()}
          className="max-h-full max-w-full rounded-lg border border-zinc-800 shadow-2xl"
        />
      </div>
    </div>
  );
}
