import type { SessionState } from '../types/api';

interface StateStyle {
  label: string;
  bg: string;
  text: string;
  border: string;
  dot: string;
  pulse?: boolean;
}

const STATE_STYLES: Record<SessionState, StateStyle> = {
  queued: {
    label: 'Na fila',
    bg: 'bg-sky-500/10',
    text: 'text-sky-300',
    border: 'border-sky-500/30',
    dot: 'bg-sky-400',
  },
  provisioning: {
    label: 'Provisionando',
    bg: 'bg-indigo-500/15',
    text: 'text-indigo-300',
    border: 'border-indigo-500/30',
    dot: 'bg-indigo-400',
    pulse: true,
  },
  running: {
    label: 'Executando',
    bg: 'bg-emerald-500/15',
    text: 'text-emerald-300',
    border: 'border-emerald-500/30',
    dot: 'bg-emerald-400',
    pulse: true,
  },
  needs_human: {
    label: 'Needs Human',
    bg: 'bg-amber-500/15',
    text: 'text-amber-300',
    border: 'border-amber-500/45',
    dot: 'bg-amber-400',
    pulse: true,
  },
  verifying: {
    label: 'Verificando',
    bg: 'bg-cyan-500/15',
    text: 'text-cyan-300',
    border: 'border-cyan-500/30',
    dot: 'bg-cyan-400',
    pulse: true,
  },
  ready_for_review: {
    label: 'Pronto p/ Review',
    bg: 'bg-emerald-500/15',
    text: 'text-emerald-200',
    border: 'border-emerald-400/40',
    dot: 'bg-emerald-400',
  },
  hibernated: {
    label: 'Hibernada',
    bg: 'bg-indigo-500/12',
    text: 'text-indigo-300',
    border: 'border-indigo-400/35',
    dot: 'bg-indigo-400',
  },
  completed: {
    label: 'Concluída',
    bg: 'bg-zinc-800/70',
    text: 'text-zinc-300',
    border: 'border-zinc-700/80',
    dot: 'bg-emerald-500/80',
  },
  failed: {
    label: 'Falhou',
    bg: 'bg-rose-500/15',
    text: 'text-rose-300',
    border: 'border-rose-500/35',
    dot: 'bg-rose-400',
  },
  destroyed: {
    label: 'Destruída',
    bg: 'bg-zinc-900',
    text: 'text-zinc-500',
    border: 'border-zinc-800',
    dot: 'bg-zinc-600',
  },
};

interface StateBadgeProps {
  state: SessionState;
  compact?: boolean;
}

export function StateBadge({ state, compact = false }: StateBadgeProps) {
  const style = STATE_STYLES[state] ?? {
    label: state,
    bg: 'bg-zinc-800',
    text: 'text-zinc-300',
    border: 'border-zinc-700',
    dot: 'bg-zinc-400',
  };

  return (
    <span
      className={`inline-flex items-center gap-1.5 rounded-full border font-medium tracking-tight whitespace-nowrap ${
        compact ? 'px-2 py-0.5 text-[10px]' : 'px-2.5 py-0.5 text-[11px]'
      } ${style.bg} ${style.text} ${style.border}`}
    >
      <span className="relative flex h-1.5 w-1.5 shrink-0">
        {style.pulse && (
          <span
            className={`absolute inline-flex h-full w-full animate-ping rounded-full opacity-75 ${style.dot}`}
          />
        )}
        <span className={`relative inline-flex h-1.5 w-1.5 rounded-full ${style.dot}`} />
      </span>
      {style.label}
    </span>
  );
}
