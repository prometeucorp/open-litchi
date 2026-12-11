import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
} from 'react';
import {
  Eye,
  Hand,
  Loader2,
  Maximize2,
  Minimize2,
  Monitor,
  Moon,
  Play,
  RefreshCw,
  WifiOff,
} from 'lucide-react';
import type RFB from '@novnc/novnc';
import { buildVncWsUrl } from '../lib/api';
import type { SessionState } from '../types/api';

type VncStatus = 'idle' | 'connecting' | 'connected' | 'disconnected' | 'error';
type VmPhase = 'booting' | 'live' | 'hibernated' | 'inactive';

const RETRY_DELAYS_MS = [2000, 3000, 5000, 5000, 5000, 5000, 5000, 5000] as const;
const MAX_AUTO_RETRIES = RETRY_DELAYS_MS.length;

const VM_BOOTING_STATES = new Set<string>(['queued', 'provisioning']);
const VM_UNAVAILABLE_STATES = new Set<string>([
  'hibernated',
  'stopped',
  'completed',
  'failed',
  'destroyed',
]);
const VM_LIVE_STATES = new Set<string>([
  'running',
  'needs_human',
  'waiting_human',
  'verifying',
  'ready_for_review',
]);

function getVmPhase(state?: SessionState | string): VmPhase {
  if (!state) return 'live';
  if (state === 'hibernated') return 'hibernated';
  if (VM_BOOTING_STATES.has(state)) return 'booting';
  if (VM_UNAVAILABLE_STATES.has(state)) return 'inactive';
  if (VM_LIVE_STATES.has(state)) return 'live';
  return 'live';
}

interface BrowserPanelProps {
  sessionId: string;
  sessionState?: SessionState | string;
  active: boolean;
  takeoverActive: boolean;
  canResume?: boolean;
  onToggleTakeover: (nextActive: boolean) => Promise<void>;
  onResumeSession?: () => Promise<void> | void;
  resuming?: boolean;
}

export function BrowserPanel({
  sessionId,
  sessionState,
  active,
  takeoverActive,
  canResume = false,
  onToggleTakeover,
  onResumeSession,
  resuming = false,
}: BrowserPanelProps) {
  const vmPhase = getVmPhase(sessionState);
  const isVmLive = vmPhase === 'live';

  const containerRef = useRef<HTMLDivElement | null>(null);
  const rfbRef = useRef<RFB | null>(null);
  const takeoverRef = useRef(takeoverActive);
  const activeRef = useRef(active);
  const isVmLiveRef = useRef(isVmLive);
  const statusRef = useRef<VncStatus>('idle');
  const togglingTakeoverRef = useRef(false);
  const retryTimerRef = useRef<number | null>(null);
  const retryCountRef = useRef(0);
  const lastConnectionKeyRef = useRef('');
  const prevSessionRef = useRef<{ sessionId: string; sessionState?: SessionState | string }>({
    sessionId,
    sessionState,
  });

  const [status, setStatus] = useState<VncStatus>('idle');
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [autoRetryPending, setAutoRetryPending] = useState(false);
  const [retryAttempt, setRetryAttempt] = useState(0);
  const [scaleViewport, setScaleViewport] = useState(true);
  const scaleViewportRef = useRef(scaleViewport);
  const [togglingTakeover, setTogglingTakeover] = useState(false);
  const [connectAttempt, setConnectAttempt] = useState(0);

  takeoverRef.current = takeoverActive;
  activeRef.current = active;
  isVmLiveRef.current = isVmLive;
  scaleViewportRef.current = scaleViewport;

  const updateStatus = useCallback((next: VncStatus) => {
    statusRef.current = next;
    setStatus(next);
  }, []);

  const clearRetryTimer = useCallback(() => {
    if (retryTimerRef.current !== null) {
      window.clearTimeout(retryTimerRef.current);
      retryTimerRef.current = null;
    }
    setAutoRetryPending(false);
  }, []);

  // Keep viewOnly synchronized dynamically without reconnecting VNC
  useEffect(() => {
    const rfb = rfbRef.current;
    if (!rfb) return;
    rfb.viewOnly = !takeoverActive;
    if (takeoverActive) {
      rfb.focus({ preventScroll: true });
      window.requestAnimationFrame(() => {
        rfbRef.current?.focus({ preventScroll: true });
      });
    }
  }, [takeoverActive]);

  // Keep scaleViewport & clipViewport synchronized
  useEffect(() => {
    const rfb = rfbRef.current;
    if (!rfb) return;
    rfb.scaleViewport = scaleViewport;
    rfb.clipViewport = false;
  }, [scaleViewport]);

  // Trigger reconnect when sessionState changes between live states while disconnected/errored
  // (Non-live -> live transitions already trigger the main connection effect via isVmLive.)
  useEffect(() => {
    const prev = prevSessionRef.current;
    prevSessionRef.current = { sessionId, sessionState };

    const sameSession = prev.sessionId === sessionId;
    const stateChanged = prev.sessionState !== sessionState;
    const wasAlreadyLive = getVmPhase(prev.sessionState) === 'live';

    if (
      sameSession &&
      stateChanged &&
      wasAlreadyLive &&
      isVmLive &&
      active &&
      statusRef.current !== 'connected' &&
      statusRef.current !== 'connecting'
    ) {
      clearRetryTimer();
      retryCountRef.current = 0;
      setRetryAttempt(0);
      setConnectAttempt((n) => n + 1);
    }
  }, [sessionId, sessionState, isVmLive, active, clearRetryTimer]);

  // Lazy-connect RFB only while Browser tab is active and VM is in a live state
  useEffect(() => {
    const connectionKey = `${sessionId}:${active ? '1' : '0'}:${isVmLive ? '1' : '0'}`;
    if (lastConnectionKeyRef.current !== connectionKey) {
      lastConnectionKeyRef.current = connectionKey;
      retryCountRef.current = 0;
      setRetryAttempt(0);
    }

    clearRetryTimer();

    if (!active || !isVmLive) {
      if (rfbRef.current) {
        try {
          rfbRef.current.disconnect();
        } catch {
          // ignore disconnect errors
        }
        rfbRef.current = null;
      }
      if (containerRef.current) {
        containerRef.current.innerHTML = '';
      }
      updateStatus('idle');
      setErrorMessage(null);
      return;
    }

    let cancelled = false;
    let handledFailureForAttempt = false;
    let instance: RFB | null = null;
    const container = containerRef.current;
    if (!container) return;

    updateStatus('connecting');
    setErrorMessage(null);

    const scheduleAutoRetry = (nextStatus: 'disconnected' | 'error', message: string | null) => {
      if (cancelled || handledFailureForAttempt) return;
      handledFailureForAttempt = true;

      if (!activeRef.current || !isVmLiveRef.current) {
        updateStatus('idle');
        setErrorMessage(null);
        return;
      }

      if (retryCountRef.current < MAX_AUTO_RETRIES) {
        const delayMs =
          RETRY_DELAYS_MS[retryCountRef.current] ?? RETRY_DELAYS_MS[RETRY_DELAYS_MS.length - 1];
        retryCountRef.current += 1;
        const attemptNumber = retryCountRef.current;

        updateStatus(nextStatus);
        setErrorMessage(message);
        setRetryAttempt(attemptNumber);
        setAutoRetryPending(true);

        if (retryTimerRef.current !== null) {
          window.clearTimeout(retryTimerRef.current);
        }
        retryTimerRef.current = window.setTimeout(() => {
          retryTimerRef.current = null;
          if (cancelled || !activeRef.current || !isVmLiveRef.current) return;
          setAutoRetryPending(false);
          setConnectAttempt((n) => n + 1);
        }, delayMs);
      } else {
        updateStatus(nextStatus);
        setErrorMessage(message);
        setAutoRetryPending(false);
      }
    };

    const startVnc = async () => {
      try {
        const mod = await import('@novnc/novnc');
        const RFBClass = mod.default;
        if (cancelled || !containerRef.current) return;

        containerRef.current.innerHTML = '';
        const wsUrl = buildVncWsUrl(sessionId);
        const rfb = new RFBClass(containerRef.current, wsUrl, {
          shared: true,
          wsProtocols: ['binary'],
        });

        rfb.viewOnly = !takeoverRef.current;
        rfb.scaleViewport = scaleViewportRef.current;
        rfb.clipViewport = false;
        rfb.resizeSession = false;
        rfb.showDotCursor = true;
        rfb.focusOnClick = true;
        rfb.background = '#09090b';

        rfb.addEventListener('connect', () => {
          if (cancelled) return;
          clearRetryTimer();
          retryCountRef.current = 0;
          setRetryAttempt(0);
          updateStatus('connected');
          setErrorMessage(null);
          if (takeoverRef.current) {
            rfb.focus({ preventScroll: true });
          }
        });

        rfb.addEventListener('disconnect', (ev: Event) => {
          if (cancelled) return;
          const custom = ev as CustomEvent<{ clean?: boolean }>;
          if (custom.detail?.clean) {
            scheduleAutoRetry('disconnected', null);
          } else {
            scheduleAutoRetry(
              'error',
              'Conexão VNC encerrada (verifique se x11vnc/Xvfb está ativo na VM).',
            );
          }
        });

        rfb.addEventListener('securityfailure', (ev: Event) => {
          if (cancelled) return;
          const custom = ev as CustomEvent<{ reason?: string }>;
          scheduleAutoRetry('error', custom.detail?.reason || 'Falha de segurança no handshake RFB.');
        });

        instance = rfb;
        rfbRef.current = rfb;
      } catch (err) {
        if (cancelled) return;
        scheduleAutoRetry(
          'error',
          err instanceof Error ? err.message : 'Falha ao inicializar noVNC',
        );
      }
    };

    void startVnc();

    return () => {
      cancelled = true;
      clearRetryTimer();
      if (instance) {
        try {
          instance.disconnect();
        } catch {
          // ignore
        }
      }
      if (rfbRef.current === instance) {
        rfbRef.current = null;
      }
    };
  }, [active, sessionId, isVmLive, connectAttempt, clearRetryTimer, updateStatus]);

  const handleReconnect = useCallback(() => {
    if (!isVmLiveRef.current) return;
    clearRetryTimer();
    retryCountRef.current = 0;
    setRetryAttempt(0);
    setConnectAttempt((n) => n + 1);
  }, [clearRetryTimer]);

  const handleToggleTakeover = useCallback(async () => {
    if (togglingTakeoverRef.current) return;
    const nextActive = !takeoverRef.current;
    togglingTakeoverRef.current = true;
    setTogglingTakeover(true);
    try {
      await onToggleTakeover(nextActive);
      if (nextActive) {
        window.requestAnimationFrame(() => {
          rfbRef.current?.focus({ preventScroll: true });
        });
      }
    } finally {
      togglingTakeoverRef.current = false;
      setTogglingTakeover(false);
    }
  }, [onToggleTakeover]);

  // Use capture phase because noVNC's canvas mouse handlers call stopPropagation()
  // and activate an overlay mouse-capture element that suppresses bubble click events.
  const handleStagePointerDownCapture = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      if (statusRef.current !== 'connected' || !isVmLiveRef.current) {
        return;
      }
      if (!takeoverRef.current) {
        if (e.pointerType === 'mouse' && e.button !== 0) {
          return;
        }
        if (!togglingTakeoverRef.current) {
          void handleToggleTakeover();
        }
        return;
      }
      rfbRef.current?.focus({ preventScroll: true });
    },
    [handleToggleTakeover],
  );

  const handleStageClickCapture = useCallback(() => {
    if (statusRef.current === 'connected' && isVmLiveRef.current && takeoverRef.current) {
      rfbRef.current?.focus({ preventScroll: true });
    }
  }, []);

  // Derive toolbar connection pill appearance & label cleanly from vmPhase + VNC status
  const isConnectingOrRetrying = isVmLive && (status === 'connecting' || autoRetryPending);
  let pillToneClass = 'border-zinc-700 bg-zinc-900 text-zinc-400';
  let pillDotClass = 'bg-zinc-500';
  let pillLabel = 'Desconectado';

  if (vmPhase === 'booting') {
    pillToneClass = 'border-indigo-500/35 bg-indigo-500/10 text-indigo-300';
    pillDotClass = 'animate-pulse bg-indigo-400';
    pillLabel = 'Provisionando VM…';
  } else if (vmPhase === 'hibernated') {
    pillToneClass = 'border-indigo-500/30 bg-indigo-500/10 text-indigo-300';
    pillDotClass = 'bg-indigo-400';
    pillLabel = 'VM Hibernada';
  } else if (vmPhase === 'inactive') {
    pillToneClass = 'border-zinc-700 bg-zinc-900 text-zinc-400';
    pillDotClass = 'bg-zinc-500';
    pillLabel = 'Display Encerrado';
  } else if (status === 'connected') {
    pillToneClass = 'border-emerald-500/35 bg-emerald-500/10 text-emerald-300';
    pillDotClass = 'bg-emerald-400';
    pillLabel = 'VNC Conectado';
  } else if (isConnectingOrRetrying) {
    pillToneClass = 'border-sky-500/35 bg-sky-500/10 text-sky-300';
    pillDotClass = 'animate-pulse bg-sky-400';
    pillLabel = autoRetryPending
      ? `Reconectando (${retryAttempt}/${MAX_AUTO_RETRIES})…`
      : 'Conectando VNC…';
  } else if (status === 'error') {
    pillToneClass = 'border-rose-500/35 bg-rose-500/10 text-rose-300';
    pillDotClass = 'bg-rose-400';
    pillLabel = 'Erro VNC';
  }

  return (
    <div className="flex h-full min-h-0 flex-col bg-zinc-950">
      {/* Control Toolbar */}
      <div
        className={`flex flex-wrap items-center justify-between gap-2 border-b px-3.5 py-2.5 transition ${
          takeoverActive
            ? 'border-amber-500/45 bg-amber-500/10'
            : 'border-zinc-800/80 bg-[#0c0d10]'
        }`}
      >
        <div className="flex items-center gap-2.5">
          {/* Connection Status Pill */}
          <span
            className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 font-mono text-[10px] font-medium ${pillToneClass}`}
          >
            <span className={`h-1.5 w-1.5 rounded-full ${pillDotClass}`} />
            {pillLabel}
          </span>

          {/* Mode indicator */}
          <span
            className={`hidden items-center gap-1 text-[11px] sm:inline-flex ${
              takeoverActive ? 'font-medium text-amber-200' : 'text-zinc-400'
            }`}
          >
            {takeoverActive ? (
              <>
                <Hand className="h-3.5 w-3.5 text-amber-400" />
                Você está no controle (agente pausado)
              </>
            ) : (
              <>
                <Eye className="h-3.5 w-3.5 text-zinc-500" />
                Somente leitura
              </>
            )}
          </span>
        </div>

        <div className="flex items-center gap-2">
          <button
            type="button"
            onClick={() => setScaleViewport((v) => !v)}
            className="inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2 py-1.5 text-[11px] font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100"
            title={scaleViewport ? 'Tamanho real 1:1' : 'Ajustar à janela'}
          >
            {scaleViewport ? <Minimize2 className="h-3.5 w-3.5" /> : <Maximize2 className="h-3.5 w-3.5" />}
            <span className="hidden sm:inline">{scaleViewport ? 'Ajustado' : '1:1'}</span>
          </button>

          <button
            type="button"
            onClick={handleReconnect}
            disabled={!isVmLive}
            className="inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1.5 text-[11px] font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100 disabled:cursor-not-allowed disabled:opacity-45"
          >
            <RefreshCw className={`h-3.5 w-3.5 ${isConnectingOrRetrying ? 'animate-spin' : ''}`} />
            Reconectar
          </button>

          {/* Prominent Takeover CTA */}
          <button
            type="button"
            onClick={() => void handleToggleTakeover()}
            disabled={togglingTakeover || (!isVmLive && !takeoverActive)}
            className={`inline-flex items-center gap-1.5 rounded-lg px-3 py-1.5 text-xs font-semibold shadow-sm transition disabled:cursor-not-allowed disabled:opacity-50 ${
              takeoverActive
                ? 'bg-amber-400 text-zinc-950 hover:bg-amber-300'
                : 'bg-emerald-500 text-zinc-950 hover:bg-emerald-400'
            }`}
          >
            {togglingTakeover ? (
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
            ) : (
              <Hand className="h-3.5 w-3.5" />
            )}
            {takeoverActive ? 'Devolver Controle' : 'Assumir Controle'}
          </button>
        </div>
      </div>

      {/* VNC Stage */}
      <div className="relative flex-1 min-h-0 overflow-hidden bg-zinc-950">
        <div
          ref={containerRef}
          onPointerDownCapture={handleStagePointerDownCapture}
          onClickCapture={handleStageClickCapture}
          className={`novnc-stage h-full w-full ${
            takeoverActive
              ? 'ring-2 ring-inset ring-amber-400/50'
              : status === 'connected' && isVmLive
                ? 'cursor-pointer'
                : ''
          }`}
        />

        {/* Floating click-to-takeover hint pill in read-only mode */}
        {status === 'connected' && !takeoverActive && isVmLive && (
          <div className="pointer-events-none absolute inset-x-0 bottom-4 z-10 flex justify-center px-4">
            <button
              type="button"
              onClick={() => void handleToggleTakeover()}
              disabled={togglingTakeover}
              className="pointer-events-auto inline-flex items-center gap-2 rounded-full border border-zinc-700/80 bg-zinc-900/90 px-3.5 py-1.5 text-xs font-medium text-zinc-200 shadow-lg backdrop-blur-md transition hover:border-emerald-500/60 hover:bg-zinc-900 hover:text-emerald-200 disabled:opacity-70"
            >
              {togglingTakeover ? (
                <>
                  <Loader2 className="h-3.5 w-3.5 animate-spin text-emerald-400" />
                  <span>Assumindo controle…</span>
                </>
              ) : (
                <>
                  <span className="h-1.5 w-1.5 rounded-full bg-emerald-400" />
                  <span>Somente leitura · Clique na tela para assumir controle</span>
                </>
              )}
            </button>
          </div>
        )}

        {/* VM Booting Overlay (queued / provisioning) */}
        {vmPhase === 'booting' && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-zinc-950/90 p-6 text-center backdrop-blur-xs">
            <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-indigo-500/30 bg-indigo-500/10 text-indigo-300">
              <Loader2 className="h-6 w-6 animate-spin" />
            </div>
            <h3 className="mt-3 text-sm font-semibold text-zinc-200">
              Preparando display virtual
            </h3>
            <p className="mt-1 max-w-sm text-xs leading-relaxed text-zinc-400">
              Provisionando VM e display virtual… conectará automaticamente
            </p>
          </div>
        )}

        {/* VM Hibernated Overlay */}
        {vmPhase === 'hibernated' && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-zinc-950/92 p-6 text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-indigo-500/30 bg-indigo-500/10 text-indigo-300">
              <Moon className="h-5 w-5" />
            </div>
            <h3 className="mt-3 text-sm font-semibold text-zinc-200">VM Hibernada</h3>
            <p className="mt-1 max-w-sm text-xs leading-relaxed text-zinc-400">
              VM hibernada — clique em Retomar para abrir o browser
            </p>
            {onResumeSession && (
              <button
                type="button"
                onClick={() => void onResumeSession()}
                disabled={resuming}
                className="mt-4 inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-60"
              >
                {resuming ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                ) : (
                  <Play className="h-3.5 w-3.5 fill-current" />
                )}
                Retomar
              </button>
            )}
          </div>
        )}

        {/* VM Inactive / Finalized Overlay (stopped / completed / failed / destroyed) */}
        {vmPhase === 'inactive' && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-zinc-950/92 p-6 text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-zinc-800 bg-zinc-900 text-zinc-400">
              <Monitor className="h-5 w-5" />
            </div>
            <h3 className="mt-3 text-sm font-semibold text-zinc-200">
              Display Virtual Encerrado
            </h3>
            <p className="mt-1 max-w-sm text-xs leading-relaxed text-zinc-400">
              {canResume
                ? 'VM encerrada — clique em Retomar VM para religar o display virtual'
                : 'Sessão finalizada — display virtual encerrado'}
            </p>
            {canResume && onResumeSession && (
              <button
                type="button"
                onClick={() => void onResumeSession()}
                disabled={resuming}
                className="mt-4 inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-3.5 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-60"
              >
                {resuming ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                ) : (
                  <Play className="h-3.5 w-3.5 fill-current" />
                )}
                {sessionState === 'hibernated' ? 'Acordar' : 'Retomar VM'}
              </button>
            )}
          </div>
        )}

        {/* Live VM Connecting / Auto-retrying Overlay */}
        {isVmLive && (status === 'connecting' || autoRetryPending) && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-zinc-950/85 p-6 text-center backdrop-blur-xs">
            <Loader2 className="h-7 w-7 animate-spin text-emerald-400" />
            <p className="mt-3 text-xs font-medium text-zinc-200">
              {autoRetryPending
                ? `Aguardando display virtual da VM… nova tentativa (${retryAttempt}/${MAX_AUTO_RETRIES})`
                : retryAttempt > 0
                  ? `Reconectando ao display virtual da VM (${retryAttempt}/${MAX_AUTO_RETRIES})…`
                  : 'Conectando ao display virtual da VM (Xvfb / VNC)…'}
            </p>
            <p className="mt-1 font-mono text-[10px] text-zinc-500">
              /ws/sessions/{sessionId.slice(0, 8)}/vnc
            </p>
            {autoRetryPending && (
              <button
                type="button"
                onClick={handleReconnect}
                className="mt-4 inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-zinc-200 transition hover:border-emerald-500/50 hover:bg-zinc-800"
              >
                <RefreshCw className="h-3.5 w-3.5" />
                Reconectar agora
              </button>
            )}
          </div>
        )}

        {/* Live VM Disconnected / Error Overlay (after auto-retries exhausted) */}
        {isVmLive && !autoRetryPending && (status === 'disconnected' || status === 'error') && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-zinc-950/90 p-6 text-center">
            <div className="flex h-12 w-12 items-center justify-center rounded-xl border border-zinc-800 bg-zinc-900 text-zinc-400">
              {status === 'error' ? (
                <WifiOff className="h-5 w-5 text-rose-400" />
              ) : (
                <Monitor className="h-5 w-5" />
              )}
            </div>
            <h3 className="mt-3 text-sm font-semibold text-zinc-200">
              {status === 'error' ? 'Stream do Browser Indisponível' : 'Sessão VNC Desconectada'}
            </h3>
            <p className="mt-1 max-w-sm text-xs leading-relaxed text-zinc-400">
              {errorMessage ||
                'O stream noVNC só fica ativo quando a VM possui x11vnc na porta 5900.'}
            </p>
            <button
              type="button"
              onClick={handleReconnect}
              className="mt-4 inline-flex items-center gap-1.5 rounded-lg border border-zinc-700 bg-zinc-900 px-3.5 py-2 text-xs font-medium text-zinc-100 transition hover:border-emerald-500/50 hover:bg-zinc-800"
            >
              <RefreshCw className="h-3.5 w-3.5" />
              Tentar Reconectar
            </button>
          </div>
        )}
      </div>
    </div>
  );
}
