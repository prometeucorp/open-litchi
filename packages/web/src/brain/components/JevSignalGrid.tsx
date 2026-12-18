export interface JevSignalGridProps {
  signals: Record<string, unknown>;
  compact?: boolean;
}

const SCORE_MAX_3_KEYS = new Set(['okr_impact', 'urgency', 'blast_radius']);

const PAIRED_CHOICE_KEYS: Record<string, string> = {
  needs_engage: 'engage_mode',
  needs_action: 'action_kind',
};

const HIDDEN_PAIRED_VALUES = new Set(['engage_mode', 'action_kind']);

const PREFERRED_ORDER = [
  'is_relevant',
  'extract_knowledge',
  'needs_engage',
  'needs_action',
  'needs_followup',
  'resolves_open_item',
  'okr_impact',
  'urgency',
  'blast_radius',
  'confidence',
];

export function JevSignalGrid({ signals, compact = false }: JevSignalGridProps) {
  const entries = Object.entries(signals || {}).filter(([k, v]) => {
    if (HIDDEN_PAIRED_VALUES.has(k) && typeof signals[k] === 'string') {
      const parentKey = k === 'engage_mode' ? 'needs_engage' : 'needs_action';
      if (typeof signals[parentKey] === 'number') return false;
    }
    return typeof v === 'number' || typeof v === 'string' || typeof v === 'boolean';
  });

  if (entries.length === 0) {
    return (
      <div className="text-[11.5px] text-ink-muted">
        Nenhum sinal Jev registrado para esta conversa ainda.
      </div>
    );
  }

  entries.sort(([a], [b]) => {
    const ia = PREFERRED_ORDER.indexOf(a);
    const ib = PREFERRED_ORDER.indexOf(b);
    if (ia !== -1 && ib !== -1) return ia - ib;
    if (ia !== -1) return -1;
    if (ib !== -1) return 1;
    return a.localeCompare(b);
  });

  return (
    <div
      className={
        compact
          ? 'flex flex-col gap-1.5'
          : 'grid grid-cols-1 gap-1.5 sm:grid-cols-2 md:grid-cols-3'
      }
    >
      {entries.map(([key, rawVal]) => {
        if (typeof rawVal === 'number') {
          const maxVal = SCORE_MAX_3_KEYS.has(key) || rawVal > 1.001 ? 3 : 1;
          const pct = Math.max(2, Math.min(100, Math.round((rawVal / maxVal) * 100)));
          const pairedKey = PAIRED_CHOICE_KEYS[key];
          const pairedChoice =
            pairedKey && typeof signals[pairedKey] === 'string'
              ? String(signals[pairedKey])
              : undefined;

          let barColor = 'var(--text-muted)';
          if (key === 'resolves_open_item' && rawVal >= 0.75) {
            barColor = 'var(--status-paused)';
          } else if (pct >= 72) {
            barColor = 'var(--status-success)';
          } else if (pct >= 42) {
            barColor = 'var(--status-attention)';
          }

          const displayVal =
            maxVal === 3
              ? `${rawVal.toFixed(1)}/3`
              : `${rawVal.toFixed(2)}${pairedChoice ? ` (${pairedChoice})` : ''}`;

          return (
            <div
              key={key}
              className="rounded-md border border-line-subtle bg-canvas px-2.5 py-1.5"
            >
              <div className="mb-1 flex items-center justify-between gap-2 font-mono text-[10.8px]">
                <span className="truncate text-ink-secondary">{key}</span>
                <span className="shrink-0 font-semibold text-ink tabular-nums">
                  {displayVal}
                </span>
              </div>
              <div className="h-[3.5px] overflow-hidden rounded-full bg-elevated">
                <div
                  className="h-full rounded-full transition-all duration-200"
                  style={{ width: `${pct}%`, backgroundColor: barColor }}
                />
              </div>
            </div>
          );
        }

        return (
          <div
            key={key}
            className="flex items-center justify-between gap-2 rounded-md border border-line-subtle bg-canvas px-2.5 py-1.5 font-mono text-[10.8px]"
          >
            <span className="truncate text-ink-secondary">{key}</span>
            <span className="truncate font-semibold text-ink">{String(rawVal)}</span>
          </div>
        );
      })}
    </div>
  );
}
