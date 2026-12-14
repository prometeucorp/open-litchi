import { useEffect, useId, useMemo, useRef, useState, type FormEvent } from 'react';
import { AlertTriangle, Box, FolderGit2, Layers } from 'lucide-react';
import { hubApi } from '../../hub/api';
import { environmentDisplayName } from '../../hub/format';
import type { Environment, Node, Project, RuntimeType, Snapshot } from '../../hub/types';
import { APIError } from '../../shared/api/client';
import { formatMemMB } from '../../shared/lib/format';
import {
  Badge,
  Button,
  Dialog,
  Disclosure,
  Field,
  Input,
  Select,
  Tabs,
  Textarea,
} from '../../shared/components/ui';
import type { CLIAdapter, CreateRunRequest } from '../types';

const DEFAULT_CLI: CLIAdapter = 'claude-code';
const DEFAULT_RUNTIME: RuntimeType = 'vm';
const DEFAULT_VCPU = 2;
const DEFAULT_MEMORY_GB = 4;
const DEFAULT_DISK_GB = 25;

const AGENT_OPTIONS: ReadonlyArray<{ id: CLIAdapter; label: string }> = [
  { id: 'claude-code', label: 'Claude Code' },
  { id: 'antigravity', label: 'Antigravity' },
  { id: 'codex', label: 'Codex' },
  { id: 'opencode', label: 'OpenCode' },
];

type TargetMode = 'fresh' | 'attach';

export interface NewRunModalProps {
  open: boolean;
  nodes: Node[];
  projects: Project[];
  environments: Environment[];
  initialEnvironmentId?: string | null;
  onClose: () => void;
  onCreateRun: (req: CreateRunRequest) => Promise<void>;
}

export function NewRunModal({
  open,
  nodes,
  projects,
  environments,
  initialEnvironmentId,
  onClose,
  onCreateRun,
}: NewRunModalProps) {
  const formId = useId();
  const promptRef = useRef<HTMLTextAreaElement>(null);

  const [targetMode, setTargetMode] = useState<TargetMode>('fresh');
  const [selectedEnvId, setSelectedEnvId] = useState('');
  const [forceAcquireLease, setForceAcquireLease] = useState(false);

  const [selectedProjectId, setSelectedProjectId] = useState('');
  const [showCustomRepo, setShowCustomRepo] = useState(false);
  const [repoUrl, setRepoUrl] = useState('');
  const [defaultBranch, setDefaultBranch] = useState('main');

  const [title, setTitle] = useState('');
  const [prompt, setPrompt] = useState('');
  const [cliAdapter, setCliAdapter] = useState<CLIAdapter>(DEFAULT_CLI);
  const [runtimeType, setRuntimeType] = useState<RuntimeType>(DEFAULT_RUNTIME);
  const [vcpu, setVcpu] = useState(DEFAULT_VCPU);
  const [memoryGb, setMemoryGb] = useState(DEFAULT_MEMORY_GB);
  const [diskGb, setDiskGb] = useState(DEFAULT_DISK_GB);
  const [nodeId, setNodeId] = useState('');
  const [persistent, setPersistent] = useState(false);
  const [budgetUsd, setBudgetUsd] = useState('');

  const [projectSnapshots, setProjectSnapshots] = useState<Snapshot[]>([]);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [leaseConflict, setLeaseConflict] = useState<string | null>(null);

  const onlineNodes = useMemo(() => nodes.filter((n) => n.status === 'online'), [nodes]);
  const attachableEnvs = useMemo(
    () =>
      environments.filter(
        (e) =>
          e.state !== 'destroyed' &&
          e.state !== 'destroying' &&
          !(e.lease?.mode === 'exclusive' && e.lease.owner_type === 'autonomous'),
      ),
    [environments],
  );

  const selectedEnv = useMemo(
    () => environments.find((e) => e.id === selectedEnvId) ?? null,
    [environments, selectedEnvId],
  );
  const selectedProject = useMemo(
    () => projects.find((p) => p.id === selectedProjectId) ?? null,
    [projects, selectedProjectId],
  );
  const readySnapshots = useMemo(
    () => projectSnapshots.filter((s) => s.status === 'ready' && !s.stale),
    [projectSnapshots],
  );

  const hasInteractiveLease = Boolean(
    selectedEnv &&
      (selectedEnv.lease?.owner_type === 'client' ||
        selectedEnv.lease?.owner_type === 'ssh' ||
        (selectedEnv.lease?.active_ssh_connections ?? 0) > 0),
  );

  const prevOpenRef = useRef(false);
  useEffect(() => {
    const justOpened = open && !prevOpenRef.current;
    prevOpenRef.current = open;
    if (!justOpened) return;

    setError(null);
    setLeaseConflict(null);
    setForceAcquireLease(false);
    setTitle('');
    setPrompt('');

    if (initialEnvironmentId) {
      setTargetMode('attach');
      setSelectedEnvId(initialEnvironmentId);
    } else {
      setTargetMode('fresh');
      setSelectedEnvId('');
    }

    window.requestAnimationFrame(() => promptRef.current?.focus());
  }, [open, initialEnvironmentId]);

  useEffect(() => {
    if (!open || targetMode !== 'fresh' || !selectedProjectId) {
      setProjectSnapshots([]);
      return;
    }
    let cancelled = false;
    void hubApi
      .listProjectSnapshots(selectedProjectId)
      .then((list) => {
        if (!cancelled) setProjectSnapshots(Array.isArray(list) ? list : []);
      })
      .catch(() => {
        if (!cancelled) setProjectSnapshots([]);
      });
    return () => {
      cancelled = true;
    };
  }, [open, targetMode, selectedProjectId]);

  const handleCloneFreshFromEnv = () => {
    if (selectedEnv?.project_id) {
      setSelectedProjectId(selectedEnv.project_id);
      setShowCustomRepo(false);
    }
    setTargetMode('fresh');
    setLeaseConflict(null);
    setForceAcquireLease(false);
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!prompt.trim()) {
      setError('Describe what the autonomous agent should work on.');
      return;
    }
    if (targetMode === 'attach' && !selectedEnvId) {
      setError('Select an environment to attach this run to.');
      return;
    }

    setError(null);
    setLeaseConflict(null);
    setSubmitting(true);
    try {
      const parsedBudget = Number(budgetUsd);
      const req: CreateRunRequest = {
        prompt: prompt.trim(),
        cli_adapter: cliAdapter,
      };
      if (title.trim()) req.title = title.trim();
      if (Number.isFinite(parsedBudget) && parsedBudget > 0) {
        req.budget_usd = parsedBudget;
      }

      if (targetMode === 'attach') {
        req.environment_id = selectedEnvId;
        if (forceAcquireLease || hasInteractiveLease) {
          req.force_acquire_lease = forceAcquireLease;
        }
      } else {
        req.runtime_type = runtimeType;
        req.vcpu = Math.max(1, Math.min(32, Math.round(Number(vcpu) || DEFAULT_VCPU)));
        req.memory_mb = Math.max(512, Math.round((Number(memoryGb) || DEFAULT_MEMORY_GB) * 1024));
        req.disk_gb = Math.max(5, Math.round(Number(diskGb) || DEFAULT_DISK_GB));
        req.persistent = persistent;
        if (selectedProjectId) req.project_id = selectedProjectId;
        if (showCustomRepo && repoUrl.trim()) {
          req.repo_url = repoUrl.trim();
          req.default_branch = defaultBranch.trim() || 'main';
        }
        if (nodeId) req.node_id = nodeId;
      }

      await onCreateRun(req);
      setPrompt('');
      setTitle('');
      onClose();
    } catch (err) {
      if (err instanceof APIError && err.status === 409) {
        setLeaseConflict(
          err.message ||
            'This environment currently has an active SSH/client lease. Confirm lease acquisition or launch on a fresh environment.',
        );
      } else {
        setError(err instanceof Error ? err.message : 'Failed to start autonomous run.');
      }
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
      title="New Autonomous Run"
      description="Dispatch a headless coding agent on a new or existing environment."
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
            disabled={!prompt.trim() || (targetMode === 'attach' && !selectedEnvId)}
          >
            {forceAcquireLease ? 'Acquire lease & start run' : 'Start run'}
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

        {/* 1. Task Prompt */}
        <div className="space-y-2.5">
          <Field
            label="Task prompt"
            htmlFor="new-run-prompt"
            required
            labelRight={<span className="font-mono text-[11px] text-ink-muted">⌘/Ctrl + Enter</span>}
          >
            <Textarea
              ref={promptRef}
              id="new-run-prompt"
              rows={4}
              required
              value={prompt}
              onChange={(e) => setPrompt(e.target.value)}
              onKeyDown={(e) => {
                if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
                  e.preventDefault();
                  e.currentTarget.form?.requestSubmit();
                }
              }}
              placeholder="What should the autonomous agent build, fix, or verify?"
              className="min-h-[104px] resize-y text-[13.5px]"
            />
          </Field>

          <Input
            id="new-run-title"
            type="text"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
            placeholder="Optional title (auto-generated if left blank)"
            aria-label="Optional run title"
          />
        </div>

        {/* 2. Target Environment Mode */}
        <div className="space-y-3">
          <Tabs<TargetMode>
            variant="segmented"
            size="sm"
            ariaLabel="Environment target"
            value={targetMode}
            onChange={(next) => {
              setTargetMode(next);
              setLeaseConflict(null);
            }}
            className="w-full [&>button]:flex-1 [&>button]:justify-center"
            items={[
              { id: 'fresh', label: 'New environment', icon: <FolderGit2 className="h-3.5 w-3.5" /> },
              {
                id: 'attach',
                label: `Attach to existing (${attachableEnvs.length})`,
                icon: <Box className="h-3.5 w-3.5" />,
                disabled: attachableEnvs.length === 0 && !initialEnvironmentId,
              },
            ]}
          />

          {targetMode === 'attach' ? (
            <div className="space-y-2.5">
              <Field label="Target environment" htmlFor="new-run-env">
                <Select
                  id="new-run-env"
                  value={selectedEnvId}
                  onChange={(e) => {
                    setSelectedEnvId(e.target.value);
                    setLeaseConflict(null);
                    setForceAcquireLease(false);
                  }}
                >
                  <option value="">Select an environment…</option>
                  {attachableEnvs.map((e) => (
                    <option key={e.id} value={e.id}>
                      {environmentDisplayName(e)} ({e.state}
                      {e.lease?.owner_type ? ` · ${e.lease.owner_type}` : ''})
                    </option>
                  ))}
                </Select>
              </Field>

              {(hasInteractiveLease || leaseConflict) && (
                <div className="space-y-2.5 rounded-xl border border-status-attention/35 bg-status-attention-soft p-3.5 text-[12px] text-status-attention">
                  <div className="flex items-start gap-2">
                    <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
                    <div className="min-w-0">
                      <div className="font-semibold">Active SSH / client lease detected</div>
                      <p className="mt-0.5 leading-snug">
                        {leaseConflict ||
                          'This environment is currently connected via SSH/client. Starting an autonomous run will acquire an exclusive agent lease on /workspace.'}
                      </p>
                    </div>
                  </div>
                  <div className="flex flex-wrap items-center justify-between gap-2 pt-1">
                    <label className="inline-flex cursor-pointer items-center gap-2 font-medium text-ink">
                      <input
                        type="checkbox"
                        checked={forceAcquireLease}
                        onChange={(e) => setForceAcquireLease(e.target.checked)}
                        className="h-3.5 w-3.5 accent-accent cursor-pointer"
                      />
                      <span>Acquire exclusive lease on this environment</span>
                    </label>
                    <Button variant="secondary" size="xs" onClick={handleCloneFreshFromEnv}>
                      Launch on fresh environment instead
                    </Button>
                  </div>
                </div>
              )}
            </div>
          ) : (
            <div className="space-y-2.5">
              <div className="flex items-center justify-between gap-2">
                <label htmlFor="new-run-project" className="text-[12.5px] font-medium text-ink">
                  Project / Repository
                </label>
                {projects.length > 0 && (
                  <Button
                    variant="ghost"
                    size="xs"
                    onClick={() => {
                      setShowCustomRepo((v) => !v);
                      setSelectedProjectId('');
                    }}
                  >
                    {showCustomRepo ? 'Saved project' : 'Custom repo'}
                  </Button>
                )}
              </div>

              {showCustomRepo || projects.length === 0 ? (
                <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                  <div className="sm:col-span-2">
                    <Input
                      id="new-run-project"
                      mono
                      value={repoUrl}
                      onChange={(e) => setRepoUrl(e.target.value)}
                      placeholder="https://github.com/org/repo (optional)"
                    />
                  </div>
                  <Input
                    mono
                    value={defaultBranch}
                    onChange={(e) => setDefaultBranch(e.target.value)}
                    placeholder="main"
                  />
                </div>
              ) : (
                <div className="space-y-1.5">
                  <Select
                    id="new-run-project"
                    value={selectedProjectId}
                    onChange={(e) => setSelectedProjectId(e.target.value)}
                  >
                    <option value="">No project (blank workspace)</option>
                    {projects.map((p) => (
                      <option key={p.id} value={p.id}>
                        {p.name}
                      </option>
                    ))}
                  </Select>
                  {selectedProject && readySnapshots.length > 0 && (
                    <Badge tone="success" size="sm" dot>
                      <Layers className="h-3 w-3" />
                      Golden Snapshot ready · fast start
                    </Badge>
                  )}
                </div>
              )}
            </div>
          )}
        </div>

        {/* 3. Agent CLI & Budget */}
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-4">
          <Field label="Agent CLI" className="sm:col-span-3">
            <div
              role="radiogroup"
              aria-label="Agent CLI"
              className="grid grid-cols-2 gap-1 rounded-lg border border-line bg-rail p-1 sm:grid-cols-4"
            >
              {AGENT_OPTIONS.map((agent) => {
                const active = cliAdapter === agent.id;
                return (
                  <button
                    key={agent.id}
                    type="button"
                    role="radio"
                    aria-checked={active}
                    onClick={() => setCliAdapter(agent.id)}
                    className={`rounded-md px-2 py-1.5 text-[12px] font-medium transition-colors cursor-pointer ${
                      active
                        ? 'bg-elevated text-ink shadow-2xs'
                        : 'text-ink-secondary hover:text-ink'
                    }`}
                  >
                    {agent.label}
                  </button>
                );
              })}
            </div>
          </Field>

          <Field label="Budget (USD)" htmlFor="new-run-budget">
            <Input
              id="new-run-budget"
              type="number"
              mono
              min={0}
              step={0.5}
              value={budgetUsd}
              onChange={(e) => setBudgetUsd(e.target.value)}
              placeholder="No limit"
              className="tabular-nums"
            />
          </Field>
        </div>

        {/* 4. Fresh Environment Compute Overrides */}
        {targetMode === 'fresh' && (
          <Disclosure title="Compute & node overrides" variant="subtle" contentClassName="space-y-3">
            <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
              <Field label="Node" htmlFor="new-run-node">
                <Select id="new-run-node" value={nodeId} onChange={(e) => setNodeId(e.target.value)}>
                  <option value="">Auto ({onlineNodes.length} online)</option>
                  {onlineNodes.map((n) => (
                    <option key={n.id} value={n.id}>
                      {n.name} ({formatMemMB(n.capabilities?.memory_free_mb)} free)
                    </option>
                  ))}
                </Select>
              </Field>
              <Field label="Runtime" htmlFor="new-run-rt">
                <Select
                  id="new-run-rt"
                  value={runtimeType}
                  onChange={(e) => setRuntimeType(e.target.value as RuntimeType)}
                >
                  <option value="vm">VM</option>
                  <option value="container">Container</option>
                  <option value="microvm">MicroVM</option>
                </Select>
              </Field>
            </div>

            <div className="grid grid-cols-3 gap-3">
              <Field label="vCPU" htmlFor="new-run-vcpu">
                <Input
                  id="new-run-vcpu"
                  type="number"
                  mono
                  min={1}
                  max={32}
                  value={vcpu}
                  onChange={(e) => setVcpu(Number(e.target.value))}
                />
              </Field>
              <Field label="RAM (GB)" htmlFor="new-run-ram">
                <Input
                  id="new-run-ram"
                  type="number"
                  mono
                  min={0.5}
                  max={256}
                  step={0.5}
                  value={memoryGb}
                  onChange={(e) => setMemoryGb(Number(e.target.value))}
                />
              </Field>
              <Field label="Disk (GB)" htmlFor="new-run-disk">
                <Input
                  id="new-run-disk"
                  type="number"
                  mono
                  min={5}
                  max={2000}
                  step={5}
                  value={diskGb}
                  onChange={(e) => setDiskGb(Number(e.target.value))}
                />
              </Field>
            </div>

            <label className="inline-flex cursor-pointer items-center gap-2 text-[12.5px] text-ink-secondary">
              <input
                type="checkbox"
                checked={persistent}
                onChange={(e) => setPersistent(e.target.checked)}
                className="h-3.5 w-3.5 accent-accent cursor-pointer"
              />
              <span>Keep environment awake (skip idle auto-hibernation)</span>
            </label>
          </Disclosure>
        )}
      </form>
    </Dialog>
  );
}
