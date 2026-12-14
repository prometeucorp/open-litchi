import type { ProjectRepo, RuntimeType } from '../types';

export interface BlueprintServiceDraft {
  name: string;
  workdir: string;
  command: string;
  port: string;
  preview: boolean;
  readyUrl: string;
  readyTimeout: string;
  preserveHost: boolean;
}

export interface HubBlueprintConfig {
  version: 1 | 2;
  runtimeType: RuntimeType;
  vcpu: number;
  memoryGb: number;
  diskGb: number;
  idleTimeoutMinutes: number;
  workspaceEntry: 'primary' | 'workspace';
  repos: ProjectRepo[];
  buildCommands: string;
  startCommands: string;
  resumeCommands: string;
  services: BlueprintServiceDraft[];
}

export const DEFAULT_HUB_BLUEPRINT_CONFIG: HubBlueprintConfig = {
  version: 2,
  runtimeType: 'vm',
  vcpu: 2,
  memoryGb: 4,
  diskGb: 25,
  idleTimeoutMinutes: 30,
  workspaceEntry: 'primary',
  repos: [],
  buildCommands: '',
  startCommands: '',
  resumeCommands: '',
  services: [],
};

export const DEFAULT_V2_BLUEPRINT_YAML = `version: 2
runtime:
  type: vm
  vcpu: 2
  memory: 4GiB
  disk: 25GiB
  idle_timeout: 30m
workspace:
  entry: primary
build:
  commands:
    - "npm ci"
services:
  - name: web
    workdir: web
    command: "npm run dev -- --host 127.0.0.1 --port 3000"
    port: 3000
    preview: true
    ready_url: http://127.0.0.1:3000
    ready_timeout: 90s
`;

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
  const commentIdx = trimmed.indexOf(' #');
  return (commentIdx >= 0 ? trimmed.slice(0, commentIdx) : trimmed).trim();
}

function quoteYamlString(val: string): string {
  return JSON.stringify(val);
}

function formatYamlMemory(gb: number): string {
  const safe = Number.isFinite(gb) && gb >= 0.5 ? gb : 4;
  if (Number.isInteger(safe)) return `${safe}GiB`;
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

function parseDurationMinutes(raw: string): number | undefined {
  const trimmed = raw.trim().toLowerCase();
  const hm = trimmed.match(/^(\d+)h(?:(\d+)m)?$/);
  if (hm) return Number(hm[1]) * 60 + (hm[2] ? Number(hm[2]) : 0);
  const mm = trimmed.match(/^(\d+)m$/);
  if (mm) return Number(mm[1]);
  const sm = trimmed.match(/^(\d+)s$/);
  if (sm) return Math.max(1, Math.round(Number(sm[1]) / 60));
  return undefined;
}

interface TopLevelBlock {
  key: string | null;
  lines: string[];
}

export function splitTopLevelBlocks(yaml: string): TopLevelBlock[] {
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
  const body = blockLines.slice(1);
  while (body.length > 0 && body[body.length - 1].trim() === '') body.pop();
  const entries: ChildEntry[] = [];
  let childIndent: number | null = null;

  for (const line of body) {
    const trimmed = line.trim();
    const indent = line.length - line.trimStart().length;
    if (trimmed && !trimmed.startsWith('#')) {
      if (childIndent === null || indent < childIndent) childIndent = indent;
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

function splitYamlListItems(blockLines: string[]): string[][] {
  const body = blockLines.slice(1);
  while (body.length > 0 && body[body.length - 1].trim() === '') body.pop();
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
    if (items.length > 0) items[items.length - 1].push(line);
  }
  return items;
}

function parseItemMap(itemLines: string[]): Record<string, string> {
  const map: Record<string, string> = {};
  for (let i = 0; i < itemLines.length; i++) {
    let trimmed = itemLines[i].trim();
    if (!trimmed || trimmed.startsWith('#')) continue;
    if (i === 0 && trimmed.startsWith('-')) {
      trimmed = trimmed.slice(1).trim();
    }
    const m = trimmed.match(/^([a-zA-Z0-9_-]+)\s*:\s*(.*)$/);
    if (m) {
      map[m[1].toLowerCase()] = m[2].trim();
    }
  }
  return map;
}

/**
 * Parses polymorphic CommandStep items:
 * - v1 plain string: `- "npm ci"`
 * - v2 object: `- cmd: "go mod download"\n  workdir: api` -> rendered visually as `api :: go mod download`
 */
function parseCommandSteps(lines: string[]): string {
  if (lines.length === 0) return '';
  const items = splitYamlListItems(lines);
  if (items.length === 0) {
    const inline = lines[0].replace(/^[^:]*:\s*/, '').trim();
    if (inline.startsWith('[') && inline.endsWith(']')) {
      return inline
        .slice(1, -1)
        .split(',')
        .map((s) => unquoteYamlScalar(s))
        .filter(Boolean)
        .join('\n');
    }
    return '';
  }

  const out: string[] = [];
  for (const item of items) {
    const first = item[0].trim().replace(/^-\s*/, '').trim();
    if (/^(cmd|command|workdir)\s*:/i.test(first)) {
      const kv = parseItemMap(item);
      const cmd = unquoteYamlScalar(kv.cmd || kv.command || '');
      const workdir = unquoteYamlScalar(kv.workdir || '');
      if (cmd) {
        out.push(workdir ? `${workdir} :: ${cmd}` : cmd);
      }
    } else {
      const scalar = unquoteYamlScalar(first);
      if (scalar) out.push(scalar);
    }
  }
  return out.join('\n');
}

function serializeCommandSteps(rawText: string): string[] {
  const lines = rawText
    .split(/\r?\n/)
    .map((l) => l.trim())
    .filter(Boolean);
  const out: string[] = [];
  for (const line of lines) {
    const sepIdx = line.indexOf(' :: ');
    if (sepIdx > 0) {
      const workdir = line.slice(0, sepIdx).trim();
      const cmd = line.slice(sepIdx + 4).trim();
      if (cmd && workdir) {
        out.push(`    - cmd: ${quoteYamlString(cmd)}`);
        out.push(`      workdir: ${workdir}`);
        continue;
      }
    }
    out.push(`    - ${quoteYamlString(line)}`);
  }
  return out;
}

export function parseHubBlueprintConfig(
  yaml: string | undefined | null,
  fallbackRepos: ProjectRepo[] = [],
): HubBlueprintConfig {
  const cfg: HubBlueprintConfig = {
    ...DEFAULT_HUB_BLUEPRINT_CONFIG,
    repos: fallbackRepos.map((r) => ({ ...r })),
    services: [],
  };
  if (!yaml || !yaml.trim()) return cfg;

  const blocks = splitTopLevelBlocks(yaml);
  let sawReposBlock = false;

  for (const block of blocks) {
    if (block.key === 'version') {
      const val = unquoteYamlScalar(block.lines[0].replace(/^[^:]*:\s*/, ''));
      if (val === '1') cfg.version = 1;
      if (val === '2') cfg.version = 2;
    } else if (block.key === 'runtime') {
      for (const entry of splitMapChildEntries(block.lines)) {
        if (!entry.key) continue;
        const val = unquoteYamlScalar(entry.lines[0].replace(/^[^:]*:\s*/, ''));
        if (entry.key === 'type') {
          const lower = val.toLowerCase();
          if (lower === 'vm' || lower === 'container' || lower === 'microvm') {
            cfg.runtimeType = lower;
          }
        } else if (entry.key === 'vcpu') {
          const n = Number.parseInt(val, 10);
          if (Number.isFinite(n) && n >= 1) cfg.vcpu = Math.min(32, n);
        } else if (entry.key === 'memory') {
          const gb = parseYamlMemoryGb(val);
          if (gb !== undefined) cfg.memoryGb = gb;
        } else if (entry.key === 'disk') {
          const gb = parseYamlDiskGb(val);
          if (gb !== undefined) cfg.diskGb = gb;
        } else if (entry.key === 'idle_timeout') {
          const mins = parseDurationMinutes(val);
          if (mins !== undefined) cfg.idleTimeoutMinutes = mins;
        }
      }
    } else if (block.key === 'workspace') {
      for (const entry of splitMapChildEntries(block.lines)) {
        if (entry.key === 'entry') {
          const val = unquoteYamlScalar(entry.lines[0].replace(/^[^:]*:\s*/, '')).toLowerCase();
          if (val === 'workspace' || val === 'primary') cfg.workspaceEntry = val;
        }
      }
    } else if (block.key === 'repos') {
      sawReposBlock = true;
      const items = splitYamlListItems(block.lines);
      const parsedRepos: ProjectRepo[] = [];
      for (const item of items) {
        const kv = parseItemMap(item);
        const name = unquoteYamlScalar(kv.name || '');
        const url = unquoteYamlScalar(kv.url || '');
        // Canonical YAML key is `branch`; accept `default_branch` as parse alias
        const branch = unquoteYamlScalar(kv.branch || kv.default_branch || '') || 'main';
        const ref = unquoteYamlScalar(kv.ref || '') || undefined;
        const path = unquoteYamlScalar(kv.path || '') || undefined;
        const primary = unquoteYamlScalar(kv.primary || '').toLowerCase() === 'true';
        if (name || url) {
          parsedRepos.push({
            name: name || `repo-${parsedRepos.length + 1}`,
            url,
            default_branch: branch,
            ref,
            path,
            primary,
          });
        }
      }
      cfg.repos = parsedRepos;
    } else if (block.key === 'build') {
      const cmdEntry = splitMapChildEntries(block.lines).find((e) => e.key === 'commands');
      if (cmdEntry) cfg.buildCommands = parseCommandSteps(cmdEntry.lines);
    } else if (block.key === 'start') {
      const cmdEntry = splitMapChildEntries(block.lines).find((e) => e.key === 'commands');
      if (cmdEntry) cfg.startCommands = parseCommandSteps(cmdEntry.lines);
    } else if (block.key === 'resume') {
      const cmdEntry = splitMapChildEntries(block.lines).find((e) => e.key === 'commands');
      if (cmdEntry) cfg.resumeCommands = parseCommandSteps(cmdEntry.lines);
    } else if (block.key === 'services') {
      const items = splitYamlListItems(block.lines);
      for (const item of items) {
        const kv = parseItemMap(item);
        const portNum = Number.parseInt(unquoteYamlScalar(kv.port || ''), 10);
        cfg.services.push({
          name: unquoteYamlScalar(kv.name || '') || `svc-${cfg.services.length + 1}`,
          // Canonical key `workdir`; accept `cwd` as parse alias
          workdir: unquoteYamlScalar(kv.workdir || kv.cwd || ''),
          command: unquoteYamlScalar(kv.command || ''),
          port: Number.isFinite(portNum) && portNum > 0 ? String(portNum) : '',
          preview: unquoteYamlScalar(kv.preview || 'true').toLowerCase() !== 'false',
          readyUrl: unquoteYamlScalar(kv.ready_url || ''),
          readyTimeout: unquoteYamlScalar(kv.ready_timeout || ''),
          preserveHost: unquoteYamlScalar(kv.preserve_host || '').toLowerCase() === 'true',
        });
      }
    }
  }

  if (!sawReposBlock && fallbackRepos.length > 0) {
    cfg.repos = fallbackRepos.map((r) => ({ ...r }));
  }

  return cfg;
}

function buildRuntimeBlock(existingLines: string[] | null, cfg: HubBlueprintConfig): string[] {
  const existingEntries = existingLines ? splitMapChildEntries(existingLines) : [];
  const otherEntries = existingEntries.filter(
    (e) => !e.key || !['type', 'vcpu', 'memory', 'disk', 'idle_timeout'].includes(e.key),
  );
  const out: string[] = [
    'runtime:',
    `  type: ${cfg.runtimeType}`,
    `  vcpu: ${Math.max(1, Math.min(32, Math.round(cfg.vcpu || 2)))}`,
    `  memory: ${formatYamlMemory(cfg.memoryGb)}`,
    `  disk: ${Math.max(5, Math.round(cfg.diskGb || 25))}GiB`,
    `  idle_timeout: ${Math.max(5, Math.round(cfg.idleTimeoutMinutes || 30))}m`,
  ];
  for (const entry of otherEntries) out.push(...entry.lines);
  return out;
}

function buildWorkspaceBlock(
  existingLines: string[] | null,
  cfg: HubBlueprintConfig,
): string[] | null {
  const existingEntries = existingLines ? splitMapChildEntries(existingLines) : [];
  const otherEntries = existingEntries.filter((e) => e.key !== 'entry');
  if (cfg.repos.length <= 1 && otherEntries.every((e) => e.key === null) && cfg.workspaceEntry === 'primary') {
    return null;
  }
  const out: string[] = ['workspace:', `  entry: ${cfg.workspaceEntry}`];
  for (const entry of otherEntries) out.push(...entry.lines);
  return out;
}

function buildReposBlock(cfg: HubBlueprintConfig): string[] | null {
  const valid = cfg.repos.filter((r) => r.name.trim() || r.url.trim());
  if (valid.length === 0) return null;
  const out: string[] = ['repos:'];
  for (const repo of valid) {
    out.push(`  - name: ${repo.name.trim() || 'repo'}`);
    out.push(`    url: ${quoteYamlString(repo.url.trim())}`);
    // Canonical YAML key is `branch`
    out.push(`    branch: ${repo.default_branch.trim() || 'main'}`);
    if (repo.ref?.trim()) out.push(`    ref: ${repo.ref.trim()}`);
    if (repo.path?.trim() && repo.path.trim() !== repo.name.trim()) {
      out.push(`    path: ${repo.path.trim()}`);
    }
    if (repo.primary) out.push('    primary: true');
  }
  return out;
}

function buildPhaseCommandsBlock(
  key: 'build' | 'start' | 'resume',
  existingLines: string[] | null,
  commandsText: string,
): string[] | null {
  const existingEntries = existingLines ? splitMapChildEntries(existingLines) : [];
  const otherEntries = existingEntries.filter((e) => e.key !== 'commands');
  const serialized = serializeCommandSteps(commandsText);
  if (serialized.length === 0 && otherEntries.every((e) => e.key === null)) {
    return null;
  }
  const out: string[] = [`${key}:`];
  for (const entry of otherEntries) out.push(...entry.lines);
  if (serialized.length > 0) {
    out.push('  commands:');
    out.push(...serialized);
  }
  return out;
}

function buildServicesBlock(cfg: HubBlueprintConfig): string[] | null {
  const valid = cfg.services.filter((s) => s.command.trim() || s.name.trim());
  if (valid.length === 0) return null;
  const out: string[] = ['services:'];
  for (const svc of valid) {
    out.push(`  - name: ${svc.name.trim() || 'web'}`);
    if (svc.workdir.trim()) out.push(`    workdir: ${svc.workdir.trim()}`);
    if (svc.command.trim()) out.push(`    command: ${quoteYamlString(svc.command.trim())}`);
    const p = Number.parseInt(svc.port.trim(), 10);
    if (Number.isFinite(p) && p > 0 && p <= 65535) out.push(`    port: ${p}`);
    out.push(`    preview: ${svc.preview ? 'true' : 'false'}`);
    if (svc.readyUrl.trim()) out.push(`    ready_url: ${svc.readyUrl.trim()}`);
    if (svc.readyTimeout.trim()) out.push(`    ready_timeout: ${svc.readyTimeout.trim()}`);
    if (svc.preserveHost) out.push('    preserve_host: true');
  }
  return out;
}

/**
 * Applies Layer 1 Hub visual config back into litchi.yaml while preserving all
 * unknown blocks (such as `verify:`, `workspace.env_files`, or optional L2 `agent:`).
 */
export function applyHubBlueprintConfigToYaml(baseYaml: string, cfg: HubBlueprintConfig): string {
  const blocks = splitTopLevelBlocks(baseYaml);
  const existingMap = new Map<string, TopLevelBlock>();
  for (const b of blocks) {
    if (b.key) existingMap.set(b.key, b);
  }

  const targetVersion = cfg.repos.length > 1 || cfg.version === 2 ? 2 : 1;
  const nextRuntime = buildRuntimeBlock(existingMap.get('runtime')?.lines ?? null, cfg);
  const nextWorkspace = buildWorkspaceBlock(existingMap.get('workspace')?.lines ?? null, cfg);
  const nextRepos = buildReposBlock(cfg);
  const nextBuild = buildPhaseCommandsBlock('build', existingMap.get('build')?.lines ?? null, cfg.buildCommands);
  const nextStart = buildPhaseCommandsBlock('start', existingMap.get('start')?.lines ?? null, cfg.startCommands);
  const nextResume = buildPhaseCommandsBlock('resume', existingMap.get('resume')?.lines ?? null, cfg.resumeCommands);
  const nextServices = buildServicesBlock(cfg);

  const outputBlocks: string[][] = [];
  const handled = new Set<string>();

  if (!existingMap.has('version')) {
    outputBlocks.push([`version: ${targetVersion}`]);
    handled.add('version');
  }

  for (const block of blocks) {
    if (!block.key) {
      const cleaned = block.lines.filter((l) => l.trim().length > 0);
      if (cleaned.length > 0) outputBlocks.push(cleaned);
      continue;
    }

    switch (block.key) {
      case 'version':
        handled.add('version');
        outputBlocks.push([`version: ${targetVersion}`]);
        break;
      case 'runtime':
        handled.add('runtime');
        outputBlocks.push(nextRuntime);
        break;
      case 'workspace':
        handled.add('workspace');
        if (nextWorkspace) outputBlocks.push(nextWorkspace);
        break;
      case 'repos':
        handled.add('repos');
        if (nextRepos) outputBlocks.push(nextRepos);
        break;
      case 'build':
        handled.add('build');
        if (nextBuild) outputBlocks.push(nextBuild);
        break;
      case 'start':
        handled.add('start');
        if (nextStart) outputBlocks.push(nextStart);
        break;
      case 'resume':
        handled.add('resume');
        if (nextResume) outputBlocks.push(nextResume);
        break;
      case 'services':
        handled.add('services');
        if (nextServices) outputBlocks.push(nextServices);
        break;
      default: {
        // Preserve unknown blocks untouched (including `verify:` and optional L2 `agent:`)
        const trimmed = [...block.lines];
        while (trimmed.length > 0 && trimmed[trimmed.length - 1].trim() === '') trimmed.pop();
        if (trimmed.length > 0) outputBlocks.push(trimmed);
      }
    }
  }

  if (!handled.has('runtime')) outputBlocks.push(nextRuntime);
  if (!handled.has('workspace') && nextWorkspace) outputBlocks.push(nextWorkspace);
  if (!handled.has('repos') && nextRepos) outputBlocks.push(nextRepos);
  if (!handled.has('build') && nextBuild) outputBlocks.push(nextBuild);
  if (!handled.has('start') && nextStart) outputBlocks.push(nextStart);
  if (!handled.has('resume') && nextResume) outputBlocks.push(nextResume);
  if (!handled.has('services') && nextServices) outputBlocks.push(nextServices);

  return `${outputBlocks.map((b) => b.join('\n')).join('\n')}\n`;
}
