import { ExternalLink, FileText, Globe, Image as ImageIcon } from 'lucide-react';
import { hubApi } from '../../hub/api';
import type { EnvironmentPreview } from '../../hub/types';
import { formatBytes, formatClock } from '../../shared/lib/format';
import { PreviewCard } from '../../shared/components/PreviewCard';
import { EmptyState } from '../../shared/components/ui';
import { artifactUrl } from '../format';
import type { Artifact } from '../types';
import type { LightboxImage } from './ArtifactLightbox';

export interface ArtifactsGridProps {
  environmentId: string;
  previews: EnvironmentPreview[];
  artifacts: Artifact[];
  publicPreviews?: boolean;
  hasAuthToken: boolean;
  onOpenImage: (image: LightboxImage) => void;
}

export function ArtifactsGrid({
  environmentId,
  previews,
  artifacts,
  publicPreviews = false,
  hasAuthToken,
  onOpenImage,
}: ArtifactsGridProps) {
  const hasNothing = previews.length === 0 && artifacts.length === 0;
  const requiresAuthUrl = hasAuthToken && !publicPreviews;

  const handleMintAuthUrl = async (previewId: string): Promise<string> => {
    const res = await hubApi.mintPreviewAuthUrl(environmentId, previewId);
    return res.url;
  };

  if (hasNothing) {
    return (
      <div className="flex h-full items-center justify-center bg-canvas">
        <EmptyState
          icon={<Globe className="h-5 w-5" />}
          title="No previews or artifacts yet"
          description="Live Review Apps and captured Playwright screenshots will appear here as the agent works."
        />
      </div>
    );
  }

  return (
    <div className="flex h-full min-h-0 flex-col overflow-y-auto bg-canvas">
      <div className="space-y-6 p-4">
        {previews.length > 0 && (
          <section>
            <div className="mb-2.5 flex items-center justify-between">
              <h3 className="text-[12px] font-semibold tracking-tight text-ink-secondary">
                Live Review Apps
              </h3>
              <span className="font-mono text-[11px] text-ink-muted tabular-nums">
                {previews.length}
              </span>
            </div>

            <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
              {previews.map((prev) => (
                <PreviewCard
                  key={prev.id || `${prev.environment_id}-${prev.vm_port}`}
                  preview={prev}
                  requiresAuthUrl={requiresAuthUrl}
                  onMintAuthUrl={handleMintAuthUrl}
                />
              ))}
            </div>
          </section>
        )}

        {artifacts.length > 0 && (
          <section>
            <div className="mb-2.5 flex items-center justify-between">
              <h3 className="text-[12px] font-semibold tracking-tight text-ink-secondary">
                Artifacts &amp; Screenshots
              </h3>
              <span className="font-mono text-[11px] text-ink-muted tabular-nums">
                {artifacts.length}
              </span>
            </div>

            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              {artifacts.map((art) => {
                const url = artifactUrl(art.id, art.url);
                const isImage = (art.mime_type || '').startsWith('image/');

                if (isImage) {
                  return (
                    <button
                      key={art.id}
                      type="button"
                      onClick={() =>
                        onOpenImage({
                          url,
                          name: art.name,
                          mimeType: art.mime_type,
                          sizeBytes: art.size_bytes,
                          createdAt: art.created_at,
                        })
                      }
                      className="group overflow-hidden rounded-xl border border-line bg-surface text-left transition-colors cursor-pointer hover:border-line-strong"
                    >
                      <div className="aspect-video w-full overflow-hidden bg-rail">
                        <img
                          src={url}
                          alt={art.name}
                          loading="lazy"
                          className="h-full w-full object-cover transition duration-200 group-hover:scale-[1.02]"
                        />
                      </div>
                      <div className="flex items-center justify-between gap-2 px-3 py-2">
                        <span className="inline-flex min-w-0 items-center gap-1.5 truncate font-mono text-[11.5px] font-medium text-ink">
                          <ImageIcon className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                          <span className="truncate">{art.name}</span>
                        </span>
                        <span className="shrink-0 font-mono text-[10.5px] text-ink-muted tabular-nums">
                          {formatBytes(art.size_bytes)}
                        </span>
                      </div>
                    </button>
                  );
                }

                return (
                  <a
                    key={art.id}
                    href={url}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="group flex items-center justify-between gap-3 rounded-xl border border-line bg-surface p-3 transition-colors hover:border-line-strong hover:bg-elevated/40"
                  >
                    <div className="flex min-w-0 items-center gap-2.5">
                      <div className="flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-line-subtle bg-rail text-ink-secondary">
                        <FileText className="h-4 w-4" />
                      </div>
                      <div className="min-w-0">
                        <div className="truncate font-mono text-[12px] font-medium text-ink">
                          {art.name}
                        </div>
                        <div className="mt-0.5 flex items-center gap-1.5 font-mono text-[10.5px] text-ink-muted tabular-nums">
                          <span>{formatBytes(art.size_bytes)}</span>
                          <span>·</span>
                          <span>{formatClock(art.created_at)}</span>
                        </div>
                      </div>
                    </div>
                    <ExternalLink className="h-3.5 w-3.5 shrink-0 text-ink-muted transition-colors group-hover:text-ink" />
                  </a>
                );
              })}
            </div>
          </section>
        )}
      </div>
    </div>
  );
}
