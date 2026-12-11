import { useCallback, useEffect, useRef, useState } from 'react';
import { RefreshCw, Terminal as TerminalIcon, Trash2 } from 'lucide-react';
import { Terminal } from '@xterm/xterm';
import { FitAddon } from '@xterm/addon-fit';
import { buildTerminalWsUrl } from '../lib/api';

type TermStatus = 'connecting' | 'connected' | 'disconnected' | 'error';

interface TerminalPanelProps {
  sessionId: string;
  active: boolean;
}

export function TerminalPanel({ sessionId, active }: TerminalPanelProps) {
  const hostRef = useRef<HTMLDivElement | null>(null);
  const termRef = useRef<Terminal | null>(null);
  const fitRef = useRef<FitAddon | null>(null);
  const wsRef = useRef<WebSocket | null>(null);

  const [activatedSessionId, setActivatedSessionId] = useState<string | null>(
    active ? sessionId : null,
  );
  const [status, setStatus] = useState<TermStatus>('disconnected');
  const [reconnectSeq, setReconnectSeq] = useState(0);
  const [dims, setDims] = useState<{ cols: number; rows: number }>({ cols: 120, rows: 36 });

  useEffect(() => {
    if (active) {
      setActivatedSessionId(sessionId);
    }
  }, [active, sessionId]);

  const shouldMount = active || activatedSessionId === sessionId;

  const sendResize = useCallback((cols: number, rows: number) => {
    setDims({ cols, rows });
    const ws = wsRef.current;
    if (ws && ws.readyState === WebSocket.OPEN && cols > 0 && rows > 0) {
      ws.send(JSON.stringify({ type: 'resize', cols, rows }));
    }
  }, []);

  // Refit whenever the tab becomes visible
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

  // Initialize xterm + WebSocket PTY connection once tab has been opened for this session
  useEffect(() => {
    if (!shouldMount || !hostRef.current) return;

    const container = hostRef.current;
    const term = new Terminal({
      cursorBlink: true,
      cursorStyle: 'block',
      fontSize: 12.5,
      lineHeight: 1.25,
      fontFamily: '"JetBrains Mono", ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace',
      scrollback: 5000,
      theme: {
        background: '#09090b',
        foreground: '#e4e4e7',
        cursor: '#34d399',
        cursorAccent: '#09090b',
        selectionBackground: 'rgba(16, 185, 129, 0.25)',
        black: '#18181b',
        red: '#fb7185',
        green: '#34d399',
        yellow: '#fbbf24',
        blue: '#60a5fa',
        magenta: '#c084fc',
        cyan: '#22d3ee',
        white: '#e4e4e7',
        brightBlack: '#52525b',
        brightRed: '#fda4af',
        brightGreen: '#6ee7b7',
        brightYellow: '#fcd34d',
        brightBlue: '#93c5fd',
        brightMagenta: '#d8b4fe',
        brightCyan: '#67e8f9',
        brightWhite: '#fafafa',
      },
    });

    const fit = new FitAddon();
    term.loadAddon(fit);
    container.innerHTML = '';
    term.open(container);

    try {
      fit.fit();
    } catch {
      // fallback if layout not ready yet
    }

    termRef.current = term;
    fitRef.current = fit;

    const initialCols = Math.max(40, term.cols || 120);
    const initialRows = Math.max(12, term.rows || 36);
    setDims({ cols: initialCols, rows: initialRows });
    setStatus('connecting');

    const encoder = new TextEncoder();
    const ws = new WebSocket(buildTerminalWsUrl(sessionId, initialCols, initialRows));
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
      term.writeln('\r\n\x1b[90m[terminal desconectado — clique em Reconectar]\x1b[0m');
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
  }, [shouldMount, sessionId, reconnectSeq, sendResize]);

  return (
    <div className="flex h-full min-h-0 flex-col bg-zinc-950">
      {/* Toolbar */}
      <div className="flex items-center justify-between gap-2 border-b border-zinc-800/80 bg-[#0c0d10] px-3.5 py-2">
        <div className="flex items-center gap-2.5">
          <span
            className={`inline-flex items-center gap-1.5 rounded-full border px-2.5 py-0.5 font-mono text-[10px] font-medium ${
              status === 'connected'
                ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-300'
                : status === 'connecting'
                  ? 'border-sky-500/35 bg-sky-500/10 text-sky-300'
                  : status === 'error'
                    ? 'border-rose-500/35 bg-rose-500/10 text-rose-300'
                    : 'border-zinc-700 bg-zinc-900 text-zinc-400'
            }`}
          >
            <span
              className={`h-1.5 w-1.5 rounded-full ${
                status === 'connected'
                  ? 'bg-emerald-400'
                  : status === 'connecting'
                    ? 'animate-pulse bg-sky-400'
                    : status === 'error'
                      ? 'bg-rose-400'
                      : 'bg-zinc-500'
              }`}
            />
            {status === 'connected'
              ? 'PTY Conectado'
              : status === 'connecting'
                ? 'Conectando PTY…'
                : status === 'error'
                  ? 'Erro PTY'
                  : 'Desconectado'}
          </span>

          <span className="hidden items-center gap-1 font-mono text-[10px] text-zinc-500 tabular-nums sm:inline-flex">
            <TerminalIcon className="h-3 w-3" />
            {dims.cols}×{dims.rows}
          </span>
        </div>

        <div className="flex items-center gap-1.5">
          <button
            type="button"
            onClick={() => termRef.current?.clear()}
            className="inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2 py-1 text-[11px] font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100"
            title="Limpar saída"
          >
            <Trash2 className="h-3 w-3" />
            Limpar
          </button>
          <button
            type="button"
            onClick={() => setReconnectSeq((n) => n + 1)}
            className="inline-flex items-center gap-1 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-[11px] font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100"
          >
            <RefreshCw className={`h-3 w-3 ${status === 'connecting' ? 'animate-spin' : ''}`} />
            Reconectar
          </button>
        </div>
      </div>

      {/* Terminal Host */}
      <div ref={hostRef} className="flex-1 min-h-0 w-full overflow-hidden bg-zinc-950" />
    </div>
  );
}
