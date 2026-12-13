import { useMemo, useState, type FormEvent } from 'react';
import { Eye, EyeOff, KeyRound, Lock, Plus, Trash2 } from 'lucide-react';
import { formatRelativeTime } from '../../shared/lib/format';
import {
  PROVIDER_KEY_OWNER,
  PROVIDER_SECRET_KEY_SET,
  SINGLE_TOKEN_PROVIDER_KEYS,
  sanitizeProviderToken,
} from '../../shared/lib/secrets';
import {
  Badge,
  Button,
  Dialog,
  EmptyState,
  Field,
  Input,
  Select,
  Tabs,
} from '../../shared/components/ui';
import type { CreateSecretRequest, Project, SecretMeta, SecretScope } from '../types';

export interface VaultSecretsTabProps {
  secrets: SecretMeta[];
  projects: Project[];
  lockedProjectId?: string;
  nowMs: number;
  onCreateSecret: (req: CreateSecretRequest) => Promise<void>;
  onDeleteSecret: (id: string) => Promise<void>;
}

export function VaultSecretsTab({
  secrets,
  projects,
  lockedProjectId,
  nowMs,
  onCreateSecret,
  onDeleteSecret,
}: VaultSecretsTabProps) {
  const [scopeFilter, setScopeFilter] = useState<string>(lockedProjectId || 'all');
  const [showProviderKeys, setShowProviderKeys] = useState(false);

  const [addOpen, setAddOpen] = useState(false);
  const [scope, setScope] = useState<SecretScope>(lockedProjectId ? 'project' : 'global');
  const [projectId, setProjectId] = useState(lockedProjectId || '');
  const [secretKey, setSecretKey] = useState('');
  const [secretValue, setSecretValue] = useState('');
  const [showValue, setShowValue] = useState(false);
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  const [confirmDeleteId, setConfirmDeleteId] = useState<string | null>(null);
  const [deletingId, setDeletingId] = useState<string | null>(null);
  const [listError, setListError] = useState<string | null>(null);

  const projectMap = useMemo(() => new Map(projects.map((p) => [p.id, p])), [projects]);
  const effectiveFilter = lockedProjectId || scopeFilter;

  const hiddenProviderCount = useMemo(
    () =>
      secrets.filter(
        (sec) => sec.scope === 'global' && PROVIDER_SECRET_KEY_SET.has(sec.key),
      ).length,
    [secrets],
  );

  const visibleSecrets = useMemo(() => {
    return secrets.filter((sec) => {
      const isProviderManaged =
        sec.scope === 'global' && PROVIDER_SECRET_KEY_SET.has(sec.key);
      if (lockedProjectId) {
        return sec.scope === 'project' && sec.project_id === lockedProjectId;
      }
      if (!showProviderKeys && isProviderManaged) return false;
      if (effectiveFilter === 'global') return sec.scope === 'global';
      if (effectiveFilter !== 'all') {
        return sec.scope === 'project' && sec.project_id === effectiveFilter;
      }
      return true;
    });
  }, [secrets, lockedProjectId, showProviderKeys, effectiveFilter]);

  const inheritedGlobalCount = useMemo(() => {
    if (!lockedProjectId) return 0;
    return secrets.filter((s) => s.scope === 'global').length;
  }, [secrets, lockedProjectId]);

  const openAddDialog = () => {
    if (lockedProjectId) {
      setScope('project');
      setProjectId(lockedProjectId);
    } else {
      setScope(effectiveFilter !== 'all' && effectiveFilter !== 'global' ? 'project' : 'global');
      setProjectId(effectiveFilter !== 'all' && effectiveFilter !== 'global' ? effectiveFilter : '');
    }
    setSecretKey('');
    setSecretValue('');
    setShowValue(false);
    setFormError(null);
    setAddOpen(true);
  };

  const closeAddDialog = () => {
    if (saving) return;
    setAddOpen(false);
    setSecretValue('');
    setShowValue(false);
    setFormError(null);
  };

  const handleCreate = async (e: FormEvent) => {
    e.preventDefault();
    const cleanKey = secretKey.trim();
    const cleanValue = SINGLE_TOKEN_PROVIDER_KEYS.has(cleanKey)
      ? sanitizeProviderToken(cleanKey, secretValue)
      : secretValue;

    if (!cleanKey || !cleanValue) {
      setFormError('Enter both a secret name and value.');
      return;
    }
    const targetScope: SecretScope = lockedProjectId ? 'project' : scope;
    const targetProjectId = lockedProjectId || projectId;
    if (targetScope === 'project' && !targetProjectId) {
      setFormError('Select a project for a project-scoped secret.');
      return;
    }

    setSaving(true);
    setFormError(null);
    try {
      await onCreateSecret({
        scope: targetScope,
        project_id: targetScope === 'project' ? targetProjectId : undefined,
        key: cleanKey,
        value: cleanValue,
      });
      setAddOpen(false);
      setSecretKey('');
      setSecretValue('');
      setShowValue(false);
    } catch (err) {
      setFormError(err instanceof Error ? err.message : 'Failed to save secret.');
    } finally {
      setSaving(false);
    }
  };

  const handleDelete = async (id: string) => {
    setDeletingId(id);
    setListError(null);
    try {
      await onDeleteSecret(id);
      setConfirmDeleteId(null);
    } catch (err) {
      setListError(err instanceof Error ? err.message : 'Failed to delete secret.');
    } finally {
      setDeletingId(null);
    }
  };

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-end justify-between gap-3">
        <div>
          <h2 className="text-[14.5px] font-semibold tracking-tight text-ink">
            {lockedProjectId ? 'Project Secrets (Vault ENVs)' : 'Vault & Environment Secrets'}
          </h2>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Encrypted environment variables injected into RAM-only tmpfs at environment boot — never
            saved in Golden Snapshots.
          </p>
        </div>

        <Button
          variant="primary"
          size="sm"
          icon={<Plus className="h-3.5 w-3.5" />}
          onClick={openAddDialog}
        >
          Add secret
        </Button>
      </div>

      {lockedProjectId && inheritedGlobalCount > 0 && (
        <div className="rounded-lg border border-line-subtle bg-rail/55 px-3.5 py-2 text-[12px] text-ink-secondary">
          This project also inherits{' '}
          <span className="font-mono font-medium text-ink">{inheritedGlobalCount}</span> global
          Vault {inheritedGlobalCount === 1 ? 'secret' : 'secrets'} (managed in Settings → Vault &amp;
          Secrets).
        </div>
      )}

      {!lockedProjectId && (
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="w-full sm:w-56">
            <Select
              aria-label="Filter secrets by scope"
              value={scopeFilter}
              onChange={(e) => setScopeFilter(e.target.value)}
            >
              <option value="all">All scopes</option>
              <option value="global">Global</option>
              {projects.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </Select>
          </div>

          <label className="inline-flex cursor-pointer select-none items-center gap-2 text-[12.5px] text-ink-secondary hover:text-ink">
            <input
              type="checkbox"
              checked={showProviderKeys}
              onChange={(e) => setShowProviderKeys(e.target.checked)}
              className="h-3.5 w-3.5 rounded border-line bg-surface accent-accent cursor-pointer"
            />
            <span>
              Show Git &amp; credential keys
              {hiddenProviderCount > 0 && !showProviderKeys && (
                <span className="ml-1 font-mono text-[11px] text-ink-muted tabular-nums">
                  ({hiddenProviderCount})
                </span>
              )}
            </span>
          </label>
        </div>
      )}

      {listError && (
        <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12.5px] text-status-danger">
          {listError}
        </div>
      )}

      {visibleSecrets.length === 0 ? (
        <div className="rounded-xl border border-line bg-surface">
          <EmptyState
            compact
            icon={<Lock className="h-4 w-4" />}
            title={
              lockedProjectId
                ? 'No project-specific secrets yet'
                : effectiveFilter === 'all'
                  ? 'No environment secrets yet'
                  : 'No secrets in this scope'
            }
            description="Add database URLs, API keys, or custom environment variables needed by your workspaces."
            action={
              <Button
                variant="secondary"
                size="sm"
                icon={<Plus className="h-3.5 w-3.5" />}
                onClick={openAddDialog}
              >
                Add secret
              </Button>
            }
          />
        </div>
      ) : (
        <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
          {visibleSecrets.map((sec) => {
            const proj = sec.project_id ? projectMap.get(sec.project_id) : undefined;
            const providerOwner =
              sec.scope === 'global' ? PROVIDER_KEY_OWNER[sec.key] : undefined;
            const isConfirming = confirmDeleteId === sec.id;
            const isDeleting = deletingId === sec.id;

            return (
              <div
                key={sec.id}
                className="flex flex-wrap items-center justify-between gap-3 px-4 py-3 transition-colors hover:bg-elevated/35"
              >
                <div className="flex min-w-0 items-center gap-3">
                  <KeyRound className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <span className="truncate font-mono text-[13px] font-medium text-ink">
                        {sec.key}
                      </span>
                      {!lockedProjectId && (
                        <Badge size="sm" tone="neutral">
                          {sec.scope === 'global' ? 'Global' : proj?.name || sec.project_id}
                        </Badge>
                      )}
                      {providerOwner && (
                        <Badge size="sm" tone="info">
                          {providerOwner}
                        </Badge>
                      )}
                    </div>
                  </div>
                </div>

                <div className="flex items-center gap-3">
                  <span className="font-mono text-[11.5px] text-ink-muted tabular-nums">
                    Updated {formatRelativeTime(sec.updated_at, nowMs)}
                  </span>

                  {isConfirming ? (
                    <div className="flex items-center gap-1.5">
                      <Button
                        variant="ghost"
                        size="xs"
                        disabled={isDeleting}
                        onClick={() => setConfirmDeleteId(null)}
                      >
                        Cancel
                      </Button>
                      <Button
                        variant="danger"
                        size="xs"
                        loading={isDeleting}
                        onClick={() => void handleDelete(sec.id)}
                      >
                        Delete
                      </Button>
                    </div>
                  ) : (
                    <Button
                      variant="ghost"
                      size="xs"
                      iconOnly
                      aria-label={`Delete secret ${sec.key}`}
                      icon={<Trash2 className="h-3.5 w-3.5" />}
                      onClick={() => setConfirmDeleteId(sec.id)}
                    />
                  )}
                </div>
              </div>
            );
          })}
        </div>
      )}

      <Dialog
        open={addOpen}
        onClose={closeAddDialog}
        size="md"
        title="Add secret"
        description="Values are AES-256-GCM encrypted at rest and never displayed after saving."
        footer={
          <>
            <Button variant="secondary" size="sm" onClick={closeAddDialog} disabled={saving}>
              Cancel
            </Button>
            <Button
              type="submit"
              form="add-secret-form"
              variant="primary"
              size="sm"
              loading={saving}
              disabled={!secretKey.trim() || !secretValue}
            >
              Save secret
            </Button>
          </>
        }
      >
        <form id="add-secret-form" onSubmit={(e) => void handleCreate(e)} className="space-y-4">
          {formError && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12.5px] text-status-danger">
              {formError}
            </div>
          )}

          {!lockedProjectId && (
            <>
              <Field label="Scope">
                <Tabs
                  variant="segmented"
                  size="sm"
                  ariaLabel="Secret scope"
                  value={scope}
                  onChange={(next) => {
                    setScope(next);
                    setFormError(null);
                  }}
                  items={[
                    { id: 'global', label: 'Global' },
                    { id: 'project', label: 'Project' },
                  ]}
                />
              </Field>

              {scope === 'project' && (
                <Field label="Project" htmlFor="secret-project" required>
                  <Select
                    id="secret-project"
                    value={projectId}
                    onChange={(e) => {
                      setProjectId(e.target.value);
                      if (formError) setFormError(null);
                    }}
                  >
                    <option value="">Select a project...</option>
                    {projects.map((p) => (
                      <option key={p.id} value={p.id}>
                        {p.name}
                      </option>
                    ))}
                  </Select>
                </Field>
              )}
            </>
          )}

          <Field label="Name" htmlFor="secret-key-input" required>
            <Input
              id="secret-key-input"
              mono
              required
              value={secretKey}
              onChange={(e) => {
                setSecretKey(e.target.value);
                if (formError) setFormError(null);
              }}
              placeholder="DATABASE_URL"
              autoComplete="off"
              spellCheck={false}
              autoFocus
            />
          </Field>

          <Field label="Value" htmlFor="secret-value-input" required>
            <div className="relative">
              <Input
                id="secret-value-input"
                type={showValue ? 'text' : 'password'}
                mono
                required
                value={secretValue}
                onChange={(e) => {
                  setSecretValue(e.target.value);
                  if (formError) setFormError(null);
                }}
                placeholder="Paste secret value"
                autoComplete="off"
                spellCheck={false}
                className="pr-9"
              />
              <button
                type="button"
                onClick={() => setShowValue((v) => !v)}
                className="absolute inset-y-0 right-1.5 my-auto flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                aria-label={showValue ? 'Hide value' : 'Show value'}
              >
                {showValue ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
              </button>
            </div>
          </Field>
        </form>
      </Dialog>
    </div>
  );
}
