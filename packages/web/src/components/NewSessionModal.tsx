import { useEffect, useRef, useState, type FormEvent } from 'react';
import {
  Box,
  ChevronDown,
  ChevronRight,
  Cpu,
  DollarSign,
  FolderGit2,
  HardDrive,
  Infinity as InfinityIcon,
  Layers,
  Loader2,
  MemoryStick,
  Plus,
  Rocket,
  Server,
  Shield,
  Sparkles,
  X,
} from 'lucide-react';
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

const DEFAULT_CLI_ADAPTER: CLIAdapter = 'claude-code';
const DEFAULT_RUNTIME_TYPE: RuntimeType = 'vm';
const DEFAULT_VCPU = 2;
const DEFAULT_MEMORY_MB = 4096;
const DEFAULT_DISK_GB = 25;

interface ParsedBlueprintDefaults {
  runtimeType?: RuntimeType;
  vcpu?: number;
  memoryMb?: number;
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

function parseBlueprintMemoryMb(raw: string): number | undefined {
  const m = raw.trim().match(/^(\d+(?:\.\d+)?)\s*(gib|gb|mib|mb)?$/i);
  if (!m) return undefined;
  const val = Number(m[1]);
  if (!Number.isFinite(val) || val <= 0) return undefined;
  const unit = (m[2] || 'mb').toLowerCase();
  const mb = unit === 'gib' || unit === 'gb' ? Math.round(val * 1024) : Math.round(val);
  return mb >= 512 ? mb : undefined;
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
        const mb = parseBlueprintMemoryMb(val);
        if (mb !== undefined) out.memoryMb = mb;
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
  # claude-code | codex | opencode | antigravity
  default_cli: claude-code
  browser: true
`;

interface NewSessionModalProps {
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
  const [selectedProjectId, setSelectedProjectId] = useState<string>('');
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
  const [memoryMb, setMemoryMb] = useState(DEFAULT_MEMORY_MB);
  const [diskGb, setDiskGb] = useState(DEFAULT_DISK_GB);
  const [nodeId, setNodeId] = useState('');
  const [persistent, setPersistent] = useState(false);
  const [budgetUsd, setBudgetUsd] = useState<string>('');
  const [showBlueprint, setShowBlueprint] = useState(false);
  const [blueprintYaml, setBlueprintYaml] = useState('');

  // Golden snapshot availability for selected project
  const [projectSnapshots, setProjectSnapshots] = useState<Snapshot[]>([]);
  const [loadingSnapshots, setLoadingSnapshots] = useState(false);

  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const onlineNodes = nodes.filter((n) => n.status === 'online');
  const readySnapshots = projectSnapshots.filter((s) => s.status === 'ready');

  const initialProjectId = initialProject?.id ?? null;
  const initialProjectRef = useRef(initialProject);
  initialProjectRef.current = initialProject;

  // Pre-fill when opened from ProjectsView
  useEffect(() => {
    if (!open || !initialProjectId) return;
    const proj = initialProjectRef.current;
    if (!proj) return;
    setSelectedProjectId(proj.id);
    setRepoUrl(proj.repo_url);
    setDefaultBranch(proj.default_branch || 'main');
    const yaml = proj.blueprint_yaml || '';
    setBlueprintYaml(yaml);
    const parsed = parseBlueprintDefaults(yaml);
    setRuntimeType(parsed.runtimeType ?? DEFAULT_RUNTIME_TYPE);
    setVcpu(parsed.vcpu ?? DEFAULT_VCPU);
    setMemoryMb(parsed.memoryMb ?? DEFAULT_MEMORY_MB);
    setDiskGb(parsed.diskGb ?? DEFAULT_DISK_GB);
    setCliAdapter(parsed.cliAdapter ?? DEFAULT_CLI_ADAPTER);
  }, [open, initialProjectId]);

  // Fetch Golden Snapshots when a project is selected
  useEffect(() => {
    if (!open || !selectedProjectId) {
      setProjectSnapshots([]);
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

  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !submitting) onClose();
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [open, submitting, onClose]);

  if (!open) return null;

  const handleProjectSelect = (projId: string) => {
    setSelectedProjectId(projId);
    const found = projects.find((p) => p.id === projId);
    if (found) {
      setRepoUrl(found.repo_url);
      setDefaultBranch(found.default_branch || 'main');
      const yaml = found.blueprint_yaml || '';
      setBlueprintYaml(yaml);
      const parsed = parseBlueprintDefaults(yaml);
      setRuntimeType(parsed.runtimeType ?? DEFAULT_RUNTIME_TYPE);
      setVcpu(parsed.vcpu ?? DEFAULT_VCPU);
      setMemoryMb(parsed.memoryMb ?? DEFAULT_MEMORY_MB);
      setDiskGb(parsed.diskGb ?? DEFAULT_DISK_GB);
      setCliAdapter(parsed.cliAdapter ?? DEFAULT_CLI_ADAPTER);
    } else {
      setBlueprintYaml('');
      setRuntimeType(DEFAULT_RUNTIME_TYPE);
      setVcpu(DEFAULT_VCPU);
      setMemoryMb(DEFAULT_MEMORY_MB);
      setDiskGb(DEFAULT_DISK_GB);
      setCliAdapter(DEFAULT_CLI_ADAPTER);
    }
  };

  const handleSaveNewProject = async () => {
    if (!newProjName.trim() || !newProjRepo.trim()) {
      setError('Informe nome e URL do repositório para criar o projeto.');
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
      setNewProjName('');
      setNewProjRepo('');
      setNewProjBranch('main');
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Falha ao criar projeto');
    } finally {
      setSavingProject(false);
    }
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!prompt.trim()) {
      setError('Descreva o prompt da tarefa para o agente.');
      return;
    }
    setError(null);
    setSubmitting(true);
    try {
      const parsedBudget = Number(budgetUsd);
      const req: CreateSessionRequest = {
        prompt: prompt.trim(),
        cli_adapter: cliAdapter,
        runtime_type: runtimeType,
        vcpu: Math.max(1, Math.min(32, Number(vcpu) || 2)),
        memory_mb: Math.max(512, Number(memoryMb) || 4096),
        disk_gb: Math.max(5, Number(diskGb) || 25),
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
      setError(err instanceof Error ? err.message : 'Falha ao iniciar sessão');
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm"
      onClick={() => !submitting && onClose()}
      role="dialog"
      aria-modal="true"
      aria-label="Nova Sessão"
    >
      <div
        className="flex max-h-[92vh] w-full max-w-2xl flex-col overflow-hidden rounded-xl border border-zinc-800 bg-[#0c0d10] shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        {/* Header */}
        <div className="flex items-center justify-between border-b border-zinc-800/90 px-5 py-4">
          <div className="flex items-center gap-2.5">
            <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-emerald-500/35 bg-emerald-500/10 text-emerald-400">
              <Rocket className="h-4 w-4" />
            </div>
            <div>
              <h2 className="text-sm font-semibold text-zinc-100">Nova Sessão Autônoma</h2>
              <p className="text-xs text-zinc-400">
                Provisiona um ambiente Linux isolado com browser e CLI do agente.
              </p>
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            disabled={submitting}
            className="rounded-md p-1.5 text-zinc-400 transition hover:bg-zinc-900 hover:text-zinc-200 disabled:opacity-40"
            aria-label="Fechar"
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Form Body */}
        <form onSubmit={handleSubmit} className="flex min-h-0 flex-1 flex-col">
          <div className="flex-1 space-y-4 overflow-y-auto p-5">
          {error && (
            <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-200">
              {error}
            </div>
          )}

          {onlineNodes.length === 0 && (
            <div className="rounded-lg border border-amber-500/35 bg-amber-500/10 px-3.5 py-2.5 text-xs text-amber-200">
              Nenhum node online conectado no momento. Conecte um <code className="font-mono">litchi-node</code> antes de criar uma sessão.
            </div>
          )}

          {/* Project & Repo + Golden Snapshot Indicator */}
          <div className="space-y-3 rounded-lg border border-zinc-800/80 bg-zinc-950/60 p-3.5">
            <div className="flex items-center justify-between gap-2">
              <label className="flex items-center gap-1.5 text-xs font-medium text-zinc-300">
                <FolderGit2 className="h-3.5 w-3.5 text-zinc-400" />
                Projeto / Repositório
              </label>
              <button
                type="button"
                onClick={() => setCreatingProject((v) => !v)}
                className="inline-flex items-center gap-1 rounded px-2 py-0.5 text-[11px] font-medium text-emerald-400 transition hover:bg-emerald-500/10"
              >
                <Plus className="h-3 w-3" />
                {creatingProject ? 'Cancelar projeto' : 'Salvar como Projeto'}
              </button>
            </div>

            {creatingProject ? (
              <div className="space-y-2.5 rounded-md border border-emerald-500/30 bg-emerald-500/[0.04] p-3">
                <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                  <input
                    type="text"
                    value={newProjName}
                    onChange={(e) => setNewProjName(e.target.value)}
                    placeholder="Nome do projeto (ex: example-backend)"
                    className="rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                  />
                  <input
                    type="text"
                    value={newProjBranch}
                    onChange={(e) => setNewProjBranch(e.target.value)}
                    placeholder="Branch padrão (main)"
                    className="rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                  />
                </div>
                <input
                  type="text"
                  value={newProjRepo}
                  onChange={(e) => setNewProjRepo(e.target.value)}
                  placeholder="https://github.com/org/repo.git"
                  className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                />
                <div className="flex justify-end">
                  <button
                    type="button"
                    onClick={handleSaveNewProject}
                    disabled={savingProject}
                    className="inline-flex items-center gap-1.5 rounded-md bg-emerald-500 px-3 py-1 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                  >
                    {savingProject && <Loader2 className="h-3 w-3 animate-spin" />}
                    Criar Projeto
                  </button>
                </div>
              </div>
            ) : (
              <div className="space-y-2.5">
                {projects.length > 0 && (
                  <select
                    value={selectedProjectId}
                    onChange={(e) => handleProjectSelect(e.target.value)}
                    className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                  >
                    <option value="">Avulso (sem projeto salvo)</option>
                    {projects.map((p) => (
                      <option key={p.id} value={p.id}>
                        {p.name} — {p.repo_url}
                      </option>
                    ))}
                  </select>
                )}

                {selectedProjectId && (
                  <div className="flex items-center gap-2 rounded-md border border-zinc-800/80 bg-zinc-900/60 px-2.5 py-1.5 text-[11px]">
                    <Layers
                      className={`h-3.5 w-3.5 shrink-0 ${
                        readySnapshots.length > 0 ? 'text-emerald-400' : 'text-zinc-500'
                      }`}
                    />
                    {loadingSnapshots ? (
                      <span className="text-zinc-400">Verificando Golden Snapshots…</span>
                    ) : readySnapshots.length > 0 ? (
                      <span className="text-emerald-300">
                        Golden Snapshot aquecido disponível em {readySnapshots.length} node(s) — clone CoW instantâneo
                      </span>
                    ) : (
                      <span className="text-zinc-400">
                        Sem Golden Snapshot pronto — iniciará a partir da imagem base
                      </span>
                    )}
                  </div>
                )}

                <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-3">
                  <input
                    type="text"
                    value={repoUrl}
                    onChange={(e) => setRepoUrl(e.target.value)}
                    placeholder="URL Git (opcional — ex: https://github.com/org/repo)"
                    className="sm:col-span-2 rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                  />
                  <input
                    type="text"
                    value={defaultBranch}
                    onChange={(e) => setDefaultBranch(e.target.value)}
                    placeholder="Branch base (main)"
                    className="rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                  />
                </div>
              </div>
            )}
          </div>

          {/* Title & Prompt */}
          <div className="space-y-3">
            <div>
              <label htmlFor="session-title" className="mb-1 block text-xs font-medium text-zinc-300">
                Título <span className="text-zinc-500">(opcional)</span>
              </label>
              <input
                id="session-title"
                type="text"
                value={title}
                onChange={(e) => setTitle(e.target.value)}
                placeholder="Ex: Corrigir checkout e validar fluxo no browser"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-900/90 px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
              />
            </div>

            <div>
              <div className="mb-1 flex items-center justify-between">
                <label htmlFor="session-prompt" className="text-xs font-medium text-zinc-300">
                  Prompt da Tarefa <span className="text-rose-400">*</span>
                </label>
                <span className="font-mono text-[10px] text-zinc-500">⌘/Ctrl + Enter</span>
              </div>
              <textarea
                id="session-prompt"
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
                placeholder="Descreva o que o agente deve implementar, testar no browser e validar..."
                className="w-full resize-y rounded-lg border border-zinc-800 bg-zinc-900/90 px-3 py-2.5 text-xs leading-relaxed text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
              />
            </div>
          </div>

          {/* CLI Adapter Picker (claude-code / codex / opencode / antigravity) */}
          <div>
            <label className="mb-1.5 block text-xs font-medium text-zinc-300">CLI do Agente</label>
            <div className="grid grid-cols-2 gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 p-1 sm:grid-cols-4">
              {(
                [
                  { id: 'claude-code', label: 'Claude Code' },
                  { id: 'codex', label: 'Codex' },
                  { id: 'opencode', label: 'OpenCode' },
                  { id: 'antigravity', label: 'Antigravity' },
                ] as const
              ).map((cli) => (
                <button
                  key={cli.id}
                  type="button"
                  onClick={() => setCliAdapter(cli.id)}
                  className={`rounded-md py-1.5 font-mono text-xs font-medium transition ${
                    cliAdapter === cli.id
                      ? 'bg-emerald-500/15 text-emerald-300 ring-1 ring-emerald-500/40'
                      : 'text-zinc-400 hover:text-zinc-200'
                  }`}
                >
                  {cli.label}
                </button>
              ))}
            </div>
          </div>

          {/* Runtime & Node & Budget/Persistence */}
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            {/* Runtime Toggle */}
            <div>
              <label className="mb-1.5 block text-xs font-medium text-zinc-300">Runtime</label>
              <div className="grid grid-cols-2 gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 p-1">
                <button
                  type="button"
                  onClick={() => setRuntimeType('vm')}
                  className={`flex items-center justify-center gap-1 rounded-md py-1.5 text-xs font-medium transition ${
                    runtimeType === 'vm'
                      ? 'bg-emerald-500/15 text-emerald-300 ring-1 ring-emerald-500/40'
                      : 'text-zinc-400 hover:text-zinc-200'
                  }`}
                >
                  <Shield className="h-3.5 w-3.5" />
                  VM
                </button>
                <button
                  type="button"
                  onClick={() => setRuntimeType('container')}
                  className={`flex items-center justify-center gap-1 rounded-md py-1.5 text-xs font-medium transition ${
                    runtimeType === 'container'
                      ? 'bg-sky-500/15 text-sky-300 ring-1 ring-sky-500/40'
                      : 'text-zinc-400 hover:text-zinc-200'
                  }`}
                >
                  <Box className="h-3.5 w-3.5" />
                  Container
                </button>
              </div>
            </div>

            {/* Node Selector */}
            <div>
              <label htmlFor="node-selector" className="mb-1.5 flex items-center gap-1 text-xs font-medium text-zinc-300">
                <Server className="h-3 w-3 text-zinc-400" />
                Node Alvo
              </label>
              <select
                id="node-selector"
                value={nodeId}
                onChange={(e) => setNodeId(e.target.value)}
                className="w-full rounded-lg border border-zinc-800 bg-zinc-900 px-2.5 py-2 text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
              >
                <option value="">Automático ({onlineNodes.length} online)</option>
                {onlineNodes.map((n) => (
                  <option key={n.id} value={n.id}>
                    {n.name} ({formatMemMB(n.capabilities?.memory_free_mb)} livre)
                  </option>
                ))}
              </select>
            </div>

            {/* Budget USD */}
            <div>
              <label htmlFor="budget-usd" className="mb-1.5 flex items-center gap-1 text-xs font-medium text-zinc-300">
                <DollarSign className="h-3 w-3 text-zinc-400" />
                Budget USD
              </label>
              <input
                id="budget-usd"
                type="number"
                min={0}
                step={0.5}
                value={budgetUsd}
                onChange={(e) => setBudgetUsd(e.target.value)}
                placeholder="Sem limite (ex: 5.00)"
                className="w-full rounded-lg border border-zinc-800 bg-zinc-900 px-2.5 py-2 font-mono text-xs text-zinc-100 tabular-nums placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
              />
            </div>
          </div>

          {/* Persistent toggle */}
          <label className="flex cursor-pointer items-center justify-between gap-3 rounded-lg border border-zinc-800/80 bg-zinc-950/60 px-3.5 py-2.5 transition hover:border-zinc-700">
            <div className="flex items-center gap-2.5">
              <InfinityIcon className="h-4 w-4 text-violet-400" />
              <div>
                <div className="text-xs font-medium text-zinc-200">Ambiente Persistente</div>
                <div className="text-[11px] text-zinc-500">
                  Preserva a VM entre ciclos sem auto-hibernação agressiva nem destruição ao concluir.
                </div>
              </div>
            </div>
            <input
              type="checkbox"
              checked={persistent}
              onChange={(e) => setPersistent(e.target.checked)}
              className="h-4 w-4 rounded border-zinc-700 bg-zinc-900 accent-emerald-500"
            />
          </label>

          {/* Quotas: vCPU / RAM / Disk */}
          <div className="grid grid-cols-3 gap-3 rounded-lg border border-zinc-800/80 bg-zinc-950/60 p-3">
            <div>
              <label htmlFor="quota-vcpu" className="mb-1 flex items-center gap-1 text-[11px] font-medium text-zinc-400">
                <Cpu className="h-3 w-3" />
                vCPU
              </label>
              <input
                id="quota-vcpu"
                type="number"
                min={1}
                max={32}
                value={vcpu}
                onChange={(e) => setVcpu(Number(e.target.value))}
                className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 font-mono text-xs text-zinc-100 tabular-nums focus:border-emerald-500/60 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="quota-ram" className="mb-1 flex items-center gap-1 text-[11px] font-medium text-zinc-400">
                <MemoryStick className="h-3 w-3" />
                RAM (MB)
              </label>
              <input
                id="quota-ram"
                type="number"
                min={512}
                step={512}
                value={memoryMb}
                onChange={(e) => setMemoryMb(Number(e.target.value))}
                className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 font-mono text-xs text-zinc-100 tabular-nums focus:border-emerald-500/60 focus:outline-none"
              />
            </div>
            <div>
              <label htmlFor="quota-disk" className="mb-1 flex items-center gap-1 text-[11px] font-medium text-zinc-400">
                <HardDrive className="h-3 w-3" />
                Disco (GB)
              </label>
              <input
                id="quota-disk"
                type="number"
                min={5}
                step={5}
                value={diskGb}
                onChange={(e) => setDiskGb(Number(e.target.value))}
                className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 font-mono text-xs text-zinc-100 tabular-nums focus:border-emerald-500/60 focus:outline-none"
              />
            </div>
          </div>

          {/* Optional litchi.yaml override */}
          <div className="rounded-lg border border-zinc-800/80 bg-zinc-950/50">
            <button
              type="button"
              onClick={() => setShowBlueprint((v) => !v)}
              className="flex w-full items-center justify-between px-3.5 py-2.5 text-left text-xs font-medium text-zinc-300 transition hover:text-zinc-100"
            >
              <span className="flex items-center gap-1.5">
                {showBlueprint ? (
                  <ChevronDown className="h-3.5 w-3.5 text-zinc-400" />
                ) : (
                  <ChevronRight className="h-3.5 w-3.5 text-zinc-400" />
                )}
                Override de <code className="font-mono text-emerald-400">litchi.yaml</code>
                {blueprintYaml.trim() && (
                  <span className="rounded bg-emerald-500/15 px-1.5 py-0.5 text-[10px] text-emerald-300">
                    ativo
                  </span>
                )}
              </span>
              <span className="text-[11px] text-zinc-500">opcional</span>
            </button>

            {showBlueprint && (
              <div className="border-t border-zinc-800/80 p-3 space-y-2">
                <div className="flex items-center justify-between">
                  <span className="text-[11px] text-zinc-400">
                    Substitui ou define hooks <code className="font-mono">start</code> e <code className="font-mono">services</code> na VM.
                  </span>
                  <button
                    type="button"
                    onClick={() => setBlueprintYaml(SAMPLE_BLUEPRINT_YAML)}
                    className="inline-flex items-center gap-1 rounded px-2 py-0.5 text-[11px] text-emerald-400 transition hover:bg-emerald-500/10"
                  >
                    <Sparkles className="h-3 w-3" />
                    Inserir exemplo
                  </button>
                </div>
                <textarea
                  rows={8}
                  value={blueprintYaml}
                  onChange={(e) => setBlueprintYaml(e.target.value)}
                  spellCheck={false}
                  placeholder="# Cole um blueprint litchi.yaml customizado..."
                  className="w-full rounded-md border border-zinc-800 bg-zinc-950 p-2.5 font-mono text-[11px] leading-relaxed text-zinc-200 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                />
              </div>
            )}
          </div>

          </div>

          {/* Sticky Footer Actions */}
          <div className="flex shrink-0 items-center justify-end gap-2.5 border-t border-zinc-800/80 bg-[#0b0c0f] px-5 py-3.5">
            <button
              type="button"
              onClick={onClose}
              disabled={submitting}
              className="rounded-lg border border-zinc-800 px-3.5 py-2 text-xs font-medium text-zinc-300 transition hover:bg-zinc-900 disabled:opacity-40"
            >
              Cancelar
            </button>
            <button
              type="submit"
              disabled={submitting || !prompt.trim()}
              className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:cursor-not-allowed disabled:opacity-50"
            >
              {submitting ? (
                <>
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  Iniciando...
                </>
              ) : (
                <>
                  <Rocket className="h-3.5 w-3.5" />
                  Lançar Sessão
                </>
              )}
            </button>
          </div>
        </form>
      </div>
    </div>
  );
}
