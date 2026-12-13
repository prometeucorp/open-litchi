import { useEffect, useId, useMemo, useRef, useState, type FormEvent } from 'react';
import { FolderGit2, Layers, Plus, Sparkles } from 'lucide-react';
import type {
  CLIAdapter,
  CreateProjectRequest,
  CreateSessionRequest,
  Node,
  Project,
  RuntimeType,
  Snapshot,
} from '../types/api';
import { api } from '../lib/api';
import { formatMemMB } from '../lib/format';
import { Badge, Button, Dialog, Disclosure, Field, Input, Select, Textarea } from './ui';

const DEFAULT_CLI_ADAPTER: CLIAdapter = 'claude-code';
const DEFAULT_RUNTIME_TYPE: RuntimeType = 'vm';
const DEFAULT_VCPU = 2;
const DEFAULT_MEMORY_GB = 4;
const DEFAULT_DISK_GB = 25;

const AGENT_OPTIONS: ReadonlyArray<{ id: CLIAdapter; label: string }> = [
  { id: 'claude-code', label: 'Claude Code' },
  { id: 'antigravity', label: 'Antigravity' },
  { id: 'codex', label: 'Codex' },
  { id: 'opencode', label: 'OpenCode' },
];

const SAMPLE_BLUEPRINT_YAML = `version: 1
runtime:
  type: vm
  vcpu: 2
  memory: 4GiB
  disk: 25GiB
  timeout: 60m
start:
  commands:
    - "npm install"
services:
  - name: web
    command: "npm run dev -- --host 0.0.0.0 --port 3000"
    port: 3000
    preview: true
agent:
  default_cli: claude-code
  browser: true
`;

interface ParsedBlueprintDefaults {
  runtimeType?: RuntimeType;
  vcpu?: number;
  memoryGb?: number;
  diskGb?: number;
  cliAdapter?: CLIAdapter;
}

function stripYamlScalar(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';
  if (trimmed.startsWith('"')) {
    const end = trimmed.indexOf('"', 1);
    return end > 0 ? trimmed.slice(1, end).trim() : trimmed.slice(1).trim();
  }
  if (trimmed.startsWith("'")) {
    const end = trimmed.indexOf("'", 1);
    return end > 0 ? trimmed.slice(1, end).trim() : trimmed.slice(1).trim();
  }
  const commentIdx = trimmed.indexOf('#');
  const withoutComment = commentIdx >= 0 ? trimmed.slice(0, commentIdx) : trimmed;
  return withoutComment.trim();
}

function parseBlueprintMemoryGb(raw: string): number | undefined {
  const m = raw.trim().match(/^(\d+(?:\.\d+)?)\s*(gib|gb|mib|mb)?$/i);
  if (!m) return undefined;
  const val = Number(m[1]);
  if (!Number.isFinite(val) || val <= 0) return undefined;
  const unit = (m[2] || 'mb').toLowerCase();
  const gb = unit === 'gib' || unit === 'gb' ? val : val / 1024;
  if (gb < 0.5) return undefined;
  return Math.round(gb * 10) / 10;
}

function parseBlueprintDiskGb(raw: string): number | undefined {
  const m = raw.trim().match(/^(\d+(?:\.\d+)?)\s*(tib|tb|gib|gb|mib|mb)?$/i);
  if (!m) return undefined;
  const val = Number(m[1]);
  if (!Number.isFinite(val) || val <= 0) return undefined;
  const unit = (m[2] || 'gb').toLowerCase();
  let gb: number;
  if (unit === 'tib' || unit === 'tb') {
    gb = Math.round(val * 1024);
  } else if (unit === 'mib' || unit === 'mb') {
    gb = Math.ceil(val / 1024);
  } else {
    gb = Math.round(val);
  }
  return gb >= 5 ? gb : undefined;
}

function parseBlueprintDefaults(yaml: string | undefined | null): ParsedBlueprintDefaults {
  if (!yaml || !yaml.trim()) return {};

  const out: ParsedBlueprintDefaults = {};
  let section: string | null = null;
  let childIndent: number | null = null;

  for (const line of yaml.split(/\r?\n/)) {
    const trimmed = line.trim();
    if (!trimmed || trimmed.startsWith('#')) continue;

    const indent = line.length - line.trimStart().length;
    if (indent === 0) {
      const topMatch = trimmed.match(/^([a-zA-Z0-9_-]+)\s*:/);
      section = topMatch ? topMatch[1].toLowerCase() : null;
      childIndent = null;
      continue;
    }

    if (section !== 'runtime' && section !== 'agent') continue;
    if (childIndent === null) {
      childIndent = indent;
    }
    if (indent !== childIndent) continue;

    const kvMatch = trimmed.match(/^([a-zA-Z0-9_-]+)\s*:\s*(.*)$/);
    if (!kvMatch) continue;
    const key = kvMatch[1].toLowerCase();
    const val = stripYamlScalar(kvMatch[2]);
    if (!val) continue;

    if (section === 'runtime') {
      if (key === 'type') {
        const lower = val.toLowerCase();
        if (lower === 'vm' || lower === 'container') {
          out.runtimeType = lower;
        }
      } else if (key === 'vcpu') {
        const n = Number.parseInt(val, 10);
        if (Number.isFinite(n) && n >= 1) {
          out.vcpu = Math.min(32, n);
        }
      } else if (key === 'memory') {
        const gb = parseBlueprintMemoryGb(val);
        if (gb !== undefined) out.memoryGb = gb;
      } else if (key === 'disk') {
        const gb = parseBlueprintDiskGb(val);
        if (gb !== undefined) out.diskGb = gb;
      }
    } else if (section === 'agent') {
      if (key === 'default_cli') {
        const lower = val.toLowerCase();
        if (lower === 'agy' || lower === 'antigravity') {
          out.cliAdapter = 'antigravity';
        } else if (lower === 'claude-code' || lower === 'codex' || lower === 'opencode') {
          out.cliAdapter = lower;
        }
      }
    }
  }

  return out;
}

function formatGbLabel(gb: number): string {
  const safe = Number.isFinite(gb) && gb > 0 ? gb : DEFAULT_MEMORY_GB;
  return `${Number.isInteger(safe) ? safe : Number(safe.toFixed(1))} GB`;
}

export interface NewSessionModalProps {
  open: boolean;
  nodes: Node[];
  projects: Project[];
  initialProject?: Project | null;
  onClose: () => void;
  onCreateProject: (req: CreateProjectRequest) => Promise<Project>;
  onCreateSession: (req: CreateSessionRequest) => Promise<void>;
}

export function NewSessionModal({
  open,
  nodes,
  projects,
  initialProject,
  onClose,
  onCreateProject,
  onCreateSession,
}: NewSessionModalProps) {
  const formId = useId();
  const promptRef = useRef<HTMLTextAreaElement>(null);

  const [selectedProjectId, setSelectedProjectId] = useState<string>('');
  const [showCustomRepo, setShowCustomRepo] = useState(false);
  const [creatingProject, setCreatingProject] = useState(false);
  const [newProjName, setNewProjName] = useState('');
  const [newProjRepo, setNewProjRepo] = useState('');
  const [newProjBranch, setNewProjBranch] = useState('main');
  const [savingProject, setSavingProject] = useState(false);

  const [title, setTitle] = useState('');
  const [repoUrl, setRepoUrl] = useState('');
  const [defaultBranch, setDefaultBranch] = useState('main');
  const [prompt, setPrompt] = useState('');
  const [cliAdapter, setCliAdapter] = useState<CLIAdapter>(DEFAULT_CLI_ADAPTER);
  const [runtimeType, setRuntimeType] = useState<RuntimeType>(DEFAULT_RUNTIME_TYPE);
  const [vcpu, setVcpu] = useState(DEFAULT_VCPU);
  const [memoryGb, setMemoryGb] = useState(DEFAULT_MEMORY_GB);
  const [diskGb, setDiskGb] = useState(DEFAULT_DISK_GB);
  const [nodeId, setNodeId] = useState('');
  const [persistent, setPersistent] = useState(false);
  const [budgetUsd, setBudgetUsd] = useState('');
  const [blueprintYaml, setBlueprintYaml] = useState('');

  // Prebuilt environment availability for selected project
  const [projectSnapshots, setProjectSnapshots] = useState<Snapshot[]>([]);
  const [loadingSnapshots, setLoadingSnapshots] = useState(false);

  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const onlineNodes = useMemo(() => nodes.filter((n) => n.status === 'online'), [nodes]);
  const readySnapshots = useMemo(
    () => projectSnapshots.filter((s) => s.status === 'ready'),
    [projectSnapshots],
  );
  const selectedProject = useMemo(
    () => projects.find((p) => p.id === selectedProjectId) ?? null,
    [projects, selectedProjectId],
  );

  // Guard initialization so 4s polling of `projects` / `nodes` never overwrites user drafts
  const initialProjectId = initialProject?.id ?? null;
  const initialProjectRef = useRef(initialProject);
  initialProjectRef.current = initialProject;
  const prevOpenRef = useRef(false);

  useEffect(() => {
    const justOpened = open && !prevOpenRef.current;
    prevOpenRef.current = open;
    if (!open) return;

    if (justOpened) {
      setError(null);
      window.requestAnimationFrame(() => {
        promptRef.current?.focus();
      });
    }

    if (justOpened && initialProjectId) {
      const proj = initialProjectRef.current;
      if (proj) {
        setSelectedProjectId(proj.id);
        setShowCustomRepo(false);
        setCreatingProject(false);
        setRepoUrl(proj.repo_url);
        setDefaultBranch(proj.default_branch || 'main');
        const yaml = proj.blueprint_yaml || '';
        setBlueprintYaml(yaml);
        const parsed = parseBlueprintDefaults(yaml);
        setRuntimeType(parsed.runtimeType ?? DEFAULT_RUNTIME_TYPE);
        setVcpu(parsed.vcpu ?? DEFAULT_VCPU);
        setMemoryGb(parsed.memoryGb ?? DEFAULT_MEMORY_GB);
        setDiskGb(parsed.diskGb ?? DEFAULT_DISK_GB);
        setCliAdapter(parsed.cliAdapter ?? DEFAULT_CLI_ADAPTER);
      }
    }
  }, [open, initialProjectId]);

  // Fetch prebuilt environments when a project is selected
  useEffect(() => {
    if (!open || !selectedProjectId) {
      setProjectSnapshots([]);
      setLoadingSnapshots(false);
      return;
    }
    let cancelled = false;
    setLoadingSnapshots(true);
    void api
      .listProjectSnapshots(selectedProjectId)
      .then((list) => {
        if (!cancelled) setProjectSnapshots(Array.isArray(list) ? list : []);
      })
      .catch(() => {
        if (!cancelled) setProjectSnapshots([]);
      })
      .finally(() => {
        if (!cancelled) setLoadingSnapshots(false);
      });
    return () => {
      cancelled = true;
    };
  }, [open, selectedProjectId]);

  const envSummary = useMemo(() => {
    const runtimeLabel = runtimeType === 'container' ? 'Container' : 'VM';
    const selectedNode = nodeId ? onlineNodes.find((n) => n.id === nodeId) : null;
    const machineLabel = selectedNode ? selectedNode.name : 'Auto machine';
    const parts = [
      runtimeLabel,
      `${vcpu || DEFAULT_VCPU} vCPU`,
      formatGbLabel(memoryGb),
      machineLabel,
    ];
    const parsedBudget = Number(budgetUsd);
    if (Number.isFinite(parsedBudget) && parsedBudget > 0) {
      parts.push(`$${parsedBudget.toFixed(2)} limit`);
    }
    if (persistent) {
      parts.push('Stay awake');
    }
    return parts.join(' · ');
  }, [runtimeType, vcpu, memoryGb, nodeId, onlineNodes, budgetUsd, persistent]);

  const handleProjectSelect = (projId: string) => {
    setSelectedProjectId(projId);
    const found = projects.find((p) => p.id === projId);
    if (found) {
      setShowCustomRepo(false);
      setRepoUrl(found.repo_url);
      setDefaultBranch(found.default_branch || 'main');
      const yaml = found.blueprint_yaml || '';
      setBlueprintYaml(yaml);
      const parsed = parseBlueprintDefaults(yaml);
      setRuntimeType(parsed.runtimeType ?? DEFAULT_RUNTIME_TYPE);
      setVcpu(parsed.vcpu ?? DEFAULT_VCPU);
      setMemoryGb(parsed.memoryGb ?? DEFAULT_MEMORY_GB);
      setDiskGb(parsed.diskGb ?? DEFAULT_DISK_GB);
      setCliAdapter(parsed.cliAdapter ?? DEFAULT_CLI_ADAPTER);
    } else {
      setRepoUrl('');
      setDefaultBranch('main');
      setBlueprintYaml('');
      setRuntimeType(DEFAULT_RUNTIME_TYPE);
      setVcpu(DEFAULT_VCPU);
      setMemoryGb(DEFAULT_MEMORY_GB);
      setDiskGb(DEFAULT_DISK_GB);
      setCliAdapter(DEFAULT_CLI_ADAPTER);
    }
  };

  const handleToggleCustomRepo = () => {
    setCreatingProject(false);
    setShowCustomRepo((prev) => {
      const next = !prev;
      if (next) {
        setSelectedProjectId('');
      }
      return next;
    });
  };

  const handleToggleQuickProject = () => {
    setShowCustomRepo(false);
    setCreatingProject((prev) => !prev);
  };

  const handleSaveNewProject = async () => {
    if (!newProjName.trim() || !newProjRepo.trim()) {
      setError('Enter both a project name and repository URL.');
      return;
    }
    setError(null);
    setSavingProject(true);
    try {
      const created = await onCreateProject({
        name: newProjName.trim(),
        repo_url: newProjRepo.trim(),
        default_branch: newProjBranch.trim() || 'main',
        blueprint_yaml: blueprintYaml.trim() || undefined,
      });
      setSelectedProjectId(created.id);
      setRepoUrl(created.repo_url);
      setDefaultBranch(created.default_branch || 'main');
      setCreatingProject(false);
      setShowCustomRepo(false);
      setNewProjName('');
      setNewProjRepo('');
      setNewProjBranch('main');
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to create project.');
    } finally {
      setSavingProject(false);
    }
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!prompt.trim()) {
      setError('Describe what the agent should work on.');
      return;
    }
    setError(null);
    setSubmitting(true);
    try {
      const parsedBudget = Number(budgetUsd);
      const memoryMb = Math.max(512, Math.round((Number(memoryGb) || DEFAULT_MEMORY_GB) * 1024));
      const req: CreateSessionRequest = {
        prompt: prompt.trim(),
        cli_adapter: cliAdapter,
        runtime_type: runtimeType,
        vcpu: Math.max(1, Math.min(32, Math.round(Number(vcpu) || DEFAULT_VCPU))),
        memory_mb: memoryMb,
        disk_gb: Math.max(5, Math.round(Number(diskGb) || DEFAULT_DISK_GB)),
        persistent,
      };
      if (Number.isFinite(parsedBudget) && parsedBudget > 0) {
        req.budget_usd = parsedBudget;
      }
      if (title.trim()) req.title = title.trim();
      if (selectedProjectId) req.project_id = selectedProjectId;
      if (repoUrl.trim()) req.repo_url = repoUrl.trim();
      if (defaultBranch.trim()) req.default_branch = defaultBranch.trim();
      if (nodeId) req.node_id = nodeId;
      if (blueprintYaml.trim()) req.blueprint_yaml = blueprintYaml.trim();

      await onCreateSession(req);
      setTitle('');
      setPrompt('');
      setError(null);
      onClose();
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to start session.');
    } finally {
      setSubmitting(false);
    }
  };

  const showRepoInputs = showCustomRepo || (projects.length === 0 && !creatingProject);

  return (
    <Dialog
      open={open}
      onClose={() => {
        if (!submitting) onClose();
      }}
      closeOnBackdrop={!submitting}
      size="lg"
      title="New Session"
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
            disabled={!prompt.trim()}
          >
            Start session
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
            No machines are online right now. Connect a machine in Machines before starting a session.
          </div>
        )}

        {/* 1. Task Prompt + Optional Title */}
        <div className="space-y-2.5">
          <Field
            label="Task prompt"
            htmlFor="new-session-prompt"
            required
            labelRight={<span className="font-mono text-[11px] text-ink-muted">⌘/Ctrl + Enter</span>}
          >
            <Textarea
              ref={promptRef}
              id="new-session-prompt"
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
              placeholder="What should the agent build, fix, or investigate?"
              className="min-h-[108px] resize-y text-[13.5px]"
            />
          </Field>

          <Input
            id="new-session-title"
            type="text"
            value={title}
            onChange={(e) => setTitle(e.target.value)}
            placeholder="Optional title (auto-generated if left blank)"
            aria-label="Optional session title"
          />
        </div>

        {/* 2. Project / Repository */}
        <div className="space-y-2">
          <div className="flex items-center justify-between gap-2">
            <label
              htmlFor="new-session-project"
              className="text-[12.5px] font-medium text-ink"
            >
              Project / Repository
            </label>
            <div className="flex items-center gap-1">
              {projects.length > 0 && (
                <Button
                  variant="ghost"
                  size="xs"
                  onClick={handleToggleCustomRepo}
                  className={showCustomRepo ? 'bg-elevated text-ink' : ''}
                >
                  {showCustomRepo ? 'Saved project' : 'Custom repo'}
                </Button>
              )}
              <Button
                variant="ghost"
                size="xs"
                icon={<Plus className="h-3.5 w-3.5" />}
                onClick={handleToggleQuickProject}
                className={creatingProject ? 'bg-elevated text-ink' : ''}
              >
                {creatingProject ? 'Cancel' : 'Quick project'}
              </Button>
            </div>
          </div>

          {creatingProject ? (
            <div className="space-y-2.5 rounded-lg border border-line bg-rail/60 p-3">
              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                <div className="sm:col-span-2">
                  <Input
                    type="text"
                    value={newProjName}
                    onChange={(e) => setNewProjName(e.target.value)}
                    placeholder="Project name (e.g. web-app)"
                    aria-label="Project name"
                  />
                </div>
                <Input
                  type="text"
                  mono
                  value={newProjBranch}
                  onChange={(e) => setNewProjBranch(e.target.value)}
                  placeholder="main"
                  aria-label="Default branch"
                />
              </div>
              <Input
                type="text"
                mono
                value={newProjRepo}
                onChange={(e) => setNewProjRepo(e.target.value)}
                placeholder="https://github.com/org/repo.git"
                aria-label="Repository URL"
              />
              <div className="flex justify-end gap-2">
                <Button
                  variant="ghost"
                  size="xs"
                  onClick={() => setCreatingProject(false)}
                  disabled={savingProject}
                >
                  Cancel
                </Button>
                <Button
                  variant="secondary"
                  size="xs"
                  loading={savingProject}
                  onClick={() => void handleSaveNewProject()}
                >
                  Save project
                </Button>
              </div>
            </div>
          ) : showRepoInputs ? (
            <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
              <div className="sm:col-span-2">
                <Input
                  id="new-session-project"
                  type="text"
                  mono
                  leadingIcon={<FolderGit2 className="h-3.5 w-3.5" />}
                  value={repoUrl}
                  onChange={(e) => setRepoUrl(e.target.value)}
                  placeholder="https://github.com/org/repo (optional)"
                  aria-label="Repository URL"
                />
              </div>
              <Input
                type="text"
                mono
                value={defaultBranch}
                onChange={(e) => setDefaultBranch(e.target.value)}
                placeholder="main"
                aria-label="Base branch"
              />
            </div>
          ) : (
            <div className="space-y-2">
              <Select
                id="new-session-project"
                value={selectedProjectId}
                onChange={(e) => handleProjectSelect(e.target.value)}
              >
                <option value="">No project (blank workspace)</option>
                {projects.map((p) => (
                  <option key={p.id} value={p.id}>
                    {p.name}
                  </option>
                ))}
              </Select>

              {selectedProject && (
                <div className="flex flex-wrap items-center justify-between gap-2 px-0.5 text-[11.5px] text-ink-muted">
                  <span className="truncate font-mono">
                    {selectedProject.repo_url} · {selectedProject.default_branch || 'main'}
                  </span>
                  {loadingSnapshots ? (
                    <span className="inline-flex items-center gap-1 text-ink-muted">
                      <Layers className="h-3 w-3" />
                      Checking environment…
                    </span>
                  ) : readySnapshots.length > 0 ? (
                    <Badge tone="success" size="sm" dot>
                      Prebuilt environment ready · fast start
                    </Badge>
                  ) : null}
                </div>
              )}
            </div>
          )}
        </div>

        {/* 3. Agent Selector */}
        <Field label="Agent">
          <div
            role="radiogroup"
            aria-label="Agent"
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
                  className={`rounded-md px-2.5 py-1.5 text-[12.5px] font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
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

        {/* Advanced Environment & Limits Disclosure */}
        <Disclosure
          title="Environment & limits"
          summary={<span className="font-mono tabular-nums">{envSummary}</span>}
          variant="subtle"
          contentClassName="space-y-4"
        >
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <Field label="Machine" htmlFor="new-session-machine">
              <Select
                id="new-session-machine"
                value={nodeId}
                onChange={(e) => setNodeId(e.target.value)}
              >
                <option value="">Auto ({onlineNodes.length} online)</option>
                {onlineNodes.map((n) => (
                  <option key={n.id} value={n.id}>
                    {n.name} ({formatMemMB(n.capabilities?.memory_free_mb)} free)
                  </option>
                ))}
              </Select>
            </Field>

            <Field label="Runtime">
              <div className="grid h-9 grid-cols-2 gap-1 rounded-lg border border-line bg-surface p-0.5">
                {(
                  [
                    { id: 'vm', label: 'VM' },
                    { id: 'container', label: 'Container' },
                  ] as const
                ).map((rt) => {
                  const active = runtimeType === rt.id;
                  return (
                    <button
                      key={rt.id}
                      type="button"
                      onClick={() => setRuntimeType(rt.id)}
                      className={`rounded-md text-[12.5px] font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
                        active
                          ? 'bg-elevated text-ink shadow-2xs'
                          : 'text-ink-secondary hover:text-ink'
                      }`}
                    >
                      {rt.label}
                    </button>
                  );
                })}
              </div>
            </Field>
          </div>

          <div className="grid grid-cols-3 gap-3">
            <Field label="vCPU" htmlFor="new-session-vcpu">
              <Input
                id="new-session-vcpu"
                type="number"
                mono
                min={1}
                max={32}
                value={vcpu}
                onChange={(e) => setVcpu(Number(e.target.value))}
                className="tabular-nums"
              />
            </Field>
            <Field label="Memory (GB)" htmlFor="new-session-memory">
              <Input
                id="new-session-memory"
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
            <Field label="Disk (GB)" htmlFor="new-session-disk">
              <Input
                id="new-session-disk"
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

          <Field label="Budget limit (USD)" htmlFor="new-session-budget">
            <Input
              id="new-session-budget"
              type="number"
              mono
              min={0}
              step={0.5}
              value={budgetUsd}
              onChange={(e) => setBudgetUsd(e.target.value)}
              placeholder="No limit (e.g. 5.00)"
              className="tabular-nums"
            />
          </Field>

          <button
            type="button"
            role="switch"
            aria-checked={persistent}
            onClick={() => setPersistent((v) => !v)}
            className="flex w-full items-center justify-between gap-3 rounded-lg border border-line bg-surface px-3.5 py-2.5 text-left transition-colors cursor-pointer hover:border-line-strong focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60"
          >
            <div className="min-w-0">
              <div className="text-[12.5px] font-medium text-ink">Keep machine awake</div>
              <div className="text-[11.5px] text-ink-muted">Skip automatic idle pause</div>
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

          <Disclosure
            variant="inline"
            title="Custom litchi.yaml"
            summary={blueprintYaml.trim() ? 'Override active' : 'Optional'}
            contentClassName="space-y-2"
          >
            <div className="flex items-center justify-between gap-2">
              <span className="text-[11.5px] text-ink-muted">
                Override startup commands, services, or runtime defaults for this session.
              </span>
              <Button
                variant="ghost"
                size="xs"
                icon={<Sparkles className="h-3 w-3" />}
                onClick={() => setBlueprintYaml(SAMPLE_BLUEPRINT_YAML)}
              >
                Insert template
              </Button>
            </div>
            <Textarea
              rows={7}
              mono
              spellCheck={false}
              value={blueprintYaml}
              onChange={(e) => setBlueprintYaml(e.target.value)}
              placeholder="# Paste a custom litchi.yaml override..."
            />
          </Disclosure>
        </Disclosure>
      </form>
    </Dialog>
  );
}
