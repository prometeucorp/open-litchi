import type {
  Automation,
  BuildSnapshotRequest,
  CreateAutomationRequest,
  CreateNodeEnrollmentRequest,
  CreateNotificationRequest,
  CreatePRRequest,
  CreatePRResponse,
  CreateProjectRequest,
  CreateSecretRequest,
  CreateSessionRequest,
  Node,
  NodeActionResponse,
  NodeEnrollmentResponse,
  NotificationChannel,
  Project,
  ProvisionSSHRequest,
  ProvisionSSHStartResponse,
  SSHProvisionJob,
  SecretMeta,
  SendMessageRequest,
  ServerInfo,
  Session,
  SessionDetailResponse,
  SessionDiffResponse,
  SessionEvent,
  Snapshot,
  TakeoverRequest,
  UpdateAutomationRequest,
  UpdateNodeBaseImageRequest,
  UpdateNodeRequest,
  UpdateProjectRequest,
} from '../types/api';

const TOKEN_STORAGE_KEY = 'litchi_auth_token';
let memoryAuthToken = '';

export class APIError extends Error {
  status: number;
  body: string;

  constructor(status: number, message: string, body = '') {
    super(message);
    this.name = 'APIError';
    this.status = status;
    this.body = body;
  }
}

function safeDecodeURIComponent(value: string): string {
  try {
    return decodeURIComponent(value);
  } catch {
    return value;
  }
}

function stripMatchingQuotes(value: string): string {
  if (
    value.length >= 2 &&
    ((value.startsWith('"') && value.endsWith('"')) ||
      (value.startsWith("'") && value.endsWith("'")))
  ) {
    return value.slice(1, -1).trim();
  }
  return value;
}

function parseTokenFromParams(paramStr: string): { found: boolean; value: string } {
  const segments = paramStr.split('&');
  for (const segment of segments) {
    if (!segment) continue;
    const eqIdx = segment.indexOf('=');
    if (eqIdx === -1) continue;
    const key = safeDecodeURIComponent(segment.slice(0, eqIdx)).trim();
    if (key === 'token') {
      const value = safeDecodeURIComponent(segment.slice(eqIdx + 1)).trim();
      return { found: true, value };
    }
  }
  return { found: false, value: '' };
}

export function extractTokenInput(raw: string): string {
  const trimmed = raw.trim();
  if (!trimmed) return '';

  // Support LITCHI_AUTH_TOKEN=... (with optional `export ` prefix and optional quotes)
  const envMatch = trimmed.match(/^(?:export\s+)?LITCHI_AUTH_TOKEN\s*=\s*(.+)$/m);
  if (envMatch) {
    return stripMatchingQuotes(envMatch[1].trim());
  }

  // Support full URLs (even if prefixed with e.g. "Open: http://...")
  const urlMatch = trimmed.match(/https?:\/\/\S+/i);
  if (urlMatch) {
    try {
      const parsed = new URL(urlMatch[0]);
      if (parsed.hash.startsWith('#')) {
        const fromHash = parseTokenFromParams(parsed.hash.slice(1));
        if (fromHash.found) return fromHash.value;
      }
      if (parsed.search.startsWith('?')) {
        const fromQuery = parseTokenFromParams(parsed.search.slice(1));
        if (fromQuery.found) return fromQuery.value;
      }
    } catch {
      // Fall through to manual hash/query parsing
    }
  }

  // Support bare fragments or host/path strings containing #token=...
  const hashIdx = trimmed.indexOf('#');
  if (hashIdx !== -1) {
    const fromHash = parseTokenFromParams(trimmed.slice(hashIdx + 1));
    if (fromHash.found) return fromHash.value;
  }

  // Support query strings containing ?token=...
  const queryIdx = trimmed.indexOf('?');
  if (queryIdx !== -1) {
    const queryPart =
      hashIdx !== -1 && hashIdx > queryIdx
        ? trimmed.slice(queryIdx + 1, hashIdx)
        : trimmed.slice(queryIdx + 1);
    const fromQuery = parseTokenFromParams(queryPart);
    if (fromQuery.found) return fromQuery.value;
  }

  // Support `token=...` pasted without leading `#` or `?`
  if (/^token=/i.test(trimmed)) {
    const fromDirect = parseTokenFromParams(trimmed);
    if (fromDirect.found) return fromDirect.value;
  }

  // Support `Bearer <token>` header value
  const bearerMatch = trimmed.match(/^Bearer\s+(\S+)$/i);
  if (bearerMatch) {
    return bearerMatch[1].trim();
  }

  return trimmed;
}

export function getAuthToken(): string {
  try {
    return window.localStorage.getItem(TOKEN_STORAGE_KEY) ?? '';
  } catch {
    return memoryAuthToken;
  }
}

export function setAuthToken(token: string): void {
  const clean = token.trim();
  memoryAuthToken = clean;
  try {
    if (clean) {
      window.localStorage.setItem(TOKEN_STORAGE_KEY, clean);
    } else {
      window.localStorage.removeItem(TOKEN_STORAGE_KEY);
    }
  } catch {
    // Ignore localStorage failures in restricted contexts
  }
  try {
    if (clean) {
      document.cookie = `litchi_token=${encodeURIComponent(clean)}; path=/; SameSite=Lax`;
    } else {
      document.cookie = 'litchi_token=; path=/; max-age=0; SameSite=Lax';
    }
  } catch {
    // Ignore cookie failures in restricted contexts
  }
}

// Consume #token=... (or #a=1&token=...) from the URL hash, persist it, and strip it from the URL bar
export function consumeHashToken(): string | null {
  if (typeof window === 'undefined' || !window.location) {
    return null;
  }
  const rawHash = window.location.hash;
  if (!rawHash || rawHash.length <= 1) {
    return null;
  }

  const segments = rawHash.slice(1).split('&');
  let foundToken = '';
  const remaining: string[] = [];

  for (const segment of segments) {
    if (!segment) continue;
    const eqIdx = segment.indexOf('=');
    if (eqIdx !== -1) {
      const key = safeDecodeURIComponent(segment.slice(0, eqIdx)).trim();
      if (key === 'token') {
        const decoded = safeDecodeURIComponent(segment.slice(eqIdx + 1)).trim();
        if (decoded && !foundToken) {
          foundToken = decoded;
        }
        continue;
      }
    }
    remaining.push(segment);
  }

  if (!foundToken) {
    return null;
  }

  setAuthToken(foundToken);

  try {
    const nextHash = remaining.length > 0 ? `#${remaining.join('&')}` : '';
    const nextUrl = `${window.location.pathname}${window.location.search}${nextHash}`;
    window.history.replaceState(null, '', nextUrl);
  } catch {
    // Ignore history.replaceState failures in restricted contexts
  }

  return foundToken;
}

export function buildAutoLoginUrl(token: string, origin?: string): string {
  const baseOrigin = (
    origin || (typeof window !== 'undefined' && window.location ? window.location.origin : '')
  ).replace(/\/+$/, '');
  return `${baseOrigin}/#token=${encodeURIComponent(token.trim())}`;
}

// Keep cookie synced on load if a token was previously persisted
export function syncAuthCookie(): void {
  const token = getAuthToken();
  if (token) {
    try {
      document.cookie = `litchi_token=${encodeURIComponent(token)}; path=/; SameSite=Lax`;
    } catch {
      // Ignore cookie failures in restricted contexts
    }
  }
}

function defaultStatusMessage(status: number, statusText?: string): string {
  if (status === 401) return 'Authentication required.';
  if (status === 403) return 'Access denied.';
  if (status === 404) return 'Resource not found.';
  if (status >= 500) return 'Server error. Please try again.';
  return statusText || `Request failed (HTTP ${status})`;
}

async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
  const headers = new Headers(init.headers);
  if (init.body && !headers.has('Content-Type')) {
    headers.set('Content-Type', 'application/json');
  }
  const token = getAuthToken();
  if (token && !headers.has('Authorization')) {
    headers.set('Authorization', `Bearer ${token}`);
  }

  let res: Response;
  try {
    res = await fetch(path, {
      ...init,
      headers,
      credentials: 'same-origin',
    });
  } catch {
    throw new APIError(0, 'Unable to reach the server. Check your connection.');
  }

  if (!res.ok) {
    const raw = await res.text().catch(() => '');
    let msg = defaultStatusMessage(res.status, res.statusText);
    if (raw) {
      try {
        const parsed = JSON.parse(raw) as { error?: string; message?: string };
        msg = parsed.error || parsed.message || raw;
      } catch {
        msg = raw;
      }
    }
    throw new APIError(res.status, msg, raw);
  }

  if (res.status === 204) {
    return undefined as T;
  }

  const text = await res.text();
  if (!text) {
    return undefined as T;
  }
  return JSON.parse(text) as T;
}

export const api = {
  health: () => request<{ ok: boolean; version?: string; commit?: string }>('/api/v1/health'),

  getServerInfo: () => request<ServerInfo>('/api/v1/server/info'),

  listNodes: () => request<Node[]>('/api/v1/nodes'),

  createNodeEnrollment: (body: CreateNodeEnrollmentRequest) =>
    request<NodeEnrollmentResponse>('/api/v1/nodes/enrollments', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteNode: (id: string, force = false) =>
    request<{ ok: boolean }>(
      `/api/v1/nodes/${encodeURIComponent(id)}${force ? '?force=true' : ''}`,
      { method: 'DELETE' },
    ),

  updateNode: (id: string, body: UpdateNodeRequest = {}) =>
    request<NodeActionResponse>(`/api/v1/nodes/${encodeURIComponent(id)}/update`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  updateNodeBaseImage: (id: string, body: UpdateNodeBaseImageRequest = {}) =>
    request<NodeActionResponse>(`/api/v1/nodes/${encodeURIComponent(id)}/update-base-image`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  provisionSSH: (body: ProvisionSSHRequest) =>
    request<ProvisionSSHStartResponse>('/api/v1/nodes/provision-ssh', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  getSSHProvisionJob: (jobId: string) =>
    request<SSHProvisionJob>(`/api/v1/nodes/provision-ssh/${encodeURIComponent(jobId)}`),

  listProjects: () => request<Project[]>('/api/v1/projects'),

  createProject: (body: CreateProjectRequest) =>
    request<Project>('/api/v1/projects', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  updateProject: (projectId: string, body: UpdateProjectRequest) =>
    request<Project>(`/api/v1/projects/${encodeURIComponent(projectId)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),

  listProjectSnapshots: (projectId: string) =>
    request<Snapshot[]>(`/api/v1/projects/${encodeURIComponent(projectId)}/snapshots`),

  buildProjectSnapshot: (projectId: string, body: BuildSnapshotRequest = {}) =>
    request<Snapshot>(`/api/v1/projects/${encodeURIComponent(projectId)}/snapshots/build`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteSnapshot: (snapshotId: string) =>
    request<void>(`/api/v1/snapshots/${encodeURIComponent(snapshotId)}`, {
      method: 'DELETE',
    }),

  listSessions: () => request<Session[]>('/api/v1/sessions'),

  createSession: (body: CreateSessionRequest) =>
    request<Session>('/api/v1/sessions', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  getSession: (id: string) =>
    request<SessionDetailResponse>(`/api/v1/sessions/${encodeURIComponent(id)}`),

  listSessionEvents: (id: string, afterSeq = 0) =>
    request<SessionEvent[]>(
      `/api/v1/sessions/${encodeURIComponent(id)}/events?after_seq=${afterSeq}`,
    ),

  sendMessage: (id: string, body: SendMessageRequest) =>
    request<unknown>(`/api/v1/sessions/${encodeURIComponent(id)}/messages`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  setTakeover: (id: string, body: TakeoverRequest) =>
    request<unknown>(`/api/v1/sessions/${encodeURIComponent(id)}/takeover`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  hibernateSession: (id: string) =>
    request<Session | { ok?: boolean; session?: Session }>(
      `/api/v1/sessions/${encodeURIComponent(id)}/hibernate`,
      { method: 'POST' },
    ),

  resumeSession: (id: string) =>
    request<Session | { ok?: boolean; session?: Session }>(
      `/api/v1/sessions/${encodeURIComponent(id)}/resume`,
      { method: 'POST' },
    ),

  createSessionPR: (id: string, body: CreatePRRequest = {}) =>
    request<CreatePRResponse>(`/api/v1/sessions/${encodeURIComponent(id)}/pr`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  stopSession: (id: string) =>
    request<unknown>(`/api/v1/sessions/${encodeURIComponent(id)}/stop`, {
      method: 'POST',
    }),

  deleteSession: (id: string) =>
    request<void>(`/api/v1/sessions/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  getSessionDiff: (id: string) =>
    request<SessionDiffResponse>(`/api/v1/sessions/${encodeURIComponent(id)}/diff`),

  listSecrets: () => request<SecretMeta[]>('/api/v1/secrets'),

  createSecret: (body: CreateSecretRequest) =>
    request<SecretMeta>('/api/v1/secrets', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteSecret: (id: string) =>
    request<void>(`/api/v1/secrets/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  listAutomations: () => request<Automation[]>('/api/v1/automations'),

  createAutomation: (body: CreateAutomationRequest) =>
    request<Automation>('/api/v1/automations', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  updateAutomation: (id: string, body: UpdateAutomationRequest) =>
    request<Automation>(`/api/v1/automations/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),

  deleteAutomation: (id: string) =>
    request<void>(`/api/v1/automations/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  triggerAutomation: (id: string) =>
    request<Session | { session?: Session; ok?: boolean }>(
      `/api/v1/automations/${encodeURIComponent(id)}/trigger`,
      { method: 'POST' },
    ),

  listNotifications: () => request<NotificationChannel[]>('/api/v1/notifications'),

  createNotification: (body: CreateNotificationRequest) =>
    request<NotificationChannel>('/api/v1/notifications', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteNotification: (id: string) =>
    request<void>(`/api/v1/notifications/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  testNotification: (id: string) =>
    request<{ ok?: boolean; message?: string }>(
      `/api/v1/notifications/${encodeURIComponent(id)}/test`,
      { method: 'POST' },
    ),
};

function wsOrigin(): string {
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  return `${proto}//${window.location.host}`;
}

export function buildEventsWsUrl(sessionId: string, afterSeq = 0): string {
  const qs = afterSeq > 0 ? `?after_seq=${afterSeq}` : '';
  return `${wsOrigin()}/ws/sessions/${encodeURIComponent(sessionId)}/events${qs}`;
}

export function buildTerminalWsUrl(sessionId: string, cols: number, rows: number): string {
  return `${wsOrigin()}/ws/sessions/${encodeURIComponent(sessionId)}/terminal?cols=${cols}&rows=${rows}`;
}

export function buildVncWsUrl(sessionId: string): string {
  return `${wsOrigin()}/ws/sessions/${encodeURIComponent(sessionId)}/vnc`;
}

export function buildSSHProvisionStreamUrl(jobId: string): string {
  syncAuthCookie();
  return `/api/v1/nodes/provision-ssh/${encodeURIComponent(jobId)}/stream`;
}
