import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  Check,
  CheckCircle2,
  Copy,
  FileCode2,
  FolderGit2,
  GitBranch,
  HardDrive,
  Layers,
  Loader2,
  Pencil,
  Plus,
  RefreshCw,
  Rocket,
  Save,
  Server,
  Sparkles,
  Trash2,
  X,
  XCircle,
} from 'lucide-react';
import type {
  BuildSnapshotRequest,
  CreateProjectRequest,
  Node,
  Project,
  Snapshot,
  UpdateProjectRequest,
} from '../types/api';
import { api } from '../lib/api';
import { formatBytes, formatRelativeTime } from '../lib/format';

const DEFAULT_BLUEPRINT = `version: 1
runtime:
  type: vm
  vcpu: 2
  memory: 4GiB
  disk: 25GiB
  timeout: 60m
build:
  packages: []
  commands:
    - "npm ci"
start:
  commands: []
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

interface ProjectsViewProps {
  projects: Project[];
  nodes: Node[];
  nowMs: number;
  onCreateProject: (req: CreateProjectRequest) => Promise<Project>;
  onUpdateProject: (id: string, req: UpdateProjectRequest) => Promise<Project>;
  onLaunchSessionForProject: (project: Project) => void;
  onRefreshProjects: () => Promise<void>;
}

export function ProjectsView({
  projects,
  nodes,
  nowMs,
  onCreateProject,
  onUpdateProject,
  onLaunchSessionForProject,
  onRefreshProjects,
}: ProjectsViewProps) {
  const [selectedId, setSelectedId] = useState<string | null>(() => projects[0]?.id ?? null);
  const [creating, setCreating] = useState(false);

  // Create form state
  const [name, setName] = useState('');
  const [repoUrl, setRepoUrl] = useState('');
  const [defaultBranch, setDefaultBranch] = useState('main');
  const [blueprintYaml, setBlueprintYaml] = useState('');
  const [saving, setSaving] = useState(false);
  const [formError, setFormError] = useState<string | null>(null);

  // Snapshots for selected project
  const [snapshots, setSnapshots] = useState<Snapshot[]>([]);
  const [loadingSnaps, setLoadingSnaps] = useState(false);
  const [snapError, setSnapError] = useState<string | null>(null);
  const [targetNodeId, setTargetNodeId] = useState('');
  const [buildingSnap, setBuildingSnap] = useState(false);
  const [deletingSnapId, setDeletingSnapId] = useState<string | null>(null);
  const [copiedYaml, setCopiedYaml] = useState(false);

  // Blueprint inline edit state
  const [editingBlueprint, setEditingBlueprint] = useState(false);
  const [blueprintDraft, setBlueprintDraft] = useState('');
  const [savingBlueprint, setSavingBlueprint] = useState(false);
  const [blueprintError, setBlueprintError] = useState<string | null>(null);

  const onlineNodes = useMemo(() => nodes.filter((n) => n.status === 'online'), [nodes]);
  const nodeMap = useMemo(() => new Map(nodes.map((n) => [n.id, n])), [nodes]);

  useEffect(() => {
    if (!selectedId && projects.length > 0) {
      setSelectedId(projects[0].id);
    } else if (selectedId && !projects.some((p) => p.id === selectedId)) {
      setSelectedId(projects[0]?.id ?? null);
    }
  }, [projects, selectedId]);

  const selectedProject = useMemo(
    () => projects.find((p) => p.id === selectedId) ?? null,
    [projects, selectedId],
  );

  const selectedIdRef = useRef<string | null>(selectedId);
  selectedIdRef.current = selectedId;

  const loadSnapshots = useCallback(async (projectId: string, silent = false) => {
    if (!silent) setLoadingSnaps(true);
    setSnapError(null);
    try {
      const list = await api.listProjectSnapshots(projectId);
      if (selectedIdRef.current !== projectId) return;
      setSnapshots(Array.isArray(list) ? list : []);
    } catch (err) {
      if (selectedIdRef.current !== projectId) return;
      if (!silent) {
        setSnapError(err instanceof Error ? err.message : 'Falha ao carregar snapshots');
      }
    } finally {
      if (!silent && selectedIdRef.current === projectId) {
        setLoadingSnaps(false);
      }
    }
  }, []);

  useEffect(() => {
    setEditingBlueprint(false);
    setBlueprintError(null);
    setBlueprintDraft('');
    if (!selectedId) {
      setSnapshots([]);
      setLoadingSnaps(false);
      setSnapError(null);
      return;
    }
    void loadSnapshots(selectedId, false);
  }, [selectedId, loadSnapshots]);

  // Poll while any snapshot is building
  const hasBuilding = snapshots.some((s) => s.status === 'building');
  useEffect(() => {
    if (!selectedId || !hasBuilding) return;
    const t = window.setInterval(() => {
      void loadSnapshots(selectedId, true);
    }, 3000);
    return () => window.clearInterval(t);
  }, [selectedId, hasBuilding, loadSnapshots]);

  const handleCreateSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!name.trim() || !repoUrl.trim()) {
      setFormError('Informe o nome e a URL Git do projeto.');
      return;
    }
    setSaving(true);
    setFormError(null);
    try {
      const created = await onCreateProject({
        name: name.trim(),
        repo_url: repoUrl.trim(),
        default_branch: defaultBranch.trim() || 'main',
        blueprint_yaml: blueprintYaml.trim() || undefined,
      });
      setSelectedId(created.id);
      setCreating(false);
      setName('');
      setRepoUrl('');
      setDefaultBranch('main');
      setBlueprintYaml('');
    } catch (err) {
      setFormError(err instanceof Error ? err.message : 'Falha ao criar projeto');
    } finally {
      setSaving(false);
    }
  };

  const handleBuildSnapshot = async () => {
    if (!selectedProject) return;
    setBuildingSnap(true);
    setSnapError(null);
    try {
      const req: BuildSnapshotRequest = {};
      if (targetNodeId) req.node_id = targetNodeId;
      await api.buildProjectSnapshot(selectedProject.id, req);
      await loadSnapshots(selectedProject.id, false);
    } catch (err) {
      setSnapError(err instanceof Error ? err.message : 'Falha ao disparar build do snapshot');
    } finally {
      setBuildingSnap(false);
    }
  };

  const handleDeleteSnapshot = async (snapId: string) => {
    if (!selectedProject) return;
    setDeletingSnapId(snapId);
    setSnapError(null);
    try {
      await api.deleteSnapshot(snapId);
      setSnapshots((prev) => prev.filter((s) => s.id !== snapId));
    } catch (err) {
      setSnapError(err instanceof Error ? err.message : 'Falha ao remover snapshot');
    } finally {
      setDeletingSnapId(null);
    }
  };

  const handleCopyYaml = () => {
    if (!selectedProject?.blueprint_yaml) return;
    void navigator.clipboard.writeText(selectedProject.blueprint_yaml);
    setCopiedYaml(true);
    window.setTimeout(() => setCopiedYaml(false), 1800);
  };

  const handleSaveBlueprint = async () => {
    if (!selectedProject) return;
    setSavingBlueprint(true);
    setBlueprintError(null);
    try {
      await onUpdateProject(selectedProject.id, { blueprint_yaml: blueprintDraft });
      setEditingBlueprint(false);
    } catch (err) {
      setBlueprintError(err instanceof Error ? err.message : 'Falha ao salvar blueprint');
    } finally {
      setSavingBlueprint(false);
    }
  };

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-zinc-950">
      {/* Header */}
      <header className="flex flex-wrap items-center justify-between gap-3 border-b border-zinc-800/80 bg-[#0b0c0f] px-5 py-3.5">
        <div className="flex items-center gap-3">
          <div className="flex h-9 w-9 items-center justify-center rounded-lg border border-zinc-800 bg-zinc-900 text-emerald-400">
            <Layers className="h-4.5 w-4.5" />
          </div>
          <div>
            <h2 className="text-sm font-semibold text-zinc-100">Projetos & Golden Snapshots</h2>
            <p className="text-xs text-zinc-400">
              Blueprints <code className="font-mono text-zinc-300">litchi.yaml</code> e snapshots CoW aquecidos por node
            </p>
          </div>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => void onRefreshProjects()}
            className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-800 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100"
          >
            <RefreshCw className="h-3.5 w-3.5" />
            Atualizar
          </button>
          <button
            type="button"
            onClick={() => setCreating((v) => !v)}
            className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
          >
            {creating ? <X className="h-3.5 w-3.5" /> : <Plus className="h-3.5 w-3.5 stroke-[2.5]" />}
            {creating ? 'Cancelar' : 'Novo Projeto'}
          </button>
        </div>
      </header>

      <div className="flex flex-1 min-h-0 flex-col overflow-y-auto p-5 space-y-5">
        {/* Inline Project Creator */}
        {creating && (
          <form
            onSubmit={handleCreateSubmit}
            className="rounded-xl border border-emerald-500/35 bg-[#0d0f14] p-4 space-y-3.5"
          >
            <div className="flex items-center justify-between">
              <h3 className="text-xs font-semibold text-emerald-300">Cadastrar Novo Projeto</h3>
              <button
                type="button"
                onClick={() => setBlueprintYaml(DEFAULT_BLUEPRINT)}
                className="inline-flex items-center gap-1 rounded px-2 py-0.5 text-[11px] font-medium text-emerald-400 hover:bg-emerald-500/10"
              >
                <Sparkles className="h-3 w-3" />
                Preencher litchi.yaml exemplo
              </button>
            </div>

            {formError && (
              <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
                {formError}
              </div>
            )}

            <div className="grid grid-cols-1 gap-3 md:grid-cols-3">
              <div>
                <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                  Nome do Projeto *
                </label>
                <input
                  type="text"
                  required
                  value={name}
                  onChange={(e) => setName(e.target.value)}
                  placeholder="ex: example-backend"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                />
              </div>
              <div>
                <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                  Repositório Git *
                </label>
                <input
                  type="text"
                  required
                  value={repoUrl}
                  onChange={(e) => setRepoUrl(e.target.value)}
                  placeholder="https://github.com/org/repo.git"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                />
              </div>
              <div>
                <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                  Branch Padrão
                </label>
                <input
                  type="text"
                  value={defaultBranch}
                  onChange={(e) => setDefaultBranch(e.target.value)}
                  placeholder="main"
                  className="w-full rounded-lg border border-zinc-800 bg-zinc-950 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                />
              </div>
            </div>

            <div>
              <label className="mb-1 block text-[11px] font-medium text-zinc-400">
                Blueprint <code className="font-mono text-emerald-400">litchi.yaml</code> (opcional)
              </label>
              <textarea
                rows={7}
                value={blueprintYaml}
                onChange={(e) => setBlueprintYaml(e.target.value)}
                spellCheck={false}
                placeholder="# Opcional — override de litchi.yaml usado em Golden Snapshots e novas sessões..."
                className="w-full rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-[11px] leading-relaxed text-zinc-200 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
              />
            </div>

            <div className="flex justify-end gap-2">
              <button
                type="button"
                onClick={() => setCreating(false)}
                className="rounded-lg border border-zinc-800 px-3 py-1.5 text-xs font-medium text-zinc-300 hover:bg-zinc-900"
              >
                Cancelar
              </button>
              <button
                type="submit"
                disabled={saving}
                className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
              >
                {saving && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
                Salvar Projeto
              </button>
            </div>
          </form>
        )}

        {/* Projects Layout */}
        {projects.length === 0 ? (
          <div className="flex flex-col items-center justify-center rounded-xl border border-dashed border-zinc-800 bg-[#0c0d10] px-6 py-16 text-center">
            <FolderGit2 className="h-10 w-10 text-zinc-600" />
            <h3 className="mt-3 text-sm font-semibold text-zinc-200">Nenhum projeto cadastrado</h3>
            <p className="mt-1 max-w-md text-xs text-zinc-400">
              Cadastre seus repositórios com <code className="font-mono text-emerald-400">litchi.yaml</code> para construir Golden Snapshots CoW e lançar sessões em segundos.
            </p>
            <button
              type="button"
              onClick={() => setCreating(true)}
              className="mt-4 inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 hover:bg-emerald-400"
            >
              <Plus className="h-3.5 w-3.5 stroke-[2.5]" />
              Criar Primeiro Projeto
            </button>
          </div>
        ) : (
          <div className="grid grid-cols-1 gap-5 lg:grid-cols-12">
            {/* Project Selector Column */}
            <div className="space-y-2 lg:col-span-4">
              <div className="text-[11px] font-semibold uppercase tracking-wider text-zinc-500">
                Repositórios ({projects.length})
              </div>
              {projects.map((proj) => {
                const active = proj.id === selectedProject?.id;
                return (
                  <button
                    key={proj.id}
                    type="button"
                    onClick={() => setSelectedId(proj.id)}
                    className={`w-full rounded-xl border p-3.5 text-left transition ${
                      active
                        ? 'border-emerald-500/50 bg-emerald-500/[0.06]'
                        : 'border-zinc-800/80 bg-[#0d0e12] hover:border-zinc-700'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="flex items-center gap-2 text-xs font-semibold text-zinc-100">
                        <FolderGit2
                          className={`h-3.5 w-3.5 ${active ? 'text-emerald-400' : 'text-zinc-500'}`}
                        />
                        {proj.name}
                      </span>
                      <span className="inline-flex items-center gap-1 rounded bg-zinc-900 px-1.5 py-0.5 font-mono text-[10px] text-zinc-400">
                        <GitBranch className="h-2.5 w-2.5" />
                        {proj.default_branch || 'main'}
                      </span>
                    </div>
                    <div className="mt-1.5 truncate font-mono text-[10.5px] text-zinc-500">
                      {proj.repo_url}
                    </div>
                  </button>
                );
              })}
            </div>

            {/* Project Detail + Golden Snapshots Column */}
            {selectedProject && (
              <div className="space-y-5 lg:col-span-8">
                {/* Summary Header Card */}
                <div className="rounded-xl border border-zinc-800 bg-[#0d0e12] p-4">
                  <div className="flex flex-wrap items-start justify-between gap-3">
                    <div className="min-w-0">
                      <h3 className="text-sm font-semibold text-zinc-100">{selectedProject.name}</h3>
                      <div className="mt-1 flex flex-wrap items-center gap-2 font-mono text-[11px] text-zinc-400">
                        <span className="truncate">{selectedProject.repo_url}</span>
                        <span>•</span>
                        <span className="inline-flex items-center gap-1 text-emerald-400">
                          <GitBranch className="h-3 w-3" />
                          {selectedProject.default_branch || 'main'}
                        </span>
                      </div>
                    </div>
                    <button
                      type="button"
                      onClick={() => onLaunchSessionForProject(selectedProject)}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3 py-1.5 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
                    >
                      <Rocket className="h-3.5 w-3.5" />
                      Nova Sessão
                    </button>
                  </div>

                  {/* Blueprint YAML Viewer / Editor */}
                  <div className="mt-4">
                    <div className="mb-1.5 flex items-center justify-between gap-2">
                      <span className="flex items-center gap-1.5 text-[11px] font-medium text-zinc-400">
                        <FileCode2 className="h-3.5 w-3.5 text-emerald-400" />
                        Blueprint <code className="font-mono text-zinc-200">litchi.yaml</code>
                      </span>
                      <div className="flex items-center gap-1.5">
                        {editingBlueprint ? (
                          <>
                            <button
                              type="button"
                              onClick={() => setBlueprintDraft(DEFAULT_BLUEPRINT)}
                              className="inline-flex items-center gap-1 rounded px-2 py-0.5 text-[11px] text-emerald-400 hover:bg-emerald-500/10"
                            >
                              <Sparkles className="h-3 w-3" />
                              Exemplo
                            </button>
                            <button
                              type="button"
                              onClick={() => {
                                setBlueprintDraft(selectedProject.blueprint_yaml || '');
                                setBlueprintError(null);
                                setEditingBlueprint(false);
                              }}
                              disabled={savingBlueprint}
                              className="rounded px-2 py-0.5 text-[11px] text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200"
                            >
                              Cancelar
                            </button>
                            <button
                              type="button"
                              onClick={() => void handleSaveBlueprint()}
                              disabled={savingBlueprint}
                              className="inline-flex items-center gap-1 rounded bg-emerald-500 px-2.5 py-0.5 text-[11px] font-semibold text-zinc-950 hover:bg-emerald-400 disabled:opacity-50"
                            >
                              {savingBlueprint ? (
                                <Loader2 className="h-3 w-3 animate-spin" />
                              ) : (
                                <Save className="h-3 w-3" />
                              )}
                              Salvar
                            </button>
                          </>
                        ) : (
                          <>
                            {selectedProject.blueprint_yaml && (
                              <button
                                type="button"
                                onClick={handleCopyYaml}
                                className="inline-flex items-center gap-1 rounded px-2 py-0.5 text-[11px] text-zinc-400 hover:bg-zinc-900 hover:text-zinc-200"
                              >
                                {copiedYaml ? (
                                  <>
                                    <Check className="h-3 w-3 text-emerald-400" />
                                    Copiado
                                  </>
                                ) : (
                                  <>
                                    <Copy className="h-3 w-3" />
                                    Copiar
                                  </>
                                )}
                              </button>
                            )}
                            <button
                              type="button"
                              onClick={() => {
                                setBlueprintDraft(selectedProject.blueprint_yaml || '');
                                setBlueprintError(null);
                                setEditingBlueprint(true);
                              }}
                              className="inline-flex items-center gap-1 rounded border border-zinc-800 bg-zinc-900 px-2 py-0.5 text-[11px] text-zinc-300 hover:border-zinc-700 hover:text-zinc-100"
                            >
                              <Pencil className="h-3 w-3" />
                              Editar YAML
                            </button>
                          </>
                        )}
                      </div>
                    </div>

                    {blueprintError && (
                      <div className="mb-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-1.5 text-xs text-rose-200">
                        {blueprintError}
                      </div>
                    )}

                    {editingBlueprint ? (
                      <textarea
                        rows={10}
                        value={blueprintDraft}
                        onChange={(e) => setBlueprintDraft(e.target.value)}
                        spellCheck={false}
                        placeholder="# Cole ou edite o blueprint litchi.yaml deste projeto..."
                        className="w-full rounded-lg border border-emerald-500/40 bg-zinc-950 p-3 font-mono text-[11px] leading-relaxed text-zinc-200 placeholder:text-zinc-600 focus:border-emerald-400 focus:outline-none"
                      />
                    ) : selectedProject.blueprint_yaml?.trim() ? (
                      <pre className="max-h-52 overflow-auto rounded-lg border border-zinc-800 bg-zinc-950 p-3 font-mono text-[11px] leading-relaxed text-zinc-300">
                        {selectedProject.blueprint_yaml}
                      </pre>
                    ) : (
                      <div className="rounded-lg border border-dashed border-zinc-800 bg-zinc-950/60 px-3.5 py-3 text-xs text-zinc-500">
                        Sem override cadastrado — usará o <code className="font-mono">litchi.yaml</code> do repositório ou defaults (VM 2 vCPU / 4 GiB / 25 GiB).
                      </div>
                    )}
                  </div>
                </div>

                {/* Golden Snapshots Section */}
                <div className="rounded-xl border border-zinc-800 bg-[#0d0e12] p-4">
                  <div className="flex flex-wrap items-center justify-between gap-3">
                    <div>
                      <h4 className="flex items-center gap-1.5 text-xs font-semibold uppercase tracking-wider text-zinc-300">
                        <HardDrive className="h-3.5 w-3.5 text-emerald-400" />
                        Golden Snapshots (CoW)
                      </h4>
                      <p className="mt-0.5 text-[11px] text-zinc-500">
                        Construídos sem segredos de runtime; novas sessões clonam via CoW em ~1–3s.
                      </p>
                    </div>

                    <div className="flex flex-wrap items-center gap-2">
                      <select
                        value={targetNodeId}
                        onChange={(e) => setTargetNodeId(e.target.value)}
                        className="rounded-lg border border-zinc-800 bg-zinc-950 px-2.5 py-1.5 text-xs text-zinc-200 focus:border-emerald-500/60 focus:outline-none"
                      >
                        <option value="">Node automático ({onlineNodes.length} online)</option>
                        {onlineNodes.map((n) => (
                          <option key={n.id} value={n.id}>
                            {n.name}
                          </option>
                        ))}
                      </select>
                      <button
                        type="button"
                        onClick={() => void handleBuildSnapshot()}
                        disabled={buildingSnap || onlineNodes.length === 0}
                        className="inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/40 bg-emerald-500/15 px-3 py-1.5 text-xs font-semibold text-emerald-300 transition hover:bg-emerald-500/25 disabled:cursor-not-allowed disabled:opacity-50"
                      >
                        {buildingSnap ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                        ) : (
                          <RefreshCw className="h-3.5 w-3.5" />
                        )}
                        Rebuild Snapshot
                      </button>
                    </div>
                  </div>

                  {snapError && (
                    <div className="mt-3 rounded-lg border border-rose-500/40 bg-rose-500/10 px-3 py-2 text-xs text-rose-200">
                      {snapError}
                    </div>
                  )}

                  <div className="mt-4 space-y-2.5">
                    {loadingSnaps && snapshots.length === 0 ? (
                      <div className="flex items-center justify-center gap-2 py-6 text-xs text-zinc-400">
                        <Loader2 className="h-4 w-4 animate-spin text-emerald-400" />
                        Carregando snapshots…
                      </div>
                    ) : snapshots.length === 0 ? (
                      <div className="rounded-lg border border-dashed border-zinc-800 bg-zinc-950/60 px-4 py-6 text-center text-xs text-zinc-500">
                        Nenhum Golden Snapshot construído para este projeto ainda. Clique em{' '}
                        <strong className="text-zinc-300">Rebuild Snapshot</strong> para pré-aquecer um node.
                      </div>
                    ) : (
                      snapshots.map((snap) => {
                        const node = nodeMap.get(snap.node_id);
                        const isReady = snap.status === 'ready';
                        const isBuilding = snap.status === 'building';
                        const isFailed = snap.status === 'failed';

                        return (
                          <div
                            key={snap.id}
                            className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-zinc-800/90 bg-zinc-950/80 px-3.5 py-3"
                          >
                            <div className="min-w-0 space-y-1">
                              <div className="flex flex-wrap items-center gap-2">
                                <span
                                  className={`inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[10px] font-medium ${
                                    isReady
                                      ? 'border-emerald-500/35 bg-emerald-500/12 text-emerald-300'
                                      : isBuilding
                                        ? 'border-sky-500/35 bg-sky-500/12 text-sky-300'
                                        : isFailed
                                          ? 'border-rose-500/35 bg-rose-500/12 text-rose-300'
                                          : 'border-zinc-700 bg-zinc-900 text-zinc-400'
                                  }`}
                                >
                                  {isReady && <CheckCircle2 className="h-3 w-3" />}
                                  {isBuilding && <Loader2 className="h-3 w-3 animate-spin" />}
                                  {isFailed && <XCircle className="h-3 w-3" />}
                                  {snap.status}
                                </span>

                                <span className="inline-flex items-center gap-1 font-mono text-xs font-medium text-zinc-200">
                                  <Server className="h-3 w-3 text-zinc-500" />
                                  {node?.name || snap.node_id}
                                </span>

                                {snap.incus_snapshot_name && (
                                  <span className="truncate rounded bg-zinc-900 px-1.5 py-0.5 font-mono text-[10.5px] text-emerald-300/90">
                                    {snap.incus_snapshot_name}
                                  </span>
                                )}
                              </div>

                              <div className="flex flex-wrap items-center gap-3 font-mono text-[10.5px] text-zinc-500 tabular-nums">
                                {snap.base_commit_sha && (
                                  <span>commit {snap.base_commit_sha.slice(0, 7)}</span>
                                )}
                                {snap.size_bytes > 0 && <span>{formatBytes(snap.size_bytes)}</span>}
                                <span>
                                  {snap.built_at
                                    ? `pronto ${formatRelativeTime(snap.built_at, nowMs)}`
                                    : `criado ${formatRelativeTime(snap.created_at, nowMs)}`}
                                </span>
                              </div>

                              {snap.error_message && (
                                <p className="text-[11px] text-rose-300">{snap.error_message}</p>
                              )}
                            </div>

                            <button
                              type="button"
                              onClick={() => void handleDeleteSnapshot(snap.id)}
                              disabled={deletingSnapId === snap.id}
                              className="inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 text-[11px] font-medium text-zinc-400 transition hover:border-rose-500/40 hover:text-rose-300 disabled:opacity-50"
                            >
                              {deletingSnapId === snap.id ? (
                                <Loader2 className="h-3 w-3 animate-spin" />
                              ) : (
                                <Trash2 className="h-3 w-3" />
                              )}
                              Remover
                            </button>
                          </div>
                        );
                      })
                    )}
                  </div>
                </div>
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
