import { Bot, Code2, Sparkles, Terminal } from 'lucide-react';
import { getCodingAgentMeta } from '../format';

export interface CodingAgentBadgeProps {
  adapter?: string;
  model?: string;
  size?: 'xs' | 'sm' | 'md';
  short?: boolean;
  live?: boolean;
  showIcon?: boolean;
  className?: string;
}

export function CodingAgentIcon({
  adapter,
  className = 'h-3 w-3 shrink-0',
}: {
  adapter?: string;
  className?: string;
}) {
  const meta = getCodingAgentMeta(adapter);
  switch (meta.adapter) {
    case 'antigravity':
      return <Sparkles className={className} />;
    case 'codex':
      return <Terminal className={className} />;
    case 'opencode':
      return <Code2 className={className} />;
    case 'claude-code':
    default:
      return <Bot className={className} />;
  }
}

const SIZE_CLASSES: Record<'xs' | 'sm' | 'md', string> = {
  xs: 'rounded px-1.5 py-0 text-[10px] leading-[15px] gap-1',
  sm: 'rounded-md px-1.5 py-0.5 text-[11px] leading-tight gap-1',
  md: 'rounded-md px-2 py-0.5 text-[11.5px] leading-tight gap-1.5',
};

const ICON_SIZE_CLASSES: Record<'xs' | 'sm' | 'md', string> = {
  xs: 'h-2.5 w-2.5 shrink-0',
  sm: 'h-3 w-3 shrink-0',
  md: 'h-3 w-3 shrink-0',
};

export function CodingAgentBadge({
  adapter,
  model,
  size = 'md',
  short,
  live = false,
  showIcon = true,
  className = '',
}: CodingAgentBadgeProps) {
  const meta = getCodingAgentMeta(adapter);
  const useShort = short ?? size === 'xs';
  const displayLabel = useShort ? meta.shortLabel : meta.label;
  const tooltip = model ? `${meta.label} · ${model}` : meta.label;

  return (
    <span
      title={tooltip}
      className={`inline-flex shrink-0 items-center border font-medium tracking-tight whitespace-nowrap transition-colors ${SIZE_CLASSES[size]} ${
        live ? meta.liveBadgeClass : meta.badgeClass
      } ${className}`}
    >
      {showIcon && <CodingAgentIcon adapter={meta.adapter} className={ICON_SIZE_CLASSES[size]} />}
      <span>{displayLabel}</span>
      {live && (
        <span className="relative inline-flex h-1.5 w-1.5 shrink-0 items-center justify-center">
          <span
            className={`animate-attention-pulse absolute inline-flex h-full w-full rounded-full ${meta.dotClass}`}
            aria-hidden="true"
          />
          <span className={`relative inline-flex h-1.5 w-1.5 rounded-full ${meta.dotClass}`} />
        </span>
      )}
    </span>
  );
}
