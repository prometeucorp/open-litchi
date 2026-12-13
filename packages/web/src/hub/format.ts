import type { Environment, EnvironmentState, Node, Project, ProjectRepo } from './types';

export const DNS_SLUG_REGEX = /^[a-z0-9](?:[a-z0-9-]{0,55}[a-z0-9])?$/;
export const MAX_ENV_SLUG_LEN = 57;

export function validateEnvironmentSlug(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null; // Optional — server auto-generates
  if (trimmed.length > MAX_ENV_SLUG_LEN) {
    return `Slug must be ${MAX_ENV_SLUG_LEN} characters or fewer (for wildcard DNS labels).`;
  }
  if (!DNS_SLUG_REGEX.test(trimmed)) {
    return 'Slug must use lowercase letters, numbers, and hyphens (cannot start or end with a hyphen).';
  }
  return null;
}

export function isEnvironmentActive(state: EnvironmentState): boolean {
  return state === 'creating' || state === 'running' || state === 'resuming' || state === 'hibernating';
}

export function isEnvironmentDestroyed(state: EnvironmentState): boolean {
  return state === 'destroyed' || state === 'destroying';
}

const ENV_SORT_PRIORITY: Record<EnvironmentState, number> = {
  running: 0,
  creating: 1,
  resuming: 2,
  hibernating: 3,
  hibernated: 4,
  error: 5,
  destroying: 6,
  destroyed: 7,
};

export function sortEnvironments(envs: Environment[]): Environment[] {
  return [...envs].sort((a, b) => {
    const pa = ENV_SORT_PRIORITY[a.state] ?? 99;
    const pb = ENV_SORT_PRIORITY[b.state] ?? 99;
    if (pa !== pb) return pa - pb;
    const ta = Date.parse(a.last_activity_at || a.updated_at || a.created_at) || 0;
    const tb = Date.parse(b.last_activity_at || b.updated_at || b.created_at) || 0;
    return tb - ta;
  });
}

export function environmentDisplayName(env: Environment): string {
  if (env.name && env.name.trim()) return env.name.trim();
  if (env.slug && env.slug.trim()) return env.slug.trim();
  return `env-${env.id.slice(0, 8)}`;
}

export function projectReposList(project: Project | null | undefined): ProjectRepo[] {
  if (!project) return [];
  if (Array.isArray(project.repos) && project.repos.length > 0) {
    return project.repos;
  }
  if (project.repo_url && project.repo_url.trim()) {
    const fallbackName =
      project.name
        .trim()
        .toLowerCase()
        .replace(/[^a-z0-9._-]+/g, '-')
        .replace(/^-+|-+$/g, '') || 'repo';
    return [
      {
        name: fallbackName,
        url: project.repo_url.trim(),
        default_branch: project.default_branch || 'main',
        primary: true,
      },
    ];
  }
  return [];
}

export function nodeActiveEnvironmentCount(node: Node): number {
  const caps = node.capabilities;
  if (typeof caps?.active_environments === 'number') {
    return caps.active_environments;
  }
  return caps?.active_sessions ?? 0;
}

export function isCloudNode(node: Node): boolean {
  const kind = (node.provider_kind || node.capabilities?.provider_kind || '').toLowerCase();
  if (kind === 'cloud') return true;
  if (node.capabilities?.elastic_capacity) return true;
  const drv = (node.provider || node.capabilities?.driver || '').toLowerCase();
  return drv !== '' && drv !== 'incus' && drv !== 'mock';
}

export function nodeDriverLabel(node: Node): string {
  const raw = (node.provider || node.capabilities?.provider || node.capabilities?.driver || 'incus').toLowerCase();
  if (raw === 'incus') return 'Incus';
  if (raw === 'fly') return 'Fly.io';
  if (raw === 'sprites') return 'Sprites';
  if (raw === 'mock') return 'Mock';
  return raw;
}
