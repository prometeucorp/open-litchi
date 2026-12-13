import {
  useCallback,
  useEffect,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
} from 'react';
import {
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
import { useTheme } from '../lib/theme';
import type { SessionState } from '../types/api';
import { Button, StatusDot, type StatusTone } from './ui';

type DisplayStatus = 'idle' | 'connecting' | 'connected' | 'disconnected' | 'error';
type DisplayPhase = 'booting' | 'live' | 'paused' | 'inactive';

const RETRY_DELAYS_MS = [2000, 3000, 5000, 5000, 5000, 5000, 5000, 5000] as const;
const MAX_AUTO_RETRIES = RETRY_DELAYS_MS.length;

const BOOTING_STATES = new Set<string>(['queued', 'provisioning']);
const UNAVAILABLE_STATES = new Set<string>([
  'hibernated',
  'stopped',
  'completed',
  'failed',
  'destroyed',
]);
const LIVE_STATES = new Set<string>([
  'running',
  'needs_human',
  'waiting_human',
  'verifying',
  'ready_for_review',
]);

function getDisplayPhase(state?: SessionState | string): DisplayPhase {
  if (!state) return 'live';
  if (state === 'hibernated') return 'paused';
  if (BOOTING_STATES.has(state)) return 'booting';
  if (UNAVAILABLE_STATES.has(state)) return 'inactive';
  if (LIVE_STATES.has(state)) return 'live';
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
  const { theme } = useTheme();
  const themeRef = useRef(theme);
  themeRef.current = theme;

  const phase = getDisplayPhase(sessionState);
  const isLive = phase === 'live';

  const containerRef = useRef<HTMLDivElement | null>(null);
  const rfbRef = useRef<RFB | null>(null);
  const takeoverRef = useRef(takeoverActive);
  const activeRef = useRef(active);
  const isLiveRef = useRef(isLive);
  const statusRef = useRef<DisplayStatus>('idle');
  const togglingTakeoverRef = useRef(false);
  const retryTimerRef = useRef<number | null>(null);
  const retryCountRef = useRef(0);
  const lastConnectionKeyRef = useRef('');
  const prevSessionRef = useRef<{ sessionId: string; sessionState?: SessionState | string }>({
    sessionId,
    sessionState,
  });

  const [status, setStatus] = useState<DisplayStatus>('idle');
  const [errorMessage, setErrorMessage] = useState<string | null>(null);
  const [autoRetryPending, setAutoRetryPending] = useState(false);
  const [retryAttempt, setRetryAttempt] = useState(0);
  const [scaleViewport, setScaleViewport] = useState(true);
  const scaleViewportRef = useRef(scaleViewport);
  const [togglingTakeover, setTogglingTakeover] = useState(false);
  const [connectAttempt, setConnectAttempt] = useState(0);

  takeoverRef.current = takeoverActive;
  activeRef.current = active;
  isLiveRef.current = isLive;
  scaleViewportRef.current = scaleViewport;

  const updateStatus = useCallback((next: DisplayStatus) => {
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

  // Sync canvas background with active theme
  useEffect(() => {
    if (rfbRef.current) {
      rfbRef.current.background = theme === 'light' ? '#FAFAFA' : '#0D0E11';
    }
  }, [theme]);

  // Keep viewOnly synchronized dynamically without reconnecting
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
  useEffect(() => {
    const prev = prevSessionRef.current;
    prevSessionRef.current = { sessionId, sessionState };

    const sameSession = prev.sessionId === sessionId;
    const stateChanged = prev.sessionState !== sessionState;
    const wasAlreadyLive = getDisplayPhase(prev.sessionState) === 'live';

    if (
      sameSession &&
      stateChanged &&
      wasAlreadyLive &&
      isLive &&
      active &&
      statusRef.current !== 'connected' &&
      statusRef.current !== 'connecting'
    ) {
      clearRetryTimer();
      retryCountRef.current = 0;
      setRetryAttempt(0);
      setConnectAttempt((n) => n + 1);
    }
  }, [sessionId, sessionState, isLive, active, clearRetryTimer]);

  // Lazy-connect remote display only while Browser tab is active and session is live
  useEffect(() => {
    const connectionKey = `${sessionId}:${active ? '1' : '0'}:${isLive ? '1' : '0'}`;
    if (lastConnectionKeyRef.current !== connectionKey) {
      lastConnectionKeyRef.current = connectionKey;
      retryCountRef.current = 0;
      setRetryAttempt(0);
    }

    clearRetryTimer();

    if (!active || !isLive) {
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

      if (!activeRef.current || !isLiveRef.current) {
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
          if (cancelled || !activeRef.current || !isLiveRef.current) return;
          setAutoRetryPending(false);
          setConnectAttempt((n) => n + 1);
        }, delayMs);
      } else {
        updateStatus(nextStatus);
        setErrorMessage(message);
        setAutoRetryPending(false);
      }
    };

    const startDisplay = async () => {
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
        rfb.background = themeRef.current === 'light' ? '#FAFAFA' : '#0D0E11';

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
              'The browser display disconnected unexpectedly. Click Retry to reconnect.',
            );
          }
        });

        rfb.addEventListener('securityfailure', () => {
          if (cancelled) return;
          scheduleAutoRetry('error', 'Unable to authenticate with the virtual display.');
        });

        instance = rfb;
        rfbRef.current = rfb;
      } catch {
        if (cancelled) return;
        scheduleAutoRetry('error', 'Unable to initialize the live browser view.');
      }
    };

    void startDisplay();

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
  }, [active, sessionId, isLive, connectAttempt, clearRetryTimer, updateStatus]);

  const handleReconnect = useCallback(() => {
    if (!isLiveRef.current) return;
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

  // Capture-phase pointer handler enables click-to-takeover over the canvas
  const handleStagePointerDownCapture = useCallback(
    (e: ReactPointerEvent<HTMLDivElement>) => {
      if (statusRef.current !== 'connected' || !isLiveRef.current) {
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
    if (statusRef.current === 'connected' && isLiveRef.current && takeoverRef.current) {
      rfbRef.current?.focus({ preventScroll: true });
    }
  }, []);

  const isConnectingOrRetrying = isLive && (status === 'connecting' || autoRetryPending);

  let statusTone: StatusTone = 'neutral';
  let statusLabel = 'Disconnected';

  if (phase === 'booting') {
    statusTone = 'info';
    statusLabel = 'Starting';
  } else if (phase === 'paused') {
    statusTone = 'paused';
    statusLabel = 'Paused';
  } else if (phase === 'inactive') {
    statusTone = 'neutral';
    statusLabel = 'Stopped';
  } else if (status === 'connected') {
    statusTone = 'success';
    statusLabel = 'Live';
  } else if (isConnectingOrRetrying) {
    statusTone = 'info';
    statusLabel = 'Connecting';
  } else if (status === 'error') {
    statusTone = 'danger';
    statusLabel = 'Unavailable';
  }

  return (
    <div className="flex h-full min-h-0 flex-col bg-canvas">
      {/* Calm Control Toolbar */}
      <div
        className={`flex h-10 shrink-0 items-center justify-between gap-2 border-b px-3.5 transition-colors ${
          takeoverActive
            ? 'border-status-attention/35 bg-status-attention-soft'
            : 'border-line-subtle bg-canvas'
        }`}
      >
        <div className="flex min-w-0 items-center gap-2.5">
          <div className="flex items-center gap-2 text-[12px]">
            <StatusDot tone={statusTone} size="sm" />
            <span className="font-medium text-ink">{statusLabel}</span>
          </div>

          {takeoverActive && (
            <span className="hidden truncate text-[12px] font-medium text-status-attention sm:inline">
              · You are in control
            </span>
          )}
        </div>

        <div className="flex items-center gap-1.5">
          <Button
            variant="ghost"
            size="xs"
            onClick={() => setScaleViewport((v) => !v)}
            icon={
              scaleViewport ? (
                <Minimize2 className="h-3.5 w-3.5" />
              ) : (
                <Maximize2 className="h-3.5 w-3.5" />
              )
            }
            title={scaleViewport ? 'Switch to 1:1 scale' : 'Fit to window'}
          >
            {scaleViewport ? 'Fit' : '1:1'}
          </Button>

          <Button
            variant="ghost"
            size="xs"
            onClick={handleReconnect}
            disabled={!isLive}
            icon={
              <RefreshCw
                className={`h-3.5 w-3.5 ${isConnectingOrRetrying ? 'animate-spin' : ''}`}
              />
            }
          >
            Reload
          </Button>

          <button
            type="button"
            onClick={() => void handleToggleTakeover()}
            disabled={togglingTakeover || (!isLive && !takeoverActive)}
            className={`inline-flex h-7 shrink-0 items-center gap-1.5 rounded-md border px-2.5 text-[11.5px] font-medium transition-colors cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 disabled:pointer-events-none disabled:opacity-45 ${
              takeoverActive
                ? 'border-status-attention/45 bg-status-attention/15 text-status-attention hover:bg-status-attention/25'
                : 'border-line bg-surface text-ink hover:border-line-strong hover:bg-elevated'
            }`}
          >
            {togglingTakeover ? (
              <Loader2 className="h-3 w-3 animate-spin" />
            ) : (
              <Hand className="h-3 w-3" />
            )}
            {takeoverActive ? 'Release control' : 'Take control'}
          </button>
        </div>
      </div>

      {/* Display Stage */}
      <div className="group/stage relative min-h-0 flex-1 overflow-hidden bg-canvas">
        <div
          ref={containerRef}
          onPointerDownCapture={handleStagePointerDownCapture}
          onClickCapture={handleStageClickCapture}
          className={`novnc-stage h-full w-full ${
            takeoverActive
              ? 'ring-2 ring-inset ring-status-attention/50'
              : status === 'connected' && isLive
                ? 'cursor-pointer'
                : ''
          }`}
        />

        {/* Quiet hover hint for click-to-takeover */}
        {status === 'connected' && !takeoverActive && isLive && (
          <div className="pointer-events-none absolute inset-x-0 bottom-3.5 z-10 flex justify-center px-4 opacity-0 transition-opacity duration-150 group-hover/stage:opacity-100">
            <span className="inline-flex items-center gap-1.5 rounded-full border border-line bg-surface/90 px-3 py-1 text-[11.5px] font-medium text-ink-secondary shadow-popover backdrop-blur-sm">
              {togglingTakeover ? (
                <>
                  <Loader2 className="h-3 w-3 animate-spin text-ink" />
                  <span>Taking control…</span>
                </>
              ) : (
                <span>Click to interact</span>
              )}
            </span>
          </div>
        )}

        {/* Booting Overlay */}
        {phase === 'booting' && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-canvas/92 p-6 text-center backdrop-blur-xs">
            <div className="flex h-11 w-11 items-center justify-center rounded-xl border border-line bg-surface text-status-info">
              <Loader2 className="h-5 w-5 animate-spin" />
            </div>
            <h3 className="mt-3 text-[14px] font-semibold text-ink">Starting virtual display…</h3>
            <p className="mt-1 max-w-xs text-[12.5px] leading-relaxed text-ink-secondary">
              The live browser will connect automatically once the environment is ready.
            </p>
          </div>
        )}

        {/* Paused Overlay */}
        {phase === 'paused' && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-canvas/94 p-6 text-center">
            <div className="flex h-11 w-11 items-center justify-center rounded-xl border border-line bg-surface text-status-paused">
              <Moon className="h-5 w-5" />
            </div>
            <h3 className="mt-3 text-[14px] font-semibold text-ink">Session paused</h3>
            <p className="mt-1 max-w-xs text-[12.5px] leading-relaxed text-ink-secondary">
              Resume this session to reconnect to the live browser.
            </p>
            {onResumeSession && (
              <div className="mt-4">
                <Button
                  variant="primary"
                  size="sm"
                  loading={resuming}
                  onClick={() => void onResumeSession()}
                  icon={<Play className="h-3.5 w-3.5 fill-current" />}
                >
                  Resume
                </Button>
              </div>
            )}
          </div>
        )}

        {/* Inactive / Finished Overlay */}
        {phase === 'inactive' && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-canvas/94 p-6 text-center">
            <div className="flex h-11 w-11 items-center justify-center rounded-xl border border-line bg-surface text-ink-secondary">
              <Monitor className="h-5 w-5" />
            </div>
            <h3 className="mt-3 text-[14px] font-semibold text-ink">
              {canResume ? 'Session stopped' : 'Session ended'}
            </h3>
            <p className="mt-1 max-w-xs text-[12.5px] leading-relaxed text-ink-secondary">
              {canResume
                ? 'Resume this session to restart the browser environment.'
                : 'The live browser display is no longer running.'}
            </p>
            {canResume && onResumeSession && (
              <div className="mt-4">
                <Button
                  variant="primary"
                  size="sm"
                  loading={resuming}
                  onClick={() => void onResumeSession()}
                  icon={<Play className="h-3.5 w-3.5 fill-current" />}
                >
                  Resume
                </Button>
              </div>
            )}
          </div>
        )}

        {/* Connecting / Auto-retrying Overlay */}
        {isLive && (status === 'connecting' || autoRetryPending) && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-canvas/88 p-6 text-center backdrop-blur-xs">
            <Loader2 className="h-6 w-6 animate-spin text-ink-secondary" />
            <p className="mt-3 text-[13px] font-medium text-ink">
              {autoRetryPending
                ? `Waiting for virtual display (${retryAttempt}/${MAX_AUTO_RETRIES})…`
                : retryAttempt > 0
                  ? `Reconnecting to browser (${retryAttempt}/${MAX_AUTO_RETRIES})…`
                  : 'Starting virtual display…'}
            </p>
            {autoRetryPending && (
              <div className="mt-3.5">
                <Button
                  variant="secondary"
                  size="xs"
                  onClick={handleReconnect}
                  icon={<RefreshCw className="h-3 w-3" />}
                >
                  Retry now
                </Button>
              </div>
            )}
          </div>
        )}

        {/* Disconnected / Error Overlay */}
        {isLive && !autoRetryPending && (status === 'disconnected' || status === 'error') && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-canvas/94 p-6 text-center">
            <div className="flex h-11 w-11 items-center justify-center rounded-xl border border-line bg-surface text-ink-secondary">
              {status === 'error' ? (
                <WifiOff className="h-5 w-5 text-status-danger" />
              ) : (
                <Monitor className="h-5 w-5" />
              )}
            </div>
            <h3 className="mt-3 text-[14px] font-semibold text-ink">
              Unable to connect to browser
            </h3>
            <p className="mt-1 max-w-xs text-[12.5px] leading-relaxed text-ink-secondary">
              {errorMessage || 'The virtual display is currently unreachable.'}
            </p>
            <div className="mt-4">
              <Button
                variant="secondary"
                size="sm"
                onClick={handleReconnect}
                icon={<RefreshCw className="h-3.5 w-3.5" />}
              >
                Retry
              </Button>
            </div>
          </div>
        )}
      </div>
    </div>
  );
}
