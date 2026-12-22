import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  AlertCircle,
  AlertTriangle,
  ArrowDown,
  Check,
  ChevronDown,
  ChevronRight,
  ExternalLink,
  FileText,
  Globe,
  Hand,
  Image as ImageIcon,
  KeyRound,
  Loader2,
  Lock,
  Milestone,
  MonitorPlay,
  RefreshCw,
  Send,
  Sparkles,
  Terminal as TerminalIcon,
  Wrench,
  X,
} from 'lucide-react';
import {
  formatBytes,
  formatClock,
  parsePayloadObject,
  pickString,
} from '../../shared/lib/format';
import { Badge, Button, CopyButton, StatusDot } from '../../shared/components/ui';
import {
  artifactUrl,
  detectCodingAgentsFromEvents,
  extractLatestHumanRequest,
  getCodingAgentMeta,
  isRunActive,
  isRunTerminal,
  parseHumanRequestPayload,
  splitTextWithHttpsLinks,
  type DetectedTurnAgent,
  type HumanRequestInfo,
} from '../format';
import type { AgentRun, AgentRunState, RunEvent } from '../types';
import type { LightboxImage } from './ArtifactLightbox';
import { CodingAgentBadge, CodingAgentIcon } from './CodingAgentBadge';
import { getRunStateMeta } from './RunStateBadge';

export interface TimelineProps {
  run: AgentRun;
  environmentHibernated?: boolean;
  events: RunEvent[];
  wsStatus: 'connecting' | 'connected' | 'disconnected';
  onSendMessage: (message: string, requestId?: string) => Promise<void>;
  onOpenBrowserAndTakeover: () => Promise<void>;
  onOpenImage: (image: LightboxImage) => void;
}

const LOW_LEVEL_TYPES = new Set<string>([
  'tool_call',
  'tool_result',
  'log',
  'state_change',
  'plan',
  'progress',
]);

const DEFAULT_AUTH_LOGIN_STEPS = [
  'Open the Google sign-in link below.',
  'Complete sign-in and copy the authorization code or full callback URL.',
  'Paste it below and click Complete sign-in.',
];

function stringifyCompact(value: unknown): string {
  if (typeof value === 'string') return value;
  try {
    return JSON.stringify(value, null, 2);
  } catch {
    return String(value);
  }
}

function summarizeInput(value: unknown): string {
  if (value === null || value === undefined) return '';
  if (typeof value === 'string') {
    const clean = value.replace(/\s+/g, ' ').trim();
    return clean.length > 84 ? `${clean.slice(0, 84)}…` : clean;
  }
  if (typeof value === 'object' && !Array.isArray(value)) {
    const obj = value as Record<string, unknown>;
    for (const k of [
      'command',
      'url',
      'path',
      'file_path',
      'pattern',
      'query',
      'selector',
      'label',
      'question',
      'summary',
    ]) {
      const v = obj[k];
      if (typeof v === 'string' && v.trim()) {
        const s = v.replace(/\s+/g, ' ').trim();
        return s.length > 84 ? `${s.slice(0, 84)}…` : s;
      }
    }
  }
  try {
    const raw = JSON.stringify(value);
    return raw.length > 84 ? `${raw.slice(0, 84)}…` : raw;
  } catch {
    return '';
  }
}

function formatDurationShort(startIso?: string, endIso?: string): string {
  if (!startIso || !endIso) return '';
  const start = Date.parse(startIso);
  const end = Date.parse(endIso);
  if (Number.isNaN(start) || Number.isNaN(end)) return '';
  const sec = Math.max(0, Math.round((end - start) / 1000));
  if (sec < 1) return '';
  if (sec < 60) return `${sec}s`;
  const mins = Math.floor(sec / 60);
  const rem = sec % 60;
  return rem > 0 ? `${mins}m ${rem}s` : `${mins}m`;
}

function extractAuthLoginSteps(reason: string): string[] {
  if (!reason || /\b(abra|conclua|cole|código|autenticar)\b/i.test(reason)) {
    return DEFAULT_AUTH_LOGIN_STEPS;
  }
  const lines = reason
    .split(/\r?\n/)
    .map((line) => line.replace(/^\d+[.)]\s*/, '').trim())
    .filter(Boolean);
  return lines.length >= 2 ? lines : DEFAULT_AUTH_LOGIN_STEPS;
}

function TextWithHttpsLinks({ text }: { text: string }) {
  const segments = useMemo(() => splitTextWithHttpsLinks(text), [text]);
  return (
    <>
      {segments.map((seg, idx) =>
        seg.href ? (
          <a
            key={idx}
            href={seg.href}
            target="_blank"
            rel="noopener noreferrer"
            className="inline-flex items-baseline gap-0.5 break-all font-medium text-accent underline decoration-accent/45 underline-offset-2 transition hover:text-accent-hover"
          >
            <span>{seg.text}</span>
            <ExternalLink className="inline h-2.5 w-2.5 shrink-0 translate-y-[1px]" />
          </a>
        ) : (
          <span key={idx}>{seg.text}</span>
        ),
      )}
    </>
  );
}

type ActivityStep =
  | {
      kind: 'tool';
      key: string;
      callId: string;
      name: string;
      inputSummary: string;
      inputBody: string;
      resultEvent?: RunEvent;
      resultSummary?: string;
      resultBody?: string;
      isError: boolean;
      createdAt: string;
    }
  | {
      kind: 'orphan_result';
      key: string;
      summary: string;
      body: string;
      isError: boolean;
      createdAt: string;
    }
  | { kind: 'plan'; key: string; text: string; createdAt: string }
  | { kind: 'progress'; key: string; phase: string; summary: string; createdAt: string }
  | { kind: 'state_change'; key: string; state: AgentRunState; reason: string; createdAt: string }
  | { kind: 'log'; key: string; stream: string; text: string; createdAt: string };

type TimelineItem =
  | { kind: 'event'; key: string; event: RunEvent }
  | { kind: 'activity'; key: string; events: RunEvent[]; steps: ActivityStep[] };

function pairActivitySteps(groupEvents: RunEvent[]): ActivityStep[] {
  const steps: ActivityStep[] = [];
  const callById = new Map<string, Extract<ActivityStep, { kind: 'tool' }>>();
  let lastUnmatchedCall: Extract<ActivityStep, { kind: 'tool' }> | null = null;

  for (const ev of groupEvents) {
    const obj = parsePayloadObject(ev.payload);
    const key = `${ev.seq}-${ev.id}`;

    if (ev.type === 'tool_call') {
      const callId = pickString(obj, ['id', 'tool_use_id', 'tool_call_id', 'call_id']);
      const name = pickString(obj, ['name', 'tool', 'method']) || 'tool';
      const inputRaw = obj.input ?? obj.args ?? obj.arguments;
      const step: Extract<ActivityStep, { kind: 'tool' }> = {
        kind: 'tool',
        key,
        callId,
        name,
        inputSummary: summarizeInput(inputRaw),
        inputBody: stringifyCompact(inputRaw ?? obj),
        isError: false,
        createdAt: ev.created_at,
      };
      steps.push(step);
      if (callId) callById.set(callId, step);
      lastUnmatchedCall = step;
      continue;
    }

    if (ev.type === 'tool_result') {
      const refId = pickString(obj, ['tool_use_id', 'tool_call_id', 'call_id', 'id']);
      const isError = Boolean(obj.is_error ?? obj.isError);
      const content = obj.content ?? obj.output ?? obj.result ?? obj;
      const summary = summarizeInput(content);
      const body = stringifyCompact(content);

      const matched: Extract<ActivityStep, { kind: 'tool' }> | undefined =
        (refId ? callById.get(refId) : undefined) ||
        (lastUnmatchedCall && !lastUnmatchedCall.resultEvent ? lastUnmatchedCall : undefined);

      if (matched) {
        matched.resultEvent = ev;
        matched.resultSummary = summary;
        matched.resultBody = body;
        matched.isError = isError;
        if (lastUnmatchedCall === matched) lastUnmatchedCall = null;
      } else {
        steps.push({ kind: 'orphan_result', key, summary, body, isError, createdAt: ev.created_at });
      }
      continue;
    }

    if (ev.type === 'plan') {
      const text = pickString(obj, ['text', 'plan', 'thinking', 'summary']) || stringifyCompact(obj);
      steps.push({ kind: 'plan', key, text, createdAt: ev.created_at });
      continue;
    }

    if (ev.type === 'progress') {
      const phase = pickString(obj, ['phase', 'stage']) || 'step';
      const summary = pickString(obj, ['summary', 'message', 'text']);
      steps.push({ kind: 'progress', key, phase, summary, createdAt: ev.created_at });
      continue;
    }

    if (ev.type === 'state_change') {
      const state = pickString(obj, ['state']) as AgentRunState;
      const reason = pickString(obj, ['reason']);
      steps.push({ kind: 'state_change', key, state, reason, createdAt: ev.created_at });
      continue;
    }

    const text =
      pickString(obj, ['text', 'message']) ||
      (obj.subtype
        ? `[${String(obj.subtype)}]${obj.model ? ` ${String(obj.model)}` : ''}`
        : stringifyCompact(obj));
    const stream = pickString(obj, ['stream']);
    steps.push({ kind: 'log', key, stream, text, createdAt: ev.created_at });
  }

  return steps;
}

function findLatestUnansweredHumanRequestSeq(events: RunEvent[]): number | null {
  for (let i = events.length - 1; i >= 0; i--) {
    const ev = events[i];
    if (ev.type === 'human_request') {
      return ev.seq;
    }
    if (
      ev.type === 'human_reply' ||
      ev.type === 'assistant_message' ||
      ev.type === 'tool_call' ||
      ev.type === 'tool_result' ||
      ev.type === 'plan' ||
      ev.type === 'progress'
    ) {
      return null;
    }
    if (ev.type === 'state_change') {
      const obj = parsePayloadObject(ev.payload);
      const st = pickString(obj, ['state']);
      const reason = pickString(obj, ['reason']);
      if (
        st === 'ready_for_review' ||
        st === 'completed' ||
        st === 'failed' ||
        st === 'cancelled' ||
        st === 'verifying'
      ) {
        return null;
      }
      if (
        st === 'running' &&
        (reason === 'human replied' ||
          reason === 'agent starting' ||
          reason === 'processing follow-up message')
      ) {
        return null;
      }
    }
  }
  return null;
}

function buildTimelineItems(events: RunEvent[]): TimelineItem[] {
  const items: TimelineItem[] = [];
  let buffer: RunEvent[] = [];

  const flush = () => {
    if (buffer.length === 0) return;
    items.push({
      kind: 'activity',
      key: `act-${buffer[0].seq}-${buffer[buffer.length - 1].seq}`,
      events: buffer,
      steps: pairActivitySteps(buffer),
    });
    buffer = [];
  };

  for (const ev of events) {
    if (LOW_LEVEL_TYPES.has(ev.type)) {
      buffer.push(ev);
    } else {
      flush();
      items.push({ kind: 'event', key: `${ev.seq}-${ev.id}`, event: ev });
    }
  }
  flush();
  return items;
}

function PairedToolStepRow({
  step,
  isGroupActive,
}: {
  step: Extract<ActivityStep, { kind: 'tool' }>;
  isGroupActive: boolean;
}) {
  const [open, setOpen] = useState(false);
  const isPending = !step.resultEvent && isGroupActive;

  return (
    <div className="overflow-hidden rounded-lg border border-line-subtle bg-surface/65">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        className="flex w-full items-center gap-2 px-2.5 py-1.5 text-left transition-colors cursor-pointer hover:bg-elevated/55"
      >
        {open ? (
          <ChevronDown className="h-3 w-3 shrink-0 text-ink-muted" />
        ) : (
          <ChevronRight className="h-3 w-3 shrink-0 text-ink-muted" />
        )}
        {step.isError ? (
          <AlertCircle className="h-3.5 w-3.5 shrink-0 text-status-danger" />
        ) : isPending ? (
          <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-ink-secondary" />
        ) : step.resultEvent ? (
          <Check className="h-3.5 w-3.5 shrink-0 text-status-success" />
        ) : (
          <Wrench className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
        )}
        <span className="shrink-0 font-mono text-[11.5px] font-medium text-ink">{step.name}</span>
        {step.inputSummary && (
          <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-ink-muted">
            {step.inputSummary}
          </span>
        )}
        <span className="shrink-0 font-mono text-[10px] text-ink-muted tabular-nums">
          {formatClock(step.createdAt)}
        </span>
      </button>

      {open && (
        <div className="space-y-2 border-t border-line-subtle bg-canvas/80 p-2.5">
          <div>
            <div className="mb-1 font-mono text-[10px] font-medium uppercase tracking-wider text-ink-muted">
              Input
            </div>
            <pre className="max-h-52 overflow-auto whitespace-pre-wrap break-words rounded-md border border-line-subtle bg-surface p-2 font-mono text-[11px] leading-relaxed text-ink-secondary">
              {step.inputBody}
            </pre>
          </div>

          {step.resultBody !== undefined && (
            <div>
              <div
                className={`mb-1 font-mono text-[10px] font-medium uppercase tracking-wider ${
                  step.isError ? 'text-status-danger' : 'text-ink-muted'
                }`}
              >
                {step.isError ? 'Error' : 'Output'}
              </div>
              <pre
                className={`max-h-64 overflow-auto whitespace-pre-wrap break-words rounded-md border p-2 font-mono text-[11px] leading-relaxed ${
                  step.isError
                    ? 'border-status-danger/30 bg-status-danger-soft text-status-danger'
                    : 'border-line-subtle bg-surface text-ink-secondary'
                }`}
              >
                {step.resultBody}
              </pre>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function PlanStepRow({ step }: { step: Extract<ActivityStep, { kind: 'plan' }> }) {
  const [open, setOpen] = useState(false);

  return (
    <div className="overflow-hidden rounded-lg border border-line-subtle bg-surface/50">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        className="flex w-full items-center gap-2 px-2.5 py-1.5 text-left transition-colors cursor-pointer hover:bg-elevated/50"
      >
        {open ? (
          <ChevronDown className="h-3 w-3 shrink-0 text-ink-muted" />
        ) : (
          <ChevronRight className="h-3 w-3 shrink-0 text-ink-muted" />
        )}
        <Sparkles className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
        <span className="shrink-0 text-[11.5px] font-medium text-ink-secondary">Reasoning</span>
        {!open && (
          <span className="min-w-0 flex-1 truncate text-[11.5px] text-ink-muted">{step.text}</span>
        )}
        <span className="shrink-0 font-mono text-[10px] text-ink-muted tabular-nums">
          {formatClock(step.createdAt)}
        </span>
      </button>
      {open && (
        <div className="whitespace-pre-wrap border-t border-line-subtle px-3 py-2 text-[12px] leading-relaxed text-ink-secondary">
          {step.text}
        </div>
      )}
    </div>
  );
}

function ActivityGroupBlock({
  events,
  steps,
  isLatestActive,
  activeAgentLabel,
}: {
  events: RunEvent[];
  steps: ActivityStep[];
  isLatestActive: boolean;
  activeAgentLabel?: string;
}) {
  const [userExpanded, setUserExpanded] = useState<boolean | null>(null);
  const expanded = userExpanded ?? isLatestActive;

  const duration = formatDurationShort(events[0]?.created_at, events[events.length - 1]?.created_at);
  const stepCount = steps.length;
  const errorCount = steps.filter(
    (s) => (s.kind === 'tool' || s.kind === 'orphan_result') && s.isError,
  ).length;

  const activeSummary = useMemo(() => {
    const prefix = activeAgentLabel || 'Agent';
    const last = steps[steps.length - 1];
    if (!last) return `${prefix} is working…`;
    if (last.kind === 'tool') {
      return `${prefix} · Running ${last.name}${last.inputSummary ? ` · ${last.inputSummary}` : '…'}`;
    }
    if (last.kind === 'plan') return `${prefix} is thinking…`;
    if (last.kind === 'progress') {
      return last.summary
        ? `${prefix} · ${last.summary}`
        : `${prefix} is working (${last.phase})…`;
    }
    if (last.kind === 'state_change' && last.state) {
      if (last.state === 'running') return `${prefix} is working…`;
      return `${getRunStateMeta(last.state).label}…`;
    }
    return `${prefix} is working…`;
  }, [steps, activeAgentLabel]);

  const completedLabel = useMemo(() => {
    const countLabel = `${stepCount} ${stepCount === 1 ? 'step' : 'steps'}`;
    return duration ? `${countLabel} · ${duration}` : countLabel;
  }, [stepCount, duration]);

  const toolNamesPreview = useMemo(() => {
    const names: string[] = [];
    for (const s of steps) {
      if (s.kind === 'tool' && !names.includes(s.name)) {
        names.push(s.name);
        if (names.length >= 3) break;
      }
    }
    return names.join(', ');
  }, [steps]);

  return (
    <div className="py-0.5">
      <button
        type="button"
        onClick={() => setUserExpanded((prev) => !(prev ?? isLatestActive))}
        className="group inline-flex max-w-full items-center gap-2 rounded-lg px-2 py-1 text-left text-[12px] text-ink-secondary transition-colors cursor-pointer hover:bg-elevated/60 hover:text-ink"
      >
        {expanded ? (
          <ChevronDown className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
        ) : (
          <ChevronRight className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
        )}

        {isLatestActive ? (
          <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-ink-secondary" />
        ) : errorCount > 0 ? (
          <StatusDot tone="danger" size="sm" />
        ) : (
          <StatusDot tone="neutral" size="sm" />
        )}

        <span className="truncate font-medium">
          {isLatestActive ? activeSummary : completedLabel}
        </span>

        {!isLatestActive && toolNamesPreview && (
          <span className="hidden truncate font-mono text-[11px] text-ink-muted sm:inline">
            · {toolNamesPreview}
          </span>
        )}
      </button>

      {expanded && (
        <div className="ml-3 mt-1.5 space-y-1.5 border-l border-line pl-3">
          {steps.map((step) => {
            if (step.kind === 'tool') {
              return <PairedToolStepRow key={step.key} step={step} isGroupActive={isLatestActive} />;
            }
            if (step.kind === 'orphan_result') {
              return (
                <div
                  key={step.key}
                  className={`flex items-center gap-2 rounded-lg border px-2.5 py-1.5 font-mono text-[11px] ${
                    step.isError
                      ? 'border-status-danger/30 bg-status-danger-soft text-status-danger'
                      : 'border-line-subtle bg-surface/50 text-ink-secondary'
                  }`}
                >
                  {step.isError ? (
                    <AlertCircle className="h-3.5 w-3.5 shrink-0" />
                  ) : (
                    <Check className="h-3.5 w-3.5 shrink-0 text-status-success" />
                  )}
                  <span className="min-w-0 flex-1 truncate">{step.summary || step.body}</span>
                  <span className="shrink-0 text-[10px] text-ink-muted tabular-nums">
                    {formatClock(step.createdAt)}
                  </span>
                </div>
              );
            }
            if (step.kind === 'plan') return <PlanStepRow key={step.key} step={step} />;
            if (step.kind === 'progress') {
              return (
                <div
                  key={step.key}
                  className="flex items-start gap-2 px-1 py-0.5 text-[12px] text-ink-secondary"
                >
                  <Milestone className="mt-0.5 h-3.5 w-3.5 shrink-0 text-status-info" />
                  <span className="min-w-0 flex-1">
                    <span className="font-mono text-[11px] font-medium text-ink">{step.phase}</span>
                    {step.summary && <span className="text-ink-secondary"> — {step.summary}</span>}
                  </span>
                  <span className="shrink-0 font-mono text-[10px] text-ink-muted tabular-nums">
                    {formatClock(step.createdAt)}
                  </span>
                </div>
              );
            }
            if (step.kind === 'state_change') {
              const meta = step.state ? getRunStateMeta(step.state) : null;
              return (
                <div
                  key={step.key}
                  className="flex items-center gap-2 px-1 py-0.5 text-[11.5px] text-ink-muted"
                >
                  <StatusDot tone={meta?.tone ?? 'neutral'} size="sm" />
                  <span className="truncate">
                    {meta ? meta.label : 'Status updated'}
                    {step.reason ? ` — ${step.reason}` : ''}
                  </span>
                  <span className="ml-auto shrink-0 font-mono text-[10px] tabular-nums">
                    {formatClock(step.createdAt)}
                  </span>
                </div>
              );
            }
            return (
              <div
                key={step.key}
                className="flex items-start gap-2 rounded-md bg-rail/60 px-2.5 py-1 font-mono text-[11px] text-ink-muted"
              >
                <TerminalIcon className="mt-0.5 h-3 w-3 shrink-0 opacity-70" />
                <span className="min-w-0 flex-1 whitespace-pre-wrap break-words">
                  {step.stream ? `[${step.stream}] ` : ''}
                  {step.text}
                </span>
                <span className="shrink-0 text-[10px] tabular-nums">
                  {formatClock(step.createdAt)}
                </span>
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

function AuthLoginCard({
  request,
  authUrl,
  busyAction,
  disabledActions,
  onRetry,
  onCancel,
}: {
  request: HumanRequestInfo;
  authUrl: string;
  busyAction: 'retry' | 'cancel' | null;
  disabledActions: boolean;
  onRetry: (requestId: string) => void;
  onCancel: (requestId: string) => void;
}) {
  const steps = useMemo(() => extractAuthLoginSteps(request.reason), [request.reason]);
  const isAntigravity = !request.provider || request.provider === 'antigravity';
  const showAttemptBadge = Boolean(request.attempt && request.attempt > 1);

  return (
    <div className="border-t border-status-attention/35 bg-surface px-4 py-3.5">
      <div className="mx-auto max-w-[68ch]">
        <div className="flex items-start gap-3">
          <div className="mt-0.5 flex h-8 w-8 shrink-0 items-center justify-center rounded-lg border border-status-attention/30 bg-status-attention-soft text-status-attention">
            <KeyRound className="h-4 w-4" />
          </div>

          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-[13px] font-semibold text-ink">
                {isAntigravity ? 'Sign in with Google' : `Sign in (${request.provider})`}
              </span>
              <Badge tone="attention" dot pulse size="sm">
                Awaiting code
              </Badge>
              {showAttemptBadge && (
                <Badge tone="neutral" mono size="sm">
                  Attempt #{request.attempt}
                </Badge>
              )}
            </div>

            {request.previousError && (
              <div className="mt-2 flex items-start gap-2 rounded-lg border border-status-danger/35 bg-status-danger-soft px-3 py-2 text-[12px] leading-snug text-status-danger">
                <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
                <div className="min-w-0 flex-1">
                  <span className="font-semibold">
                    {request.attempt && request.attempt > 1
                      ? `Attempt #${request.attempt} — `
                      : 'Previous attempt — '}
                  </span>
                  <span>{request.previousError}</span>
                </div>
              </div>
            )}

            <ol className="mt-2 space-y-1 text-[12px] leading-snug text-ink-secondary">
              {steps.map((step, idx) => (
                <li key={idx} className="flex items-start gap-2">
                  <span className="mt-0.5 flex h-4 w-4 shrink-0 items-center justify-center rounded-full bg-elevated font-mono text-[10px] font-medium text-ink-secondary">
                    {idx + 1}
                  </span>
                  <span className="min-w-0 flex-1">{step}</span>
                </li>
              ))}
            </ol>

            <div className="mt-3 flex flex-wrap items-center gap-2">
              <a
                href={authUrl}
                target="_blank"
                rel="noopener noreferrer"
                className="inline-flex h-8 items-center gap-1.5 rounded-md bg-accent px-3 text-[12.5px] font-medium text-accent-fg shadow-xs transition-colors hover:bg-accent-hover"
              >
                <ExternalLink className="h-3.5 w-3.5" />
                Open Google sign-in
              </a>

              <CopyButton value={authUrl} label="Copy link" copiedLabel="Copied" variant="secondary" size="sm" />

              <Button
                variant="secondary"
                size="sm"
                loading={busyAction === 'retry'}
                disabled={disabledActions}
                onClick={() => onRetry(request.requestId)}
                icon={<RefreshCw className="h-3.5 w-3.5" />}
              >
                New link
              </Button>

              <Button
                variant="ghost"
                size="sm"
                loading={busyAction === 'cancel'}
                disabled={disabledActions}
                onClick={() => onCancel(request.requestId)}
                icon={<X className="h-3.5 w-3.5" />}
                className="text-status-danger hover:bg-status-danger-soft hover:text-status-danger"
              >
                Cancel
              </Button>
            </div>
          </div>
        </div>
      </div>
    </div>
  );
}

export function Timeline({
  run,
  environmentHibernated = false,
  events,
  wsStatus,
  onSendMessage,
  onOpenBrowserAndTakeover,
  onOpenImage,
}: TimelineProps) {
  const [draft, setDraft] = useState('');
  const [sending, setSending] = useState(false);
  const [authActionBusy, setAuthActionBusy] = useState<'retry' | 'cancel' | null>(null);
  const [sendError, setSendError] = useState<string | null>(null);
  const [takingOver, setTakingOver] = useState(false);
  const [stickToBottom, setStickToBottom] = useState(true);

  const scrollRef = useRef<HTMLDivElement | null>(null);
  const inputRef = useRef<HTMLTextAreaElement | null>(null);

  const isNeedsHuman = run.state === 'needs_human';
  const isTerminal = isRunTerminal(run.state);
  const hasPendingHuman = !isTerminal && (isNeedsHuman || Boolean(run.pending_human_request_id));
  const isRunning = isRunActive(run.state) && !hasPendingHuman;

  const activeHumanRequest = useMemo(() => {
    if (!hasPendingHuman) return null;
    return extractLatestHumanRequest(events, run.pending_human_request_id);
  }, [events, hasPendingHuman, run.pending_human_request_id]);

  const isActiveAuthLogin = Boolean(
    hasPendingHuman && activeHumanRequest?.kind === 'auth_login' && activeHumanRequest.authUrl,
  );

  const latestUnansweredHumanReqSeq = useMemo(
    () => (isTerminal ? null : findLatestUnansweredHumanRequestSeq(events)),
    [events, isTerminal],
  );

  const timelineItems = useMemo(() => buildTimelineItems(events), [events]);

  const agentDetection = useMemo(
    () => detectCodingAgentsFromEvents(events, run.cli_adapter, run.state),
    [events, run.cli_adapter, run.state],
  );
  const activeAgent = agentDetection.effective;

  const switchedTurnBySeq = useMemo(() => {
    const map = new Map<number, DetectedTurnAgent>();
    let prevAdapter: string | null = null;
    for (const item of timelineItems) {
      if (item.kind === 'event' && item.event.type === 'assistant_message') {
        const turn = agentDetection.bySeq.get(item.event.seq) ?? agentDetection.latest;
        if (prevAdapter !== null && turn.adapter !== prevAdapter) {
          map.set(item.event.seq, turn);
        }
        prevAdapter = turn.adapter;
      }
    }
    return map;
  }, [timelineItems, agentDetection]);

  useEffect(() => {
    if (!stickToBottom || !scrollRef.current) return;
    scrollRef.current.scrollTop = scrollRef.current.scrollHeight;
  }, [events, stickToBottom]);

  useEffect(() => {
    setStickToBottom(true);
    setSendError(null);
    if (scrollRef.current) {
      scrollRef.current.scrollTop = scrollRef.current.scrollHeight;
    }
  }, [run.id]);

  const handleScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    setStickToBottom(el.scrollHeight - el.scrollTop - el.clientHeight < 80);
  };

  const scrollToBottom = () => {
    setStickToBottom(true);
    scrollRef.current?.scrollTo({ top: scrollRef.current.scrollHeight, behavior: 'smooth' });
  };

  const handleTakeoverClick = async () => {
    setTakingOver(true);
    try {
      await onOpenBrowserAndTakeover();
    } finally {
      setTakingOver(false);
    }
  };

  const handleAuthAction = async (action: 'retry' | 'cancel', requestId: string) => {
    if (authActionBusy !== null || sending) return;
    setAuthActionBusy(action);
    setSendError(null);
    try {
      const targetReqId =
        requestId ||
        run.pending_human_request_id ||
        (isNeedsHuman ? activeHumanRequest?.requestId : undefined) ||
        undefined;
      await onSendMessage(action, targetReqId);
      setStickToBottom(true);
    } catch (err) {
      setSendError(
        err instanceof Error
          ? err.message
          : action === 'retry'
            ? 'Failed to generate a new sign-in link.'
            : 'Failed to cancel sign-in.',
      );
    } finally {
      setAuthActionBusy(null);
    }
  };

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    const text = draft.trim();
    if (!text || sending || authActionBusy !== null) return;

    setSending(true);
    setSendError(null);
    try {
      const reqId =
        run.pending_human_request_id ||
        (isNeedsHuman ? activeHumanRequest?.requestId : undefined) ||
        undefined;
      await onSendMessage(text, reqId);
      setDraft('');
      setStickToBottom(true);
    } catch (err) {
      setSendError(err instanceof Error ? err.message : 'Failed to send message.');
    } finally {
      setSending(false);
    }
  };

  return (
    <div className="flex h-full min-h-0 flex-col bg-canvas">
      {wsStatus !== 'connected' && (
        <div className="flex shrink-0 items-center justify-center gap-2 border-b border-line-subtle bg-rail/70 px-3 py-1 text-[11.5px] text-ink-secondary">
          <StatusDot tone="attention" size="sm" />
          <span>{wsStatus === 'connecting' ? 'Connecting…' : 'Reconnecting…'}</span>
        </div>
      )}

      <div className="relative min-h-0 flex-1">
        <div ref={scrollRef} onScroll={handleScroll} className="h-full overflow-y-auto px-5 py-5">
          <div className="mx-auto max-w-[68ch] space-y-5">
            {run.prompt && (
              <div className="rounded-2xl border border-line-subtle bg-surface px-4 py-3.5">
                <div className="mb-1.5 flex items-center justify-between gap-2">
                  <span className="text-[11.5px] font-medium text-ink-secondary">You</span>
                  <span className="font-mono text-[10.5px] text-ink-muted tabular-nums">
                    {formatClock(run.created_at)}
                  </span>
                </div>
                <p className="whitespace-pre-wrap break-words text-[13.5px] leading-[1.58] text-ink">
                  {run.prompt}
                </p>
              </div>
            )}

            {timelineItems.map((item, itemIdx) => {
              if (item.kind === 'activity') {
                const isLatestActive = isRunning && itemIdx === timelineItems.length - 1;
                return (
                  <ActivityGroupBlock
                    key={item.key}
                    events={item.events}
                    steps={item.steps}
                    isLatestActive={isLatestActive}
                    activeAgentLabel={activeAgent.label}
                  />
                );
              }

              const ev = item.event;
              const obj = parsePayloadObject(ev.payload);

              switch (ev.type) {
                case 'assistant_message': {
                  const text =
                    pickString(obj, ['text', 'message', 'content']) || stringifyCompact(obj);
                  const turnAgent = agentDetection.bySeq.get(ev.seq) ?? activeAgent;
                  const switchedTo = switchedTurnBySeq.get(ev.seq);
                  const switchedMeta = switchedTo ? getCodingAgentMeta(switchedTo.adapter) : null;

                  return (
                    <div key={item.key} className="space-y-3">
                      {switchedTo && switchedMeta && (
                        <div className="flex items-center gap-2.5 py-0.5 text-[11px] text-ink-muted">
                          <div className="h-px flex-1 bg-line-subtle" />
                          <span className="inline-flex items-center gap-1.5 rounded-full border border-line-subtle bg-surface px-2.5 py-0.5 font-medium text-ink-secondary">
                            <CodingAgentIcon
                              adapter={switchedTo.adapter}
                              className={`h-3 w-3 shrink-0 ${switchedMeta.accentTextClass}`}
                            />
                            <span>
                              Coding agent:{' '}
                              <strong className={`font-semibold ${switchedMeta.accentTextClass}`}>
                                {switchedTo.label}
                              </strong>
                            </span>
                          </span>
                          <div className="h-px flex-1 bg-line-subtle" />
                        </div>
                      )}

                      <div className="space-y-1.5">
                        <div className="flex items-center justify-between gap-2">
                          <div className="flex min-w-0 items-center gap-1.5">
                            <CodingAgentBadge
                              adapter={turnAgent.adapter}
                              model={turnAgent.model}
                              size="sm"
                            />
                            {turnAgent.model && (
                              <span
                                title={`Model: ${turnAgent.model}`}
                                className="truncate rounded border border-line-subtle bg-surface px-1.5 py-0 font-mono text-[10px] leading-[16px] text-ink-muted"
                              >
                                {turnAgent.model}
                              </span>
                            )}
                          </div>
                          <span className="shrink-0 font-mono text-[10.5px] text-ink-muted tabular-nums">
                            {formatClock(ev.created_at)}
                          </span>
                        </div>
                        <div className="whitespace-pre-wrap break-words text-[13.5px] leading-[1.58] text-ink">
                          <TextWithHttpsLinks text={text} />
                        </div>
                      </div>
                    </div>
                  );
                }

                case 'user_message':
                case 'human_reply': {
                  const rawText = pickString(obj, ['message', 'reply', 'text']);
                  const isReply = ev.type === 'human_reply';
                  const isRedacted = isReply && obj.redacted === true;

                  if (isRedacted) {
                    return (
                      <div
                        key={item.key}
                        className="flex items-center justify-between gap-3 rounded-xl border border-line-subtle bg-surface/70 px-3.5 py-2.5 text-[12.5px] text-ink-secondary"
                      >
                        <span className="inline-flex items-center gap-2">
                          <Lock className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                          <span>Authorization code submitted (redacted)</span>
                        </span>
                        <span className="shrink-0 font-mono text-[10.5px] text-ink-muted tabular-nums">
                          {formatClock(ev.created_at)}
                        </span>
                      </div>
                    );
                  }

                  const text = rawText || stringifyCompact(obj);
                  return (
                    <div
                      key={item.key}
                      className="rounded-2xl border border-line-subtle bg-surface px-4 py-3"
                    >
                      <div className="mb-1 flex items-center justify-between gap-2">
                        <span className="text-[11.5px] font-medium text-ink-secondary">You</span>
                        <span className="font-mono text-[10.5px] text-ink-muted tabular-nums">
                          {formatClock(ev.created_at)}
                        </span>
                      </div>
                      <div className="whitespace-pre-wrap break-words text-[13.5px] leading-[1.58] text-ink">
                        {text}
                      </div>
                    </div>
                  );
                }

                case 'human_request': {
                  const req = parseHumanRequestPayload(obj, undefined, ev.seq);
                  const isEventActivePending =
                    hasPendingHuman &&
                    activeHumanRequest !== null &&
                    (activeHumanRequest.seq > 0
                      ? ev.seq === activeHumanRequest.seq
                      : Boolean(req.requestId && req.requestId === activeHumanRequest.requestId));

                  if (isEventActivePending) return null;

                  const isLatestUnansweredAuthLogin =
                    req.kind === 'auth_login' &&
                    !isTerminal &&
                    latestUnansweredHumanReqSeq === ev.seq &&
                    Boolean(req.authUrl);

                  return (
                    <div
                      key={item.key}
                      className={`rounded-xl border px-3.5 py-2.5 text-[12.5px] text-ink-secondary ${
                        isLatestUnansweredAuthLogin
                          ? 'border-status-attention/35 bg-surface'
                          : 'border-line-subtle bg-surface/60'
                      }`}
                    >
                      <div className="flex items-center justify-between gap-2">
                        <span className="inline-flex items-center gap-1.5 font-medium text-ink-secondary">
                          {req.kind === 'auth_login' ? (
                            <KeyRound
                              className={`h-3.5 w-3.5 ${
                                isLatestUnansweredAuthLogin
                                  ? 'text-status-attention'
                                  : 'text-ink-muted'
                              }`}
                            />
                          ) : (
                            <AlertTriangle className="h-3.5 w-3.5 text-ink-muted" />
                          )}
                          {req.kind === 'auth_login' ? 'Sign-in requested' : 'Input requested'}
                        </span>
                        <span className="font-mono text-[10.5px] text-ink-muted tabular-nums">
                          {formatClock(ev.created_at)}
                        </span>
                      </div>
                      {req.kind === 'auth_login' ? (
                        <div className="mt-1.5 space-y-2">
                          <p className="whitespace-pre-wrap break-words text-[12px] leading-relaxed text-ink-secondary">
                            {isLatestUnansweredAuthLogin
                              ? req.question ||
                                'Sign in to authenticate the CLI, then paste the authorization code or callback URL below.'
                              : req.question || 'OAuth sign-in was requested for this run.'}
                          </p>
                          {isLatestUnansweredAuthLogin && req.authUrl && (
                            <div className="flex flex-wrap items-center gap-2">
                              <a
                                href={req.authUrl}
                                target="_blank"
                                rel="noopener noreferrer"
                                className="inline-flex h-7 items-center gap-1.5 rounded-md border border-line bg-canvas px-2.5 text-[12px] font-medium text-ink transition-colors hover:bg-elevated"
                              >
                                <span>Open sign-in link ↗</span>
                              </a>
                              <CopyButton
                                value={req.authUrl}
                                label="Copy link"
                                copiedLabel="Copied"
                                variant="ghost"
                                size="xs"
                              />
                            </div>
                          )}
                        </div>
                      ) : (
                        req.question && (
                          <p className="mt-1 whitespace-pre-wrap break-words text-[12.5px] leading-relaxed text-ink-secondary">
                            <TextWithHttpsLinks text={req.question} />
                          </p>
                        )
                      )}
                    </div>
                  );
                }

                case 'artifact': {
                  const artId = pickString(obj, ['artifact_id', 'id']);
                  const name = pickString(obj, ['name']) || 'artifact';
                  const mime = pickString(obj, ['mime_type', 'mimeType']);
                  const url = artifactUrl(artId, pickString(obj, ['url']));
                  const sizeBytes = typeof obj.size_bytes === 'number' ? obj.size_bytes : undefined;
                  const isImage = mime.startsWith('image/');

                  return (
                    <div
                      key={item.key}
                      className="overflow-hidden rounded-xl border border-line bg-surface p-3"
                    >
                      <div className="flex items-center justify-between gap-2">
                        <div className="flex min-w-0 items-center gap-2">
                          {isImage ? (
                            <ImageIcon className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                          ) : (
                            <FileText className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                          )}
                          <span className="truncate font-mono text-[12px] font-medium text-ink">
                            {name}
                          </span>
                          {sizeBytes && (
                            <span className="shrink-0 font-mono text-[10.5px] text-ink-muted tabular-nums">
                              {formatBytes(sizeBytes)}
                            </span>
                          )}
                        </div>
                        <span className="shrink-0 font-mono text-[10.5px] text-ink-muted tabular-nums">
                          {formatClock(ev.created_at)}
                        </span>
                      </div>

                      {isImage ? (
                        <button
                          type="button"
                          onClick={() =>
                            onOpenImage({
                              url,
                              name,
                              mimeType: mime,
                              sizeBytes,
                              createdAt: ev.created_at,
                            })
                          }
                          className="group relative mt-2.5 block w-full overflow-hidden rounded-lg border border-line-subtle bg-rail text-left transition cursor-pointer hover:border-line-strong"
                        >
                          <img
                            src={url}
                            alt={name}
                            loading="lazy"
                            className="max-h-60 w-full bg-rail object-contain transition group-hover:scale-[1.01]"
                          />
                        </button>
                      ) : (
                        <div className="mt-2">
                          <a
                            href={url}
                            target="_blank"
                            rel="noopener noreferrer"
                            className="inline-flex items-center gap-1.5 rounded-md border border-line bg-canvas px-2.5 py-1 text-[12px] font-medium text-ink transition-colors hover:bg-elevated"
                          >
                            <ExternalLink className="h-3 w-3" />
                            Open file
                          </a>
                        </div>
                      )}
                    </div>
                  );
                }

                case 'preview_registered': {
                  const name = pickString(obj, ['name']) || 'Review App';
                  const port = Number(obj.vm_port ?? obj.port ?? 0);
                  const href =
                    pickString(obj, ['url', 'fallback_url', 'path']) ||
                    `/preview/${encodeURIComponent(run.environment_id)}/${port}/`;
                  return (
                    <div
                      key={item.key}
                      className="flex items-center justify-between gap-3 rounded-xl border border-line bg-surface px-3.5 py-2.5"
                    >
                      <div className="flex min-w-0 items-center gap-2.5">
                        <Globe className="h-4 w-4 shrink-0 text-status-success" />
                        <div className="min-w-0">
                          <div className="flex items-center gap-1.5 text-[12.5px] font-medium text-ink">
                            <span className="truncate">{name}</span>
                            {port > 0 && (
                              <span className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[10.5px] text-ink-secondary tabular-nums">
                                :{port}
                              </span>
                            )}
                          </div>
                          <div className="truncate font-mono text-[10.5px] text-ink-muted">
                            {href}
                          </div>
                        </div>
                      </div>
                      <a
                        href={href}
                        target="_blank"
                        rel="noopener noreferrer"
                        className="inline-flex shrink-0 items-center gap-1 rounded-md border border-line bg-canvas px-2.5 py-1 text-[12px] font-medium text-ink transition-colors hover:bg-elevated"
                      >
                        Open
                        <ExternalLink className="h-3 w-3" />
                      </a>
                    </div>
                  );
                }

                case 'takeover_change': {
                  const active = Boolean(obj.active);
                  return (
                    <div
                      key={item.key}
                      className="flex items-center gap-2 py-0.5 text-[11.5px] text-ink-muted"
                    >
                      <Hand
                        className={`h-3.5 w-3.5 shrink-0 ${
                          active ? 'text-status-attention' : 'text-ink-muted'
                        }`}
                      />
                      <span>
                        {active
                          ? 'You took control of the browser (agent paused)'
                          : 'Browser control returned to agent'}
                      </span>
                      <span className="ml-auto shrink-0 font-mono text-[10px] tabular-nums">
                        {formatClock(ev.created_at)}
                      </span>
                    </div>
                  );
                }

                case 'error': {
                  const msg =
                    pickString(obj, ['message', 'error', 'text']) || stringifyCompact(obj);
                  const phase = pickString(obj, ['phase', 'subtype']);
                  return (
                    <div
                      key={item.key}
                      className="rounded-xl border border-status-danger/35 bg-status-danger-soft p-3.5"
                    >
                      <div className="flex items-center justify-between gap-2">
                        <span className="inline-flex items-center gap-1.5 text-[12.5px] font-semibold text-status-danger">
                          <AlertCircle className="h-3.5 w-3.5" />
                          Error{phase ? ` (${phase})` : ''}
                        </span>
                        <span className="font-mono text-[10.5px] text-status-danger/70 tabular-nums">
                          {formatClock(ev.created_at)}
                        </span>
                      </div>
                      <pre className="mt-1.5 whitespace-pre-wrap break-words font-mono text-[11.5px] leading-relaxed text-ink">
                        {msg}
                      </pre>
                    </div>
                  );
                }

                default:
                  return null;
              }
            })}

            {events.length === 0 && !isTerminal && (
              <div className="flex items-center gap-2.5 py-2 text-[12.5px] text-ink-secondary">
                <Loader2 className="h-3.5 w-3.5 animate-spin text-ink-muted" />
                <span>
                  {run.state === 'running'
                    ? `${activeAgent.label} is working…`
                    : `Starting ${activeAgent.label}…`}
                </span>
              </div>
            )}

            {events.length > 0 &&
              run.state === 'running' &&
              !hasPendingHuman &&
              timelineItems[timelineItems.length - 1]?.kind !== 'activity' && (
                <div className="flex items-center gap-2 py-1 text-[12px] text-ink-secondary">
                  <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-ink-muted" />
                  <span className="font-medium">{activeAgent.label} is working…</span>
                </div>
              )}
          </div>
        </div>

        {!stickToBottom && (
          <button
            type="button"
            onClick={scrollToBottom}
            className="absolute bottom-3 right-5 inline-flex items-center gap-1.5 rounded-full border border-line bg-surface px-3 py-1.5 text-[11.5px] font-medium text-ink shadow-popover transition-colors cursor-pointer hover:bg-elevated"
          >
            <ArrowDown className="h-3 w-3" />
            Latest
          </button>
        )}
      </div>

      {hasPendingHuman &&
        activeHumanRequest &&
        (activeHumanRequest.kind === 'auth_login' && activeHumanRequest.authUrl ? (
          <AuthLoginCard
            request={activeHumanRequest}
            authUrl={activeHumanRequest.authUrl}
            busyAction={authActionBusy}
            disabledActions={sending || authActionBusy !== null}
            onRetry={(reqId) => void handleAuthAction('retry', reqId)}
            onCancel={(reqId) => void handleAuthAction('cancel', reqId)}
          />
        ) : (
          <div className="border-t border-status-attention/35 bg-status-attention-soft/60 px-4 py-3">
            <div className="mx-auto max-w-[68ch]">
              <div className="flex items-start gap-3">
                <div className="mt-1">
                  <StatusDot tone="attention" pulse size="md" />
                </div>
                <div className="min-w-0 flex-1">
                  <div className="flex flex-wrap items-center gap-2">
                    <span className="text-[12.5px] font-semibold text-ink">Input needed</span>
                    {activeHumanRequest.needsBrowserTakeover && (
                      <Badge tone="attention" size="sm">
                        Browser action
                      </Badge>
                    )}
                  </div>
                  <p className="mt-1 whitespace-pre-wrap break-words text-[13px] leading-relaxed text-ink">
                    <TextWithHttpsLinks text={activeHumanRequest.question} />
                  </p>
                  {activeHumanRequest.reason && (
                    <p className="mt-0.5 whitespace-pre-wrap break-words text-[12px] text-ink-secondary">
                      <TextWithHttpsLinks text={activeHumanRequest.reason} />
                    </p>
                  )}

                  {activeHumanRequest.needsBrowserTakeover && (
                    <div className="mt-2.5 flex flex-wrap items-center gap-2">
                      <Button
                        variant="secondary"
                        size="sm"
                        loading={takingOver}
                        onClick={() => void handleTakeoverClick()}
                        icon={<MonitorPlay className="h-3.5 w-3.5" />}
                      >
                        Open Browser &amp; Take Control
                      </Button>
                    </div>
                  )}
                </div>
              </div>
            </div>
          </div>
        ))}

      <form onSubmit={handleSubmit} className="shrink-0 bg-canvas px-4 pb-3.5 pt-2">
        <div className="mx-auto max-w-[68ch]">
          {sendError && (
            <div className="mb-2 rounded-lg border border-status-danger/35 bg-status-danger-soft px-3 py-1.5 text-[12px] text-status-danger">
              {sendError}
            </div>
          )}

          <div
            className={`overflow-hidden rounded-xl border bg-surface transition-colors focus-within:border-accent ${
              hasPendingHuman ? 'border-status-attention/50' : 'border-line'
            }`}
          >
            <textarea
              id="timeline-composer"
              ref={inputRef}
              rows={2}
              value={draft}
              disabled={sending || authActionBusy !== null || isTerminal}
              autoComplete={isActiveAuthLogin ? 'off' : undefined}
              spellCheck={isActiveAuthLogin ? false : undefined}
              onChange={(e) => setDraft(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter' && !e.shiftKey) {
                  e.preventDefault();
                  e.currentTarget.form?.requestSubmit();
                }
              }}
              placeholder={
                isTerminal
                  ? 'This run has ended.'
                  : environmentHibernated
                    ? 'Environment hibernated — send a message to wake and continue…'
                    : isActiveAuthLogin
                      ? 'Paste authorization code or callback URL…'
                      : hasPendingHuman
                        ? `Reply to ${activeAgent.label}…`
                        : `Message ${activeAgent.label}…`
              }
              className={`block w-full resize-none bg-transparent px-3.5 pt-2.5 pb-1 text-[13.5px] leading-relaxed text-ink placeholder:text-ink-muted focus:outline-none disabled:cursor-not-allowed disabled:opacity-50 ${
                isActiveAuthLogin ? 'font-mono text-[12.5px]' : ''
              }`}
            />

            <div className="flex items-center justify-between gap-2 px-3 pb-2 pt-1">
              <span className="text-[11px] text-ink-muted">
                {isActiveAuthLogin
                  ? 'Code is redacted from the timeline'
                  : 'Enter to send · Shift+Enter for new line'}
              </span>

              <Button
                type="submit"
                variant="primary"
                size="xs"
                loading={sending}
                disabled={authActionBusy !== null || isTerminal || !draft.trim()}
                icon={
                  isActiveAuthLogin ? (
                    <KeyRound className="h-3 w-3" />
                  ) : (
                    <Send className="h-3 w-3" />
                  )
                }
              >
                {isActiveAuthLogin ? 'Complete sign-in' : hasPendingHuman ? 'Reply' : 'Send'}
              </Button>
            </div>
          </div>
        </div>
      </form>
    </div>
  );
}
