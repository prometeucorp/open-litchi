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
  if (!bytes || bytes <= 0) return '0 B';
  const units = ['B', 'KB', 'MB', 'GB'];
  let idx = 0;
  let val = bytes;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx++;
  }
  return `${val >= 10 || idx === 0 ? val.toFixed(0) : val.toFixed(1)} ${units[idx]}`;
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
  if (!iso) return 'nunca';
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return '—';
  const diffSec = Math.max(0, Math.floor((nowMs - t) / 1000));
  if (diffSec < 5) return 'agora';
  if (diffSec < 60) return `há ${diffSec}s`;
  const mins = Math.floor(diffSec / 60);
  if (mins < 60) return `há ${mins}m`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `há ${hours}h`;
  const days = Math.floor(hours / 24);
  return `há ${days}d`;
}

export function formatClock(iso?: string | null): string {
  if (!iso) return '--:--:--';
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return '--:--:--';
  return d.toLocaleTimeString('pt-BR', {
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
  return firstLine || `Sessão ${session.id.slice(0, 8)}`;
}

export interface HumanRequestInfo {
  requestId: string;
  question: string;
  reason: string;
  needsBrowserTakeover: boolean;
  seq: number;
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
    return {
      requestId: reqId,
      question: pickString(obj, ['question', 'message', 'prompt', 'text']) || 'O agente aguarda sua entrada para continuar.',
      reason: pickString(obj, ['reason', 'context', 'detail']),
      needsBrowserTakeover: Boolean(obj.needs_browser_takeover ?? obj.needsBrowserTakeover ?? false),
      seq: ev.seq,
    };
  }
  if (pendingRequestId) {
    return {
      requestId: pendingRequestId,
      question: 'O agente pausou e aguarda uma resposta ou ação humana para prosseguir.',
      reason: '',
      needsBrowserTakeover: false,
      seq: 0,
    };
  }
  return null;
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
      return 'Automação';
    default:
      return triggerType || 'UI';
  }
}

