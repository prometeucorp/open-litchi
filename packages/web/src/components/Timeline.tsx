import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  AlertCircle,
  AlertTriangle,
  ArrowDown,
  Bot,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Copy,
  ExternalLink,
  FileText,
  Globe,
  Hand,
  Image as ImageIcon,
  Info,
  KeyRound,
  Loader2,
  Lock,
  MessageSquare,
  Milestone,
  MonitorPlay,
  RefreshCw,
  Send,
  ShieldCheck,
  Sparkles,
  Terminal,
  User,
  Wrench,
  X,
} from 'lucide-react';
import type { Session, SessionEvent, SessionState } from '../types/api';
import {
  artifactUrl,
  extractLatestHumanRequest,
  formatBytes,
  formatClock,
  isSessionTerminal,
  parseHumanRequestPayload,
  parsePayloadObject,
  pickString,
  previewUrl,
  splitTextWithHttpsLinks,
  type HumanRequestInfo,
} from '../lib/format';
import type { LightboxImage } from './ArtifactLightbox';
import { StateBadge } from './StateBadge';

interface TimelineProps {
  session: Session;
  events: SessionEvent[];
  wsStatus: 'connecting' | 'connected' | 'disconnected';
  onSendMessage: (message: string, requestId?: string) => Promise<void>;
  onOpenBrowserAndTakeover: () => Promise<void>;
  onOpenImage: (image: LightboxImage) => void;
}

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
    return value.length > 90 ? `${value.slice(0, 90)}…` : value;
  }
  if (typeof value === 'object' && !Array.isArray(value)) {
    const obj = value as Record<string, unknown>;
    for (const k of ['command', 'url', 'path', 'file_path', 'pattern', 'query', 'selector', 'label', 'question', 'summary']) {
      const v = obj[k];
      if (typeof v === 'string' && v.trim()) {
        const s = v.trim();
        return s.length > 90 ? `${s.slice(0, 90)}…` : s;
      }
    }
  }
  try {
    const raw = JSON.stringify(value);
    return raw.length > 90 ? `${raw.slice(0, 90)}…` : raw;
  } catch {
    return '';
  }
}

function CollapsibleToolRow({
  event,
  kind,
}: {
  event: SessionEvent;
  kind: 'tool_call' | 'tool_result';
}) {
  const [expanded, setExpanded] = useState(false);
  const obj = parsePayloadObject(event.payload);

  if (kind === 'tool_call') {
    const toolName = pickString(obj, ['name', 'tool', 'method']) || 'tool';
    const summary = summarizeInput(obj.input ?? obj.args ?? obj.arguments);
    const fullBody = stringifyCompact(obj.input ?? obj.args ?? obj.arguments ?? obj);

    return (
      <div className="rounded-lg border border-zinc-800/80 bg-[#0d0e12]">
        <button
          type="button"
          onClick={() => setExpanded((v) => !v)}
          className="flex w-full items-center gap-2 px-3 py-2 text-left transition hover:bg-zinc-900/70"
        >
          {expanded ? (
            <ChevronDown className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
          ) : (
            <ChevronRight className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
          )}
          <Wrench className="h-3.5 w-3.5 shrink-0 text-sky-400" />
          <span className="font-mono text-xs font-medium text-sky-300">{toolName}</span>
          {summary && (
            <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-zinc-400">
              {summary}
            </span>
          )}
          <span className="shrink-0 font-mono text-[10px] text-zinc-600 tabular-nums">
            {formatClock(event.created_at)}
          </span>
        </button>
        {expanded && (
          <div className="border-t border-zinc-800/70 bg-zinc-950/90 p-3">
            <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words font-mono text-[11px] leading-relaxed text-zinc-300">
              {fullBody}
            </pre>
          </div>
        )}
      </div>
    );
  }

  const isError = Boolean(obj.is_error ?? obj.isError);
  const content = obj.content ?? obj.output ?? obj.result ?? obj;
  const summary = summarizeInput(content);
  const fullBody = stringifyCompact(content);

  return (
    <div
      className={`rounded-lg border ${
        isError
          ? 'border-rose-500/35 bg-rose-500/[0.04]'
          : 'border-zinc-800/60 bg-zinc-950/60'
      }`}
    >
      <button
        type="button"
        onClick={() => setExpanded((v) => !v)}
        className="flex w-full items-center gap-2 px-3 py-1.5 text-left transition hover:bg-zinc-900/50"
      >
        {expanded ? (
          <ChevronDown className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
        ) : (
          <ChevronRight className="h-3.5 w-3.5 shrink-0 text-zinc-500" />
        )}
        <CheckCircle2
          className={`h-3.5 w-3.5 shrink-0 ${isError ? 'text-rose-400' : 'text-zinc-500'}`}
        />
        <span
          className={`font-mono text-[11px] font-medium ${
            isError ? 'text-rose-300' : 'text-zinc-400'
          }`}
        >
          {isError ? 'tool_error' : 'tool_result'}
        </span>
        {summary && (
          <span className="min-w-0 flex-1 truncate font-mono text-[11px] text-zinc-500">
            {summary}
          </span>
        )}
        <span className="shrink-0 font-mono text-[10px] text-zinc-600 tabular-nums">
          {formatClock(event.created_at)}
        </span>
      </button>
      {expanded && (
        <div className="border-t border-zinc-800/60 bg-zinc-950 p-3">
          <pre
            className={`max-h-72 overflow-auto whitespace-pre-wrap break-words font-mono text-[11px] leading-relaxed ${
              isError ? 'text-rose-200' : 'text-zinc-300'
            }`}
          >
            {fullBody}
          </pre>
        </div>
      )}
    </div>
  );
}

function CollapsiblePlanRow({ event }: { event: SessionEvent }) {
  const [expanded, setExpanded] = useState(false);
  const obj = parsePayloadObject(event.payload);
  const text = pickString(obj, ['text', 'plan', 'thinking', 'summary']) || stringifyCompact(obj);

  return (
    <div className="rounded-lg border border-indigo-500/20 bg-indigo-500/[0.04]">
      <button
        type="button"
        onClick={() => setExpanded((v) => !v)}
        className="flex w-full items-center gap-2 px-3 py-2 text-left transition hover:bg-indigo-500/[0.07]"
      >
        {expanded ? (
          <ChevronDown className="h-3.5 w-3.5 shrink-0 text-indigo-400" />
        ) : (
          <ChevronRight className="h-3.5 w-3.5 shrink-0 text-indigo-400" />
        )}
        <Sparkles className="h-3.5 w-3.5 shrink-0 text-indigo-400" />
        <span className="text-xs font-medium text-indigo-300">Raciocínio / Plano</span>
        {!expanded && (
          <span className="min-w-0 flex-1 truncate text-[11px] text-zinc-400">{text}</span>
        )}
        <span className="shrink-0 font-mono text-[10px] text-zinc-600 tabular-nums">
          {formatClock(event.created_at)}
        </span>
      </button>
      {expanded && (
        <div className="border-t border-indigo-500/15 px-3.5 py-2.5 text-xs leading-relaxed text-zinc-300 whitespace-pre-wrap">
          {text}
        </div>
      )}
    </div>
  );
}

const DEFAULT_AUTH_LOGIN_STEPS = [
  'Abra o link do Google acima.',
  'Conclua o login e copie o código de autorização (ou a URL completa de callback).',
  'Cole abaixo e clique em Concluir login.',
];

async function copyTextWithFallback(text: string): Promise<boolean> {
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // Fall through to execCommand fallback for non-HTTPS or restricted origins
    }
  }
  try {
    const el = document.createElement('textarea');
    el.value = text;
    el.setAttribute('readonly', '');
    el.style.position = 'fixed';
    el.style.left = '-9999px';
    el.style.opacity = '0';
    document.body.appendChild(el);
    el.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(el);
    return ok;
  } catch {
    return false;
  }
}

function extractAuthLoginSteps(reason: string): string[] {
  const lines = reason
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
  if (lines.length >= 2) {
    return lines.map((line) => line.replace(/^\d+[.)]\s*/, '').trim()).filter(Boolean);
  }
  return DEFAULT_AUTH_LOGIN_STEPS;
}

function renderAuthStepText(step: string) {
  const marker = 'Concluir login';
  const idx = step.indexOf(marker);
  if (idx === -1) return step;
  return (
    <>
      {step.slice(0, idx)}
      <strong className="font-semibold text-zinc-100">{marker}</strong>
      {step.slice(idx + marker.length)}
    </>
  );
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
            className="inline-flex items-baseline gap-0.5 break-all font-medium text-emerald-300 underline decoration-emerald-400/50 underline-offset-2 transition hover:text-emerald-200"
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

interface AuthLoginCardProps {
  request: HumanRequestInfo;
  authUrl: string;
  isActivePending: boolean;
  variant: 'banner' | 'event';
  createdAt?: string;
  busyAction: 'retry' | 'cancel' | null;
  disabledActions: boolean;
  onRetry: (requestId: string) => void;
  onCancel: (requestId: string) => void;
}

function AuthLoginCard({
  request,
  authUrl,
  isActivePending,
  variant,
  createdAt,
  busyAction,
  disabledActions,
  onRetry,
  onCancel,
}: AuthLoginCardProps) {
  const [copied, setCopied] = useState(false);
  const copyTimerRef = useRef<number | null>(null);

  useEffect(() => {
    setCopied(false);
  }, [authUrl]);

  useEffect(() => {
    return () => {
      if (copyTimerRef.current !== null) {
        window.clearTimeout(copyTimerRef.current);
      }
    };
  }, []);

  const handleCopy = async () => {
    const ok = await copyTextWithFallback(authUrl);
    if (!ok) return;
    setCopied(true);
    if (copyTimerRef.current !== null) {
      window.clearTimeout(copyTimerRef.current);
    }
    copyTimerRef.current = window.setTimeout(() => {
      setCopied(false);
      copyTimerRef.current = null;
    }, 2000);
  };

  const steps = useMemo(() => extractAuthLoginSteps(request.reason), [request.reason]);
  const isAntigravity = !request.provider || request.provider === 'antigravity';
  const showAttemptBadge = Boolean(request.attempt && request.attempt > 1);

  const containerClass =
    variant === 'banner'
      ? 'max-h-[45vh] overflow-y-auto border-b border-amber-500/45 bg-gradient-to-b from-amber-500/[0.11] via-[#12110e] to-[#0c0d10] px-4 py-3'
      : isActivePending
        ? 'rounded-xl border border-amber-500/45 bg-[#12110e] p-3.5 shadow-[0_0_0_1px_rgba(245,158,11,0.08)]'
        : 'rounded-xl border border-zinc-800/90 bg-[#0e1015] p-3.5';

  return (
    <div className={containerClass}>
      <div className="flex items-start gap-3">
        <div
          className={`mt-0.5 flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border ${
            isActivePending
              ? 'border-emerald-500/40 bg-emerald-500/15 text-emerald-300'
              : 'border-zinc-700/80 bg-zinc-900 text-zinc-400'
          }`}
        >
          <KeyRound className="h-3.5 w-3.5" />
        </div>

        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-xs font-semibold text-zinc-100">
                {isAntigravity ? (
                  <>
                    Login no Google Antigravity (
                    <code className="font-mono text-emerald-300">agy</code>)
                  </>
                ) : (
                  `Login (${request.provider})`
                )}
              </span>
              {isActivePending ? (
                <span className="inline-flex items-center gap-1 rounded-full border border-amber-400/35 bg-amber-500/15 px-2 py-0.5 text-[10px] font-medium text-amber-200">
                  <span className="h-1.5 w-1.5 animate-pulse rounded-full bg-amber-400" />
                  Aguardando código
                </span>
              ) : (
                <span className="rounded-full border border-zinc-700/80 bg-zinc-900 px-2 py-0.5 text-[10px] font-medium text-zinc-400">
                  Link anterior
                </span>
              )}
              {showAttemptBadge && (
                <span className="rounded-full border border-zinc-700/80 bg-zinc-900/90 px-2 py-0.5 font-mono text-[10px] text-zinc-300">
                  Tentativa #{request.attempt}
                </span>
              )}
            </div>

            {variant === 'event' && createdAt && (
              <span className="shrink-0 font-mono text-[10px] text-zinc-500 tabular-nums">
                {formatClock(createdAt)}
              </span>
            )}
          </div>

          {request.question && (
            <p className="mt-1 text-xs leading-relaxed text-zinc-300">{request.question}</p>
          )}

          {request.previousError && (
            <div className="mt-2 flex items-start gap-2 rounded-lg border border-rose-500/40 bg-rose-500/10 px-2.5 py-2 text-[11px] leading-snug text-rose-100">
              <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-rose-400" />
              <div className="min-w-0 flex-1">
                <span className="font-semibold text-rose-200">
                  {request.attempt && request.attempt > 1
                    ? `Tentativa #${request.attempt} — `
                    : 'Tentativa anterior — '}
                </span>
                <span>{request.previousError}</span>
                <span className="mt-0.5 block text-[10.5px] text-rose-200/75">
                  Um novo link de login foi gerado abaixo.
                </span>
              </div>
            </div>
          )}

          {/* Action Buttons */}
          <div className="mt-2.5 flex flex-wrap items-center gap-2">
            <a
              href={authUrl}
              target="_blank"
              rel="noopener noreferrer"
              className={
                isActivePending
                  ? 'inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3 py-1.5 text-xs font-semibold text-zinc-950 shadow-sm transition hover:bg-emerald-400'
                  : 'inline-flex items-center gap-1.5 rounded-lg border border-emerald-500/35 bg-emerald-500/10 px-3 py-1.5 text-xs font-medium text-emerald-200 transition hover:bg-emerald-500/20'
              }
            >
              <ExternalLink className="h-3.5 w-3.5" />
              Abrir link de login no Google
            </a>

            <button
              type="button"
              onClick={() => void handleCopy()}
              className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-700/80 bg-zinc-900/90 px-2.5 py-1.5 text-xs font-medium text-zinc-200 transition hover:border-zinc-600 hover:bg-zinc-800"
            >
              {copied ? (
                <>
                  <Check className="h-3.5 w-3.5 text-emerald-400" />
                  <span className="text-emerald-300">Copiado!</span>
                </>
              ) : (
                <>
                  <Copy className="h-3.5 w-3.5 text-zinc-400" />
                  Copiar link
                </>
              )}
            </button>

            {isActivePending && (
              <>
                <button
                  type="button"
                  onClick={() => onRetry(request.requestId)}
                  disabled={disabledActions}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-zinc-700/80 bg-zinc-900/90 px-2.5 py-1.5 text-xs font-medium text-zinc-200 transition hover:border-amber-500/45 hover:text-amber-200 disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {busyAction === 'retry' ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin text-amber-300" />
                  ) : (
                    <RefreshCw className="h-3.5 w-3.5 text-zinc-400" />
                  )}
                  Gerar novo link
                </button>

                <button
                  type="button"
                  onClick={() => onCancel(request.requestId)}
                  disabled={disabledActions}
                  className="inline-flex items-center gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-xs font-medium text-rose-200 transition hover:bg-rose-500/20 disabled:cursor-not-allowed disabled:opacity-50"
                >
                  {busyAction === 'cancel' ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    <X className="h-3.5 w-3.5" />
                  )}
                  Cancelar
                </button>
              </>
            )}
          </div>

          {/* Verified HTTPS URL preview */}
          <div className="mt-2 flex items-center gap-1.5 rounded-md border border-zinc-800/80 bg-zinc-950/85 px-2.5 py-1 font-mono text-[10px] text-zinc-400">
            <Lock className="h-2.5 w-2.5 shrink-0 text-emerald-400/80" />
            <span className="min-w-0 flex-1 truncate">{authUrl}</span>
          </div>

          {/* Numbered PT-BR instructions */}
          <ol className="mt-2.5 space-y-1 text-[11px] leading-snug text-zinc-300">
            {steps.map((step, idx) => (
              <li key={idx} className="flex items-start gap-2">
                <span className="mt-0.5 flex h-4 w-4 shrink-0 items-center justify-center rounded-full border border-emerald-500/35 bg-emerald-500/10 font-mono text-[10px] font-semibold text-emerald-300">
                  {idx + 1}
                </span>
                <span className="min-w-0 flex-1">{renderAuthStepText(step)}</span>
              </li>
            ))}
          </ol>
        </div>
      </div>
    </div>
  );
}

export function Timeline({
  session,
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

  const isNeedsHuman = session.state === 'needs_human';
  const isTerminal = isSessionTerminal(session.state);

  const activeHumanRequest = useMemo(() => {
    if (!isNeedsHuman && !session.pending_human_request_id) return null;
    return extractLatestHumanRequest(events, session.pending_human_request_id);
  }, [events, isNeedsHuman, session.pending_human_request_id]);

  const isActiveAuthLogin = Boolean(isNeedsHuman && activeHumanRequest?.kind === 'auth_login');

  // Auto-scroll when new events arrive if user is near bottom
  useEffect(() => {
    if (!stickToBottom || !scrollRef.current) return;
    scrollRef.current.scrollTop = scrollRef.current.scrollHeight;
  }, [events.length, stickToBottom]);

  // Reset scroll behavior on session change
  useEffect(() => {
    setStickToBottom(true);
    setSendError(null);
    if (scrollRef.current) {
      scrollRef.current.scrollTop = scrollRef.current.scrollHeight;
    }
  }, [session.id]);

  const handleScroll = () => {
    const el = scrollRef.current;
    if (!el) return;
    const distanceFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    setStickToBottom(distanceFromBottom < 80);
  };

  const scrollToBottom = () => {
    setStickToBottom(true);
    if (scrollRef.current) {
      scrollRef.current.scrollTo({
        top: scrollRef.current.scrollHeight,
        behavior: 'smooth',
      });
    }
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
        session.pending_human_request_id ||
        (isNeedsHuman ? activeHumanRequest?.requestId : undefined) ||
        undefined;
      await onSendMessage(action, targetReqId);
      setStickToBottom(true);
    } catch (err) {
      setSendError(
        err instanceof Error
          ? err.message
          : action === 'retry'
            ? 'Falha ao gerar novo link de login'
            : 'Falha ao cancelar login',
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
        session.pending_human_request_id ||
        (isNeedsHuman ? activeHumanRequest?.requestId : undefined) ||
        undefined;
      await onSendMessage(text, reqId);
      setDraft('');
      setStickToBottom(true);
    } catch (err) {
      setSendError(err instanceof Error ? err.message : 'Falha ao enviar mensagem');
    } finally {
      setSending(false);
    }
  };

  return (
    <div className="flex h-full min-h-0 flex-col bg-zinc-950">
      {/* Sub-header */}
      <div className="flex items-center justify-between border-b border-zinc-800/80 bg-[#0c0d10] px-4 py-2">
        <div className="flex items-center gap-2">
          <MessageSquare className="h-3.5 w-3.5 text-zinc-400" />
          <span className="text-xs font-semibold text-zinc-200">Timeline ao Vivo</span>
          <span className="rounded bg-zinc-900 px-1.5 py-0.5 font-mono text-[10px] text-zinc-400 tabular-nums">
            {events.length}
          </span>
        </div>

        <div className="flex items-center gap-1.5 font-mono text-[10px]">
          <span
            className={`h-1.5 w-1.5 rounded-full ${
              wsStatus === 'connected'
                ? 'bg-emerald-400'
                : wsStatus === 'connecting'
                  ? 'animate-pulse bg-amber-400'
                  : 'bg-zinc-600'
            }`}
          />
          <span className="text-zinc-400">
            {wsStatus === 'connected'
              ? 'stream ativo'
              : wsStatus === 'connecting'
                ? 'conectando…'
                : 'reconectando…'}
          </span>
        </div>
      </div>

      {/* Prominent Sticky Needs Human Banner */}
      {isNeedsHuman &&
        activeHumanRequest &&
        (activeHumanRequest.kind === 'auth_login' && activeHumanRequest.authUrl ? (
          <AuthLoginCard
            request={activeHumanRequest}
            authUrl={activeHumanRequest.authUrl}
            isActivePending={true}
            variant="banner"
            busyAction={authActionBusy}
            disabledActions={sending || authActionBusy !== null}
            onRetry={(reqId) => void handleAuthAction('retry', reqId)}
            onCancel={(reqId) => void handleAuthAction('cancel', reqId)}
          />
        ) : (
          <div className="border-b border-amber-500/45 bg-amber-500/10 px-4 py-3">
            <div className="flex items-start gap-3">
              <div className="mt-0.5 flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border border-amber-400/40 bg-amber-400/15 text-amber-300">
                <AlertTriangle className="h-4 w-4 animate-pulse" />
              </div>
              <div className="min-w-0 flex-1">
                <div className="flex flex-wrap items-center gap-2">
                  <span className="text-xs font-semibold uppercase tracking-wide text-amber-300">
                    Ação Humana Necessária
                  </span>
                  {activeHumanRequest.needsBrowserTakeover && (
                    <span className="rounded-full border border-amber-400/35 bg-amber-500/20 px-2 py-0.5 text-[10px] font-medium text-amber-200">
                      Requer Browser Takeover
                    </span>
                  )}
                </div>
                <p className="mt-1 whitespace-pre-wrap break-words text-xs font-medium leading-relaxed text-amber-50">
                  <TextWithHttpsLinks text={activeHumanRequest.question} />
                </p>
                {activeHumanRequest.reason && (
                  <p className="mt-0.5 whitespace-pre-wrap break-words text-[11px] text-amber-200/80">
                    <TextWithHttpsLinks text={activeHumanRequest.reason} />
                  </p>
                )}

                <div className="mt-2.5 flex flex-wrap items-center gap-2">
                  {activeHumanRequest.needsBrowserTakeover && (
                    <button
                      type="button"
                      onClick={handleTakeoverClick}
                      disabled={takingOver}
                      className="inline-flex items-center gap-1.5 rounded-lg bg-amber-400 px-3 py-1.5 text-xs font-semibold text-zinc-950 shadow-sm transition hover:bg-amber-300 disabled:opacity-60"
                    >
                      {takingOver ? (
                        <Loader2 className="h-3.5 w-3.5 animate-spin" />
                      ) : (
                        <MonitorPlay className="h-3.5 w-3.5" />
                      )}
                      Abrir Browser e Assumir Controle
                    </button>
                  )}
                  <button
                    type="button"
                    onClick={() => inputRef.current?.focus()}
                    className="inline-flex items-center gap-1.5 rounded-lg border border-amber-400/40 bg-zinc-950/60 px-2.5 py-1.5 text-xs font-medium text-amber-200 transition hover:bg-amber-500/15"
                  >
                    Responder abaixo
                  </button>
                </div>
              </div>
            </div>
          </div>
        ))}

      {/* Event Stream */}
      <div className="relative flex-1 min-h-0">
        <div
          ref={scrollRef}
          onScroll={handleScroll}
          className="h-full overflow-y-auto px-4 py-4 space-y-3"
        >
          {/* Initial Task Prompt Card */}
          <div className="rounded-xl border border-zinc-800/90 bg-[#0e1015] p-3.5">
            <div className="flex items-center justify-between gap-2 text-[11px] text-zinc-400">
              <span className="inline-flex items-center gap-1.5 font-medium text-zinc-300">
                <User className="h-3.5 w-3.5 text-emerald-400" />
                Prompt Inicial
              </span>
              <span className="font-mono text-[10px] text-zinc-500 tabular-nums">
                {formatClock(session.created_at)}
              </span>
            </div>
            <p className="mt-2 whitespace-pre-wrap text-xs leading-relaxed text-zinc-100">
              {session.prompt}
            </p>
            {session.repo_url && (
              <div className="mt-2.5 flex items-center gap-2 border-t border-zinc-800/70 pt-2 font-mono text-[10px] text-zinc-500">
                <span className="truncate">{session.repo_url}</span>
                {session.branch_name && (
                  <span className="shrink-0 rounded bg-zinc-900 px-1.5 py-0.5 text-emerald-400">
                    {session.branch_name}
                  </span>
                )}
              </div>
            )}
          </div>

          {/* Events */}
          {events.map((ev) => {
            const obj = parsePayloadObject(ev.payload);

            switch (ev.type) {
              case 'assistant_message': {
                const text = pickString(obj, ['text', 'message', 'content']) || stringifyCompact(obj);
                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="rounded-xl border border-zinc-800/80 bg-[#0f1117] p-3.5"
                  >
                    <div className="mb-1.5 flex items-center justify-between gap-2">
                      <span className="inline-flex items-center gap-1.5 text-[11px] font-medium text-emerald-300">
                        <Bot className="h-3.5 w-3.5" />
                        Agente
                      </span>
                      <span className="font-mono text-[10px] text-zinc-600 tabular-nums">
                        #{ev.seq} • {formatClock(ev.created_at)}
                      </span>
                    </div>
                    <div className="whitespace-pre-wrap break-words text-xs leading-relaxed text-zinc-100">
                      {text}
                    </div>
                  </div>
                );
              }

              case 'user_message':
              case 'human_reply': {
                const rawText = pickString(obj, ['message', 'reply', 'text']);
                const isReply = ev.type === 'human_reply';
                const isRedacted = isReply && obj.redacted === true;
                const text =
                  rawText ||
                  (isRedacted
                    ? 'Código de autorização enviado (ocultado por segurança)'
                    : stringifyCompact(obj));
                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className={`rounded-xl border p-3.5 ${
                      isReply
                        ? 'border-amber-500/35 bg-amber-500/[0.08]'
                        : 'border-emerald-500/30 bg-emerald-500/[0.06]'
                    }`}
                  >
                    <div className="mb-1.5 flex items-center justify-between gap-2">
                      <div className="flex flex-wrap items-center gap-2">
                        <span
                          className={`inline-flex items-center gap-1.5 text-[11px] font-medium ${
                            isReply ? 'text-amber-300' : 'text-emerald-300'
                          }`}
                        >
                          <User className="h-3.5 w-3.5" />
                          {isReply ? 'Resposta do Operador' : 'Operador'}
                        </span>
                        {isRedacted && (
                          <span className="inline-flex items-center gap-1 rounded-full border border-emerald-500/35 bg-emerald-500/12 px-2 py-0.5 text-[10px] font-medium text-emerald-300">
                            <ShieldCheck className="h-3 w-3" />
                            Ocultado por segurança
                          </span>
                        )}
                      </div>
                      <span className="font-mono text-[10px] text-zinc-500 tabular-nums">
                        {formatClock(ev.created_at)}
                      </span>
                    </div>
                    {isRedacted ? (
                      <div className="flex items-center gap-2 text-xs leading-relaxed text-zinc-200">
                        <Lock className="h-3.5 w-3.5 shrink-0 text-emerald-400/90" />
                        <span className="whitespace-pre-wrap break-words">{text}</span>
                      </div>
                    ) : (
                      <div className="whitespace-pre-wrap break-words text-xs leading-relaxed text-zinc-100">
                        {text}
                      </div>
                    )}
                  </div>
                );
              }

              case 'tool_call':
                return <CollapsibleToolRow key={`${ev.seq}-${ev.id}`} event={ev} kind="tool_call" />;

              case 'tool_result':
                return <CollapsibleToolRow key={`${ev.seq}-${ev.id}`} event={ev} kind="tool_result" />;

              case 'plan':
                return <CollapsiblePlanRow key={`${ev.seq}-${ev.id}`} event={ev} />;

              case 'progress': {
                const phase = pickString(obj, ['phase', 'stage']) || 'progresso';
                const summary = pickString(obj, ['summary', 'message', 'text']);
                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="flex items-start gap-2.5 rounded-lg border border-cyan-500/25 bg-cyan-500/[0.06] px-3 py-2.5"
                  >
                    <Milestone className="mt-0.5 h-3.5 w-3.5 shrink-0 text-cyan-400" />
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center justify-between gap-2">
                        <span className="rounded bg-cyan-500/15 px-1.5 py-0.5 font-mono text-[10px] font-semibold uppercase tracking-wide text-cyan-300">
                          {phase}
                        </span>
                        <span className="font-mono text-[10px] text-zinc-500 tabular-nums">
                          {formatClock(ev.created_at)}
                        </span>
                      </div>
                      {summary && (
                        <p className="mt-1 text-xs leading-snug text-zinc-200">{summary}</p>
                      )}
                    </div>
                  </div>
                );
              }

              case 'artifact': {
                const artId = pickString(obj, ['artifact_id', 'id']);
                const name = pickString(obj, ['name']) || 'artefato';
                const mime = pickString(obj, ['mime_type', 'mimeType']);
                const url = artifactUrl(artId, pickString(obj, ['url']));
                const sizeBytes = typeof obj.size_bytes === 'number' ? obj.size_bytes : undefined;
                const isImage = mime.startsWith('image/');

                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="rounded-xl border border-zinc-800 bg-[#0d0e12] p-3"
                  >
                    <div className="flex items-center justify-between gap-2">
                      <div className="flex items-center gap-2 min-w-0">
                        {isImage ? (
                          <ImageIcon className="h-3.5 w-3.5 shrink-0 text-emerald-400" />
                        ) : (
                          <FileText className="h-3.5 w-3.5 shrink-0 text-sky-400" />
                        )}
                        <span className="truncate font-mono text-xs font-medium text-zinc-200">
                          {name}
                        </span>
                        {sizeBytes && (
                          <span className="shrink-0 font-mono text-[10px] text-zinc-500 tabular-nums">
                            {formatBytes(sizeBytes)}
                          </span>
                        )}
                      </div>
                      <span className="shrink-0 font-mono text-[10px] text-zinc-600 tabular-nums">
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
                        className="group relative mt-2.5 block w-full overflow-hidden rounded-lg border border-zinc-800 bg-zinc-950 text-left transition hover:border-emerald-500/50"
                      >
                        <img
                          src={url}
                          alt={name}
                          loading="lazy"
                          className="max-h-56 w-full object-contain bg-zinc-950 transition group-hover:scale-[1.01]"
                        />
                        <div className="absolute bottom-2 right-2 rounded-md border border-zinc-700/80 bg-zinc-950/90 px-2 py-1 text-[10px] font-medium text-zinc-200 opacity-90 group-hover:opacity-100">
                          Ampliar screenshot
                        </div>
                      </button>
                    ) : (
                      <div className="mt-2">
                        <a
                          href={url}
                          target="_blank"
                          rel="noopener noreferrer"
                          className="inline-flex items-center gap-1.5 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-[11px] font-medium text-zinc-200 transition hover:border-zinc-700 hover:bg-zinc-800"
                        >
                          <ExternalLink className="h-3 w-3" />
                          Abrir artefato
                        </a>
                      </div>
                    )}
                  </div>
                );
              }

              case 'preview_registered': {
                const name = pickString(obj, ['name']) || 'preview';
                const port = Number(obj.vm_port ?? obj.port ?? 0);
                const href = previewUrl(session.id, port, pickString(obj, ['path']));
                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="flex items-center justify-between gap-3 rounded-lg border border-emerald-500/30 bg-emerald-500/[0.06] px-3 py-2.5"
                  >
                    <div className="flex items-center gap-2 min-w-0">
                      <Globe className="h-4 w-4 shrink-0 text-emerald-400" />
                      <div className="min-w-0">
                        <div className="flex items-center gap-1.5 text-xs font-medium text-emerald-200">
                          <span className="truncate">Preview registrado: {name}</span>
                          {port > 0 && (
                            <span className="rounded bg-emerald-500/15 px-1.5 py-0.2 font-mono text-[10px] text-emerald-300">
                              :{port}
                            </span>
                          )}
                        </div>
                        <div className="truncate font-mono text-[10px] text-zinc-400">{href}</div>
                      </div>
                    </div>
                    <a
                      href={href}
                      target="_blank"
                      rel="noopener noreferrer"
                      className="inline-flex shrink-0 items-center gap-1 rounded-md border border-emerald-500/40 bg-emerald-500/15 px-2.5 py-1 text-[11px] font-semibold text-emerald-200 transition hover:bg-emerald-500/25"
                    >
                      Abrir
                      <ExternalLink className="h-3 w-3" />
                    </a>
                  </div>
                );
              }

              case 'human_request': {
                const req = parseHumanRequestPayload(obj, undefined, ev.seq);
                const isEventActivePending =
                  isNeedsHuman &&
                  activeHumanRequest !== null &&
                  (activeHumanRequest.seq > 0
                    ? ev.seq === activeHumanRequest.seq
                    : Boolean(req.requestId && req.requestId === activeHumanRequest.requestId));

                if (req.kind === 'auth_login' && req.authUrl) {
                  return (
                    <AuthLoginCard
                      key={`${ev.seq}-${ev.id}`}
                      request={req}
                      authUrl={req.authUrl}
                      isActivePending={isEventActivePending}
                      variant="event"
                      createdAt={ev.created_at}
                      busyAction={authActionBusy}
                      disabledActions={sending || authActionBusy !== null}
                      onRetry={(reqId) => void handleAuthAction('retry', reqId)}
                      onCancel={(reqId) => void handleAuthAction('cancel', reqId)}
                    />
                  );
                }

                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="rounded-xl border border-amber-500/40 bg-amber-500/[0.08] p-3.5"
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="inline-flex items-center gap-1.5 text-xs font-semibold text-amber-300">
                        <AlertTriangle className="h-3.5 w-3.5" />
                        Pedido de Ajuda (Needs Human)
                      </span>
                      <span className="font-mono text-[10px] text-amber-200/60 tabular-nums">
                        {formatClock(ev.created_at)}
                      </span>
                    </div>
                    <p className="mt-1.5 whitespace-pre-wrap break-words text-xs leading-relaxed text-amber-50">
                      <TextWithHttpsLinks text={req.question} />
                    </p>
                    {req.reason && (
                      <p className="mt-1 whitespace-pre-wrap break-words text-[11px] text-amber-200/75">
                        <TextWithHttpsLinks text={req.reason} />
                      </p>
                    )}
                    {req.needsBrowserTakeover && (
                      <div className="mt-2.5">
                        <button
                          type="button"
                          onClick={handleTakeoverClick}
                          disabled={takingOver}
                          className="inline-flex items-center gap-1.5 rounded-md bg-amber-400 px-2.5 py-1 text-[11px] font-semibold text-zinc-950 transition hover:bg-amber-300"
                        >
                          <MonitorPlay className="h-3.5 w-3.5" />
                          Abrir Browser e Assumir Controle
                        </button>
                      </div>
                    )}
                  </div>
                );
              }

              case 'takeover_change': {
                const active = Boolean(obj.active);
                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="flex items-center gap-2 px-1 py-0.5 text-[11px] text-zinc-400"
                  >
                    <Hand className={`h-3 w-3 ${active ? 'text-amber-400' : 'text-emerald-400'}`} />
                    <span>
                      {active
                        ? 'Operador assumiu o controle do browser (agente pausado)'
                        : 'Controle do browser devolvido ao agente'}
                    </span>
                    <span className="ml-auto font-mono text-[10px] text-zinc-600 tabular-nums">
                      {formatClock(ev.created_at)}
                    </span>
                  </div>
                );
              }

              case 'state_change': {
                const state = pickString(obj, ['state']) as SessionState;
                const reason = pickString(obj, ['reason']);
                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="flex flex-wrap items-center gap-2 px-1 py-0.5 text-[11px] text-zinc-500"
                  >
                    <Info className="h-3 w-3 shrink-0 text-zinc-600" />
                    <span>Estado</span>
                    {state && <StateBadge state={state} compact />}
                    {reason && <span className="truncate text-zinc-400">— {reason}</span>}
                    <span className="ml-auto font-mono text-[10px] text-zinc-600 tabular-nums">
                      {formatClock(ev.created_at)}
                    </span>
                  </div>
                );
              }

              case 'error': {
                const msg = pickString(obj, ['message', 'error', 'text']) || stringifyCompact(obj);
                const phase = pickString(obj, ['phase', 'subtype']);
                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="rounded-lg border border-rose-500/40 bg-rose-500/10 p-3"
                  >
                    <div className="flex items-center justify-between gap-2">
                      <span className="inline-flex items-center gap-1.5 text-xs font-semibold text-rose-300">
                        <AlertCircle className="h-3.5 w-3.5" />
                        Erro{phase ? ` (${phase})` : ''}
                      </span>
                      <span className="font-mono text-[10px] text-rose-300/60 tabular-nums">
                        {formatClock(ev.created_at)}
                      </span>
                    </div>
                    <pre className="mt-1.5 whitespace-pre-wrap break-words font-mono text-[11px] leading-relaxed text-rose-100">
                      {msg}
                    </pre>
                  </div>
                );
              }

              case 'log':
              default: {
                const text =
                  pickString(obj, ['text', 'message']) ||
                  (obj.subtype
                    ? `[${String(obj.subtype)}]${obj.model ? ` model=${String(obj.model)}` : ''}`
                    : stringifyCompact(obj));
                const stream = pickString(obj, ['stream']);
                return (
                  <div
                    key={`${ev.seq}-${ev.id}`}
                    className="flex items-start gap-2 rounded-md bg-zinc-900/40 px-2.5 py-1.5 font-mono text-[11px] text-zinc-400"
                  >
                    <Terminal className="mt-0.5 h-3 w-3 shrink-0 text-zinc-600" />
                    <span className="min-w-0 flex-1 whitespace-pre-wrap break-words">
                      {stream ? `[${stream}] ` : ''}
                      {text}
                    </span>
                    <span className="shrink-0 text-[10px] text-zinc-600 tabular-nums">
                      {formatClock(ev.created_at)}
                    </span>
                  </div>
                );
              }
            }
          })}

          {events.length === 0 && (
            <div className="flex items-center gap-2 rounded-lg border border-zinc-800/70 bg-zinc-900/30 px-3.5 py-3 text-xs text-zinc-400">
              <Loader2 className="h-3.5 w-3.5 animate-spin text-emerald-400" />
              Aguardando eventos do ambiente da VM…
            </div>
          )}
        </div>

        {/* Floating Jump-to-Bottom Button */}
        {!stickToBottom && (
          <button
            type="button"
            onClick={scrollToBottom}
            className="absolute bottom-3 right-4 inline-flex items-center gap-1 rounded-full border border-zinc-700 bg-zinc-900/95 px-3 py-1 text-[11px] font-medium text-zinc-200 shadow-lg backdrop-blur-xs transition hover:border-emerald-500/50 hover:text-emerald-200"
          >
            <ArrowDown className="h-3 w-3" />
            Mais recentes
          </button>
        )}
      </div>

      {/* Bottom Message Composer */}
      <form
        onSubmit={handleSubmit}
        className={`border-t p-3 ${
          isActiveAuthLogin
            ? 'border-emerald-500/40 bg-emerald-500/[0.05]'
            : isNeedsHuman
              ? 'border-amber-500/40 bg-amber-500/[0.06]'
              : 'border-zinc-800/80 bg-[#0b0c0f]'
        }`}
      >
        {sendError && (
          <div className="mb-2 rounded-md border border-rose-500/40 bg-rose-500/10 px-2.5 py-1.5 text-[11px] text-rose-200">
            {sendError}
          </div>
        )}

        <div className="mb-1.5 flex items-center justify-between gap-2">
          <label
            htmlFor="timeline-composer"
            className={`inline-flex items-center gap-1.5 text-[11px] font-medium ${
              isActiveAuthLogin
                ? 'text-emerald-300'
                : isNeedsHuman
                  ? 'text-amber-300'
                  : 'text-zinc-400'
            }`}
          >
            {isActiveAuthLogin && <KeyRound className="h-3 w-3" />}
            {isActiveAuthLogin
              ? 'Colar código de autorização do Google'
              : isNeedsHuman
                ? 'Responder ao agente...'
                : 'Enviar mensagem ao agente'}
          </label>
          <span className="font-mono text-[10px] text-zinc-500">
            {isActiveAuthLogin
              ? 'Enter conclui login • código ocultado na timeline'
              : 'Enter envia • Shift+Enter quebra linha'}
          </span>
        </div>

        <div className="flex items-end gap-2">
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
                ? 'Sessão finalizada — não aceita novas mensagens.'
                : session.state === 'hibernated'
                  ? 'Sessão hibernada — envie uma mensagem para acordar a VM automaticamente...'
                  : isActiveAuthLogin
                    ? 'Cole aqui o código (ou URL de callback) exibido após autenticar...'
                    : isNeedsHuman
                      ? 'Responder ao agente... (ex: Login concluído, pode prosseguir!)'
                      : 'Enviar orientação, ajuste ou novo passo...'
            }
            className={`min-h-[42px] flex-1 resize-none rounded-lg border px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:outline-none disabled:opacity-50 ${
              isActiveAuthLogin
                ? 'border-emerald-500/45 bg-zinc-950/90 font-mono focus:border-emerald-400'
                : isNeedsHuman
                  ? 'border-amber-500/45 bg-zinc-950/90 focus:border-amber-400'
                  : 'border-zinc-800 bg-zinc-900/90 focus:border-emerald-500/60'
            }`}
          />
          <button
            type="submit"
            disabled={sending || authActionBusy !== null || isTerminal || !draft.trim()}
            className={`inline-flex h-[42px] shrink-0 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold transition disabled:cursor-not-allowed disabled:opacity-45 ${
              isActiveAuthLogin
                ? 'bg-emerald-500 text-zinc-950 hover:bg-emerald-400'
                : isNeedsHuman
                  ? 'bg-amber-400 text-zinc-950 hover:bg-amber-300'
                  : 'bg-emerald-500 text-zinc-950 hover:bg-emerald-400'
            }`}
          >
            {sending ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : isActiveAuthLogin ? (
              <KeyRound className="h-3.5 w-3.5" />
            ) : (
              <Send className="h-3.5 w-3.5" />
            )}
            {isActiveAuthLogin ? 'Concluir login' : isNeedsHuman ? 'Responder' : 'Enviar'}
          </button>
        </div>
      </form>
    </div>
  );
}
