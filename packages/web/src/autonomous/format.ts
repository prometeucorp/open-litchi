import { parsePayloadObject, pickString, sanitizeHttpsUrl } from '../shared/lib/format';
import type { AgentRun, AgentRunState, RunEvent } from './types';

export function isRunActive(state: AgentRunState): boolean {
  return (
    state === 'queued' ||
    state === 'provisioning' ||
    state === 'running' ||
    state === 'needs_human' ||
    state === 'verifying'
  );
}

export function isRunTerminal(state: AgentRunState): boolean {
  return state === 'completed' || state === 'failed' || state === 'cancelled';
}

const RUN_STATE_PRIORITY: Record<AgentRunState, number> = {
  needs_human: 0,
  running: 1,
  verifying: 2,
  provisioning: 3,
  queued: 4,
  ready_for_review: 5,
  failed: 6,
  completed: 7,
  cancelled: 8,
};

export function sortRunsATC(runs: AgentRun[]): AgentRun[] {
  return [...runs].sort((a, b) => {
    const pa = RUN_STATE_PRIORITY[a.state] ?? 99;
    const pb = RUN_STATE_PRIORITY[b.state] ?? 99;
    if (pa !== pb) return pa - pb;
    return Date.parse(b.created_at) - Date.parse(a.created_at);
  });
}

export function runDisplayTitle(run: AgentRun): string {
  if (run.title && run.title.trim()) return run.title.trim();
  const firstLine = (run.prompt || '').split('\n')[0]?.trim() || '';
  if (firstLine.length > 72) return `${firstLine.slice(0, 72)}…`;
  return firstLine || `Run ${run.id.slice(0, 8)}`;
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
  events: RunEvent[],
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
      if (trailing) pushPlain(trailing);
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
