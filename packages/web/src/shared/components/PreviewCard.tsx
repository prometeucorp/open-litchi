import { useState } from 'react';
import { Check, Copy, ExternalLink, Loader2, Trash2 } from 'lucide-react';
import { copyToClipboard } from '../lib/clipboard';
import { Button, StatusDot } from './ui';

export interface PreviewCardModel {
  id: string;
  environment_id: string;
  name: string;
  vm_port: number;
  url?: string;
  fallback_url?: string;
  path?: string;
  healthy?: boolean;
  active: boolean;
}

export interface PreviewCardProps {
  preview: PreviewCardModel;
  requiresAuthUrl?: boolean;
  onMintAuthUrl?: (previewId: string) => Promise<string>;
  onDelete?: (previewId: string) => Promise<void> | void;
  deleting?: boolean;
}

export function resolvePreviewUrls(preview: PreviewCardModel): {
  primary: string;
  fallback: string;
  isWildcard: boolean;
} {
  const pathFallback =
    preview.fallback_url ||
    (preview.path && preview.path.startsWith('/preview/')
      ? preview.path
      : `/preview/${encodeURIComponent(preview.environment_id)}/${preview.vm_port}/`);
  const primary = preview.url || pathFallback;
  const isWildcard = /^https?:\/\//i.test(primary);
  return { primary, fallback: pathFallback, isWildcard };
}

export function PreviewCard({
  preview,
  requiresAuthUrl = false,
  onMintAuthUrl,
  onDelete,
  deleting = false,
}: PreviewCardProps) {
  const [opening, setOpening] = useState(false);
  const [copyingSigned, setCopyingSigned] = useState(false);
  const [copiedSigned, setCopiedSigned] = useState(false);
  const [openError, setOpenError] = useState<string | null>(null);

  const { primary, fallback, isWildcard } = resolvePreviewUrls(preview);
  const needsTicket = isWildcard && requiresAuthUrl && Boolean(onMintAuthUrl);
  const healthy = preview.healthy ?? preview.active;

  const handleOpen = async () => {
    setOpenError(null);
    if (!needsTicket || !onMintAuthUrl) {
      window.open(primary, '_blank', 'noopener,noreferrer');
      return;
    }
    setOpening(true);
    try {
      const signedUrl = await onMintAuthUrl(preview.id);
      window.open(signedUrl, '_blank', 'noopener,noreferrer');
    } catch (err) {
      setOpenError(err instanceof Error ? err.message : 'Failed to authorize preview link.');
    } finally {
      setOpening(false);
    }
  };

  const handleCopyUrl = async () => {
    setOpenError(null);
    if (needsTicket && onMintAuthUrl) {
      setCopyingSigned(true);
      try {
        const signedUrl = await onMintAuthUrl(preview.id);
        await copyToClipboard(signedUrl);
        setCopiedSigned(true);
        window.setTimeout(() => setCopiedSigned(false), 1800);
      } catch (err) {
        setOpenError(err instanceof Error ? err.message : 'Failed to create signed URL.');
      } finally {
        setCopyingSigned(false);
      }
      return;
    }
    const absoluteUrl = primary.startsWith('/') && typeof window !== 'undefined'
      ? `${window.location.origin}${primary}`
      : primary;
    await copyToClipboard(absoluteUrl);
    setCopiedSigned(true);
    window.setTimeout(() => setCopiedSigned(false), 1800);
  };

  return (
    <div className="flex flex-col justify-between gap-2.5 rounded-xl border border-line bg-surface p-3.5 transition-colors hover:border-line-strong">
      <div className="flex items-start justify-between gap-2.5">
        <div className="min-w-0 flex-1">
          <div className="flex items-center gap-2">
            <StatusDot
              tone={healthy ? 'success' : preview.active ? 'attention' : 'neutral'}
              size="sm"
            />
            <span className="truncate text-[13px] font-medium text-ink">
              {preview.name || `Service :${preview.vm_port}`}
            </span>
            <span className="shrink-0 rounded bg-elevated px-1.5 py-0.5 font-mono text-[10.5px] text-ink-secondary tabular-nums">
              :{preview.vm_port}
            </span>
          </div>
          <div className="mt-1 truncate font-mono text-[11px] text-ink-muted" title={primary}>
            {primary}
          </div>
          {isWildcard && fallback && fallback !== primary && (
            <a
              href={fallback}
              target="_blank"
              rel="noopener noreferrer"
              className="mt-0.5 inline-block truncate font-mono text-[10.5px] text-ink-muted underline decoration-line underline-offset-2 hover:text-ink-secondary"
            >
              Fallback: {fallback}
            </a>
          )}
        </div>

        {onDelete && (
          <Button
            variant="ghost"
            size="xs"
            iconOnly
            loading={deleting}
            onClick={() => void onDelete(preview.id)}
            aria-label={`Remove preview on port ${preview.vm_port}`}
            title="Remove preview"
            className="hover:text-status-danger"
            icon={<Trash2 className="h-3.5 w-3.5" />}
          />
        )}
      </div>

      {openError && (
        <p className="text-[11.5px] text-status-danger">{openError}</p>
      )}

      <div className="flex items-center justify-end gap-1.5 pt-0.5">
        <Button
          variant="ghost"
          size="xs"
          loading={copyingSigned}
          onClick={() => void handleCopyUrl()}
          icon={
            copiedSigned ? (
              <Check className="h-3 w-3 text-status-success" />
            ) : (
              <Copy className="h-3 w-3" />
            )
          }
          title={needsTicket ? 'Copy signed 60s preview URL (for Orca browser)' : 'Copy preview URL'}
        >
          {copiedSigned ? 'Copied' : needsTicket ? 'Copy signed URL' : 'Copy URL'}
        </Button>

        <Button
          variant="secondary"
          size="xs"
          loading={opening}
          onClick={() => void handleOpen()}
          icon={
            opening ? (
              <Loader2 className="h-3 w-3 animate-spin" />
            ) : (
              <ExternalLink className="h-3 w-3" />
            )
          }
        >
          Open
        </Button>
      </div>
    </div>
  );
}
