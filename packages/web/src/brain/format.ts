import type { BadgeTone, StatusTone } from '../shared/components/ui';
import type { GitHubAccountState, SlackWSState, ThreadChannelKind } from './types';

const EMOJI_SHORTCODES: Record<string, string> = {
  '+1': '👍',
  thumbsup: '👍',
  '-1': '👎',
  thumbsdown: '👎',
  eyes: '👀',
  white_check_mark: '✅',
  heavy_check_mark: '✔️',
  rocket: '🚀',
  fire: '🔥',
  pray: '🙏',
  tada: '🎉',
  heart: '❤️',
  raised_hands: '🙌',
  clap: '👏',
  sparkles: '✨',
  thinking_face: '🤔',
  warning: '⚠️',
  bug: '🐛',
  hammer_and_wrench: '🛠️',
};

export function formatReactionEmoji(name: string): string {
  const clean = name.replace(/^:+|:+$/g, '').split('::')[0] || name;
  return EMOJI_SHORTCODES[clean] || `:${clean}:`;
}

export function getWSStateMeta(state: SlackWSState): {
  label: string;
  tone: StatusTone;
  badgeTone: BadgeTone;
} {
  switch (state) {
    case 'connected':
      return { label: 'WS Live', tone: 'success', badgeTone: 'success' };
    case 'connecting':
      return { label: 'Connecting…', tone: 'info', badgeTone: 'info' };
    case 'reconnecting':
      return { label: 'Reconnecting…', tone: 'attention', badgeTone: 'attention' };
    case 'auth_expired':
      return { label: 'Session Expired', tone: 'attention', badgeTone: 'attention' };
    case 'error':
      return { label: 'WS Error', tone: 'danger', badgeTone: 'danger' };
    default:
      return { label: 'Idle', tone: 'neutral', badgeTone: 'neutral' };
  }
}

export function getGitHubStateMeta(state: GitHubAccountState): {
  label: string;
  tone: StatusTone;
  badgeTone: BadgeTone;
} {
  switch (state) {
    case 'connected':
      return { label: 'Connected', tone: 'success', badgeTone: 'success' };
    case 'polling':
      return { label: 'Polling', tone: 'info', badgeTone: 'info' };
    case 'auth_missing':
      return { label: 'Auth Missing', tone: 'attention', badgeTone: 'attention' };
    case 'error':
      return { label: 'Poll Error', tone: 'danger', badgeTone: 'danger' };
    default:
      return { label: 'Disabled', tone: 'neutral', badgeTone: 'neutral' };
  }
}

export function formatRelativeAgo(isoOrDate: string | undefined | null, nowMs: number): string {
  if (!isoOrDate) return '—';
  const ts = Date.parse(isoOrDate);
  if (Number.isNaN(ts)) return '—';
  const diffSec = Math.max(0, Math.floor((nowMs - ts) / 1000));
  if (diffSec < 15) return 'just now';
  if (diffSec < 60) return `${diffSec}s ago`;
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `${diffMin}m ago`;
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return `${diffHr}h ago`;
  const diffDays = Math.floor(diffHr / 24);
  if (diffDays < 30) return `${diffDays}d ago`;
  return new Date(ts).toLocaleDateString();
}

export function formatUnixActivityAgo(unixSec: number, nowMs: number): string | null {
  if (!unixSec || unixSec <= 0) return null;
  const diffSec = Math.max(0, Math.floor(nowMs / 1000 - unixSec));
  if (diffSec < 3600) return 'active <1h';
  if (diffSec < 24 * 3600) return 'active today';
  const days = Math.floor(diffSec / 86400);
  if (days === 1) return 'yesterday';
  if (days < 14) return `${days}d ago`;
  const weeks = Math.floor(days / 7);
  if (weeks < 8) return `${weeks}w ago`;
  const months = Math.floor(days / 30);
  return `${months}mo ago`;
}

export function formatMessageTimestamp(iso: string): string {
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return iso;
  const d = new Date(ts);
  const now = new Date();
  const sameDay =
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate();
  const timePart = d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' });
  if (sameDay) return timePart;
  return `${d.toLocaleDateString([], { month: 'short', day: 'numeric' })} · ${timePart}`;
}

export function formatChannelTitle(name: string, kind: ThreadChannelKind): string {
  const clean = (name || '').trim();
  if (!clean) return 'channel';
  if (
    kind === 'dm' ||
    kind === 'mpim' ||
    kind === 'github_pr' ||
    kind === 'github_issue' ||
    kind === 'github_branch'
  ) {
    return clean;
  }
  if (clean.startsWith('#') || clean.startsWith('DM:') || clean.startsWith('Group:')) {
    return clean;
  }
  return `#${clean}`;
}

export function captureReasonMeta(reason: string): { label: string; tone: BadgeTone } {
  switch (reason) {
    case 'mention':
      return { label: '@mention', tone: 'attention' };
    case 'dm':
      return { label: 'DM', tone: 'info' };
    case 'followed_channel':
      return { label: 'Followed', tone: 'neutral' };
    case 'tracked_thread':
      return { label: 'Thread reply', tone: 'neutral' };
    case 'manual_sync':
      return { label: 'Synced', tone: 'neutral' };
    case 'review_requested':
      return { label: 'Review requested', tone: 'attention' };
    case 'authored_pr':
      return { label: 'My PR', tone: 'info' };
    case 'ci_failure':
      return { label: 'CI Failed', tone: 'danger' };
    case 'branch_push':
      return { label: 'Branch', tone: 'neutral' };
    default:
      return { label: reason || 'Slack', tone: 'neutral' };
  }
}

export function authorInitials(name: string): string {
  const clean = (name || '')
    .replace(/^(DM|Group|bot):\s*/i, '')
    .replace(/^@/, '')
    .trim();
  if (!clean) return '?';
  const parts = clean.split(/[\s._-]+/).filter(Boolean);
  if (parts.length === 1) return parts[0].slice(0, 2).toUpperCase();
  return `${parts[0][0] ?? ''}${parts[parts.length - 1][0] ?? ''}`.toUpperCase();
}

const WORKSPACE_PILL_STYLES = [
  'border-indigo-500/30 bg-indigo-500/10 text-indigo-400',
  'border-emerald-500/30 bg-emerald-500/10 text-emerald-400',
  'border-sky-500/30 bg-sky-500/10 text-sky-400',
  'border-amber-500/30 bg-amber-500/10 text-amber-400',
  'border-violet-500/30 bg-violet-500/10 text-violet-400',
  'border-rose-500/30 bg-rose-500/10 text-rose-400',
];

export function workspacePillClass(seed: string): string {
  let h = 0;
  for (let i = 0; i < seed.length; i++) {
    h = (h * 31 + seed.charCodeAt(i)) | 0;
  }
  return WORKSPACE_PILL_STYLES[Math.abs(h) % WORKSPACE_PILL_STYLES.length];
}
