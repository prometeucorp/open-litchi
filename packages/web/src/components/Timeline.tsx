import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  AlertCircle,
  AlertTriangle,
  ArrowDown,
  Bot,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  ExternalLink,
  FileText,
  Globe,
  Hand,
  Image as ImageIcon,
  Info,
  Loader2,
  MessageSquare,
  Milestone,
  MonitorPlay,
  Send,
  Sparkles,
  Terminal,
  User,
  Wrench,
} from 'lucide-react';
import type { Session, SessionEvent, SessionState } from '../types/api';
import {
  artifactUrl,
  extractLatestHumanRequest,
  formatBytes,
  formatClock,
  isSessionTerminal,
  parsePayloadObject,
  pickString,
  previewUrl,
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

  const handleSubmit = async (e: FormEvent) => {
    e.preventDefault();
    const text = draft.trim();
    if (!text || sending) return;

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
      {isNeedsHuman && activeHumanRequest && (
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
              <p className="mt-1 text-xs font-medium leading-relaxed text-amber-50">
                {activeHumanRequest.question}
              </p>
              {activeHumanRequest.reason && (
                <p className="mt-0.5 text-[11px] text-amber-200/80">{activeHumanRequest.reason}</p>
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
      )}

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
                const text = pickString(obj, ['message', 'reply', 'text']) || stringifyCompact(obj);
                const isReply = ev.type === 'human_reply';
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
                      <span
                        className={`inline-flex items-center gap-1.5 text-[11px] font-medium ${
                          isReply ? 'text-amber-300' : 'text-emerald-300'
                        }`}
                      >
                        <User className="h-3.5 w-3.5" />
                        {isReply ? 'Resposta do Operador' : 'Operador'}
                      </span>
                      <span className="font-mono text-[10px] text-zinc-500 tabular-nums">
                        {formatClock(ev.created_at)}
                      </span>
                    </div>
                    <div className="whitespace-pre-wrap break-words text-xs leading-relaxed text-zinc-100">
                      {text}
                    </div>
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
                const question = pickString(obj, ['question', 'message', 'text']);
                const reason = pickString(obj, ['reason', 'context']);
                const needsTakeover = Boolean(
                  obj.needs_browser_takeover ?? obj.needsBrowserTakeover ?? false,
                );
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
                    <p className="mt-1.5 text-xs leading-relaxed text-amber-50">{question}</p>
                    {reason && <p className="mt-1 text-[11px] text-amber-200/75">{reason}</p>}
                    {needsTakeover && (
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
          isNeedsHuman
            ? 'border-amber-500/40 bg-amber-500/[0.06]'
            : 'border-zinc-800/80 bg-[#0b0c0f]'
        }`}
      >
        {sendError && (
          <div className="mb-2 rounded-md border border-rose-500/40 bg-rose-500/10 px-2.5 py-1.5 text-[11px] text-rose-200">
            {sendError}
          </div>
        )}

        <div className="mb-1.5 flex items-center justify-between">
          <label
            htmlFor="timeline-composer"
            className={`text-[11px] font-medium ${
              isNeedsHuman ? 'text-amber-300' : 'text-zinc-400'
            }`}
          >
            {isNeedsHuman ? 'Responder ao agente...' : 'Enviar mensagem ao agente'}
          </label>
          <span className="font-mono text-[10px] text-zinc-500">Enter envia • Shift+Enter quebra linha</span>
        </div>

        <div className="flex items-end gap-2">
          <textarea
            id="timeline-composer"
            ref={inputRef}
            rows={2}
            value={draft}
            disabled={sending || isTerminal}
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
                  : isNeedsHuman
                    ? 'Responder ao agente... (ex: Login concluído, pode prosseguir!)'
                    : 'Enviar orientação, ajuste ou novo passo...'
            }
            className={`min-h-[42px] flex-1 resize-none rounded-lg border px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:outline-none disabled:opacity-50 ${
              isNeedsHuman
                ? 'border-amber-500/45 bg-zinc-950/90 focus:border-amber-400'
                : 'border-zinc-800 bg-zinc-900/90 focus:border-emerald-500/60'
            }`}
          />
          <button
            type="submit"
            disabled={sending || isTerminal || !draft.trim()}
            className={`inline-flex h-[42px] shrink-0 items-center gap-1.5 rounded-lg px-3.5 text-xs font-semibold transition disabled:cursor-not-allowed disabled:opacity-45 ${
              isNeedsHuman
                ? 'bg-amber-400 text-zinc-950 hover:bg-amber-300'
                : 'bg-emerald-500 text-zinc-950 hover:bg-emerald-400'
            }`}
          >
            {sending ? <Loader2 className="h-3.5 w-3.5 animate-spin" /> : <Send className="h-3.5 w-3.5" />}
            {isNeedsHuman ? 'Responder' : 'Enviar'}
          </button>
        </div>
      </form>
    </div>
  );
}
