import { useCallback, useEffect, useId, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  Check,
  FileCode2,
  FolderGit2,
  GitBranch,
  Layers,
  Loader2,
  Plus,
  RefreshCw,
  Server,
  SlidersHorizontal,
  Sparkles,
  Trash2,
} from 'lucide-react';
import type {
  BuildSnapshotRequest,
  CLIAdapter,
  CreateProjectRequest,
  Node,
  Project,
  RuntimeType,
  Snapshot,
  UpdateProjectRequest,
} from '../types/api';
import { api } from '../lib/api';
import { formatBytes, formatRelativeTime } from '../lib/format';
import {
  Badge,
  Button,
  CopyButton,
  Dialog,
  Disclosure,
  EmptyState,
  Field,
  Input,
  Select,
  Tabs,
  Textarea,
  type TabItem,
} from './ui';

type ProjectDetailTab = 'config' | 'yaml' | 'environments';

const AGENT_OPTIONS: ReadonlyArray<{ id: CLIAdapter; label: string }> = [
  { id: 'claude-code', label: 'Claude Code' },
  { id: 'antigravity', label: 'Antigravity' },
  { id: 'codex', label: 'Codex' },
  { id: 'opencode', label: 'OpenCode' },
];

const DEFAULT_BLUEPRINT = `version: 1
runtime:
  type: vm
  vcpu: 2
  memory: 4GiB
  disk: 25GiB
  timeout: 60m
build:
  commands:
    - "npm ci"
services:
  - name: web
    command: "npm run dev -- --host 0.0.0.0 --port 3000"
    port: 3000
    preview: true
agent:
  default_cli: claude-code
  browser: true
`;

interface VisualProjectConfig {
  defaultCli: CLIAdapter;
  runtimeType: RuntimeType;
  vcpu: number;
  memoryGb: number;
  diskGb: number;
  buildCommands: string;
  devCommand: string;
  devPort: string;
  instructions: string;
}

const DEFAULT_VISUAL_CONFIG: VisualProjectConfig = {
  defaultCli: 'claude-code',
  runtimeType: 'vm',
  vcpu: 2,
  memoryGb: 4,
  diskGb: 25,
  buildCommands: '',
  devCommand: '',
  devPort: '',
  instructions: '',
};

/* -------------------------------------------------------------------------- */
/*  Bi-directional YAML <-> Visual Config helpers (preserving unknown fields) */
/* -------------------------------------------------------------------------- */

function unquoteYamlScalar(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';
  if (trimmed.startsWith('"') && trimmed.endsWith('"') && trimmed.length >= 2) {
    try {
      const parsed = JSON.parse(trimmed);
      if (typeof parsed === 'string') return parsed;
    } catch {
      return trimmed.slice(1, -1);
    }
  }
  if (trimmed.startsWith("'") && trimmed.endsWith("'") && trimmed.length >= 2) {
    return trimmed.slice(1, -1).replace(/''/g, "'");
  }
  // Strip trailing inline comment only for unquoted scalars
  const commentIdx = trimmed.indexOf(' #');
  const withoutComment = commentIdx >= 0 ? trimmed.slice(0, commentIdx) : trimmed;
  return withoutComment.trim();
}

function quoteYamlString(val: string): string {
  return JSON.stringify(val);
}

function formatYamlMemory(gb: number): string {
  const safe = Number.isFinite(gb) && gb >= 0.5 ? gb : 4;
  if (Number.isInteger(safe)) {
    return `${safe}GiB`;
  }
  return `${Math.max(512, Math.round(safe * 1024))}MiB`;
}

function parseYamlMemoryGb(raw: string): number | undefined {
  const m = raw.trim().match(/^(\d+(?:\.\d+)?)\s*(gib|gb|mib|mb)?$/i);
  if (!m) return undefined;
  const val = Number(m[1]);
  if (!Number.isFinite(val) || val <= 0) return undefined;
  const unit = (m[2] || 'mb').toLowerCase();
  const gb = unit === 'gib' || unit === 'gb' ? val : val / 1024;
  if (gb < 0.5) return undefined;
  return Math.round(gb * 10) / 10;
}

function parseYamlDiskGb(raw: string): number | undefined {
  const m = raw.trim().match(/^(\d+(?:\.\d+)?)\s*(tib|tb|gib|gb|mib|mb)?$/i);
  if (!m) return undefined;
  const val = Number(m[1]);
  if (!Number.isFinite(val) || val <= 0) return undefined;
  const unit = (m[2] || 'gb').toLowerCase();
  if (unit === 'tib' || unit === 'tb') return Math.max(5, Math.round(val * 1024));
  if (unit === 'mib' || unit === 'mb') return Math.max(5, Math.ceil(val / 1024));
  return Math.max(5, Math.round(val));
}

function normalizeCliAdapter(raw: string): CLIAdapter {
  const lower = raw.trim().toLowerCase();
  if (lower === 'agy' || lower === 'antigravity') return 'antigravity';
  if (lower === 'codex') return 'codex';
  if (lower === 'opencode') return 'opencode';
  return 'claude-code';
}

interface TopLevelBlock {
  key: string | null;
  lines: string[];
}

function splitTopLevelBlocks(yaml: string): TopLevelBlock[] {
  if (!yaml.trim()) return [];
  const rawLines = yaml.replace(/\r\n/g, '\n').split('\n');
  const blocks: TopLevelBlock[] = [];

  for (const line of rawLines) {
    const trimmed = line.trim();
    const indent = line.length - line.trimStart().length;
    if (indent === 0 && trimmed && !trimmed.startsWith('#')) {
      const m = trimmed.match(/^([a-zA-Z0-9_-]+)\s*:/);
      if (m) {
        blocks.push({ key: m[1].toLowerCase(), lines: [line] });
        continue;
      }
    }
    if (blocks.length === 0) {
      blocks.push({ key: null, lines: [line] });
    } else {
      blocks[blocks.length - 1].lines.push(line);
    }
  }

  return blocks;
}

interface ChildEntry {
  key: string | null;
  lines: string[];
}

function splitMapChildEntries(blockLines: string[]): ChildEntry[] {
  // blockLines[0] is the top-level header (e.g. "runtime:")
  const body = blockLines.slice(1);
  // Trim trailing empty lines so we don't duplicate whitespace
  while (body.length > 0 && body[body.length - 1].trim() === '') {
    body.pop();
  }
  const entries: ChildEntry[] = [];
  let childIndent: number | null = null;

  for (const line of body) {
    const trimmed = line.trim();
    const indent = line.length - line.trimStart().length;

    if (trimmed && !trimmed.startsWith('#')) {
      if (childIndent === null || indent < childIndent) {
        childIndent = indent;
      }
      if (indent === childIndent) {
        const m = trimmed.match(/^([a-zA-Z0-9_-]+)\s*:/);
        if (m) {
          entries.push({ key: m[1].toLowerCase(), lines: [line] });
          continue;
        }
      }
    }

    if (entries.length === 0) {
      entries.push({ key: null, lines: [line] });
    } else {
      entries[entries.length - 1].lines.push(line);
    }
  }

  return entries;
}

function extractYamlListFromEntry(lines: string[]): string[] {
  if (lines.length === 0) return [];
  const firstVal = lines[0].replace(/^[^:]*:\s*/, '').trim();
  if (firstVal.startsWith('[') && firstVal.endsWith(']')) {
    const inner = firstVal.slice(1, -1).trim();
    if (!inner) return [];
    return inner
      .split(',')
      .map((item) => unquoteYamlScalar(item))
      .filter(Boolean);
  }
  const items: string[] = [];
  for (let i = 1; i < lines.length; i++) {
    const m = lines[i].trim().match(/^-\s+(.*)$/);
    if (m) {
      const val = unquoteYamlScalar(m[1]);
      if (val) items.push(val);
    }
  }
  return items;
}

function extractBlockScalarFromEntry(lines: string[]): string {
  if (lines.length === 0) return '';
  const firstVal = lines[0].replace(/^[^:]*:\s*/, '').trim();
  if (firstVal === '|' || firstVal === '|-' || firstVal === '|+' || firstVal === '>' || firstVal === '>-') {
    const body = lines.slice(1);
    while (body.length > 0 && body[body.length - 1].trim() === '') {
      body.pop();
    }
    let minIndent = Number.POSITIVE_INFINITY;
    for (const l of body) {
      if (l.trim().length === 0) continue;
      const ind = l.length - l.trimStart().length;
      if (ind < minIndent) minIndent = ind;
    }
    if (!Number.isFinite(minIndent)) return '';
    return body.map((l) => (l.length >= minIndent ? l.slice(minIndent) : l.trimStart())).join('\n');
  }
  return unquoteYamlScalar(firstVal);
}

function splitServiceItems(blockLines: string[]): string[][] {
  const body = blockLines.slice(1);
  while (body.length > 0 && body[body.length - 1].trim() === '') {
    body.pop();
  }
  const items: string[][] = [];
  let itemIndent: number | null = null;

  for (const line of body) {
    const trimmed = line.trim();
    const indent = line.length - line.trimStart().length;
    if (trimmed.startsWith('- ') || trimmed === '-') {
      if (itemIndent === null || indent <= itemIndent) {
        itemIndent = indent;
        items.push([line]);
        continue;
      }
    }
    if (items.length > 0) {
      items[items.length - 1].push(line);
    }
  }

  return items;
}

function parseServiceItemMap(itemLines: string[]): Array<{ key: string; rawVal: string }> {
  const out: Array<{ key: string; rawVal: string }> = [];
  for (let i = 0; i < itemLines.length; i++) {
    let trimmed = itemLines[i].trim();
    if (!trimmed || trimmed.startsWith('#')) continue;
    if (i === 0 && trimmed.startsWith('-')) {
      trimmed = trimmed.slice(1).trim();
    }
    const m = trimmed.match(/^([a-zA-Z0-9_-]+)\s*:\s*(.*)$/);
    if (m) {
      out.push({ key: m[1].toLowerCase(), rawVal: m[2].trim() });
    }
  }
  return out;
}

function parseVisualConfig(yaml: string | undefined | null): VisualProjectConfig {
  const cfg: VisualProjectConfig = { ...DEFAULT_VISUAL_CONFIG };
  if (!yaml || !yaml.trim()) return cfg;

  const blocks = splitTopLevelBlocks(yaml);

  for (const block of blocks) {
    if (block.key === 'runtime') {
      const entries = splitMapChildEntries(block.lines);
      for (const entry of entries) {
        if (!entry.key) continue;
        const val = unquoteYamlScalar(entry.lines[0].replace(/^[^:]*:\s*/, ''));
        if (entry.key === 'type') {
          const lower = val.toLowerCase();
          if (lower === 'vm' || lower === 'container') cfg.runtimeType = lower;
        } else if (entry.key === 'vcpu') {
          const n = Number.parseInt(val, 10);
          if (Number.isFinite(n) && n >= 1) cfg.vcpu = Math.min(32, n);
        } else if (entry.key === 'memory') {
          const gb = parseYamlMemoryGb(val);
          if (gb !== undefined) cfg.memoryGb = gb;
        } else if (entry.key === 'disk') {
          const gb = parseYamlDiskGb(val);
          if (gb !== undefined) cfg.diskGb = gb;
        }
      }
    } else if (block.key === 'build') {
      const entries = splitMapChildEntries(block.lines);
      const cmdEntry = entries.find((e) => e.key === 'commands');
      if (cmdEntry) {
        cfg.buildCommands = extractYamlListFromEntry(cmdEntry.lines).join('\n');
      }
    } else if (block.key === 'services') {
      const items = splitServiceItems(block.lines);
      if (items.length > 0) {
        const kv = parseServiceItemMap(items[0]);
        for (const { key, rawVal } of kv) {
          if (key === 'command') cfg.devCommand = unquoteYamlScalar(rawVal);
          if (key === 'port') {
            const p = Number.parseInt(unquoteYamlScalar(rawVal), 10);
            if (Number.isFinite(p) && p > 0) cfg.devPort = String(p);
          }
        }
      }
    } else if (block.key === 'agent') {
      const entries = splitMapChildEntries(block.lines);
      for (const entry of entries) {
        if (entry.key === 'default_cli') {
          const val = unquoteYamlScalar(entry.lines[0].replace(/^[^:]*:\s*/, ''));
          if (val) cfg.defaultCli = normalizeCliAdapter(val);
        } else if (entry.key === 'instructions') {
          cfg.instructions = extractBlockScalarFromEntry(entry.lines);
        }
      }
    }
  }

  return cfg;
}

function buildRuntimeBlock(existingLines: string[] | null, cfg: VisualProjectConfig): string[] {
  const existingEntries = existingLines ? splitMapChildEntries(existingLines) : [];
  const otherEntries = existingEntries.filter(
    (e) => !e.key || !['type', 'vcpu', 'memory', 'disk'].includes(e.key),
  );
  const hasTimeout = otherEntries.some((e) => e.key === 'timeout');

  const out: string[] = [
    'runtime:',
    `  type: ${cfg.runtimeType}`,
    `  vcpu: ${Math.max(1, Math.min(32, Math.round(cfg.vcpu || 2)))}`,
    `  memory: ${formatYamlMemory(cfg.memoryGb)}`,
    `  disk: ${Math.max(5, Math.round(cfg.diskGb || 25))}GiB`,
  ];

  for (const entry of otherEntries) {
    out.push(...entry.lines);
  }
  if (!hasTimeout) {
    out.push('  timeout: 60m');
  }
  return out;
}

function buildBuildBlock(existingLines: string[] | null, cfg: VisualProjectConfig): string[] | null {
  const existingEntries = existingLines ? splitMapChildEntries(existingLines) : [];
  const otherEntries = existingEntries.filter((e) => e.key !== 'commands');
  const cmds = cfg.buildCommands
    .split(/\r?\n/)
    .map((s) => s.trim())
    .filter(Boolean);

  if (cmds.length === 0 && otherEntries.every((e) => e.key === null)) {
    return null;
  }

  const out: string[] = ['build:'];
  for (const entry of otherEntries) {
    out.push(...entry.lines);
  }
  if (cmds.length > 0) {
    out.push('  commands:');
    for (const cmd of cmds) {
      out.push(`    - ${quoteYamlString(cmd)}`);
    }
  }
  return out;
}

function buildServicesBlock(existingLines: string[] | null, cfg: VisualProjectConfig): string[] | null {
  const existingItems = existingLines ? splitServiceItems(existingLines) : [];
  const restItems = existingItems.slice(1);
  const devCmd = cfg.devCommand.trim();
  const parsedPort = Number.parseInt(cfg.devPort.trim(), 10);
  const hasValidPort = Number.isFinite(parsedPort) && parsedPort > 0 && parsedPort <= 65535;

  const out: string[] = ['services:'];

  if (devCmd) {
    const existingFirst = existingItems.length > 0 ? parseServiceItemMap(existingItems[0]) : [];
    const existingName = existingFirst.find((k) => k.key === 'name')?.rawVal;
    const existingPreview = existingFirst.find((k) => k.key === 'preview')?.rawVal;
    const preservedExtra = existingFirst.filter(
      (k) => !['name', 'command', 'port', 'preview'].includes(k.key),
    );

    const svcName = existingName ? unquoteYamlScalar(existingName) : 'web';
    out.push(`  - name: ${svcName || 'web'}`);
    out.push(`    command: ${quoteYamlString(devCmd)}`);
    if (hasValidPort) {
      out.push(`    port: ${parsedPort}`);
    }
    out.push(`    preview: ${existingPreview || 'true'}`);
    for (const extra of preservedExtra) {
      out.push(`    ${extra.key}: ${extra.rawVal}`);
    }
  }

  for (const item of restItems) {
    out.push(...item);
  }

  return out.length > 1 ? out : null;
}

function buildAgentBlock(existingLines: string[] | null, cfg: VisualProjectConfig): string[] {
  const existingEntries = existingLines ? splitMapChildEntries(existingLines) : [];
  const otherEntries = existingEntries.filter(
    (e) => e.key !== 'default_cli' && e.key !== 'instructions',
  );
  const hasBrowser = otherEntries.some((e) => e.key === 'browser');

  const out: string[] = ['agent:', `  default_cli: ${cfg.defaultCli}`];
  if (!hasBrowser) {
    out.push('  browser: true');
  }
  for (const entry of otherEntries) {
    out.push(...entry.lines);
  }

  const instr = cfg.instructions.replace(/\s+$/, '');
  if (instr.trim()) {
    if (instr.includes('\n')) {
      out.push('  instructions: |');
      for (const line of instr.split('\n')) {
        out.push(line.length > 0 ? `    ${line}` : '');
      }
    } else {
      out.push(`  instructions: ${quoteYamlString(instr.trim())}`);
    }
  }

  return out;
}

function applyVisualConfigToYaml(baseYaml: string, cfg: VisualProjectConfig): string {
  const blocks = splitTopLevelBlocks(baseYaml);
  const existingMap = new Map<string, TopLevelBlock>();
  for (const b of blocks) {
    if (b.key) existingMap.set(b.key, b);
  }

  const nextRuntime = buildRuntimeBlock(existingMap.get('runtime')?.lines ?? null, cfg);
  const nextBuild = buildBuildBlock(existingMap.get('build')?.lines ?? null, cfg);
  const nextServices = buildServicesBlock(existingMap.get('services')?.lines ?? null, cfg);
  const nextAgent = buildAgentBlock(existingMap.get('agent')?.lines ?? null, cfg);

  const outputBlocks: string[][] = [];
  const handled = new Set<string>();

  if (!existingMap.has('version')) {
    outputBlocks.push(['version: 1']);
  }

  for (const block of blocks) {
    if (!block.key) {
      const cleaned = block.lines.filter((l) => l.trim().length > 0);
      if (cleaned.length > 0) outputBlocks.push(cleaned);
      continue;
    }

    if (block.key === 'runtime') {
      handled.add('runtime');
      outputBlocks.push(nextRuntime);
    } else if (block.key === 'build') {
      handled.add('build');
      if (nextBuild) outputBlocks.push(nextBuild);
    } else if (block.key === 'services') {
      handled.add('services');
      if (nextServices) outputBlocks.push(nextServices);
    } else if (block.key === 'agent') {
      handled.add('agent');
      outputBlocks.push(nextAgent);
    } else {
      const trimmedLines = [...block.lines];
      while (trimmedLines.length > 0 && trimmedLines[trimmedLines.length - 1].trim() === '') {
        trimmedLines.pop();
      }
      if (trimmedLines.length > 0) outputBlocks.push(trimmedLines);
    }
  }

  if (!handled.has('runtime')) outputBlocks.push(nextRuntime);
  if (!handled.has('build') && nextBuild) outputBlocks.push(nextBuild);
  if (!handled.has('services') && nextServices) outputBlocks.push(nextServices);
  if (!handled.has('agent')) outputBlocks.push(nextAgent);

  return `${outputBlocks.map((b) => b.join('\n')).join('\n')}\n`;
}

/* -------------------------------------------------------------------------- */
/*  Component                                                                 */
/* -------------------------------------------------------------------------- */

export interface ProjectsViewProps {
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
  onLaunchSessionForProject: _onLaunchSessionForProject,
  onRefreshProjects,
}: ProjectsViewProps) {
  const createFormId = useId();
  const [selectedId, setSelectedId] = useState<string | null>(() => projects[0]?.id ?? null);
  const [activeTab, setActiveTab] = useState<ProjectDetailTab>('config');
  const [refreshing, setRefreshing] = useState(false);

  // Create project dialog state
  const [createOpen, setCreateOpen] = useState(false);
  const [newName, setNewName] = useState('');
  const [newRepoUrl, setNewRepoUrl] = useState('');
  const [newBranch, setNewBranch] = useState('main');
  const [newBlueprintYaml, setNewBlueprintYaml] = useState('');
  const [creating, setCreating] = useState(false);
  const [createError, setCreateError] = useState<string | null>(null);

  // Polling-safe draft state keyed on selectedId
  const [yamlDraft, setYamlDraft] = useState('');
  const [visualConfig, setVisualConfig] = useState<VisualProjectConfig>(DEFAULT_VISUAL_CONFIG);
  const [isDirty, setIsDirty] = useState(false);
  const [savingConfig, setSavingConfig] = useState(false);
  const [saveError, setSaveError] = useState<string | null>(null);
  const [savedNotice, setSavedNotice] = useState(false);

  const loadedProjectIdRef = useRef<string | null>(null);
  const serverYamlRef = useRef<string>('');
  const isDirtyRef = useRef(false);
  isDirtyRef.current = isDirty;

  // Prebuilt environments (snapshots) state
  const [snapshots, setSnapshots] = useState<Snapshot[]>([]);
  const [loadingSnaps, setLoadingSnaps] = useState(false);
  const [snapError, setSnapError] = useState<string | null>(null);
  const [targetNodeId, setTargetNodeId] = useState('');
  const [buildingSnap, setBuildingSnap] = useState(false);
  const [deletingSnapId, setDeletingSnapId] = useState<string | null>(null);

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
        setSnapError(err instanceof Error ? err.message : 'Failed to load prebuilt environments.');
      }
    } finally {
      if (!silent && selectedIdRef.current === projectId) {
        setLoadingSnaps(false);
      }
    }
  }, []);

  // Initialize drafts ONLY when selectedId changes (polling-safe!)
  useEffect(() => {
    if (!selectedId) {
      loadedProjectIdRef.current = null;
      serverYamlRef.current = '';
      setYamlDraft('');
      setVisualConfig(DEFAULT_VISUAL_CONFIG);
      setIsDirty(false);
      setSaveError(null);
      setSavedNotice(false);
      setSnapshots([]);
      setLoadingSnaps(false);
      setSnapError(null);
      return;
    }

    if (loadedProjectIdRef.current !== selectedId) {
      const proj = projects.find((p) => p.id === selectedId);
      const yaml = proj?.blueprint_yaml ?? '';
      loadedProjectIdRef.current = selectedId;
      serverYamlRef.current = yaml;
      setYamlDraft(yaml);
      setVisualConfig(parseVisualConfig(yaml));
      setIsDirty(false);
      setSaveError(null);
      setSavedNotice(false);
      void loadSnapshots(selectedId, false);
    }
  }, [selectedId, projects, loadSnapshots]);

  // If server data changed for the currently selected project while user has NO unsaved edits, sync cleanly
  useEffect(() => {
    if (!selectedProject || loadedProjectIdRef.current !== selectedProject.id) return;
    const latestYaml = selectedProject.blueprint_yaml ?? '';
    if (!isDirtyRef.current && latestYaml !== serverYamlRef.current) {
      serverYamlRef.current = latestYaml;
      setYamlDraft(latestYaml);
      setVisualConfig(parseVisualConfig(latestYaml));
    }
  }, [selectedProject]);

  // Poll snapshots while any environment is building
  const hasBuilding = snapshots.some((s) => s.status === 'building');
  useEffect(() => {
    if (!selectedId || !hasBuilding) return;
    const t = window.setInterval(() => {
      void loadSnapshots(selectedId, true);
    }, 3000);
    return () => window.clearInterval(t);
  }, [selectedId, hasBuilding, loadSnapshots]);

  const handleRefresh = async () => {
    setRefreshing(true);
    try {
      await onRefreshProjects();
      if (selectedId) {
        await loadSnapshots(selectedId, true);
      }
    } finally {
      setRefreshing(false);
    }
  };

  const updateVisualField = <K extends keyof VisualProjectConfig>(
    field: K,
    value: VisualProjectConfig[K],
  ) => {
    setVisualConfig((prev) => {
      const next = { ...prev, [field]: value };
      setYamlDraft((currentYaml) => applyVisualConfigToYaml(currentYaml, next));
      return next;
    });
    setIsDirty(true);
    setSavedNotice(false);
    setSaveError(null);
  };

  const handleRawYamlChange = (nextYaml: string) => {
    setYamlDraft(nextYaml);
    setVisualConfig(parseVisualConfig(nextYaml));
    setIsDirty(true);
    setSavedNotice(false);
    setSaveError(null);
  };

  const handleResetDraft = () => {
    const serverYaml = serverYamlRef.current;
    setYamlDraft(serverYaml);
    setVisualConfig(parseVisualConfig(serverYaml));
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
      const updated = await onUpdateProject(selectedProject.id, {
        blueprint_yaml: yamlDraft,
      });
      const persistedYaml = updated.blueprint_yaml ?? yamlDraft;
      serverYamlRef.current = persistedYaml;
      setYamlDraft(persistedYaml);
      setVisualConfig(parseVisualConfig(persistedYaml));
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
      setCreateError('Enter both a project name and Git repository URL.');
      return;
    }
    setCreating(true);
    setCreateError(null);
    try {
      const created = await onCreateProject({
        name: newName.trim(),
        repo_url: newRepoUrl.trim(),
        default_branch: newBranch.trim() || 'main',
        blueprint_yaml: newBlueprintYaml.trim() || undefined,
      });
      setSelectedId(created.id);
      setActiveTab('config');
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
      setSnapError(err instanceof Error ? err.message : 'Failed to start environment build.');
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
      setSnapError(err instanceof Error ? err.message : 'Failed to delete environment.');
    } finally {
      setDeletingSnapId(null);
    }
  };

  const readyCount = snapshots.filter((s) => s.status === 'ready').length;

  const detailTabs: TabItem<ProjectDetailTab>[] = [
    {
      id: 'config',
      label: 'Configuration',
      icon: <SlidersHorizontal className="h-3.5 w-3.5" />,
    },
    {
      id: 'yaml',
      label: 'litchi.yaml',
      icon: <FileCode2 className="h-3.5 w-3.5" />,
    },
    {
      id: 'environments',
      label: 'Prebuilt Environments',
      icon: <Layers className="h-3.5 w-3.5" />,
      count: readyCount > 0 ? readyCount : snapshots.length > 0 ? snapshots.length : undefined,
    },
  ];

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas">
      {/* Page Header */}
      <header className="flex flex-wrap items-center justify-between gap-3 border-b border-line-subtle bg-canvas px-6 py-4">
        <div className="min-w-0">
          <h1 className="text-[16px] font-semibold tracking-tight text-ink">Projects</h1>
          <p className="mt-0.5 text-[12.5px] text-ink-secondary">
            Configure repositories, runtime resources, and prebuilt environments.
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

      {/* Main Master-Detail Content */}
      {projects.length === 0 ? (
        <div className="flex flex-1 items-center justify-center p-6">
          <EmptyState
            icon={<FolderGit2 className="h-5 w-5" />}
            title="No projects yet"
            description="Add a Git repository to configure default resources, dev servers, and fast-starting prebuilt environments."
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
          {/* Left Master List */}
          <aside className="flex shrink-0 flex-col border-b border-line-subtle bg-rail/40 lg:w-[272px] lg:border-b-0 lg:border-r">
            <div className="flex items-center justify-between px-4 py-2.5 text-[11px] font-medium uppercase tracking-wider text-ink-muted">
              <span>Repositories</span>
              <span className="font-mono tabular-nums">{projects.length}</span>
            </div>
            <div className="flex-1 space-y-0.5 overflow-y-auto px-2 pb-3">
              {projects.map((proj) => {
                const active = proj.id === selectedProject?.id;
                return (
                  <button
                    key={proj.id}
                    type="button"
                    onClick={() => setSelectedId(proj.id)}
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
                      <span className="shrink-0 font-mono text-[11px] text-ink-muted">
                        {proj.default_branch || 'main'}
                      </span>
                    </div>
                    <div className="mt-1 truncate pl-5.5 font-mono text-[11px] text-ink-muted">
                      {proj.repo_url}
                    </div>
                  </button>
                );
              })}
            </div>
          </aside>

          {/* Right Detail Pane */}
          {selectedProject && (
            <section className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-canvas">
              {/* Project Summary Header */}
              <div className="border-b border-line-subtle px-6 pt-5 pb-0">
                <div className="flex flex-wrap items-center justify-between gap-3 pb-3">
                  <div className="min-w-0">
                    <div className="flex flex-wrap items-center gap-2.5">
                      <h2 className="truncate text-[15px] font-semibold tracking-tight text-ink">
                        {selectedProject.name}
                      </h2>
                      <Badge tone="neutral" size="sm" mono>
                        <GitBranch className="h-3 w-3" />
                        {selectedProject.default_branch || 'main'}
                      </Badge>
                    </div>
                    <p className="mt-1 truncate font-mono text-[12px] text-ink-muted">
                      {selectedProject.repo_url}
                    </p>
                  </div>

                  {readyCount > 0 && (
                    <Badge tone="success" size="sm" dot>
                      Ready · fast start
                    </Badge>
                  )}
                </div>

                <Tabs
                  items={detailTabs}
                  value={activeTab}
                  onChange={setActiveTab}
                  variant="underline"
                  size="sm"
                  ariaLabel="Project sections"
                  className="border-b-0"
                />
              </div>

              {/* Tab Content */}
              <div className="flex-1 overflow-y-auto px-6 py-5">
                {saveError && activeTab !== 'environments' && (
                  <div className="mb-4 max-w-2xl rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
                    {saveError}
                  </div>
                )}

                {/* TAB 1: Visual Configuration */}
                {activeTab === 'config' && (
                  <form
                    onSubmit={(e) => void handleSaveConfig(e)}
                    className="max-w-2xl space-y-6"
                  >
                    {/* Agent & Runtime */}
                    <div className="space-y-4">
                      <Field label="Default agent">
                        <div
                          role="radiogroup"
                          aria-label="Default agent"
                          className="grid grid-cols-2 gap-1 rounded-lg border border-line bg-rail p-1 sm:grid-cols-4"
                        >
                          {AGENT_OPTIONS.map((agent) => {
                            const active = visualConfig.defaultCli === agent.id;
                            return (
                              <button
                                key={agent.id}
                                type="button"
                                role="radio"
                                aria-checked={active}
                                onClick={() => updateVisualField('defaultCli', agent.id)}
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

                      <div className="grid grid-cols-1 gap-4 sm:grid-cols-4">
                        <Field label="Runtime">
                          <div className="grid h-9 grid-cols-2 gap-1 rounded-lg border border-line bg-rail p-0.5">
                            {(
                              [
                                { id: 'vm', label: 'VM' },
                                { id: 'container', label: 'Container' },
                              ] as const
                            ).map((rt) => {
                              const active = visualConfig.runtimeType === rt.id;
                              return (
                                <button
                                  key={rt.id}
                                  type="button"
                                  onClick={() => updateVisualField('runtimeType', rt.id)}
                                  className={`rounded-md text-[12px] font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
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
                            onChange={(e) => updateVisualField('vcpu', Number(e.target.value))}
                            className="tabular-nums"
                          />
                        </Field>

                        <Field label="Memory (GB)" htmlFor="proj-memory">
                          <Input
                            id="proj-memory"
                            type="number"
                            mono
                            min={0.5}
                            max={256}
                            step={0.5}
                            value={visualConfig.memoryGb}
                            onChange={(e) => updateVisualField('memoryGb', Number(e.target.value))}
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
                            onChange={(e) => updateVisualField('diskGb', Number(e.target.value))}
                            className="tabular-nums"
                          />
                        </Field>
                      </div>
                    </div>

                    <div className="border-t border-line-subtle" />

                    {/* Build & Dev Server */}
                    <div className="space-y-4">
                      <Field
                        label="Build command"
                        htmlFor="proj-build-cmd"
                        hint="Runs when preparing prebuilt environments. One command per line."
                      >
                        <Textarea
                          id="proj-build-cmd"
                          mono
                          rows={2}
                          value={visualConfig.buildCommands}
                          onChange={(e) => updateVisualField('buildCommands', e.target.value)}
                          placeholder="npm ci"
                          className="min-h-[60px]"
                        />
                      </Field>

                      <div className="grid grid-cols-1 gap-4 sm:grid-cols-4">
                        <div className="sm:col-span-3">
                          <Field
                            label="Dev server command"
                            htmlFor="proj-dev-cmd"
                            hint="Started automatically with live preview."
                          >
                            <Input
                              id="proj-dev-cmd"
                              type="text"
                              mono
                              value={visualConfig.devCommand}
                              onChange={(e) => updateVisualField('devCommand', e.target.value)}
                              placeholder="npm run dev -- --host 0.0.0.0 --port 3000"
                            />
                          </Field>
                        </div>

                        <Field label="Port" htmlFor="proj-dev-port">
                          <Input
                            id="proj-dev-port"
                            type="number"
                            mono
                            min={1}
                            max={65535}
                            value={visualConfig.devPort}
                            onChange={(e) => updateVisualField('devPort', e.target.value)}
                            placeholder="3000"
                            className="tabular-nums"
                          />
                        </Field>
                      </div>
                    </div>

                    <div className="border-t border-line-subtle" />

                    {/* Agent Instructions */}
                    <Field
                      label="Agent instructions"
                      htmlFor="proj-instructions"
                      hint="Persistent guidelines appended to every session in this project."
                    >
                      <Textarea
                        id="proj-instructions"
                        rows={4}
                        value={visualConfig.instructions}
                        onChange={(e) => updateVisualField('instructions', e.target.value)}
                        placeholder="e.g. Run unit tests before opening a pull request. Follow existing code conventions."
                      />
                    </Field>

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

                {/* TAB 2: Raw litchi.yaml Editor */}
                {activeTab === 'yaml' && (
                  <div className="max-w-3xl space-y-3">
                    <div className="flex flex-wrap items-center justify-between gap-2">
                      <p className="text-[12.5px] text-ink-secondary">
                        Edit the full <code className="font-mono text-ink">litchi.yaml</code>{' '}
                        configuration directly. Changes stay synced with the Configuration tab.
                      </p>
                      <div className="flex items-center gap-1.5">
                        {yamlDraft.trim() && (
                          <CopyButton value={yamlDraft} label="Copy" variant="ghost" size="xs" />
                        )}
                        <Button
                          variant="ghost"
                          size="xs"
                          icon={<Sparkles className="h-3.5 w-3.5" />}
                          onClick={() => handleRawYamlChange(DEFAULT_BLUEPRINT)}
                        >
                          Insert template
                        </Button>
                      </div>
                    </div>

                    <Textarea
                      rows={18}
                      mono
                      spellCheck={false}
                      value={yamlDraft}
                      onChange={(e) => handleRawYamlChange(e.target.value)}
                      placeholder="# Leave empty to use the repository's litchi.yaml or default settings..."
                      className="min-h-[340px] bg-rail/50 leading-relaxed"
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

                {/* TAB 3: Prebuilt Environments */}
                {activeTab === 'environments' && (
                  <div className="max-w-3xl space-y-4">
                    <div className="flex flex-wrap items-center justify-between gap-3">
                      <div>
                        <h3 className="text-[13.5px] font-semibold text-ink">
                          Prebuilt Environments
                        </h3>
                        <p className="mt-0.5 text-[12px] text-ink-secondary">
                          Pre-install dependencies on your machines so new sessions start in seconds.
                        </p>
                      </div>

                      <div className="flex flex-wrap items-center gap-2">
                        {onlineNodes.length > 1 && (
                          <Select
                            value={targetNodeId}
                            onChange={(e) => setTargetNodeId(e.target.value)}
                            aria-label="Target machine"
                            className="w-44"
                          >
                            <option value="">Auto machine</option>
                            {onlineNodes.map((n) => (
                              <option key={n.id} value={n.id}>
                                {n.name}
                              </option>
                            ))}
                          </Select>
                        )}
                        <Button
                          variant="secondary"
                          size="sm"
                          loading={buildingSnap}
                          disabled={onlineNodes.length === 0}
                          icon={<RefreshCw className="h-3.5 w-3.5" />}
                          onClick={() => void handleBuildSnapshot()}
                        >
                          {snapshots.length > 0 ? 'Rebuild' : 'Build'}
                        </Button>
                      </div>
                    </div>

                    {onlineNodes.length === 0 && (
                      <div className="rounded-lg border border-status-attention/30 bg-status-attention-soft px-3.5 py-2.5 text-[12.5px] text-status-attention">
                        Connect an online machine in Machines to build a prebuilt environment.
                      </div>
                    )}

                    {snapError && (
                      <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
                        {snapError}
                      </div>
                    )}

                    {loadingSnaps && snapshots.length === 0 ? (
                      <div className="flex items-center justify-center gap-2 py-12 text-[12.5px] text-ink-muted">
                        <Loader2 className="h-4 w-4 animate-spin" />
                        Loading environments…
                      </div>
                    ) : snapshots.length === 0 ? (
                      <div className="rounded-xl border border-dashed border-line bg-surface/50">
                        <EmptyState
                          compact
                          icon={<Layers className="h-4.5 w-4.5" />}
                          title="No prebuilt environments yet"
                          description="Build an environment snapshot to clone this repository and install dependencies ahead of time."
                          action={
                            <Button
                              variant="secondary"
                              size="sm"
                              loading={buildingSnap}
                              disabled={onlineNodes.length === 0}
                              onClick={() => void handleBuildSnapshot()}
                            >
                              Build environment
                            </Button>
                          }
                        />
                      </div>
                    ) : (
                      <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
                        {snapshots.map((snap) => {
                          const node = nodeMap.get(snap.node_id);
                          const isReady = snap.status === 'ready';
                          const isBuilding = snap.status === 'building';
                          const isFailed = snap.status === 'failed';

                          return (
                            <div
                              key={snap.id}
                              className="flex flex-wrap items-center justify-between gap-3 px-4 py-3.5"
                            >
                              <div className="min-w-0 space-y-1">
                                <div className="flex flex-wrap items-center gap-2.5">
                                  <span className="inline-flex items-center gap-1.5 text-[13px] font-medium text-ink">
                                    <Server className="h-3.5 w-3.5 text-ink-muted" />
                                    {node?.name || snap.node_id}
                                  </span>

                                  {isReady ? (
                                    <Badge tone="success" size="sm" dot>
                                      Ready · fast start
                                    </Badge>
                                  ) : isBuilding ? (
                                    <Badge tone="info" size="sm">
                                      <Loader2 className="h-3 w-3 animate-spin" />
                                      Building
                                    </Badge>
                                  ) : isFailed ? (
                                    <Badge tone="danger" size="sm" dot>
                                      Failed
                                    </Badge>
                                  ) : (
                                    <Badge tone="neutral" size="sm">
                                      {snap.status}
                                    </Badge>
                                  )}
                                </div>

                                <div className="flex flex-wrap items-center gap-x-3 gap-y-0.5 font-mono text-[11px] text-ink-muted tabular-nums">
                                  <span>
                                    {snap.built_at
                                      ? `Built ${formatRelativeTime(snap.built_at, nowMs)}`
                                      : `Started ${formatRelativeTime(snap.created_at, nowMs)}`}
                                  </span>
                                  {snap.base_commit_sha && (
                                    <span>commit {snap.base_commit_sha.slice(0, 7)}</span>
                                  )}
                                  {snap.size_bytes > 0 && <span>{formatBytes(snap.size_bytes)}</span>}
                                </div>

                                {snap.error_message && (
                                  <p className="text-[12px] text-status-danger">
                                    {snap.error_message}
                                  </p>
                                )}
                              </div>

                              <Button
                                variant="ghost"
                                size="xs"
                                iconOnly
                                loading={deletingSnapId === snap.id}
                                onClick={() => void handleDeleteSnapshot(snap.id)}
                                aria-label="Delete prebuilt environment"
                                title="Delete"
                                className="hover:text-status-danger"
                                icon={<Trash2 className="h-3.5 w-3.5" />}
                              />
                            </div>
                          );
                        })}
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
        description="Connect a Git repository to configure defaults and prebuilt environments."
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
                  placeholder="e.g. web-app"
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

          <Field label="Git repository URL" htmlFor="create-proj-repo" required>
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
                You can also configure runtime, commands, and instructions visually after creating.
              </span>
              <Button
                variant="ghost"
                size="xs"
                icon={<Sparkles className="h-3 w-3" />}
                onClick={() => setNewBlueprintYaml(DEFAULT_BLUEPRINT)}
              >
                Insert template
              </Button>
            </div>
            <Textarea
              rows={7}
              mono
              spellCheck={false}
              value={newBlueprintYaml}
              onChange={(e) => setNewBlueprintYaml(e.target.value)}
              placeholder="# Optional litchi.yaml configuration..."
            />
          </Disclosure>
        </form>
      </Dialog>
    </div>
  );
}
