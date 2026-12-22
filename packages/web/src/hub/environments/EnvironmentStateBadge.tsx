import { Lock, Terminal, Unplug } from 'lucide-react';
import { Badge, type StatusTone } from '../../shared/components/ui';
import type { EnvironmentLease, EnvironmentState } from '../types';

export interface EnvironmentStateMeta {
  label: string;
  tone: StatusTone;
  pulse?: boolean;
}

const ENV_STATE_META: Record<EnvironmentState, EnvironmentStateMeta> = {
  creating: { label: 'Creating', tone: 'info', pulse: true },
  running: { label: 'Running', tone: 'success' },
  hibernating: { label: 'Hibernating', tone: 'paused', pulse: true },
  hibernated: { label: 'Hibernated', tone: 'paused' },
  resuming: { label: 'Resuming', tone: 'info', pulse: true },
  error: { label: 'Error', tone: 'danger' },
  destroying: { label: 'Destroying', tone: 'neutral', pulse: true },
  destroyed: { label: 'Destroyed', tone: 'neutral' },
};

export function getEnvironmentStateMeta(state: EnvironmentState): EnvironmentStateMeta {
  return ENV_STATE_META[state] ?? { label: state, tone: 'neutral' };
}

export interface EnvironmentStateBadgeProps {
  state: EnvironmentState;
  compact?: boolean;
  className?: string;
}

export function EnvironmentStateBadge({
  state,
  compact = false,
  className = '',
}: EnvironmentStateBadgeProps) {
  const meta = getEnvironmentStateMeta(state);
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

export interface LeaseBadgeProps {
  lease?: EnvironmentLease;
  compact?: boolean;
  onClick?: () => void;
}

export function LeaseBadge({ lease, compact = true, onClick }: LeaseBadgeProps) {
  if (!lease) return null;
  const sshCount = lease.active_ssh_connections || 0;
  const owner = lease.owner_type;

  if (lease.mode === 'exclusive' && (owner === 'autonomous' || owner === 'automation')) {
    const content = (
      <Badge tone="attention" size={compact ? 'sm' : 'md'} dot>
        <Lock className="h-2.5 w-2.5" />
        {owner === 'automation' ? 'Automation' : 'Autonomous'}
      </Badge>
    );
    if (onClick) {
      return (
        <button
          type="button"
          onClick={(e) => {
            e.stopPropagation();
            onClick();
          }}
          className="cursor-pointer transition-opacity hover:opacity-85"
          title="Open autonomous run"
        >
          {content}
        </button>
      );
    }
    return content;
  }

  if (owner === 'client') {
    return (
      <Badge tone="info" size={compact ? 'sm' : 'md'} dot>
        Client{sshCount > 0 ? ` (${sshCount})` : ''}
      </Badge>
    );
  }

  if (owner === 'ssh' || sshCount > 0) {
    return (
      <Badge tone="info" size={compact ? 'sm' : 'md'}>
        <Terminal className="h-2.5 w-2.5" />
        SSH{sshCount > 1 ? ` (${sshCount})` : ''}
      </Badge>
    );
  }

  if (lease.mode !== 'none' && owner) {
    return (
      <Badge tone="neutral" size={compact ? 'sm' : 'md'}>
        <Unplug className="h-2.5 w-2.5" />
        {owner}
      </Badge>
    );
  }

  return null;
}
