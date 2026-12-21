import { useEffect, useState, type ReactNode } from 'react';
import {
  AlertCircle,
  ArrowUpRight,
  Bot,
  Box,
  Check,
  Clock,
  Code2,
  GitBranch,
  Loader2,
  Sparkles,
  Terminal,
} from 'lucide-react';
import { Button, StatusDot } from '../../shared/components/ui';
import { brainApi } from '../api';
import type {
  BrainWorkspaceLiveStatus,
  BrainWorkspacePhase,
  ThreadWorkspace,
} from '../types';

export function isSafeExternalUrl(raw?: string): boolean {
  if (!raw) return false;
  return /^https?:\/\//i.test(raw.trim());
}

export function formatAdapterShortLabel(adapter?: string, fallback = 'Agente'): string {
  const raw = (adapter || '').trim().toLowerCase();
  if (!raw) return fallback;
  if (raw.includes('claude')) return 'Claude';
  if (raw.includes('antigravity') || raw.includes('agy')) return 'Antigravity';
  if (raw.includes('codex')) return 'Codex';
  if (raw.includes('opencode') || raw.includes('open-code')) return 'OpenCode';
  if (raw.includes('gemini')) return 'Gemini';
  return raw.charAt(0).toUpperCase() + raw.slice(1);
}

export function formatAdapterFullLabel(adapter?: string, fallback = 'Agente'): string {
  const raw = (adapter || '').trim().toLowerCase();
  if (!raw) return fallback;
  if (raw.includes('claude')) return 'Claude Code';
  if (raw.includes('antigravity') || raw.includes('agy')) return 'Antigravity';
  if (raw.includes('codex')) return 'Codex';
  if (raw.includes('opencode') || raw.includes('open-code')) return 'OpenCode';
  if (raw.includes('gemini')) return 'Gemini';
  return raw.charAt(0).toUpperCase() + raw.slice(1);
}

function getAdapterBadgeToneClass(adapter?: string): string {
  const raw = (adapter || '').trim().toLowerCase();
  if (raw.includes('claude')) {
    return 'border-status-attention/30 bg-status-attention-soft text-status-attention';
  }
  if (raw.includes('antigravity') || raw.includes('agy')) {
    return 'border-status-paused/35 bg-status-paused-soft text-status-paused';
  }
  if (raw.includes('codex')) {
    return 'border-status-success/30 bg-status-success-soft text-status-success';
  }
  if (raw.includes('opencode') || raw.includes('open-code')) {
    return 'border-status-info/30 bg-status-info-soft text-status-info';
  }
  return 'border-line-subtle bg-elevated text-ink-secondary';
}

export function BrainAdapterIcon({
  adapter,
  className = 'h-2.5 w-2.5 shrink-0',
}: {
  adapter?: string;
  className?: string;
}) {
  const raw = (adapter || '').trim().toLowerCase();
  if (raw.includes('antigravity') || raw.includes('agy')) {
    return <Sparkles className={className} />;
  }
  if (raw.includes('codex')) {
    return <Terminal className={className} />;
  }
  if (raw.includes('opencode') || raw.includes('open-code')) {
    return <Code2 className={className} />;
  }
  return <Bot className={className} />;
}

export function BrainAdapterBadge({
  adapter,
  compact = false,
}: {
  adapter?: string;
  compact?: boolean;
}) {
  if (!adapter || !adapter.trim()) return null;
  const fullLabel = formatAdapterFullLabel(adapter);
  const label = compact ? formatAdapterShortLabel(adapter) : fullLabel;
  return (
    <span
      title={`Coding agent: ${fullLabel}`}
      className={`inline-flex shrink-0 items-center gap-1 rounded border px-1.5 py-0.5 text-[10.5px] leading-tight font-medium whitespace-nowrap ${getAdapterBadgeToneClass(adapter)}`}
    >
      <BrainAdapterIcon adapter={adapter} />
      <span>{label}</span>
    </span>
  );
}

export function isWorkspaceAwaitingHuman(
  ws: BrainWorkspaceLiveStatus | null | undefined,
): boolean {
  if (!ws) return false;
  return (
    ws.phase === 'needs_human' &&
    (!ws.run_state || ws.run_state === 'needs_human')
  );
}

export function getEffectiveWorkspacePhase(
  ws: BrainWorkspaceLiveStatus,
): BrainWorkspacePhase {
  const rawPhase = ws.phase as string;
  if (rawPhase === 'ready') {
    return 'ready_for_review';
  }
  if (
    ws.run_state === 'ready_for_review' &&
    ws.phase !== 'hibernated' &&
    ws.phase !== 'inactive'
  ) {
    if (
      ws.environment_state === 'hibernated' ||
      ws.environment_state === 'hibernating'
    ) {
      return 'hibernated';
    }
    return 'ready_for_review';
  }
  if (ws.phase === 'needs_human' && !isWorkspaceAwaitingHuman(ws)) {
    switch (ws.run_state) {
      case 'queued':
      case 'provisioning':
        return 'provisioning';
      case 'running':
      case 'verifying':
        return 'running';
      case 'ready_for_review':
        return 'ready_for_review';
      case 'completed':
        return 'completed';
      case 'failed':
        return 'failed';
      case 'cancelled':
        return ws.environment_state === 'hibernated' ||
          ws.environment_state === 'hibernating'
          ? 'hibernated'
          : 'environment_ready';
      default:
        return 'environment_ready';
    }
  }
  return ws.phase;
}

export function isWorkspaceWorking(
  ws: BrainWorkspaceLiveStatus | null | undefined,
): boolean {
  if (!ws || !ws.is_working) return false;
  const phase = getEffectiveWorkspacePhase(ws);
  if (phase === 'needs_human') {
    return isWorkspaceAwaitingHuman(ws);
  }
  return phase === 'provisioning' || phase === 'running';
}

export function isWorkspaceTakeoverVisible(
  ws: BrainWorkspaceLiveStatus | null | undefined,
): boolean {
  if (!ws || !ws.takeover_active) return false;
  return (
    isWorkspaceAwaitingHuman(ws) ||
    ws.run_state === 'running' ||
    ws.run_state === 'verifying'
  );
}

export function getWorkspaceActivitySummary(ws: BrainWorkspaceLiveStatus): string {
  const summary = ws.activity_summary?.trim() ?? '';
  if (!summary) return '';
  if (!isWorkspaceAwaitingHuman(ws)) {
    const leakedQuestion = ws.pending_human_question?.trim() ?? '';
    if (leakedQuestion && summary === leakedQuestion) {
      return '';
    }
  }
  return summary;
}

export function formatElapsedDuration(
  startedAt: string | undefined,
  finishedAt: string | undefined,
  updatedAt: string | undefined,
  isWorking: boolean,
  nowMs: number = Date.now(),
): string {
  if (!startedAt) return '';
  const startMs = Date.parse(startedAt);
  if (!Number.isFinite(startMs)) return '';
  let endMs = nowMs;
  if (!isWorking) {
    const fin = finishedAt ? Date.parse(finishedAt) : Number.NaN;
    const upd = updatedAt ? Date.parse(updatedAt) : Number.NaN;
    if (Number.isFinite(fin) && fin >= startMs) {
      endMs = fin;
    } else if (Number.isFinite(upd) && upd >= startMs) {
      endMs = upd;
    } else {
      return '';
    }
  } else if (!Number.isFinite(endMs) || endMs < startMs) {
    if (!Number.isFinite(endMs) || startMs - endMs > 5_000) {
      return '';
    }
    endMs = startMs;
  }
  const diffMs = endMs - startMs;
  if (!Number.isFinite(diffMs) || diffMs < 0) return '';
  const sec = Math.floor(diffMs / 1000);
  if (sec < 60) return `${sec}s`;
  const min = Math.floor(sec / 60);
  if (min < 60) return `${min}m ${sec % 60}s`;
  const hr = Math.floor(min / 60);
  return `${hr}h ${min % 60}m`;
}

export function LiveWorkspaceRunCard({
  threadId,
  ws,
  nowMs,
  className = 'mt-7',
  onOpenRun,
  onOpenEnvironment,
  onWorkspaceStatusUpdated,
}: {
  threadId: string;
  ws: BrainWorkspaceLiveStatus;
  nowMs: number;
  className?: string;
  onOpenRun?: (runId: string) => void;
  onOpenEnvironment?: (envId: string) => void;
  onWorkspaceStatusUpdated?: (
    threadId: string,
    nextStatus: BrainWorkspaceLiveStatus | null,
    activeWorkspacesTotal?: number,
    workspace?: ThreadWorkspace | null,
  ) => void;
}) {
  const [draftsByThread, setDraftsByThread] = useState<Record<string, string>>({});
  const [sending, setSending] = useState(false);
  const [followupError, setFollowupError] = useState<string | null>(null);
  const [liveClockMs, setLiveClockMs] = useState<number>(() => Date.now());

  const effectivePhase = getEffectiveWorkspacePhase(ws);
  const awaitingHuman = isWorkspaceAwaitingHuman(ws);
  const isWorking = isWorkspaceWorking(ws);
  const showTakeoverBadge = isWorkspaceTakeoverVisible(ws);
  const cleanActivitySummary = getWorkspaceActivitySummary(ws);

  useEffect(() => {
    setFollowupError(null);
  }, [threadId]);

  useEffect(() => {
    if (!isWorking || !ws.started_at) return;
    setLiveClockMs(Date.now());
    const timer = window.setInterval(() => {
      setLiveClockMs(Date.now());
    }, 1000);
    return () => window.clearInterval(timer);
  }, [isWorking, ws.started_at]);

  const draft = draftsByThread[threadId] ?? '';
  const setDraft = (val: string) => {
    setDraftsByThread((prev) => ({ ...prev, [threadId]: val }));
  };

  const slug = ws.project_slug || 'workspace';
  const adapterLabel = formatAdapterFullLabel(ws.cli_adapter);
  const showElapsed =
    effectivePhase !== 'hibernated' &&
    effectivePhase !== 'inactive' &&
    effectivePhase !== 'environment_ready';
  const effectiveNowMs = isWorking ? Math.max(nowMs, liveClockMs) : nowMs;
  const elapsedStr = showElapsed
    ? formatElapsedDuration(
        ws.started_at,
        ws.finished_at,
        ws.updated_at,
        isWorking,
        effectiveNowMs,
      )
    : '';

  let cardBorderCls = 'border-line';
  if (awaitingHuman) {
    cardBorderCls = 'border-status-attention/45';
  } else if (effectivePhase === 'failed') {
    cardBorderCls = 'border-status-danger/40';
  } else if (isWorking) {
    cardBorderCls = 'border-status-info/35';
  }

  let headerIcon: ReactNode;
  let headerTitle: ReactNode;
  switch (effectivePhase) {
    case 'provisioning':
      headerIcon = (
        <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-status-info" />
      );
      headerTitle = (
        <span className="truncate text-ink">
          Subindo workspace · <strong className="font-semibold">{slug}</strong>
        </span>
      );
      break;
    case 'running':
      headerIcon = (
        <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-status-info" />
      );
      headerTitle = (
        <span className="truncate text-ink">
          {adapterLabel} em andamento ·{' '}
          <strong className="font-semibold">{slug}</strong>
        </span>
      );
      break;
    case 'needs_human':
      headerIcon = (
        <span className="inline-flex shrink-0 items-center gap-1 rounded bg-status-attention-soft px-1.5 py-0.5 text-[10.5px] font-semibold text-status-attention">
          <AlertCircle className="h-3 w-3 shrink-0" />
          <span>Atenção</span>
        </span>
      );
      headerTitle = (
        <span className="truncate text-ink">
          {adapterLabel} aguardando sua resposta ·{' '}
          <strong className="font-semibold">{slug}</strong>
        </span>
      );
      break;
    case 'ready_for_review':
      headerIcon = (
        <span className="inline-flex shrink-0 items-center gap-1 rounded bg-status-success-soft px-1.5 py-0.5 text-[10.5px] font-semibold text-status-success">
          <Check className="h-3 w-3 shrink-0" />
          <span>Pronto</span>
        </span>
      );
      headerTitle = (
        <span className="truncate text-ink">
          Correção pronta para revisão ·{' '}
          <strong className="font-semibold">{slug}</strong>
        </span>
      );
      break;
    case 'completed':
      headerIcon = <Check className="h-3.5 w-3.5 shrink-0 text-status-success" />;
      headerTitle = (
        <span className="truncate text-ink">
          Execução concluída · <strong className="font-semibold">{slug}</strong>
        </span>
      );
      break;
    case 'failed':
      headerIcon = (
        <AlertCircle className="h-3.5 w-3.5 shrink-0 text-status-danger" />
      );
      headerTitle = (
        <span className="truncate text-ink">
          Execução falhou · <strong className="font-semibold">{slug}</strong>
        </span>
      );
      break;
    case 'hibernated':
      headerIcon = <StatusDot tone="neutral" size="sm" />;
      headerTitle = (
        <span className="inline-flex min-w-0 items-center gap-1.5 truncate text-ink">
          <span className="truncate">
            Workspace <strong className="font-semibold">{slug}</strong>
          </span>
          <span className="shrink-0 rounded bg-elevated px-1.5 py-0 text-[10.5px] font-medium text-ink-muted">
            Hibernado
          </span>
        </span>
      );
      break;
    case 'environment_ready':
    default:
      headerIcon = <StatusDot tone="success" size="sm" />;
      headerTitle = (
        <span className="inline-flex min-w-0 items-center gap-1.5 truncate text-ink">
          <span className="truncate">
            Workspace <strong className="font-semibold">{slug}</strong>
          </span>
          <span className="shrink-0 rounded bg-status-success-soft px-1.5 py-0 text-[10.5px] font-medium text-status-success">
            Ativo
          </span>
        </span>
      );
      break;
  }

  const inputPlaceholder = awaitingHuman
    ? 'Responder ao agente…'
    : effectivePhase === 'failed'
      ? 'Tentar novamente com instrução…'
      : 'Enviar instrução ou responder ao agente…';

  const isProvisionalWithoutEnv =
    !ws.environment_id && effectivePhase === 'provisioning';

  const handleSendFollowup = async () => {
    const cleanPrompt = draft.trim();
    if (!cleanPrompt || sending || isProvisionalWithoutEnv) return;
    setSending(true);
    setFollowupError(null);
    try {
      const res = await brainApi.sendWorkspaceFollowup(threadId, {
        message: cleanPrompt,
        prompt: cleanPrompt,
        cli_adapter: ws.cli_adapter || undefined,
        project_id: ws.project_id || undefined,
      });
      setDraft('');
      if (res.workspace_status) {
        onWorkspaceStatusUpdated?.(
          threadId,
          res.workspace_status,
          res.active_workspaces_total,
          res.workspace,
        );
      } else {
        const nowIso = new Date().toISOString();
        const nextPhase: BrainWorkspacePhase =
          effectivePhase === 'hibernated' ||
          effectivePhase === 'provisioning' ||
          res.mode === 'launched'
            ? 'provisioning'
            : 'running';
        onWorkspaceStatusUpdated?.(
          threadId,
          {
            ...ws,
            environment_id: res.environment_id || ws.environment_id,
            run_id: res.run_id || ws.run_id,
            run_state: nextPhase,
            phase: nextPhase,
            is_active: true,
            is_working: true,
            pending_human_question: undefined,
            activity_summary: `Instrução enviada: ${cleanPrompt}`,
            started_at: isWorking && ws.started_at ? ws.started_at : nowIso,
            finished_at: undefined,
            updated_at: nowIso,
          },
          res.active_workspaces_total,
          res.workspace,
        );
      }
    } catch (err) {
      setFollowupError(
        err instanceof Error
          ? err.message
          : 'Falha ao enviar instrução para o workspace.',
      );
    } finally {
      setSending(false);
    }
  };

  const canOpenRun = Boolean(ws.run_id && onOpenRun);
  const canOpenEnv = Boolean(ws.environment_id && onOpenEnvironment);
  const hasHumanQuestion =
    awaitingHuman && Boolean(ws.pending_human_question?.trim());
  const hasActivityStrip = !hasHumanQuestion && Boolean(cleanActivitySummary);
  const lineCount = draft ? Math.min(4, draft.split('\n').length) : 1;

  return (
    <div
      className={`${className} overflow-hidden rounded-xl border ${cardBorderCls} bg-surface`}
    >
      {/* Header Row */}
      <div className="flex flex-wrap items-center justify-between gap-2.5 px-3.5 py-2.5 text-[12.5px]">
        <div className="flex min-w-0 flex-1 flex-wrap items-center gap-2">
          <div className="flex min-w-0 items-center gap-2">
            {headerIcon}
            {headerTitle}
          </div>

          {ws.cli_adapter && ws.cli_adapter.trim() && (
            <BrainAdapterBadge adapter={ws.cli_adapter} />
          )}

          {ws.branch && (
            <span className="inline-flex max-w-[190px] shrink-0 items-center gap-1 truncate rounded border border-line-subtle bg-elevated px-1.5 py-0.5 font-mono text-[10.5px] text-ink-secondary">
              <GitBranch className="h-2.5 w-2.5 shrink-0" />
              <span className="truncate">{ws.branch}</span>
            </span>
          )}

          {showTakeoverBadge && (
            <span className="shrink-0 rounded border border-status-attention/35 bg-status-attention-soft px-1.5 py-0.5 text-[10px] font-semibold text-status-attention">
              Takeover
            </span>
          )}

          {ws.pr_url && isSafeExternalUrl(ws.pr_url) && (
            <a
              href={ws.pr_url}
              target="_blank"
              rel="noopener noreferrer"
              className="inline-flex shrink-0 items-center gap-0.5 rounded border border-line-subtle bg-elevated px-1.5 py-0.5 text-[10.5px] font-medium text-ink-secondary transition-colors hover:border-line hover:text-ink"
            >
              <span>PR</span>
              <ArrowUpRight className="h-2.5 w-2.5" />
            </a>
          )}

          {elapsedStr && (
            <span
              className="inline-flex shrink-0 items-center gap-1 font-mono text-[11px] text-ink-muted tabular-nums"
              title={
                isWorking ? 'Tempo em execução' : 'Duração do último turno'
              }
            >
              <Clock className="h-3 w-3 shrink-0 opacity-75" />
              <span>{elapsedStr}</span>
            </span>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-1.5">
          {canOpenRun ? (
            <>
              {canOpenEnv && (
                <button
                  type="button"
                  onClick={() => onOpenEnvironment!(ws.environment_id)}
                  title="Abrir ambiente virtual (VM)"
                  className="inline-flex h-6 items-center gap-1 rounded-md border border-line-subtle bg-canvas px-2 text-[11px] font-medium text-ink-secondary transition-colors hover:border-line hover:text-ink cursor-pointer"
                >
                  <Box className="h-3 w-3 shrink-0 opacity-80" />
                  <span>VM</span>
                </button>
              )}
              <Button
                variant="secondary"
                size="xs"
                onClick={() => onOpenRun!(ws.run_id!)}
              >
                Abrir Run →
              </Button>
            </>
          ) : canOpenEnv ? (
            <Button
              variant="secondary"
              size="xs"
              onClick={() => onOpenEnvironment!(ws.environment_id)}
            >
              Abrir Workspace →
            </Button>
          ) : null}
        </div>
      </div>

      {/* Live Activity / Pending Human Question Strip */}
      {hasHumanQuestion && (
        <div className="border-t border-status-attention/25 bg-status-attention-soft/55 px-3.5 py-2.5 text-[12.5px] leading-relaxed text-ink">
          <div className="mb-0.5 text-[10.5px] font-semibold tracking-wide text-status-attention uppercase">
            Pergunta do agente
          </div>
          <div className="whitespace-pre-wrap break-words">
            {ws.pending_human_question}
          </div>
        </div>
      )}

      {hasActivityStrip && (
        <div className="flex items-center gap-2 border-t border-line-subtle bg-canvas/65 px-3.5 py-2 font-mono text-[11.5px] text-ink-secondary">
          <Terminal className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
          <span className="truncate" title={cleanActivitySummary}>
            {cleanActivitySummary}
          </span>
        </div>
      )}

      {followupError && (
        <div className="border-t border-status-danger/25 bg-status-danger-soft/60 px-3.5 py-1.5 text-[11.5px] text-status-danger">
          {followupError}
        </div>
      )}

      {/* Inline Follow-Up / Reply Input */}
      <div className="flex items-end gap-2 border-t border-line-subtle bg-surface px-3.5 py-2">
        <textarea
          rows={lineCount}
          value={draft}
          disabled={sending || isProvisionalWithoutEnv}
          onChange={(e) => setDraft(e.target.value)}
          onKeyDown={(e) => {
            if (
              e.key === 'Enter' &&
              !e.shiftKey &&
              !e.nativeEvent.isComposing
            ) {
              e.preventDefault();
              if (draft.trim() && !isProvisionalWithoutEnv) {
                void handleSendFollowup();
              }
            }
          }}
          placeholder={inputPlaceholder}
          className="max-h-28 min-h-[24px] flex-1 resize-none border-0 bg-transparent py-0.5 text-[12.5px] leading-[1.45] text-ink placeholder:text-ink-muted outline-none disabled:opacity-60"
        />
        <Button
          variant="primary"
          size="xs"
          loading={sending}
          disabled={!draft.trim() || isProvisionalWithoutEnv}
          onClick={() => void handleSendFollowup()}
        >
          Enviar
        </Button>
      </div>
    </div>
  );
}
