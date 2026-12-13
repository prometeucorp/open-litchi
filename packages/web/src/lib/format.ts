import type { Session, SessionEvent, SessionState } from '../types/api';

export function formatMemMB(mb: number | undefined | null): string {
  if (!mb || mb <= 0) return '0 GB';
  if (mb >= 1024) {
    const gb = mb / 1024;
    return `${gb % 1 === 0 ? gb.toFixed(0) : gb.toFixed(1)} GB`;
  }
  return `${Math.round(mb)} MB`;
}

export function formatBytes(bytes: number | undefined | null): string {
  if (!bytes || bytes <= 0 || !Number.isFinite(bytes)) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB', 'TB'];
  let idx = 0;
  let val = bytes;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  if (idx === 0) return `${Math.round(val)} B`;
  return `${val >= 100 ? val.toFixed(0) : val.toFixed(1)} ${units[idx]}`;
}

export function formatElapsed(
  startedAt?: string | null,
  finishedAt?: string | null,
  createdAt?: string | null,
  nowMs: number = Date.now(),
): string {
  const startRaw = startedAt || createdAt;
  if (!startRaw) return '—';
  const startMs = Date.parse(startRaw);
  if (Number.isNaN(startMs)) return '—';
  const endMs = finishedAt ? Date.parse(finishedAt) : nowMs;
  const diffSec = Math.max(0, Math.floor((endMs - startMs) / 1000));

  if (diffSec < 60) return `${diffSec}s`;
  const mins = Math.floor(diffSec / 60);
  const secs = diffSec % 60;
  if (mins < 60) return `${mins}m ${secs.toString().padStart(2, '0')}s`;
  const hours = Math.floor(mins / 60);
  const remMins = mins % 60;
  return `${hours}h ${remMins.toString().padStart(2, '0')}m`;
}

export function formatRelativeTime(iso?: string | null, nowMs: number = Date.now()): string {
  if (!iso) return 'never';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '—';
  const diffSec = Math.max(0, Math.floor((nowMs - t) / 1000));
  if (diffSec < 10) return 'just now';
  if (diffSec < 60) return `${diffSec}s ago`;
  const mins = Math.floor(diffSec / 60);
  if (mins < 60) return `${mins}m ago`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours}h ago`;
  const days = Math.floor(hours / 24);
  return `${days}d ago`;
}

export function formatClock(iso?: string | null): string {
  if (!iso) return '--:--:--';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '--:--:--';
  return d.toLocaleTimeString('en-US', {
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
    hour12: false,
  });
}

export function parsePayloadObject(payload: unknown): Record<string, unknown> {
  if (payload && typeof payload === 'object' && !Array.isArray(payload)) {
    return payload as Record<string, unknown>;
  }
  if (typeof payload === 'string') {
    try {
      const parsed = JSON.parse(payload);
      if (parsed && typeof parsed === 'object' && !Array.isArray(parsed)) {
        return parsed as Record<string, unknown>;
      }
      return { text: payload };
    } catch {
      return { text: payload };
    }
  }
  return {};
}

export function pickString(obj: Record<string, unknown>, keys: string[]): string {
  for (const key of keys) {
    const val = obj[key];
    if (typeof val === 'string' && val.trim().length > 0) {
      return val;
    }
  }
  return '';
}

export function isSessionActive(state: SessionState): boolean {
  return (
    state === 'queued' ||
    state === 'provisioning' ||
    state === 'running' ||
    state === 'needs_human' ||
    state === 'verifying'
  );
}

export function isSessionTerminal(state: SessionState): boolean {
  return state === 'destroyed' || state === 'completed' || state === 'failed';
}

const STATE_PRIORITY: Record<SessionState, number> = {
  needs_human: 0,
  running: 1,
  verifying: 2,
  provisioning: 3,
  queued: 4,
  ready_for_review: 5,
  hibernated: 6,
  failed: 7,
  completed: 8,
  destroyed: 9,
};

export function sortSessionsATC(sessions: Session[]): Session[] {
  return [...sessions].sort((a, b) => {
    const pa = STATE_PRIORITY[a.state] ?? 99;
    const pb = STATE_PRIORITY[b.state] ?? 99;
    if (pa !== pb) return pa - pb;
    return Date.parse(b.created_at) - Date.parse(a.created_at);
  });
}

export function sessionDisplayTitle(session: Session): string {
  if (session.title && session.title.trim()) return session.title.trim();
  const firstLine = (session.prompt || '').split('\n')[0]?.trim() || '';
  if (firstLine.length > 72) return `${firstLine.slice(0, 72)}…`;
  return firstLine || `Session ${session.id.slice(0, 8)}`;
}

export interface HumanRequestInfo {
  requestId: string;
  question: string;
  reason: string;
  needsBrowserTakeover: boolean;
  seq: number;
  kind?: string;
  provider?: string;
  authUrl?: string;
  attempt?: number;
  previousError?: string;
}

export function sanitizeHttpsUrl(raw: string): string | undefined {
  const trimmed = raw.trim();
  if (!trimmed || !/^https:\/\//i.test(trimmed) || /[\s\u0000-\u001f\u007f]/.test(trimmed)) {
    return undefined;
  }
  try {
    const parsed = new URL(trimmed);
    if (parsed.protocol !== 'https:' || !parsed.hostname) {
      return undefined;
    }
    return trimmed;
  } catch {
    return undefined;
  }
}

export function parseHumanRequestPayload(
  payload: unknown,
  fallbackRequestId?: string,
  seq = 0,
): HumanRequestInfo {
  const obj = parsePayloadObject(payload);
  const reqId = pickString(obj, ['request_id', 'requestId', 'id']) || fallbackRequestId || '';
  const kind = pickString(obj, ['kind']) || undefined;
  const provider = pickString(obj, ['provider']) || undefined;
  const rawAuthUrl = pickString(obj, ['auth_url', 'authUrl']);
  const authUrl = rawAuthUrl ? sanitizeHttpsUrl(rawAuthUrl) : undefined;

  let attempt: number | undefined;
  if (typeof obj.attempt === 'number' && Number.isFinite(obj.attempt) && obj.attempt > 0) {
    attempt = Math.floor(obj.attempt);
  } else if (typeof obj.attempt === 'string' && obj.attempt.trim()) {
    const parsedAttempt = Number(obj.attempt.trim());
    if (Number.isFinite(parsedAttempt) && parsedAttempt > 0) {
      attempt = Math.floor(parsedAttempt);
    }
  }

  const previousError = pickString(obj, ['previous_error', 'previousError']) || undefined;

  return {
    requestId: reqId,
    question:
      pickString(obj, ['question', 'message', 'prompt', 'text']) ||
      'The agent is waiting for your input to continue.',
    reason: pickString(obj, ['reason', 'context', 'detail']),
    needsBrowserTakeover: Boolean(obj.needs_browser_takeover ?? obj.needsBrowserTakeover ?? false),
    seq,
    kind,
    provider,
    authUrl,
    attempt,
    previousError,
  };
}

export function extractLatestHumanRequest(
  events: SessionEvent[],
  pendingRequestId?: string,
): HumanRequestInfo | null {
  for (let i = events.length - 1; i >= 0; i--) {
    const ev = events[i];
    if (ev.type !== 'human_request') continue;
    const obj = parsePayloadObject(ev.payload);
    const reqId = pickString(obj, ['request_id', 'requestId', 'id']) || pendingRequestId || '';
    if (pendingRequestId && reqId && reqId !== pendingRequestId) {
      continue;
    }
    return parseHumanRequestPayload(obj, pendingRequestId, ev.seq);
  }
  if (pendingRequestId) {
    return {
      requestId: pendingRequestId,
      question: 'The agent paused and needs your input to continue.',
      reason: '',
      needsBrowserTakeover: false,
      seq: 0,
    };
  }
  return null;
}

const HTTPS_URL_PATTERN = /https:\/\/[^\s<>"'`]+/gi;

function trimTrailingUrlPunctuation(candidate: string): { url: string; trailing: string } {
  let url = candidate;
  let trailing = '';

  while (url.length > 'https://'.length) {
    const last = url[url.length - 1];
    if (last === '.' || last === ',' || last === ';' || last === ':' || last === '!' || last === '?') {
      trailing = last + trailing;
      url = url.slice(0, -1);
      continue;
    }
    if (last === ')') {
      const opens = (url.match(/\(/g) || []).length;
      const closes = (url.match(/\)/g) || []).length;
      if (closes > opens) {
        trailing = last + trailing;
        url = url.slice(0, -1);
        continue;
      }
    }
    if (last === ']') {
      const opens = (url.match(/\[/g) || []).length;
      const closes = (url.match(/\]/g) || []).length;
      if (closes > opens) {
        trailing = last + trailing;
        url = url.slice(0, -1);
        continue;
      }
    }
    break;
  }

  return { url, trailing };
}

export function splitTextWithHttpsLinks(text: string): Array<{ text: string; href?: string }> {
  if (!text) return [];
  const segments: Array<{ text: string; href?: string }> = [];
  const re = new RegExp(HTTPS_URL_PATTERN.source, 'gi');
  let lastIndex = 0;

  const pushPlain = (chunk: string) => {
    if (!chunk) return;
    const prev = segments[segments.length - 1];
    if (prev && !prev.href) {
      prev.text += chunk;
    } else {
      segments.push({ text: chunk });
    }
  };

  let match: RegExpExecArray | null;
  while ((match = re.exec(text)) !== null) {
    const matchStart = match.index;
    if (matchStart > lastIndex) {
      pushPlain(text.slice(lastIndex, matchStart));
    }

    const raw = match[0];
    const { url, trailing } = trimTrailingUrlPunctuation(raw);
    const validHref = sanitizeHttpsUrl(url);
    if (validHref) {
      segments.push({ text: url, href: validHref });
      if (trailing) {
        pushPlain(trailing);
      }
    } else {
      pushPlain(raw);
    }

    lastIndex = matchStart + raw.length;
  }

  if (lastIndex < text.length) {
    pushPlain(text.slice(lastIndex));
  }

  return segments;
}

export function previewUrl(sessionId: string, vmPort: number, path?: string): string {
  if (path && path.startsWith('/preview/')) return path;
  return `/preview/${encodeURIComponent(sessionId)}/${vmPort}/`;
}

export function artifactUrl(artifactId: string, url?: string): string {
  if (url && url.startsWith('/api/v1/artifacts/')) return url;
  return `/api/v1/artifacts/${encodeURIComponent(artifactId)}`;
}

export function formatUSD(amount: number | undefined | null): string {
  const v = typeof amount === 'number' && Number.isFinite(amount) ? amount : 0;
  if (v > 0 && v < 0.01) return `$${v.toFixed(4)}`;
  return `$${v.toFixed(2)}`;
}

export function parseAutomationConfig(auto: {
  config?: Record<string, unknown>;
  config_json?: unknown;
}): Record<string, unknown> {
  if (auto.config && typeof auto.config === 'object') {
    return auto.config;
  }
  return parsePayloadObject(auto.config_json);
}

export function triggerBadgeLabel(triggerType?: string): string {
  switch (triggerType) {
    case 'cron':
      return 'Cron';
    case 'github_issue':
      return 'GitHub Issue';
    case 'github_pr_comment':
      return 'GitHub PR';
    case 'webhook':
      return 'Webhook';
    case 'manual_trigger':
      return 'Automation';
    default:
      return triggerType || 'UI';
  }
}

