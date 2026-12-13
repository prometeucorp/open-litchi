import { useCallback, useEffect, useRef, useState } from 'react';
import { Loader2, Moon, Play, RefreshCw, Terminal as TerminalIcon, Trash2 } from 'lucide-react';
import { Terminal, type ITheme } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { wsOrigin } from '../api/client';
import { useTheme, type ThemeMode } from '../lib/theme';
import { Button, StatusDot, type StatusTone } from './ui';

type TermStatus = 'connecting' | 'connected' | 'disconnected' | 'error';

export interface TerminalPanelProps {
  environmentId: string;
  environmentState?: string;
  active: boolean;
  onResume?: () => Promise<void> | void;
  resuming?: boolean;
}

function buildEnvTerminalWsUrl(environmentId: string, cols: number, rows: number): string {
  return `${wsOrigin()}/ws/v1/environments/${encodeURIComponent(environmentId)}/terminal?cols=${cols}&rows=${rows}`;
}

function getXtermTheme(mode: ThemeMode): ITheme {
  if (mode === 'light') {
    return {
      background: '#FAFAFA',
      foreground: '#111318',
      cursor: '#D94662',
      cursorAccent: '#FAFAFA',
      selectionBackground: 'rgba(217, 70, 98, 0.18)',
      black: '#111318',
      red: '#DC2626',
      green: '#16A34A',
      yellow: '#B45309',
      blue: '#2563EB',
      magenta: '#9333EA',
      cyan: '#0891B2',
      white: '#525866',
      brightBlack: '#7C8496',
      brightRed: '#EF4444',
      brightGreen: '#22C55E',
      brightYellow: '#D97706',
      brightBlue: '#3B82F6',
      brightMagenta: '#A855F7',
      brightCyan: '#06B6D4',
      brightWhite: '#111318',
    };
  }

  return {
    background: '#0D0E11',
    foreground: '#F2F4F8',
    cursor: '#E85D75',
    cursorAccent: '#0D0E11',
    selectionBackground: 'rgba(232, 93, 117, 0.24)',
    black: '#1F232D',
    red: '#E5484D',
    green: '#3ECF8E',
    yellow: '#F5A524',
    blue: '#60A5FA',
    magenta: '#C084FC',
    cyan: '#22D3EE',
    white: '#E2E6EE',
    brightBlack: '#636A7B',
    brightRed: '#F87171',
    brightGreen: '#6EE7B7',
    brightYellow: '#FBBF24',
    brightBlue: '#93C5FD',
    brightMagenta: '#D8B4FE',
    brightCyan: '#67E8F9',
    brightWhite: '#FFFFFF',
  };
}

export function TerminalPanel({
  environmentId,
  environmentState,
  active,
  onResume,
  resuming = false,
}: TerminalPanelProps) {
  const { theme } = useTheme();
  const themeRef = useRef<ThemeMode>(theme);
  themeRef.current = theme;

  const hostRef = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);

  const isRunning = !environmentState || environmentState === 'running';
  const isHibernated = environmentState === 'hibernated' || environmentState === 'hibernating';
  const isBooting = environmentState === 'creating' || environmentState === 'resuming';

  const [activatedEnvId, setActivatedEnvId] = useState<string | null>(
    active && isRunning ? environmentId : null,
  );
  const [status, setStatus] = useState<TermStatus>('disconnected');
  const [reconnectSeq, setReconnectSeq] = useState(0);

  useEffect(() => {
    if (active && isRunning) {
      setActivatedEnvId(environmentId);
    }
  }, [active, isRunning, environmentId]);

  const shouldMount = isRunning && (active || activatedEnvId === environmentId);

  const sendResize = useCallback((cols: number, rows: number) => {
    const ws = wsRef.current;
    if (ws && ws.readyState === WebSocket.OPEN && cols > 0 && rows > 0) {
      ws.send(JSON.stringify({ type: 'resize', cols, rows }));
    }
  }, []);

  useEffect(() => {
    if (termRef.current) {
      termRef.current.options.theme = getXtermTheme(theme);
    }
  }, [theme]);

  useEffect(() => {
    if (!active || !fitRef.current || !termRef.current) return;
    const id = window.requestAnimationFrame(() => {
      try {
        fitRef.current?.fit();
        if (termRef.current) {
          sendResize(termRef.current.cols, termRef.current.rows);
          termRef.current.focus();
        }
      } catch {
        // ignore if hidden
      }
    });
    return () => window.cancelAnimationFrame(id);
  }, [active, sendResize]);

  useEffect(() => {
    if (!shouldMount || !hostRef.current) {
      setStatus('disconnected');
      return;
    }

    const container = hostRef.current;
    const term = new Terminal({
      cursorBlink: true,
      cursorStyle: 'block',
      fontSize: 12.5,
      lineHeight: 1.3,
      fontFamily:
        '"JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
      scrollback: 5000,
      theme: getXtermTheme(themeRef.current),
    });

    const fit = new FitAddon();
    term.loadAddon(fit);
    container.innerHTML = '';
    term.open(container);

    try {
      fit.fit();
    } catch {
      // fallback if layout not ready
    }

    termRef.current = term;
    fitRef.current = fit;

    const initialCols = Math.max(40, term.cols || 120);
    const initialRows = Math.max(12, term.rows || 36);
    setStatus('connecting');

    const encoder = new TextEncoder();
    const ws = new WebSocket(buildEnvTerminalWsUrl(environmentId, initialCols, initialRows));
    ws.binaryType = 'arraybuffer';
    wsRef.current = ws;

    ws.onopen = () => {
      setStatus('connected');
      try {
        fit.fit();
      } catch {
        // ignore
      }
      sendResize(term.cols, term.rows);
      term.focus();
    };

    ws.onmessage = (event: MessageEvent) => {
      if (event.data instanceof ArrayBuffer) {
        term.write(new Uint8Array(event.data));
      } else if (typeof event.data === 'string') {
        term.write(event.data);
      }
    };

    ws.onerror = () => {
      setStatus('error');
    };

    ws.onclose = () => {
      setStatus((prev) => (prev === 'error' ? 'error' : 'disconnected'));
      term.writeln('\r\n\x1b[90m[Terminal disconnected — click Reconnect]\x1b[0m');
    };

    const dataDisp = term.onData((data) => {
      if (ws.readyState === WebSocket.OPEN) {
        ws.send(encoder.encode(data));
      }
    });

    const binDisp = term.onBinary((data) => {
      if (ws.readyState === WebSocket.OPEN) {
        const bytes = new Uint8Array(data.length);
        for (let i = 0; i < data.length; i++) {
          bytes[i] = data.charCodeAt(i) & 0xff;
        }
        ws.send(bytes);
      }
    });

    const resizeDisp = term.onResize(({ cols, rows }) => {
      sendResize(cols, rows);
    });

    const observer = new ResizeObserver(() => {
      if (!container.offsetWidth || !container.offsetHeight) return;
      try {
        fit.fit();
      } catch {
        // ignore resize race
      }
    });
    observer.observe(container);

    return () => {
      observer.disconnect();
      dataDisp.dispose();
      binDisp.dispose();
      resizeDisp.dispose();
      if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) {
        ws.close();
      }
      if (wsRef.current === ws) {
        wsRef.current = null;
      }
      term.dispose();
      termRef.current = null;
      fitRef.current = null;
    };
  }, [shouldMount, environmentId, reconnectSeq, sendResize]);

  const statusTone: StatusTone = !isRunning
    ? isHibernated
      ? 'paused'
      : isBooting
        ? 'info'
        : 'neutral'
    : status === 'connected'
      ? 'success'
      : status === 'connecting'
        ? 'info'
        : status === 'error'
          ? 'danger'
          : 'neutral';

  const statusLabel = !isRunning
    ? isHibernated
      ? 'Hibernated'
      : isBooting
        ? 'Starting…'
        : 'Unavailable'
    : status === 'connected'
      ? 'Connected'
      : status === 'connecting'
        ? 'Connecting…'
        : status === 'error'
          ? 'Connection error'
          : 'Disconnected';

  return (
    <div className="flex h-full min-h-0 flex-col bg-canvas">
      <div className="flex h-10 shrink-0 items-center justify-between gap-2 border-b border-line-subtle bg-canvas px-3.5">
        <div className="flex items-center gap-2 text-[12px] text-ink-secondary">
          <StatusDot tone={statusTone} size="sm" />
          <span className="font-medium">{statusLabel}</span>
        </div>

        <div className="flex items-center gap-1">
          <Button
            variant="ghost"
            size="xs"
            disabled={!isRunning}
            onClick={() => termRef.current?.clear()}
            icon={<Trash2 className="h-3.5 w-3.5" />}
            title="Clear output"
          >
            Clear
          </Button>
          <Button
            variant="ghost"
            size="xs"
            disabled={!isRunning}
            onClick={() => setReconnectSeq((n) => n + 1)}
            icon={
              <RefreshCw
                className={`h-3.5 w-3.5 ${status === 'connecting' ? 'animate-spin' : ''}`}
              />
            }
          >
            Reconnect
          </Button>
        </div>
      </div>

      <div className="relative min-h-0 flex-1 overflow-hidden bg-canvas">
        <div ref={hostRef} className="h-full w-full overflow-hidden bg-canvas" />

        {!isRunning && (
          <div className="absolute inset-0 flex flex-col items-center justify-center bg-canvas/94 p-6 text-center">
            <div className="flex h-11 w-11 items-center justify-center rounded-xl border border-line bg-surface text-ink-secondary">
              {isHibernated ? (
                <Moon className="h-5 w-5 text-status-paused" />
              ) : isBooting ? (
                <Loader2 className="h-5 w-5 animate-spin text-status-info" />
              ) : (
                <TerminalIcon className="h-5 w-5" />
              )}
            </div>
            <h3 className="mt-3 text-[14px] font-semibold text-ink">
              {isHibernated
                ? 'Environment hibernated'
                : isBooting
                  ? 'Environment starting…'
                  : 'Terminal unavailable'}
            </h3>
            <p className="mt-1 max-w-xs text-[12.5px] leading-relaxed text-ink-secondary">
              {isHibernated
                ? 'Resume this environment to open an interactive shell.'
                : isBooting
                  ? 'The web terminal will connect once the environment is running.'
                  : 'Start or resume the environment to attach a shell.'}
            </p>
            {isHibernated && onResume && (
              <div className="mt-4">
                <Button
                  variant="primary"
                  size="sm"
                  loading={resuming}
                  onClick={() => void onResume()}
                  icon={<Play className="h-3.5 w-3.5 fill-current" />}
                >
                  Resume
                </Button>
              </div>
            )}
          </div>
        )}
      </div>
    </div>
  );
}
