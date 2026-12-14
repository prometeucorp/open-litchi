import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  Box,
  Check,
  FileCode2,
  FolderGit2,
  GitBranch,
  Layers,
  Lock,
  Plus,
  RefreshCw,
  SlidersHorizontal,
  Sparkles,
  Trash2,
} from 'lucide-react';
import { formatRelativeTime } from '../../shared/lib/format';
import type { ProjectBlueprintExtension } from '../../shared/types/slots';
import {
  Badge,
  Button,
  CopyButton,
  Dialog,
  Disclosure,
  EmptyState,
  Field,
  Input,
  Tabs,
  Textarea,
  type TabItem,
} from '../../shared/components/ui';
import { hubApi } from '../api';
import { environmentDisplayName, projectReposList } from '../format';
import type {
  BuildSnapshotRequest,
  CreateProjectRequest,
  CreateSecretRequest,
  Environment,
  Node,
  Project,
  RuntimeType,
  SecretMeta,
  Snapshot,
  UpdateProjectRequest,
} from '../types';
import { EnvironmentStateBadge } from '../environments/EnvironmentStateBadge';
import { VaultSecretsTab } from '../settings/VaultSecretsTab';
import {
  applyHubBlueprintConfigToYaml,
  DEFAULT_HUB_BLUEPRINT_CONFIG,
  DEFAULT_V2_BLUEPRINT_YAML,
  parseHubBlueprintConfig,
  type BlueprintServiceDraft,
  type HubBlueprintConfig,
} from './BlueprintYamlSync';
import { GoldenSnapshotsTab } from './GoldenSnapshotsTab';
import { MultiRepoEditor } from './MultiRepoEditor';

export type ProjectDetailTab = 'blueprint' | 'yaml' | 'snapshots' | 'secrets' | 'environments';

export interface ProjectsViewProps {
  projects: Project[];
  nodes: Node[];
  environments: Environment[];
  secrets: SecretMeta[];
  selectedProjectId: string | null;
  initialTab?: string;
  nowMs: number;
  blueprintExtension?: ProjectBlueprintExtension;
  onSelectProject: (projectId: string | null, tab?: ProjectDetailTab) => void;
  onCreateProject: (req: CreateProjectRequest) => Promise<Project>;
  onUpdateProject: (id: string, req: UpdateProjectRequest) => Promise<Project>;
  onCreateSecret: (req: CreateSecretRequest) => Promise<void>;
  onDeleteSecret: (id: string) => Promise<void>;
  onLaunchEnvironmentForProject: (project: Project) => void;
  onSelectEnvironment: (envId: string) => void;
  onRefreshProjects: () => Promise<void>;
}

export function ProjectsView({
  projects,
  nodes,
  environments,
  secrets,
  selectedProjectId,
  initialTab,
  nowMs,
  blueprintExtension,
  onSelectProject,
  onCreateProject,
  onUpdateProject,
  onCreateSecret,
  onDeleteSecret,
  onLaunchEnvironmentForProject,
  onSelectEnvironment,
  onRefreshProjects,
}: ProjectsViewProps) {
  const createFormId = useId();

  const resolvedProjectId = useMemo(() => {
    if (selectedProjectId && projects.some((p) => p.id === selectedProjectId)) {
      return selectedProjectId;
    }
    return projects[0]?.id ?? null;
  }, [projects, selectedProjectId]);

  const activeTab: ProjectDetailTab =
    initialTab === 'yaml' ||
    initialTab === 'snapshots' ||
    initialTab === 'secrets' ||
    initialTab === 'environments'
      ? initialTab
      : 'blueprint';

  const [refreshing, setRefreshing] = useState(false);

  // Create project modal state
  const [createOpen, setCreateOpen] = useState(false);
  const [newName, setNewName] = useState('');
  const [newRepoUrl, setNewRepoUrl] = useState('');
  const [newBranch, setNewBranch] = useState('main');
  const [newBlueprintYaml, setNewBlueprintYaml] = useState('');
  const [creating, setCreating] = useState(false);
  const [createError, setCreateError] = useState<string | null>(null);

  // Polling-safe draft state keyed on resolvedProjectId
  const [yamlDraft, setYamlDraft] = useState('');
  const [visualConfig, setVisualConfig] = useState<HubBlueprintConfig>(DEFAULT_HUB_BLUEPRINT_CONFIG);
  const [isDirty, setIsDirty] = useState(false);
  const [savingConfig, setSavingConfig] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [savedNotice, setSavedNotice] = useState(false);

  const loadedProjectIdRef = useRef<string | null>(null);
  const serverYamlRef = useRef<string>('');
  const isDirtyRef = useRef(false);
  isDirtyRef.current = isDirty;

  // Golden Snapshots state
  const [snapshots, setSnapshots] = useState<Snapshot[]>([]);
  const [loadingSnaps, setLoadingSnaps] = useState(false);
  const [snapError, setSnapError] = useState<string | null>(null);

  const selectedProject = useMemo(
    () => projects.find((p) => p.id === resolvedProjectId) ?? null,
    [projects, resolvedProjectId],
  );

  const selectedIdRef = useRef<string | null>(resolvedProjectId);
  selectedIdRef.current = resolvedProjectId;

  const loadSnapshots = useCallback(async (projectId: string, silent = false) => {
    if (!silent) setLoadingSnaps(true);
    setSnapError(null);
    try {
      const list = await hubApi.listProjectSnapshots(projectId);
      if (selectedIdRef.current !== projectId) return;
      setSnapshots(Array.isArray(list) ? list : []);
    } catch (err) {
      if (selectedIdRef.current !== projectId) return;
      if (!silent) {
        setSnapError(err instanceof Error ? err.message : 'Failed to load Golden Snapshots.');
      }
    } finally {
      if (!silent && selectedIdRef.current === projectId) {
        setLoadingSnaps(false);
      }
    }
  }, []);

  useEffect(() => {
    if (!resolvedProjectId) {
      loadedProjectIdRef.current = null;
      serverYamlRef.current = '';
      setYamlDraft('');
      setVisualConfig(DEFAULT_HUB_BLUEPRINT_CONFIG);
      setIsDirty(false);
      setSaveError(null);
      setSavedNotice(false);
      setSnapshots([]);
      return;
    }

    if (loadedProjectIdRef.current !== resolvedProjectId) {
      const proj = projects.find((p) => p.id === resolvedProjectId);
      const yaml = proj?.blueprint_yaml ?? '';
      const fallbackRepos = projectReposList(proj);
      loadedProjectIdRef.current = resolvedProjectId;
      serverYamlRef.current = yaml;
      setYamlDraft(yaml);
      setVisualConfig(parseHubBlueprintConfig(yaml, fallbackRepos));
      setIsDirty(false);
      setSaveError(null);
      setSavedNotice(false);
      void loadSnapshots(resolvedProjectId, false);
    }
  }, [resolvedProjectId, projects, loadSnapshots]);

  useEffect(() => {
    if (!selectedProject || loadedProjectIdRef.current !== selectedProject.id) return;
    const latestYaml = selectedProject.blueprint_yaml ?? '';
    if (!isDirtyRef.current && latestYaml !== serverYamlRef.current) {
      serverYamlRef.current = latestYaml;
      setYamlDraft(latestYaml);
      setVisualConfig(parseHubBlueprintConfig(latestYaml, projectReposList(selectedProject)));
    }
  }, [selectedProject]);

  const hasBuilding = snapshots.some((s) => s.status === 'building');
  useEffect(() => {
    if (!resolvedProjectId || !hasBuilding) return;
    const t = window.setInterval(() => {
      void loadSnapshots(resolvedProjectId, true);
    }, 3000);
    return () => window.clearInterval(t);
  }, [resolvedProjectId, hasBuilding, loadSnapshots]);

  const projectEnvironments = useMemo(
    () =>
      resolvedProjectId
        ? environments.filter((e) => e.project_id === resolvedProjectId && e.state !== 'destroyed')
        : [],
    [environments, resolvedProjectId],
  );

  const projectSecretsCount = useMemo(
    () =>
      resolvedProjectId
        ? secrets.filter((s) => s.scope === 'project' && s.project_id === resolvedProjectId).length
        : 0,
    [secrets, resolvedProjectId],
  );

  const handleRefresh = async () => {
    setRefreshing(true);
    try {
      await onRefreshProjects();
      if (resolvedProjectId) await loadSnapshots(resolvedProjectId, true);
    } finally {
      setRefreshing(false);
    }
  };

  const updateVisualConfig = (updater: (prev: HubBlueprintConfig) => HubBlueprintConfig) => {
    setVisualConfig((prev) => {
      const next = updater(prev);
      setYamlDraft((cur) => applyHubBlueprintConfigToYaml(cur, next));
      return next;
    });
    setIsDirty(true);
    setSavedNotice(false);
    setSaveError(null);
  };

  const handleRawYamlChange = (nextYaml: string) => {
    setYamlDraft(nextYaml);
    setVisualConfig(parseHubBlueprintConfig(nextYaml, projectReposList(selectedProject)));
    setIsDirty(true);
    setSavedNotice(false);
    setSaveError(null);
  };

  const handleResetDraft = () => {
    const serverYaml = serverYamlRef.current;
    setYamlDraft(serverYaml);
    setVisualConfig(parseHubBlueprintConfig(serverYaml, projectReposList(selectedProject)));
    setIsDirty(false);
    setSaveError(null);
    setSavedNotice(false);
  };

  const handleSaveConfig = async (e?: FormEvent) => {
    if (e) e.preventDefault();
    if (!selectedProject) return;
    setSavingConfig(true);
    setSaveError(null);
    setSavedNotice(false);
    try {
      const cleanRepos = visualConfig.repos.filter((r) => r.name.trim() && r.url.trim());
      const primary = cleanRepos.find((r) => r.primary) || cleanRepos[0];
      const updated = await onUpdateProject(selectedProject.id, {
        blueprint_yaml: yamlDraft,
        repos: cleanRepos,
        repo_url: primary?.url,
        default_branch: primary?.default_branch,
        default_idle_timeout_sec: Math.max(300, Math.round(visualConfig.idleTimeoutMinutes * 60)),
      });
      const persistedYaml = updated.blueprint_yaml ?? yamlDraft;
      serverYamlRef.current = persistedYaml;
      setYamlDraft(persistedYaml);
      setVisualConfig(parseHubBlueprintConfig(persistedYaml, projectReposList(updated)));
      setIsDirty(false);
      setSavedNotice(true);
      window.setTimeout(() => setSavedNotice(false), 2200);
    } catch (err) {
      setSaveError(err instanceof Error ? err.message : 'Failed to save configuration.');
    } finally {
      setSavingConfig(false);
    }
  };

  const handleCreateSubmit = async (e: FormEvent) => {
    e.preventDefault();
    if (!newName.trim() || !newRepoUrl.trim()) {
      setCreateError('Enter both a project name and primary Git repository URL.');
      return;
    }
    setCreating(true);
    setCreateError(null);
    try {
      const slugName =
        newName
          .trim()
          .toLowerCase()
          .replace(/[^a-z0-9._-]+/g, '-')
          .replace(/^-+|-+$/g, '') || 'app';
      const created = await onCreateProject({
        name: newName.trim(),
        repo_url: newRepoUrl.trim(),
        default_branch: newBranch.trim() || 'main',
        repos: [
          {
            name: slugName,
            url: newRepoUrl.trim(),
            default_branch: newBranch.trim() || 'main',
            primary: true,
          },
        ],
        blueprint_yaml: newBlueprintYaml.trim() || undefined,
      });
      onSelectProject(created.id, 'blueprint');
      setCreateOpen(false);
      setNewName('');
      setNewRepoUrl('');
      setNewBranch('main');
      setNewBlueprintYaml('');
    } catch (err) {
      setCreateError(err instanceof Error ? err.message : 'Failed to create project.');
    } finally {
      setCreating(false);
    }
  };

  const handleBuildSnapshot = async (req: BuildSnapshotRequest) => {
    if (!selectedProject) return;
    await hubApi.buildProjectSnapshot(selectedProject.id, req);
    await loadSnapshots(selectedProject.id, false);
  };

  const handleDeleteSnapshot = async (snapId: string) => {
    await hubApi.deleteSnapshot(snapId);
    setSnapshots((prev) => prev.filter((s) => s.id !== snapId));
  };

  const addService = () => {
    updateVisualConfig((prev) => ({
      ...prev,
      services: [
        ...prev.services,
        {
          name: prev.services.length === 0 ? 'web' : `svc-${prev.services.length + 1}`,
          workdir: prev.repos[0]?.name || '',
          command: '',
          port: '3000',
          preview: true,
          readyUrl: '',
          readyTimeout: '90s',
          preserveHost: false,
        },
      ],
    }));
  };

  const updateService = (idx: number, patch: Partial<BlueprintServiceDraft>) => {
    updateVisualConfig((prev) => ({
      ...prev,
      services: prev.services.map((s, i) => (i === idx ? { ...s, ...patch } : s)),
    }));
  };

  const removeService = (idx: number) => {
    updateVisualConfig((prev) => ({
      ...prev,
      services: prev.services.filter((_, i) => i !== idx),
    }));
  };

  const readySnapCount = snapshots.filter((s) => s.status === 'ready' && !s.stale).length;

  const detailTabs: TabItem<ProjectDetailTab>[] = [
    { id: 'blueprint', label: 'Blueprint', icon: <SlidersHorizontal className="h-3.5 w-3.5" /> },
    { id: 'yaml', label: 'litchi.yaml', icon: <FileCode2 className="h-3.5 w-3.5" /> },
    {
      id: 'snapshots',
      label: 'Golden Snapshots',
      icon: <Layers className="h-3.5 w-3.5" />,
      count: readySnapCount > 0 ? readySnapCount : snapshots.length > 0 ? snapshots.length : undefined,
    },
    {
      id: 'secrets',
      label: 'Secrets',
      icon: <Lock className="h-3.5 w-3.5" />,
      count: projectSecretsCount > 0 ? projectSecretsCount : undefined,
    },
    {
      id: 'environments',
      label: 'Environments',
      icon: <Box className="h-3.5 w-3.5" />,
      count: projectEnvironments.length > 0 ? projectEnvironments.length : undefined,
    },
  ];

  const selectedRepos = projectReposList(selectedProject);

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas">
      {/* Header */}
      <header className="flex flex-wrap items-center justify-between gap-3 border-b border-line-subtle bg-canvas px-6 py-4">
        <div className="min-w-0">
          <h1 className="text-[17px] font-semibold tracking-tight text-ink">Projects</h1>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Multi-repo blueprints, Golden Snapshots, and project-scoped runtime secrets.
          </p>
        </div>

        <div className="flex items-center gap-2">
          <Button
            variant="ghost"
            size="sm"
            iconOnly
            onClick={() => void handleRefresh()}
            disabled={refreshing}
            aria-label="Refresh projects"
            title="Refresh"
            icon={<RefreshCw className={`h-4 w-4 ${refreshing ? 'animate-spin' : ''}`} />}
          />
          <Button
            variant="primary"
            size="sm"
            icon={<Plus className="h-3.5 w-3.5" />}
            onClick={() => {
              setCreateError(null);
              setCreateOpen(true);
            }}
          >
            New Project
          </Button>
        </div>
      </header>

      {projects.length === 0 ? (
        <div className="flex flex-1 items-center justify-center p-6">
          <EmptyState
            icon={<FolderGit2 className="h-5 w-5" />}
            title="No projects yet"
            description="Create a project to configure single- or multi-repo blueprints, Golden Snapshots, and Vault secrets."
            action={
              <Button
                variant="primary"
                size="md"
                icon={<Plus className="h-4 w-4" />}
                onClick={() => {
                  setCreateError(null);
                  setCreateOpen(true);
                }}
              >
                New Project
              </Button>
            }
          />
        </div>
      ) : (
        <div className="flex min-h-0 flex-1 flex-col lg:flex-row">
          {/* Master List */}
          <aside className="flex shrink-0 flex-col border-b border-line-subtle bg-rail/40 lg:w-[276px] lg:border-b-0 lg:border-r">
            <div className="flex items-center justify-between px-4 py-2.5 text-[11px] font-medium uppercase tracking-wider text-ink-muted">
              <span>Blueprints</span>
              <span className="font-mono tabular-nums">{projects.length}</span>
            </div>
            <div className="flex-1 space-y-0.5 overflow-y-auto px-2 pb-3">
              {projects.map((proj) => {
                const active = proj.id === selectedProject?.id;
                const repos = projectReposList(proj);
                const activeEnvCount =
                  proj.active_environment_count ??
                  environments.filter((e) => e.project_id === proj.id && e.state === 'running').length;

                return (
                  <button
                    key={proj.id}
                    type="button"
                    onClick={() => onSelectProject(proj.id, activeTab)}
                    className={`w-full rounded-lg px-3 py-2.5 text-left transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
                      active
                        ? 'bg-elevated text-ink'
                        : 'text-ink-secondary hover:bg-elevated/50 hover:text-ink'
                    }`}
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="flex min-w-0 items-center gap-2 text-[13px] font-medium text-ink">
                        <FolderGit2 className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                        <span className="truncate">{proj.name}</span>
                      </span>
                      <span className="shrink-0 font-mono text-[10.5px] text-ink-muted tabular-nums">
                        {repos.length > 1
                          ? `${repos.length} repos`
                          : repos[0]?.default_branch || proj.default_branch || 'main'}
                      </span>
                    </div>
                    <div className="mt-1 flex items-center justify-between gap-2 pl-5.5 font-mono text-[11px] text-ink-muted">
                      <span className="truncate">
                        {repos.length > 1
                          ? repos.map((r) => r.name).join(', ')
                          : proj.repo_url || repos[0]?.url || 'No repo'}
                      </span>
                      {activeEnvCount > 0 && (
                        <span className="shrink-0 text-status-success">{activeEnvCount} live</span>
                      )}
                    </div>
                  </button>
                );
              })}
            </div>
          </aside>

          {/* Detail Pane */}
          {selectedProject && (
            <section className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-canvas">
              <div className="border-b border-line-subtle px-6 pt-5 pb-0">
                <div className="flex flex-wrap items-center justify-between gap-3 pb-3">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2">
                      <h2 className="truncate text-[15px] font-semibold tracking-tight text-ink">
                        {selectedProject.name}
                      </h2>
                      {selectedRepos.length > 1 ? (
                        <Badge tone="neutral" size="sm" mono>
                          {selectedRepos.length} repositories
                        </Badge>
                      ) : (
                        <Badge tone="neutral" size="sm" mono>
                          <GitBranch className="h-3 w-3" />
                          {selectedRepos[0]?.default_branch || selectedProject.default_branch || 'main'}
                        </Badge>
                      )}
                      {readySnapCount > 0 && (
                        <Badge tone="success" size="sm" dot>
                          Golden Snapshot ready
                        </Badge>
                      )}
                    </div>
                    <p className="mt-1 truncate font-mono text-[12px] text-ink-muted">
                      {selectedRepos.length > 1
                        ? selectedRepos.map((r) => `/workspace/${r.path || r.name}`).join(' · ')
                        : selectedProject.repo_url || selectedRepos[0]?.url}
                    </p>
                  </div>

                  <Button
                    variant="primary"
                    size="sm"
                    onClick={() => onLaunchEnvironmentForProject(selectedProject)}
                    icon={<Plus className="h-3.5 w-3.5" />}
                  >
                    New Environment
                  </Button>
                </div>

                <Tabs
                  items={detailTabs}
                  value={activeTab}
                  onChange={(next) => onSelectProject(selectedProject.id, next)}
                  variant="underline"
                  size="sm"
                  ariaLabel="Project sections"
                  className="border-b-0 overflow-x-auto"
                />
              </div>

              <div className="flex-1 overflow-y-auto px-6 py-5">
                {saveError && (activeTab === 'blueprint' || activeTab === 'yaml') && (
                  <div className="mb-4 max-w-3xl rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
                    {saveError}
                  </div>
                )}

                {/* TAB 1: VISUAL MULTI-REPO BLUEPRINT */}
                {activeTab === 'blueprint' && (
                  <form onSubmit={(e) => void handleSaveConfig(e)} className="max-w-3xl space-y-6">
                    <MultiRepoEditor
                      repos={visualConfig.repos}
                      workspaceEntry={visualConfig.workspaceEntry}
                      onChangeRepos={(nextRepos) =>
                        updateVisualConfig((prev) => ({
                          ...prev,
                          version: nextRepos.length > 1 ? 2 : prev.version,
                          repos: nextRepos,
                        }))
                      }
                      onChangeWorkspaceEntry={(nextEntry) =>
                        updateVisualConfig((prev) => ({ ...prev, workspaceEntry: nextEntry }))
                      }
                    />

                    <div className="border-t border-line-subtle" />

                    {/* Runtime Defaults */}
                    <div className="space-y-3">
                      <h3 className="text-[13px] font-semibold text-ink">Runtime &amp; Hibernation</h3>
                      <div className="grid grid-cols-1 gap-3 sm:grid-cols-5">
                        <Field label="Runtime" className="sm:col-span-2">
                          <div className="grid h-9 grid-cols-3 gap-1 rounded-lg border border-line bg-rail p-0.5">
                            {(
                              [
                                { id: 'vm', label: 'VM' },
                                { id: 'container', label: 'Container' },
                                { id: 'microvm', label: 'MicroVM' },
                              ] as ReadonlyArray<{ id: RuntimeType; label: string }>
                            ).map((rt) => {
                              const active = visualConfig.runtimeType === rt.id;
                              return (
                                <button
                                  key={rt.id}
                                  type="button"
                                  onClick={() =>
                                    updateVisualConfig((prev) => ({ ...prev, runtimeType: rt.id }))
                                  }
                                  className={`rounded-md text-[11.5px] font-medium transition-colors cursor-pointer ${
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

                        <Field label="vCPU" htmlFor="proj-vcpu">
                          <Input
                            id="proj-vcpu"
                            type="number"
                            mono
                            min={1}
                            max={32}
                            value={visualConfig.vcpu}
                            onChange={(e) =>
                              updateVisualConfig((prev) => ({
                                ...prev,
                                vcpu: Number(e.target.value),
                              }))
                            }
                            className="tabular-nums"
                          />
                        </Field>

                        <Field label="RAM (GB)" htmlFor="proj-mem">
                          <Input
                            id="proj-mem"
                            type="number"
                            mono
                            min={0.5}
                            max={256}
                            step={0.5}
                            value={visualConfig.memoryGb}
                            onChange={(e) =>
                              updateVisualConfig((prev) => ({
                                ...prev,
                                memoryGb: Number(e.target.value),
                              }))
                            }
                            className="tabular-nums"
                          />
                        </Field>

                        <Field label="Disk (GB)" htmlFor="proj-disk">
                          <Input
                            id="proj-disk"
                            type="number"
                            mono
                            min={5}
                            max={2000}
                            step={5}
                            value={visualConfig.diskGb}
                            onChange={(e) =>
                              updateVisualConfig((prev) => ({
                                ...prev,
                                diskGb: Number(e.target.value),
                              }))
                            }
                            className="tabular-nums"
                          />
                        </Field>
                      </div>

                      <Field
                        label="Default idle auto-hibernate (minutes)"
                        htmlFor="proj-idle"
                        className="max-w-xs"
                      >
                        <Input
                          id="proj-idle"
                          type="number"
                          mono
                          min={5}
                          max={1440}
                          value={visualConfig.idleTimeoutMinutes}
                          onChange={(e) =>
                            updateVisualConfig((prev) => ({
                              ...prev,
                              idleTimeoutMinutes: Number(e.target.value),
                            }))
                          }
                          className="tabular-nums"
                        />
                      </Field>
                    </div>

                    <div className="border-t border-line-subtle" />

                    {/* Lifecycle Commands */}
                    <div className="space-y-4">
                      <Field
                        label="Build commands (Golden Snapshot — zero secrets)"
                        htmlFor="proj-build-cmds"
                        hint="One per line. Use `workdir :: command` for multi-repo subdirectories (e.g. `web :: pnpm install`)."
                      >
                        <Textarea
                          id="proj-build-cmds"
                          mono
                          rows={2}
                          value={visualConfig.buildCommands}
                          onChange={(e) =>
                            updateVisualConfig((prev) => ({
                              ...prev,
                              buildCommands: e.target.value,
                            }))
                          }
                          placeholder="api :: go mod download&#10;web :: pnpm install --frozen-lockfile"
                        />
                      </Field>

                      <div className="grid grid-cols-1 gap-4 sm:grid-cols-2">
                        <Field
                          label="Start commands (on boot with Vault ENVs)"
                          htmlFor="proj-start-cmds"
                        >
                          <Textarea
                            id="proj-start-cmds"
                            mono
                            rows={2}
                            value={visualConfig.startCommands}
                            onChange={(e) =>
                              updateVisualConfig((prev) => ({
                                ...prev,
                                startCommands: e.target.value,
                              }))
                            }
                            placeholder="api :: docker compose up -d"
                          />
                        </Field>

                        <Field
                          label="Resume commands (on wake from hibernation)"
                          htmlFor="proj-resume-cmds"
                        >
                          <Textarea
                            id="proj-resume-cmds"
                            mono
                            rows={2}
                            value={visualConfig.resumeCommands}
                            onChange={(e) =>
                              updateVisualConfig((prev) => ({
                                ...prev,
                                resumeCommands: e.target.value,
                              }))
                            }
                            placeholder="api :: docker compose up -d"
                          />
                        </Field>
                      </div>
                    </div>

                    <div className="border-t border-line-subtle" />

                    {/* Services & Review Apps */}
                    <div className="space-y-3">
                      <div className="flex items-center justify-between gap-2">
                        <div>
                          <h3 className="text-[13px] font-semibold text-ink">
                            Services &amp; Review Apps
                          </h3>
                          <p className="text-[12px] text-ink-secondary">
                            Managed dev servers automatically exposed as Review App previews.
                          </p>
                        </div>
                        <Button
                          variant="secondary"
                          size="xs"
                          icon={<Plus className="h-3.5 w-3.5" />}
                          onClick={addService}
                        >
                          Add service
                        </Button>
                      </div>

                      {visualConfig.services.length === 0 ? (
                        <div className="rounded-xl border border-dashed border-line bg-surface/50 px-4 py-4 text-center text-[12px] text-ink-muted">
                          No services configured yet.
                        </div>
                      ) : (
                        <div className="space-y-3">
                          {visualConfig.services.map((svc, idx) => (
                            <div
                              key={idx}
                              className="rounded-xl border border-line bg-surface p-3.5 space-y-3"
                            >
                              <div className="flex items-center justify-between gap-2">
                                <span className="font-mono text-[12px] font-medium text-ink">
                                  Service #{idx + 1}
                                </span>
                                <Button
                                  variant="ghost"
                                  size="xs"
                                  iconOnly
                                  onClick={() => removeService(idx)}
                                  aria-label={`Remove service ${svc.name}`}
                                  className="hover:text-status-danger"
                                  icon={<Trash2 className="h-3.5 w-3.5" />}
                                />
                              </div>

                              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-4">
                                <Field label="Name" htmlFor={`svc-name-${idx}`}>
                                  <Input
                                    id={`svc-name-${idx}`}
                                    mono
                                    value={svc.name}
                                    onChange={(e) => updateService(idx, { name: e.target.value })}
                                    placeholder="web"
                                  />
                                </Field>
                                <Field label="Workdir" htmlFor={`svc-workdir-${idx}`}>
                                  <Input
                                    id={`svc-workdir-${idx}`}
                                    mono
                                    value={svc.workdir}
                                    onChange={(e) => updateService(idx, { workdir: e.target.value })}
                                    placeholder="web"
                                  />
                                </Field>
                                <Field label="Port" htmlFor={`svc-port-${idx}`}>
                                  <Input
                                    id={`svc-port-${idx}`}
                                    type="number"
                                    mono
                                    min={1}
                                    max={65535}
                                    value={svc.port}
                                    onChange={(e) => updateService(idx, { port: e.target.value })}
                                    placeholder="3000"
                                  />
                                </Field>
                                <Field label="Ready timeout" htmlFor={`svc-timeout-${idx}`}>
                                  <Input
                                    id={`svc-timeout-${idx}`}
                                    mono
                                    value={svc.readyTimeout}
                                    onChange={(e) =>
                                      updateService(idx, { readyTimeout: e.target.value })
                                    }
                                    placeholder="90s"
                                  />
                                </Field>
                              </div>

                              <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                                <Field label="Command" htmlFor={`svc-cmd-${idx}`}>
                                  <Input
                                    id={`svc-cmd-${idx}`}
                                    mono
                                    value={svc.command}
                                    onChange={(e) => updateService(idx, { command: e.target.value })}
                                    placeholder="pnpm dev --hostname 127.0.0.1 --port 3000"
                                  />
                                </Field>
                                <Field label="Ready URL" htmlFor={`svc-ready-${idx}`}>
                                  <Input
                                    id={`svc-ready-${idx}`}
                                    mono
                                    value={svc.readyUrl}
                                    onChange={(e) => updateService(idx, { readyUrl: e.target.value })}
                                    placeholder="http://127.0.0.1:3000/healthz"
                                  />
                                </Field>
                              </div>

                              <div className="flex flex-wrap items-center gap-4 pt-0.5 text-[12px] text-ink-secondary">
                                <label className="inline-flex cursor-pointer items-center gap-2">
                                  <input
                                    type="checkbox"
                                    checked={svc.preview}
                                    onChange={(e) =>
                                      updateService(idx, { preview: e.target.checked })
                                    }
                                    className="h-3.5 w-3.5 accent-accent cursor-pointer"
                                  />
                                  <span>Expose as Review App preview</span>
                                </label>

                                <label
                                  className="inline-flex cursor-pointer items-center gap-2"
                                  title="Forward real preview Host header instead of 127.0.0.1 (for apps generating OAuth callback URLs)"
                                >
                                  <input
                                    type="checkbox"
                                    checked={svc.preserveHost}
                                    onChange={(e) =>
                                      updateService(idx, { preserveHost: e.target.checked })
                                    }
                                    className="h-3.5 w-3.5 accent-accent cursor-pointer"
                                  />
                                  <span>Preserve Host header</span>
                                </label>
                              </div>
                            </div>
                          ))}
                        </div>
                      )}
                    </div>

                    {/* Optional Layer 2 Extension Slot (NEVER imported by hub/) */}
                    {blueprintExtension && (
                      <>
                        <div className="border-t border-line-subtle" />
                        {blueprintExtension({
                          yaml: yamlDraft,
                          onChangeYaml: handleRawYamlChange,
                        })}
                      </>
                    )}

                    {/* Save Bar */}
                    <div className="flex items-center justify-between gap-3 border-t border-line-subtle pt-4">
                      <div className="text-[12px] text-ink-muted">
                        {savedNotice ? (
                          <span className="inline-flex items-center gap-1.5 text-status-success">
                            <Check className="h-3.5 w-3.5" />
                            Changes saved
                          </span>
                        ) : isDirty ? (
                          <span>Unsaved changes</span>
                        ) : (
                          <span>Synced with litchi.yaml</span>
                        )}
                      </div>

                      <div className="flex items-center gap-2">
                        {isDirty && (
                          <Button
                            variant="ghost"
                            size="sm"
                            onClick={handleResetDraft}
                            disabled={savingConfig}
                          >
                            Discard
                          </Button>
                        )}
                        <Button
                          variant="primary"
                          size="sm"
                          type="submit"
                          loading={savingConfig}
                          disabled={!isDirty}
                        >
                          Save changes
                        </Button>
                      </div>
                    </div>
                  </form>
                )}

                {/* TAB 2: RAW litchi.yaml */}
                {activeTab === 'yaml' && (
                  <div className="max-w-3xl space-y-3">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <p className="text-[12.5px] text-ink-secondary">
                        Edit the full <code className="font-mono text-ink">litchi.yaml</code> v2
                        blueprint directly. Changes stay synced with the Blueprint tab.
                      </p>
                      <div className="flex items-center gap-1.5">
                        {yamlDraft.trim() && (
                          <CopyButton value={yamlDraft} label="Copy" variant="ghost" size="xs" />
                        )}
                        <Button
                          variant="ghost"
                          size="xs"
                          icon={<Sparkles className="h-3.5 w-3.5" />}
                          onClick={() => handleRawYamlChange(DEFAULT_V2_BLUEPRINT_YAML)}
                        >
                          Insert v2 template
                        </Button>
                      </div>
                    </div>

                    <Textarea
                      rows={20}
                      mono
                      spellCheck={false}
                      value={yamlDraft}
                      onChange={(e) => handleRawYamlChange(e.target.value)}
                      placeholder="# Leave empty to read litchi.yaml from the primary repository..."
                      className="min-h-[360px] bg-rail/50 leading-relaxed"
                    />

                    <div className="flex items-center justify-between gap-3 pt-1">
                      <div className="text-[12px] text-ink-muted">
                        {savedNotice ? (
                          <span className="inline-flex items-center gap-1.5 text-status-success">
                            <Check className="h-3.5 w-3.5" />
                            Changes saved
                          </span>
                        ) : isDirty ? (
                          <span>Unsaved changes</span>
                        ) : (
                          <span>Up to date</span>
                        )}
                      </div>

                      <div className="flex items-center gap-2">
                        {isDirty && (
                          <Button
                            variant="ghost"
                            size="sm"
                            onClick={handleResetDraft}
                            disabled={savingConfig}
                          >
                            Discard
                          </Button>
                        )}
                        <Button
                          variant="primary"
                          size="sm"
                          loading={savingConfig}
                          disabled={!isDirty}
                          onClick={() => void handleSaveConfig()}
                        >
                          Save changes
                        </Button>
                      </div>
                    </div>
                  </div>
                )}

                {/* TAB 3: GOLDEN SNAPSHOTS */}
                {activeTab === 'snapshots' && (
                  <GoldenSnapshotsTab
                    project={selectedProject}
                    snapshots={snapshots}
                    nodes={nodes}
                    nowMs={nowMs}
                    loading={loadingSnaps}
                    error={snapError}
                    onBuildSnapshot={handleBuildSnapshot}
                    onDeleteSnapshot={handleDeleteSnapshot}
                  />
                )}

                {/* TAB 4: PROJECT SECRETS */}
                {activeTab === 'secrets' && (
                  <div className="max-w-3xl">
                    <VaultSecretsTab
                      secrets={secrets}
                      projects={projects}
                      lockedProjectId={selectedProject.id}
                      nowMs={nowMs}
                      onCreateSecret={onCreateSecret}
                      onDeleteSecret={onDeleteSecret}
                    />
                  </div>
                )}

                {/* TAB 5: PROJECT ENVIRONMENTS */}
                {activeTab === 'environments' && (
                  <div className="max-w-3xl space-y-3">
                    {projectEnvironments.length === 0 ? (
                      <div className="rounded-xl border border-dashed border-line bg-surface/50">
                        <EmptyState
                          compact
                          icon={<Box className="h-4.5 w-4.5" />}
                          title="No environments for this project"
                          description="Launch an isolated environment using this project's blueprint and Golden Snapshot."
                          action={
                            <Button
                              variant="primary"
                              size="sm"
                              icon={<Plus className="h-3.5 w-3.5" />}
                              onClick={() => onLaunchEnvironmentForProject(selectedProject)}
                            >
                              New Environment
                            </Button>
                          }
                        />
                      </div>
                    ) : (
                      <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
                        {projectEnvironments.map((env) => (
                          <button
                            key={env.id}
                            type="button"
                            onClick={() => onSelectEnvironment(env.id)}
                            className="flex w-full items-center justify-between gap-3 px-4 py-3 text-left transition-colors cursor-pointer hover:bg-elevated/45"
                          >
                            <div className="min-w-0">
                              <div className="flex items-center gap-2">
                                <span className="truncate text-[13.5px] font-medium text-ink">
                                  {environmentDisplayName(env)}
                                </span>
                                <EnvironmentStateBadge state={env.state} compact />
                              </div>
                              <div className="mt-0.5 truncate font-mono text-[11px] text-ink-muted">
                                {env.slug} · {formatRelativeTime(env.created_at, nowMs)}
                              </div>
                            </div>
                            <span className="text-[12px] font-medium text-ink-secondary">Open →</span>
                          </button>
                        ))}
                      </div>
                    )}
                  </div>
                )}
              </div>
            </section>
          )}
        </div>
      )}

      {/* New Project Dialog */}
      <Dialog
        open={createOpen}
        onClose={() => {
          if (!creating) setCreateOpen(false);
        }}
        closeOnBackdrop={!creating}
        size="md"
        title="New Project"
        description="Connect a primary Git repository (you can add additional repositories for multi-repo workspaces right after)."
        footer={
          <>
            <Button
              variant="secondary"
              size="md"
              onClick={() => setCreateOpen(false)}
              disabled={creating}
            >
              Cancel
            </Button>
            <Button
              variant="primary"
              size="md"
              type="submit"
              form={createFormId}
              loading={creating}
              disabled={!newName.trim() || !newRepoUrl.trim()}
            >
              Create project
            </Button>
          </>
        }
      >
        <form id={createFormId} onSubmit={handleCreateSubmit} className="space-y-4">
          {createError && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
              {createError}
            </div>
          )}

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div className="sm:col-span-2">
              <Field label="Project name" htmlFor="create-proj-name" required>
                <Input
                  id="create-proj-name"
                  type="text"
                  required
                  autoFocus
                  value={newName}
                  onChange={(e) => setNewName(e.target.value)}
                  placeholder="e.g. acme-platform"
                />
              </Field>
            </div>
            <Field label="Default branch" htmlFor="create-proj-branch">
              <Input
                id="create-proj-branch"
                type="text"
                mono
                value={newBranch}
                onChange={(e) => setNewBranch(e.target.value)}
                placeholder="main"
              />
            </Field>
          </div>

          <Field label="Primary Git repository URL" htmlFor="create-proj-repo" required>
            <Input
              id="create-proj-repo"
              type="text"
              required
              mono
              value={newRepoUrl}
              onChange={(e) => setNewRepoUrl(e.target.value)}
              placeholder="https://github.com/org/repo.git"
            />
          </Field>

          <Disclosure
            variant="inline"
            title="Initial litchi.yaml"
            summary={newBlueprintYaml.trim() ? 'Custom' : 'Optional'}
            contentClassName="space-y-2"
          >
            <div className="flex items-center justify-between gap-2">
              <span className="text-[11.5px] text-ink-muted">
                Configure multi-repo mounts, build commands, and services visually after creating.
              </span>
              <Button
                variant="ghost"
                size="xs"
                icon={<Sparkles className="h-3 w-3" />}
                onClick={() => setNewBlueprintYaml(DEFAULT_V2_BLUEPRINT_YAML)}
              >
                Insert v2 template
              </Button>
            </div>
            <Textarea
              rows={7}
              mono
              spellCheck={false}
              value={newBlueprintYaml}
              onChange={(e) => setNewBlueprintYaml(e.target.value)}
              placeholder="# Optional litchi.yaml v2 configuration..."
            />
          </Disclosure>
        </form>
      </Dialog>
    </div>
  );
}
