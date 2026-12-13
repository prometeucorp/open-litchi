import type { SessionState } from '../types/api';
import { Badge, type StatusTone } from './ui';

export interface SessionStateMeta {
  label: string;
  tone: StatusTone;
  pulse?: boolean;
}

const SESSION_STATE_META: Record<SessionState, SessionStateMeta> = {
  queued: { label: 'Queued', tone: 'info' },
  provisioning: { label: 'Starting', tone: 'info' },
  running: { label: 'Running', tone: 'success' },
  needs_human: { label: 'Needs input', tone: 'attention', pulse: true },
  verifying: { label: 'Verifying', tone: 'info' },
  ready_for_review: { label: 'Ready', tone: 'success' },
  hibernated: { label: 'Paused', tone: 'paused' },
  completed: { label: 'Completed', tone: 'neutral' },
  failed: { label: 'Failed', tone: 'danger' },
  destroyed: { label: 'Stopped', tone: 'neutral' },
};

export function getSessionStateMeta(state: SessionState): SessionStateMeta {
  return SESSION_STATE_META[state] ?? { label: state, tone: 'neutral' };
}

export interface StateBadgeProps {
  state: SessionState;
  compact?: boolean;
  className?: string;
}

export function StateBadge({ state, compact = false, className = '' }: StateBadgeProps) {
  const meta = getSessionStateMeta(state);

  return (
    <Badge
      tone={meta.tone}
      size={compact ? 'sm' : 'md'}
      dot
      pulse={Boolean(meta.pulse)}
      className={className}
    >
      {meta.label}
    </Badge>
  );
}
