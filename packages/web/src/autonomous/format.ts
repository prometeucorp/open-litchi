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

export type CanonicalCLIAdapter = 'claude-code' | 'antigravity' | 'codex' | 'opencode';

export interface CodingAgentMeta {
  adapter: string;
  label: string;
  shortLabel: string;
  badgeClass: string;
  liveBadgeClass: string;
  accentTextClass: string;
  dotClass: string;
}

export function normalizeCLIAdapter(raw?: string, fallback = 'claude-code'): string {
  const lower = (raw || '').trim().toLowerCase();
  if (!lower) return fallback;
  if (lower === 'claude-code' || lower === 'claude' || lower.includes('claude')) {
    return 'claude-code';
  }
  if (lower === 'antigravity' || lower === 'agy' || lower.includes('antigravity')) {
    return 'antigravity';
  }
  if (lower === 'codex' || lower.includes('codex')) {
    return 'codex';
  }
  if (lower === 'opencode' || lower === 'open-code' || lower.includes('opencode')) {
    return 'opencode';
  }
  return lower;
}

const CODING_AGENT_META: Record<CanonicalCLIAdapter, CodingAgentMeta> = {
  'claude-code': {
    adapter: 'claude-code',
    label: 'Claude Code',
    shortLabel: 'Claude',
    badgeClass: 'border-status-attention/30 bg-status-attention-soft text-status-attention',
    liveBadgeClass:
      'border-status-attention/55 bg-status-attention-soft text-status-attention ring-1 ring-status-attention/20',
    accentTextClass: 'text-status-attention',
    dotClass: 'bg-status-attention',
  },
  antigravity: {
    adapter: 'antigravity',
    label: 'Antigravity',
    shortLabel: 'Antigravity',
    badgeClass: 'border-status-paused/35 bg-status-paused-soft text-status-paused',
    liveBadgeClass:
      'border-status-paused/60 bg-status-paused-soft text-status-paused ring-1 ring-status-paused/25',
    accentTextClass: 'text-status-paused',
    dotClass: 'bg-status-paused',
  },
  codex: {
    adapter: 'codex',
    label: 'Codex',
    shortLabel: 'Codex',
    badgeClass: 'border-status-success/30 bg-status-success-soft text-status-success',
    liveBadgeClass:
      'border-status-success/55 bg-status-success-soft text-status-success ring-1 ring-status-success/20',
    accentTextClass: 'text-status-success',
    dotClass: 'bg-status-success',
  },
  opencode: {
    adapter: 'opencode',
    label: 'OpenCode',
    shortLabel: 'OpenCode',
    badgeClass: 'border-status-info/30 bg-status-info-soft text-status-info',
    liveBadgeClass:
      'border-status-info/55 bg-status-info-soft text-status-info ring-1 ring-status-info/20',
    accentTextClass: 'text-status-info',
    dotClass: 'bg-status-info',
  },
};

export function getCodingAgentMeta(raw?: string): CodingAgentMeta {
  const canonical = normalizeCLIAdapter(raw);
  if (canonical in CODING_AGENT_META) {
    return CODING_AGENT_META[canonical as CanonicalCLIAdapter];
  }
  const formatted = canonical.charAt(0).toUpperCase() + canonical.slice(1);
  return {
    adapter: canonical,
    label: formatted,
    shortLabel: formatted,
    badgeClass: 'border-line bg-elevated text-ink-secondary',
    liveBadgeClass: 'border-line-strong bg-elevated text-ink ring-1 ring-line',
    accentTextClass: 'text-ink-secondary',
    dotClass: 'bg-ink-muted',
  };
}

export function formatCodingAgentLabel(raw?: string): string {
  return getCodingAgentMeta(raw).label;
}

export function formatCodingAgentShortLabel(raw?: string): string {
  return getCodingAgentMeta(raw).shortLabel;
}

export interface DetectedTurnAgent {
  adapter: string;
  label: string;
  shortLabel: string;
  model?: string;
}

export interface RunAgentDetection {
  bySeq: Map<number, DetectedTurnAgent>;
  latest: DetectedTurnAgent;
  effective: DetectedTurnAgent;
  historicalAdapters: string[];
}

function detectSessionFromLogPayload(
  obj: Record<string, unknown>,
): { adapter?: string; model?: string; isExplicitInit: boolean } {
  const threadObj =
    obj.thread && typeof obj.thread === 'object' && !Array.isArray(obj.thread)
      ? (obj.thread as Record<string, unknown>)
      : null;
  const partObj =
    obj.part && typeof obj.part === 'object' && !Array.isArray(obj.part)
      ? (obj.part as Record<string, unknown>)
      : null;

  const model =
    pickString(obj, ['model', 'modelID']) ||
    (threadObj ? pickString(threadObj, ['model', 'modelID']) : '') ||
    (partObj ? pickString(partObj, ['model', 'modelID']) : '') ||
    undefined;
  const subtype = pickString(obj, ['subtype']);
  const isExplicitInit = subtype === 'init' || subtype === 'thread.started';

  const explicitAdapter = pickString(obj, ['cli_adapter', 'cliAdapter']);
  if (explicitAdapter) {
    return { adapter: normalizeCLIAdapter(explicitAdapter), model, isExplicitInit };
  }

  if (pickString(obj, ['conversation_id', 'conversationId'])) {
    return { adapter: 'antigravity', model, isExplicitInit: true };
  }

  if (
    pickString(obj, ['thread_id', 'threadId']) ||
    (threadObj && pickString(threadObj, ['id', 'thread_id', 'threadId']))
  ) {
    return { adapter: 'codex', model, isExplicitInit };
  }

  if (pickString(obj, ['sessionID']) || (partObj && pickString(partObj, ['sessionID']))) {
    return { adapter: 'opencode', model, isExplicitInit };
  }

  if (isExplicitInit && pickString(obj, ['session_id'])) {
    return { adapter: 'claude-code', model, isExplicitInit: true };
  }

  return { model, isExplicitInit: false };
}

export function detectCodingAgentsFromEvents(
  events: RunEvent[],
  fallbackCliAdapter?: string,
  runState?: AgentRunState,
): RunAgentDetection {
  const hasExplicitConfiguredAdapter = Boolean(fallbackCliAdapter && fallbackCliAdapter.trim());
  const configuredAdapter = normalizeCLIAdapter(fallbackCliAdapter, 'claude-code');
  let currentAdapter = configuredAdapter;
  let currentModel: string | undefined;
  const lastModelByAdapter = new Map<string, string>();
  let lastSessionDetectSeq = -1;
  let lastLiveAdapterSessionSeq = -1;
  let lastTurnBoundarySeq = -1;
  let lastTurnEndSeq = -1;

  // Fast O(n) check before allocating/sorting
  let ordered = events;
  for (let i = 1; i < events.length; i++) {
    if (events[i].seq < events[i - 1].seq) {
      ordered = [...events].sort((a, b) => a.seq - b.seq);
      break;
    }
  }

  const bySeq = new Map<number, DetectedTurnAgent>();

  for (const ev of ordered) {
    if (ev.type === 'log') {
      const obj = parsePayloadObject(ev.payload);
      const detected = detectSessionFromLogPayload(obj);
      if (detected.adapter) {
        const switchedOrInit = detected.adapter !== currentAdapter || detected.isExplicitInit;
        currentAdapter = detected.adapter;
        if (switchedOrInit) {
          currentModel = detected.model;
        } else if (detected.model) {
          currentModel = detected.model;
        }
        if (detected.model) {
          lastModelByAdapter.set(detected.adapter, detected.model);
        }
        lastSessionDetectSeq = ev.seq;
        lastLiveAdapterSessionSeq = ev.seq;
      } else if (detected.model) {
        currentModel = detected.model;
        lastModelByAdapter.set(currentAdapter, detected.model);
      }
      continue;
    }

    if (ev.type === 'user_message' || ev.type === 'human_reply' || ev.type === 'state_change') {
      const obj = parsePayloadObject(ev.payload);
      if (ev.type === 'user_message' || ev.type === 'human_reply') {
        lastTurnBoundarySeq = ev.seq;
      } else {
        const st = pickString(obj, ['state']);
        const reason = pickString(obj, ['reason']);
        if (
          st === 'running' &&
          (reason === 'agent starting' ||
            reason === 'processing follow-up message' ||
            reason === 'human replied')
        ) {
          lastTurnBoundarySeq = ev.seq;
        } else if (
          st === 'ready_for_review' ||
          st === 'completed' ||
          st === 'failed' ||
          st === 'cancelled'
        ) {
          lastTurnEndSeq = ev.seq;
        }
      }

      const explicit = pickString(obj, ['cli_adapter', 'cliAdapter']);
      if (explicit) {
        const nextAdapter = normalizeCLIAdapter(explicit);
        const nextModel = pickString(obj, ['model', 'modelID']) || undefined;
        if (nextAdapter !== currentAdapter) {
          currentAdapter = nextAdapter;
          currentModel = nextModel ?? lastModelByAdapter.get(nextAdapter);
        } else if (nextModel) {
          currentModel = nextModel;
        }
        if (nextModel) {
          lastModelByAdapter.set(nextAdapter, nextModel);
        }
        lastSessionDetectSeq = ev.seq;
      }
      continue;
    }

    if (ev.type === 'assistant_message') {
      const obj = parsePayloadObject(ev.payload);
      const explicit = pickString(obj, ['cli_adapter', 'cliAdapter']);
      const explicitModel = pickString(obj, ['model', 'modelID']) || undefined;
      const msgAdapter = explicit ? normalizeCLIAdapter(explicit) : currentAdapter;
      const msgModel =
        explicitModel ||
        (msgAdapter === currentAdapter ? currentModel : lastModelByAdapter.get(msgAdapter));

      if (explicit) {
        currentAdapter = msgAdapter;
        currentModel = msgModel;
        lastSessionDetectSeq = ev.seq;
        lastLiveAdapterSessionSeq = ev.seq;
      } else if (explicitModel) {
        currentModel = explicitModel;
      }
      if (msgModel) {
        lastModelByAdapter.set(msgAdapter, msgModel);
      }

      const meta = getCodingAgentMeta(msgAdapter);
      bySeq.set(ev.seq, {
        adapter: meta.adapter,
        label: meta.label,
        shortLabel: meta.shortLabel,
        model: msgModel,
      });
    }
  }

  let latestAdapter = currentAdapter;
  let latestModel = currentModel;
  if (lastTurnBoundarySeq > lastSessionDetectSeq && hasExplicitConfiguredAdapter) {
    if (configuredAdapter !== currentAdapter) {
      latestAdapter = configuredAdapter;
      latestModel = lastModelByAdapter.get(configuredAdapter);
    }
  }

  const latestMeta = getCodingAgentMeta(latestAdapter);
  const latest: DetectedTurnAgent = {
    adapter: latestMeta.adapter,
    label: latestMeta.label,
    shortLabel: latestMeta.shortLabel,
    model: latestModel,
  };

  const isRunMidTurn =
    runState === 'running' || runState === 'verifying' || runState === 'needs_human';
  const hasLiveOpenTurnSession =
    isRunMidTurn &&
    lastLiveAdapterSessionSeq >= 0 &&
    lastLiveAdapterSessionSeq > lastTurnEndSeq &&
    lastLiveAdapterSessionSeq >= lastTurnBoundarySeq;

  let effective: DetectedTurnAgent = latest;
  if (hasExplicitConfiguredAdapter && !hasLiveOpenTurnSession) {
    const configuredMeta = getCodingAgentMeta(configuredAdapter);
    const configuredModel =
      latest.adapter === configuredMeta.adapter
        ? latest.model
        : lastModelByAdapter.get(configuredMeta.adapter);
    effective = {
      adapter: configuredMeta.adapter,
      label: configuredMeta.label,
      shortLabel: configuredMeta.shortLabel,
      model: configuredModel,
    };
  }

  const historicalAdapters: string[] = [];
  for (const turn of bySeq.values()) {
    if (turn.adapter !== effective.adapter && !historicalAdapters.includes(turn.adapter)) {
      historicalAdapters.push(turn.adapter);
    }
  }

  return {
    bySeq,
    latest,
    effective,
    historicalAdapters,
  };
}
