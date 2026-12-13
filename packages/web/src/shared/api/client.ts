import type { ServerInfo } from '../types/server';

const TOKEN_STORAGE_KEY = 'litchi_auth_token';
let memoryAuthToken = '';

export class APIError extends Error {
  status: number;
  body: string;
  code?: string;
  data?: Record<string, unknown>;

  constructor(
    status: number,
    message: string,
    body = '',
    code?: string,
    data?: Record<string, unknown>,
  ) {
    super(message);
    this.name = 'APIError';
    this.status = status;
    this.body = body;
    this.code = code;
    this.data = data;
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

  const envMatch = trimmed.match(/^(?:export\s+)?LITCHI_AUTH_TOKEN\s*=\s*(.+)$/m);
  if (envMatch) {
    return stripMatchingQuotes(envMatch[1].trim());
  }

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

  const hashIdx = trimmed.indexOf('#');
  if (hashIdx !== -1) {
    const fromHash = parseTokenFromParams(trimmed.slice(hashIdx + 1));
    if (fromHash.found) return fromHash.value;
  }

  const queryIdx = trimmed.indexOf('?');
  if (queryIdx !== -1) {
    const queryPart =
      hashIdx !== -1 && hashIdx > queryIdx
        ? trimmed.slice(queryIdx + 1, hashIdx)
        : trimmed.slice(queryIdx + 1);
    const fromQuery = parseTokenFromParams(queryPart);
    if (fromQuery.found) return fromQuery.value;
  }

  if (/^token=/i.test(trimmed)) {
    const fromDirect = parseTokenFromParams(trimmed);
    if (fromDirect.found) return fromDirect.value;
  }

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
    // Host-only cookie (never Domain=); wildcard previews use ticket exchange.
    if (clean) {
      document.cookie = `litchi_token=${encodeURIComponent(clean)}; path=/; SameSite=Lax`;
    } else {
      document.cookie = 'litchi_token=; path=/; max-age=0; SameSite=Lax';
    }
  } catch {
    // Ignore cookie failures in restricted contexts
  }
}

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
    // Ignore history.replaceState failures
  }

  return foundToken;
}

export function buildAutoLoginUrl(token: string, origin?: string): string {
  const baseOrigin = (
    origin || (typeof window !== 'undefined' && window.location ? window.location.origin : '')
  ).replace(/\/+$/, '');
  return `${baseOrigin}/#token=${encodeURIComponent(token.trim())}`;
}

export function syncAuthCookie(): void {
  const token = getAuthToken();
  if (token) {
    try {
      document.cookie = `litchi_token=${encodeURIComponent(token)}; path=/; SameSite=Lax`;
    } catch {
      // Ignore cookie failures
    }
  }
}

/**
 * Validates a `?return_to=` redirect target for wildcard preview SSO bounces.
 * Strictly requires a same-origin `/api/v1/previews/authorize?...` path without
 * protocol-relative prefixes, backslashes, or ASCII control characters.
 */
export function sanitizePreviewReturnTo(raw: string | null | undefined): string | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed.startsWith('/api/v1/previews/authorize?')) return null;
  if (trimmed.startsWith('//') || trimmed.startsWith('/\\') || trimmed.includes('\\')) return null;
  if (/[\u0000-\u001f\u007f]/.test(trimmed)) return null;
  try {
    const parsed = new URL(trimmed, 'http://localhost');
    if (parsed.origin !== 'http://localhost' || parsed.pathname !== '/api/v1/previews/authorize') {
      return null;
    }
    return `${parsed.pathname}${parsed.search}`;
  } catch {
    return null;
  }
}

export function getPreviewReturnToFromLocation(): string | null {
  if (typeof window === 'undefined' || !window.location) return null;
  const params = new URLSearchParams(window.location.search);
  return sanitizePreviewReturnTo(params.get('return_to'));
}

function defaultStatusMessage(status: number, statusText?: string): string {
  if (status === 401) return 'Authentication required.';
  if (status === 403) return 'Access denied.';
  if (status === 404) return 'Resource not found.';
  if (status === 409) return 'Operation conflicts with the current resource state.';
  if (status >= 500) return 'Server error. Please try again.';
  return statusText || `Request failed (HTTP ${status})`;
}

export async function request<T>(path: string, init: RequestInit = {}): Promise<T> {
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
    let code: string | undefined;
    let data: Record<string, unknown> | undefined;
    if (raw) {
      try {
        const parsed = JSON.parse(raw) as Record<string, unknown>;
        if (typeof parsed.error === 'string' && parsed.error) {
          msg = parsed.error;
        } else if (typeof parsed.message === 'string' && parsed.message) {
          msg = parsed.message;
        } else {
          msg = raw;
        }
        if (typeof parsed.code === 'string') {
          code = parsed.code;
        }
        data = parsed;
      } catch {
        msg = raw;
      }
    }
    throw new APIError(res.status, msg, raw, code, data);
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

export function wsOrigin(): string {
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  return `${proto}//${window.location.host}`;
}

export const sharedApi = {
  health: () => request<{ ok: boolean; version?: string; commit?: string }>('/api/v1/health'),
  getServerInfo: () => request<ServerInfo>('/api/v1/server/info'),
};
