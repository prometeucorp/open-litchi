import { useState, type FormEvent } from 'react';
import { Globe, Lock, Plus } from 'lucide-react';
import { PreviewCard } from '../../shared/components/PreviewCard';
import { Button, EmptyState, Field, Input } from '../../shared/components/ui';
import { hubApi } from '../api';
import type { CreatePreviewRequest, EnvironmentPreview } from '../types';

export interface PreviewsPanelProps {
  environmentId: string;
  previews: EnvironmentPreview[];
  publicPreviews?: boolean;
  hasAuthToken: boolean;
  canManage: boolean;
  onTogglePublicPreviews?: (next: boolean) => Promise<void>;
  onPreviewCreated: (preview: EnvironmentPreview) => void;
  onPreviewDeleted: (previewId: string) => void;
}

export function PreviewsPanel({
  environmentId,
  previews,
  publicPreviews = false,
  hasAuthToken,
  canManage,
  onTogglePublicPreviews,
  onPreviewCreated,
  onPreviewDeleted,
}: PreviewsPanelProps) {
  const [adding, setAdding] = useState(false);
  const [name, setName] = useState('');
  const [port, setPort] = useState('');
  const [submitting, setSubmitting] = useState(false);
  const [togglingPublic, setTogglingPublic] = useState(false);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [error, setError] = useState<string | null>(null);

  const requiresAuthUrl = hasAuthToken && !publicPreviews;

  const handleTogglePublic = async () => {
    if (!onTogglePublicPreviews || togglingPublic) return;
    setTogglingPublic(true);
    setError(null);
    try {
      await onTogglePublicPreviews(!publicPreviews);
    } catch (err) {
      setError(
        err instanceof Error ? err.message : 'Failed to update preview visibility setting.',
      );
    } finally {
      setTogglingPublic(false);
    }
  };

  const handleMintAuthUrl = async (previewId: string): Promise<string> => {
    const res = await hubApi.mintPreviewAuthUrl(environmentId, previewId);
    return res.url;
  };

  const handleCreate = async (e: FormEvent) => {
    e.preventDefault();
    const parsedPort = Number.parseInt(port.trim(), 10);
    if (!Number.isFinite(parsedPort) || parsedPort < 1 || parsedPort > 65535) {
      setError('Enter a valid port between 1 and 65535.');
      return;
    }
    setSubmitting(true);
    setError(null);
    try {
      const req: CreatePreviewRequest = {
        vm_port: parsedPort,
        name: name.trim() || undefined,
      };
      const created = await hubApi.createEnvironmentPreview(environmentId, req);
      onPreviewCreated(created);
      setName('');
      setPort('');
      setAdding(false);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to expose preview port.');
    } finally {
      setSubmitting(false);
    }
  };

  const handleDelete = async (previewId: string) => {
    setDeletingId(previewId);
    setError(null);
    try {
      await hubApi.deleteEnvironmentPreview(environmentId, previewId);
      onPreviewDeleted(previewId);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to remove preview.');
    } finally {
      setDeletingId(null);
    }
  };

  return (
    <section className="space-y-3">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex items-center gap-2">
          <Globe className="h-3.5 w-3.5 text-ink-muted" />
          <h3 className="text-[13px] font-semibold tracking-tight text-ink">
            Review App Previews
          </h3>
          <span className="font-mono text-[11px] text-ink-muted tabular-nums">
            {previews.length}
          </span>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          {onTogglePublicPreviews && (
            <label
              className="inline-flex cursor-pointer items-center gap-1.5 rounded-lg border border-line bg-surface px-2.5 py-1 text-[11.5px] text-ink-secondary transition hover:border-line-strong hover:text-ink"
              title="When disabled (default), preview URLs require operator authentication."
            >
              <input
                type="checkbox"
                checked={publicPreviews}
                disabled={togglingPublic}
                onChange={() => void handleTogglePublic()}
                className="h-3.5 w-3.5 accent-accent"
              />
              {publicPreviews ? (
                <Globe className="h-3 w-3 text-status-attention" />
              ) : (
                <Lock className="h-3 w-3 text-ink-muted" />
              )}
              <span>Public previews</span>
            </label>
          )}

          {canManage && (
            <Button
              variant="secondary"
              size="xs"
              icon={<Plus className="h-3.5 w-3.5" />}
              onClick={() => {
                setAdding((v) => !v);
                setError(null);
              }}
            >
              {adding ? 'Cancel' : 'Expose port'}
            </Button>
          )}
        </div>
      </div>

      {error && (
        <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12px] text-status-danger">
          {error}
        </div>
      )}

      {adding && (
        <form
          onSubmit={(e) => void handleCreate(e)}
          className="flex flex-wrap items-end gap-2.5 rounded-xl border border-line bg-rail/60 p-3"
        >
          <Field label="Port" htmlFor="expose-port" required className="w-28">
            <Input
              id="expose-port"
              type="number"
              mono
              min={1}
              max={65535}
              required
              autoFocus
              value={port}
              onChange={(e) => setPort(e.target.value)}
              placeholder="3000"
            />
          </Field>
          <Field label="Label (optional)" htmlFor="expose-name" className="min-w-[160px] flex-1">
            <Input
              id="expose-name"
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="web, storybook, docs…"
            />
          </Field>
          <Button type="submit" variant="primary" size="sm" loading={submitting}>
            Expose
          </Button>
        </form>
      )}

      {previews.length === 0 ? (
        <div className="rounded-xl border border-dashed border-line bg-surface/50">
          <EmptyState
            compact
            icon={<Globe className="h-4 w-4" />}
            title="No active previews"
            description="Services with preview: true in litchi.yaml appear here automatically, or expose any listening port manually."
          />
        </div>
      ) : (
        <div className="grid grid-cols-1 gap-2.5 md:grid-cols-2">
          {previews.map((prev) => (
            <PreviewCard
              key={prev.id || `${prev.environment_id}-${prev.vm_port}`}
              preview={prev}
              requiresAuthUrl={requiresAuthUrl}
              onMintAuthUrl={handleMintAuthUrl}
              onDelete={canManage ? handleDelete : undefined}
              deleting={deletingId === prev.id}
            />
          ))}
        </div>
      )}
    </section>
  );
}
