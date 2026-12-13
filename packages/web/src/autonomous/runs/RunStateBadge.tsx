import { Badge, type StatusTone } from '../../shared/components/ui';
import type { AgentRunState } from '../types';

export interface RunStateMeta {
  label: string;
  tone: StatusTone;
  pulse?: boolean;
}

const RUN_STATE_META: Record<AgentRunState, RunStateMeta> = {
  queued: { label: 'Queued', tone: 'info' },
  provisioning: { label: 'Starting', tone: 'info' },
  running: { label: 'Running', tone: 'success' },
  needs_human: { label: 'Needs input', tone: 'attention', pulse: true },
  verifying: { label: 'Verifying', tone: 'info' },
  ready_for_review: { label: 'Ready', tone: 'success' },
  completed: { label: 'Completed', tone: 'neutral' },
  failed: { label: 'Failed', tone: 'danger' },
  cancelled: { label: 'Cancelled', tone: 'neutral' },
};

export function getRunStateMeta(state: AgentRunState): RunStateMeta {
  return RUN_STATE_META[state] ?? { label: state, tone: 'neutral' };
}

export interface RunStateBadgeProps {
  state: AgentRunState;
  compact?: boolean;
  className?: string;
}

export function RunStateBadge({ state, compact = false, className = '' }: RunStateBadgeProps) {
  const meta = getRunStateMeta(state);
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
