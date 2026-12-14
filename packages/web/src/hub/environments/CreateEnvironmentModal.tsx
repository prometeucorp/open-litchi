import { useEffect, useId, useMemo, useRef, useState, type FormEvent } from 'react';
import { FolderGit2, GitBranch, Globe, Layers, Sparkles } from 'lucide-react';
import { formatMemMB } from '../../shared/lib/format';
import {
  Badge,
  Button,
  Dialog,
  Disclosure,
  Field,
  Input,
  Select,
  Textarea,
} from '../../shared/components/ui';
import { hubApi } from '../api';
import {
  isCloudNode,
  nodeDriverLabel,
  projectReposList,
  validateEnvironmentSlug,
} from '../format';
import { parseHubBlueprintConfig } from '../projects/BlueprintYamlSync';
import type {
  CreateEnvironmentRequest,
  Environment,
  Node,
  Project,
  RuntimeType,
  Snapshot,
} from '../types';

const DEFAULT_RUNTIME: RuntimeType = 'vm';
const DEFAULT_VCPU = 2;
const DEFAULT_MEMORY_GB = 4;
const DEFAULT_DISK_GB = 25;
const DEFAULT_IDLE_MINUTES = 30;

const SAMPLE_V2_YAML = `version: 2
runtime:
  type: vm
  vcpu: 2
  memory: 4GiB
  disk: 25GiB
  idle_timeout: 30m
services:
  - name: web
    workdir: web
    command: "npm run dev -- --host 127.0.0.1 --port 3000"
    port: 3000
    preview: true
    ready_url: http://127.0.0.1:3000
`;

export interface CreateEnvironmentModalProps {
  open: boolean;
  nodes: Node[];
  projects: Project[];
  initialProject?: Project | null;
  previewWildcardDomain?: string;
  onClose: () => void;
  onCreateEnvironment: (req: CreateEnvironmentRequest) => Promise<Environment>;
  onCreated?: (env: Environment) => void;
}

export function CreateEnvironmentModal({
  open,
  nodes,
  projects,
  initialProject,
  previewWildcardDomain = '',
  onClose,
  onCreateEnvironment,
  onCreated,
}: CreateEnvironmentModalProps) {
  const formId = useId();
  const nameRef = useRef<HTMLInputElement>(null);

  const [selectedProjectId, setSelectedProjectId] = useState('');
  const [branchOverrides, setBranchOverrides] = useState<Record<string, string>>({});
  const [adhocRepoUrl, setAdhocRepoUrl] = useState('');
  const [adhocBranch, setAdhocBranch] = useState('main');

  const [name, setName] = useState('');
  const [slug, setSlug] = useState('');
  const [nodeId, setNodeId] = useState('');
  const [runtimeType, setRuntimeType] = useState<RuntimeType>(DEFAULT_RUNTIME);
  const [vcpu, setVcpu] = useState(DEFAULT_VCPU);
  const [memoryGb, setMemoryGb] = useState(DEFAULT_MEMORY_GB);
  const [diskGb, setDiskGb] = useState(DEFAULT_DISK_GB);
  const [idleMinutes, setIdleMinutes] = useState(DEFAULT_IDLE_MINUTES);
  const [persistent, setPersistent] = useState(false);
  const [publicPreviews, setPublicPreviews] = useState(false);
  const [blueprintYaml, setBlueprintYaml] = useState('');

  const [projectSnapshots, setProjectSnapshots] = useState<Snapshot[]>([]);
  const [loadingSnaps, setLoadingSnaps] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const onlineNodes = useMemo(() => nodes.filter((n) => n.status === 'online'), [nodes]);
  const selectedProject = useMemo(
    () => projects.find((p) => p.id === selectedProjectId) ?? null,
    [projects, selectedProjectId],
  );
  const projectRepos = useMemo(() => projectReposList(selectedProject), [selectedProject]);

  const selectedNode = useMemo(
    () => (nodeId ? onlineNodes.find((n) => n.id === nodeId) ?? null : null),
    [nodeId, onlineNodes],
  );

  const availableRuntimes = useMemo<RuntimeType[]>(() => {
    if (selectedNode?.capabilities?.supported_types?.length) {
      return selectedNode.capabilities.supported_types;
    }
    const set = new Set<RuntimeType>(['vm', 'container']);
    for (const n of onlineNodes) {
      for (const t of n.capabilities?.supported_types || []) {
        if (t === 'vm' || t === 'container' || t === 'microvm') set.add(t);
      }
    }
    return Array.from(set);
  }, [selectedNode, onlineNodes]);

  const readySnapshots = useMemo(
    () => projectSnapshots.filter((s) => s.status === 'ready' && !s.stale),
    [projectSnapshots],
  );

  const staleSnapshots = useMemo(
    () => projectSnapshots.filter((s) => s.status === 'ready' && Boolean(s.stale)),
    [projectSnapshots],
  );

  // Initialize ONLY on modal open transition so 4s polling never resets user drafts
  const prevOpenRef = useRef(false);
  const initialProjectRef = useRef(initialProject);
  initialProjectRef.current = initialProject;

  const applyProjectDefaults = (proj: Project | null) => {
    if (!proj) {
      setBranchOverrides({});
      setBlueprintYaml('');
      setRuntimeType(DEFAULT_RUNTIME);
      setVcpu(DEFAULT_VCPU);
      setMemoryGb(DEFAULT_MEMORY_GB);
      setDiskGb(DEFAULT_DISK_GB);
      setIdleMinutes(DEFAULT_IDLE_MINUTES);
      return;
    }
    const parsed = parseHubBlueprintConfig(proj.blueprint_yaml);
    setBranchOverrides({});
    setBlueprintYaml('');
    setRuntimeType(parsed.runtimeType);
    setVcpu(parsed.vcpu);
    setMemoryGb(parsed.memoryGb);
    setDiskGb(parsed.diskGb);
    const defaultIdle = proj.default_idle_timeout_sec
      ? Math.round(proj.default_idle_timeout_sec / 60)
      : parsed.idleTimeoutMinutes;
    setIdleMinutes(defaultIdle || DEFAULT_IDLE_MINUTES);
  };

  useEffect(() => {
    const justOpened = open && !prevOpenRef.current;
    prevOpenRef.current = open;
    if (!justOpened) return;

    setError(null);
    setPublicPreviews(false);
    setPersistent(false);
    setName('');
    setSlug('');
    setNodeId('');
    setAdhocRepoUrl('');
    setAdhocBranch('main');

    const initProj = initialProjectRef.current ?? null;
    if (initProj) {
      setSelectedProjectId(initProj.id);
      applyProjectDefaults(initProj);
    } else {
      setSelectedProjectId('');
      applyProjectDefaults(null);
    }

    window.requestAnimationFrame(() => {
      nameRef.current?.focus();
    });
  }, [open]);

  // Keep runtime valid if node changes
  useEffect(() => {
    if (availableRuntimes.length > 0 && !availableRuntimes.includes(runtimeType)) {
      setRuntimeType(availableRuntimes[0]);
    }
  }, [availableRuntimes, runtimeType]);

  // Fetch snapshots when selected project changes
  useEffect(() => {
    if (!open || !selectedProjectId) {
      setProjectSnapshots([]);
      setLoadingSnaps(false);
      return;
    }
    let cancelled = false;
    setLoadingSnaps(true);
    void hubApi
      .listProjectSnapshots(selectedProjectId)
      .then((list) => {
        if (!cancelled) setProjectSnapshots(Array.isArray(list) ? list : []);
      })
      .catch(() => {
        if (!cancelled) setProjectSnapshots([]);
      })
      .finally(() => {
        if (!cancelled) setLoadingSnaps(false);
      });
    return () => {
      cancelled = true;
    };
  }, [open, selectedProjectId]);

  const slugValidationError = useMemo(() => validateEnvironmentSlug(slug), [slug]);

  const computeSummary = useMemo(() => {
    const rtLabel =
      runtimeType === 'microvm' ? 'MicroVM' : runtimeType === 'container' ? 'Container' : 'VM';
    const nodeLabel = selectedNode ? selectedNode.name : 'Auto node';
    const parts = [rtLabel, `${vcpu} vCPU`, `${memoryGb} GB`, `${diskGb} GB`, nodeLabel];
    if (persistent) {
      parts.push('Stay awake');
    } else {
      parts.push(`Idle ${idleMinutes}m`);
    }
    if (publicPreviews) {
      parts.push('Public previews');
    }
    return parts.join(' · ');
  }, [runtimeType, vcpu, memoryGb, diskGb, selectedNode, persistent, idleMinutes, publicPreviews]);

  const handleProjectChange = (nextId: string) => {
    setSelectedProjectId(nextId);
    const found = projects.find((p) => p.id === nextId) ?? null;
    applyProjectDefaults(found);
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (slugValidationError) {
      setError(slugValidationError);
      return;
    }
    setError(null);
    setSubmitting(true);
    try {
      const memoryMb = Math.max(512, Math.round((Number(memoryGb) || DEFAULT_MEMORY_GB) * 1024));
      const req: CreateEnvironmentRequest = {
        runtime_type: runtimeType,
        vcpu: Math.max(1, Math.min(32, Math.round(Number(vcpu) || DEFAULT_VCPU))),
        memory_mb: memoryMb,
        disk_gb: Math.max(5, Math.round(Number(diskGb) || DEFAULT_DISK_GB)),
        persistent,
        public_previews: publicPreviews,
      };
      if (!persistent && Number.isFinite(idleMinutes) && idleMinutes > 0) {
        req.idle_timeout_sec = Math.round(idleMinutes * 60);
      }
      if (name.trim()) req.name = name.trim();
      if (slug.trim()) req.slug = slug.trim();
      if (nodeId) req.node_id = nodeId;
      if (blueprintYaml.trim()) req.blueprint_yaml = blueprintYaml.trim();

      if (selectedProjectId) {
        req.project_id = selectedProjectId;
        const cleanOverrides: Record<string, string> = {};
        for (const [repoName, br] of Object.entries(branchOverrides)) {
          if (br.trim()) cleanOverrides[repoName] = br.trim();
        }
        if (Object.keys(cleanOverrides).length > 0) {
          req.branch_overrides = cleanOverrides;
        }
      } else if (adhocRepoUrl.trim()) {
        req.repos = [
          {
            name: 'workspace',
            url: adhocRepoUrl.trim(),
            branch: adhocBranch.trim() || 'main',
          },
        ];
      }

      const created = await onCreateEnvironment(req);
      onClose();
      onCreated?.(created);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to create environment.');
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <Dialog
      open={open}
      onClose={() => {
        if (!submitting) onClose();
      }}
      closeOnBackdrop={!submitting}
      size="lg"
      title="New Environment"
      description="Provision an isolated VM or container ready for SSH, remote editors, Web Terminal, and live Review Apps."
      footer={
        <>
          <Button variant="secondary" size="md" onClick={onClose} disabled={submitting}>
            Cancel
          </Button>
          <Button
            variant="primary"
            size="md"
            type="submit"
            form={formId}
            loading={submitting}
            disabled={Boolean(slugValidationError)}
          >
            Create environment
          </Button>
        </>
      }
    >
      <form id={formId} onSubmit={handleSubmit} className="space-y-5">
        {error && (
          <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
            {error}
          </div>
        )}

        {onlineNodes.length === 0 && (
          <div className="rounded-lg border border-status-attention/30 bg-status-attention-soft px-3.5 py-2.5 text-[12.5px] text-status-attention">
            No online nodes in Fleet right now. Connect a Linux machine in Fleet before creating an
            environment.
          </div>
        )}

        {/* 1. Project & Repositories */}
        <div className="space-y-2.5">
          <Field label="Project blueprint" htmlFor="create-env-project">
            <Select
              id="create-env-project"
              value={selectedProjectId}
              onChange={(e) => handleProjectChange(e.target.value)}
            >
              <option value="">Blank / Ad-hoc workspace</option>
              {projects.map((p) => {
                const count = projectReposList(p).length;
                return (
                  <option key={p.id} value={p.id}>
                    {p.name} {count > 1 ? `(${count} repos)` : ''}
                  </option>
                );
              })}
            </Select>
          </Field>

          {selectedProject ? (
            <div className="space-y-2.5 rounded-xl border border-line-subtle bg-rail/55 p-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex flex-wrap items-center gap-1.5">
                  {projectRepos.map((repo) => (
                    <Badge key={repo.name} tone="neutral" size="sm" mono>
                      <FolderGit2 className="h-3 w-3 text-ink-muted" />
                      {repo.name}
                      <span className="text-ink-muted">
                        @{branchOverrides[repo.name]?.trim() || repo.default_branch || 'main'}
                      </span>
                    </Badge>
                  ))}
                  {projectRepos.length === 0 && (
                    <span className="text-[12px] text-ink-muted">No repositories configured</span>
                  )}
                </div>

                {loadingSnaps ? (
                  <span className="inline-flex items-center gap-1 text-[11.5px] text-ink-muted">
                    <Layers className="h-3 w-3" />
                    Checking snapshots…
                  </span>
                ) : readySnapshots.length > 0 ? (
                  <Badge tone="success" size="sm" dot>
                    Golden Snapshot ready · fast start
                  </Badge>
                ) : staleSnapshots.length > 0 ? (
                  <Badge tone="attention" size="sm" dot>
                    Snapshot stale · cold start
                  </Badge>
                ) : (
                  <Badge tone="neutral" size="sm">
                    Cold start · no snapshot
                  </Badge>
                )}
              </div>

              {projectRepos.length > 0 && (
                <Disclosure
                  variant="inline"
                  title="Branch overrides"
                  summary={
                    Object.values(branchOverrides).some((v) => v.trim())
                      ? 'Custom branches'
                      : 'Using defaults'
                  }
                  contentClassName="space-y-2 pt-1"
                >
                  {projectRepos.map((repo) => (
                    <div
                      key={repo.name}
                      className="grid grid-cols-1 items-center gap-2 sm:grid-cols-5"
                    >
                      <span className="truncate font-mono text-[11.5px] text-ink-secondary sm:col-span-2">
                        <GitBranch className="mr-1 inline h-3 w-3 text-ink-muted" />
                        {repo.name}
                      </span>
                      <div className="sm:col-span-3">
                        <Input
                          type="text"
                          mono
                          value={branchOverrides[repo.name] ?? ''}
                          onChange={(e) =>
                            setBranchOverrides((prev) => ({
                              ...prev,
                              [repo.name]: e.target.value,
                            }))
                          }
                          placeholder={repo.default_branch || 'main'}
                          aria-label={`Branch override for ${repo.name}`}
                        />
                      </div>
                    </div>
                  ))}
                </Disclosure>
              )}
            </div>
          ) : (
            <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
              <div className="sm:col-span-2">
                <Input
                  type="text"
                  mono
                  leadingIcon={<FolderGit2 className="h-3.5 w-3.5" />}
                  value={adhocRepoUrl}
                  onChange={(e) => setAdhocRepoUrl(e.target.value)}
                  placeholder="https://github.com/org/repo.git (optional)"
                  aria-label="Repository URL"
                />
              </div>
              <Input
                type="text"
                mono
                value={adhocBranch}
                onChange={(e) => setAdhocBranch(e.target.value)}
                placeholder="main"
                aria-label="Branch"
              />
            </div>
          )}
        </div>

        {/* 2. Name & DNS Slug */}
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <Field label="Environment name" htmlFor="create-env-name" labelRight="Optional">
            <Input
              ref={nameRef}
              id="create-env-name"
              type="text"
              value={name}
              onChange={(e) => setName(e.target.value)}
              placeholder="e.g. checkout-refactor"
            />
          </Field>

          <Field
            label="Preview slug"
            htmlFor="create-env-slug"
            labelRight="Optional · max 57 chars"
            error={slugValidationError ?? undefined}
            hint={
              !slugValidationError && previewWildcardDomain && slug.trim()
                ? `https://${slug.trim()}-3000.${previewWildcardDomain}`
                : !slugValidationError
                  ? 'Lowercase letters, numbers, and hyphens.'
                  : undefined
            }
          >
            <Input
              id="create-env-slug"
              type="text"
              mono
              invalid={Boolean(slugValidationError)}
              value={slug}
              onChange={(e) => setSlug(e.target.value.toLowerCase())}
              placeholder="auto-generated"
            />
          </Field>
        </div>

        {/* 3. Target Node / Provider */}
        <Field label="Target node / provider" htmlFor="create-env-node">
          <Select
            id="create-env-node"
            value={nodeId}
            onChange={(e) => setNodeId(e.target.value)}
          >
            <option value="">
              Auto ({onlineNodes.length} online · prefers Golden Snapshot node)
            </option>
            {onlineNodes.map((n) => (
              <option key={n.id} value={n.id}>
                {n.name} · {nodeDriverLabel(n)}
                {isCloudNode(n)
                  ? n.region
                    ? ` (${n.region})`
                    : ' (elastic)'
                  : ` (${formatMemMB(n.capabilities?.memory_free_mb)} free)`}
              </option>
            ))}
          </Select>
        </Field>

        {/* 4. Compute, Hibernation & Preview Sharing */}
        <Disclosure
          title="Compute, hibernation & previews"
          summary={<span className="font-mono tabular-nums">{computeSummary}</span>}
          variant="subtle"
          contentClassName="space-y-4"
        >
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Runtime">
              <div
                className={`grid h-9 gap-1 rounded-lg border border-line bg-surface p-0.5 ${
                  availableRuntimes.length === 3 ? 'grid-cols-3' : 'grid-cols-2'
                }`}
              >
                {availableRuntimes.map((rt) => {
                  const active = runtimeType === rt;
                  const label =
                    rt === 'microvm' ? 'MicroVM' : rt === 'container' ? 'Container' : 'VM';
                  return (
                    <button
                      key={rt}
                      type="button"
                      onClick={() => setRuntimeType(rt)}
                      className={`rounded-md text-[12px] font-medium transition-colors cursor-pointer ${
                        active
                          ? 'bg-elevated text-ink shadow-2xs'
                          : 'text-ink-secondary hover:text-ink'
                      }`}
                    >
                      {label}
                    </button>
                  );
                })}
              </div>
            </Field>

            <Field
              label="Auto-hibernate idle (min)"
              htmlFor="create-env-idle"
              hint={persistent ? 'Disabled while Stay awake is on' : 'Hibernates to 0 MB RAM'}
            >
              <Input
                id="create-env-idle"
                type="number"
                mono
                min={5}
                max={1440}
                disabled={persistent}
                value={idleMinutes}
                onChange={(e) => setIdleMinutes(Number(e.target.value))}
                className="tabular-nums"
              />
            </Field>
          </div>

          <div className="grid grid-cols-3 gap-3">
            <Field label="vCPU" htmlFor="create-env-vcpu">
              <Input
                id="create-env-vcpu"
                type="number"
                mono
                min={1}
                max={32}
                value={vcpu}
                onChange={(e) => setVcpu(Number(e.target.value))}
                className="tabular-nums"
              />
            </Field>
            <Field label="Memory (GB)" htmlFor="create-env-mem">
              <Input
                id="create-env-mem"
                type="number"
                mono
                min={0.5}
                max={256}
                step={0.5}
                value={memoryGb}
                onChange={(e) => setMemoryGb(Number(e.target.value))}
                className="tabular-nums"
              />
            </Field>
            <Field label="Disk (GB)" htmlFor="create-env-disk">
              <Input
                id="create-env-disk"
                type="number"
                mono
                min={5}
                max={2000}
                step={5}
                value={diskGb}
                onChange={(e) => setDiskGb(Number(e.target.value))}
                className="tabular-nums"
              />
            </Field>
          </div>

          <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
            <button
              type="button"
              role="switch"
              aria-checked={persistent}
              onClick={() => setPersistent((v) => !v)}
              className="flex items-center justify-between gap-3 rounded-lg border border-line bg-surface px-3.5 py-2.5 text-left transition-colors cursor-pointer hover:border-line-strong"
            >
              <div className="min-w-0">
                <div className="text-[12.5px] font-medium text-ink">Keep environment awake</div>
                <div className="text-[11px] text-ink-muted">Skip idle auto-hibernation</div>
              </div>
              <span
                className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
                  persistent ? 'bg-ink' : 'bg-elevated border border-line'
                }`}
              >
                <span
                  className={`inline-block h-3.5 w-3.5 rounded-full transition-transform ${
                    persistent ? 'translate-x-5 bg-canvas' : 'translate-x-0.5 bg-ink-muted'
                  }`}
                />
              </span>
            </button>

            <button
              type="button"
              role="switch"
              aria-checked={publicPreviews}
              onClick={() => setPublicPreviews((v) => !v)}
              className="flex items-center justify-between gap-3 rounded-lg border border-line bg-surface px-3.5 py-2.5 text-left transition-colors cursor-pointer hover:border-line-strong"
            >
              <div className="min-w-0">
                <div className="flex items-center gap-1.5 text-[12.5px] font-medium text-ink">
                  <Globe className="h-3.5 w-3.5 text-ink-muted" />
                  <span>Public previews</span>
                </div>
                <div className="text-[11px] text-ink-muted">
                  Allow unauthenticated Review App access
                </div>
              </div>
              <span
                className={`relative inline-flex h-5 w-9 shrink-0 items-center rounded-full transition-colors ${
                  publicPreviews ? 'bg-ink' : 'bg-elevated border border-line'
                }`}
              >
                <span
                  className={`inline-block h-3.5 w-3.5 rounded-full transition-transform ${
                    publicPreviews ? 'translate-x-5 bg-canvas' : 'translate-x-0.5 bg-ink-muted'
                  }`}
                />
              </span>
            </button>
          </div>

          <Disclosure
            variant="inline"
            title="Custom litchi.yaml override"
            summary={blueprintYaml.trim() ? 'Override active' : 'Optional'}
            contentClassName="space-y-2"
          >
            <div className="flex items-center justify-between gap-2">
              <span className="text-[11.5px] text-ink-muted">
                Override services, lifecycle hooks, or runtime defaults for this environment only.
              </span>
              <Button
                variant="ghost"
                size="xs"
                icon={<Sparkles className="h-3 w-3" />}
                onClick={() => setBlueprintYaml(SAMPLE_V2_YAML)}
              >
                Insert v2 template
              </Button>
            </div>
            <Textarea
              rows={7}
              mono
              spellCheck={false}
              value={blueprintYaml}
              onChange={(e) => setBlueprintYaml(e.target.value)}
              placeholder="# Optional litchi.yaml override..."
            />
          </Disclosure>
        </Disclosure>
      </form>
    </Dialog>
  );
}
