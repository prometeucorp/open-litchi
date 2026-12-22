import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type FormEvent,
  type JSX,
  type KeyboardEvent,
} from 'react';
import {
  AlertTriangle,
  ArrowUpRight,
  Check,
  CheckCircle2,
  ExternalLink,
  Github,
  Hash,
  KeyRound,
  Loader2,
  Lock,
  MessageSquare,
  Plus,
  Radio,
  RefreshCw,
  Search,
  ShieldCheck,
  Trash2,
  Users,
  X,
} from 'lucide-react';
import { request } from '../../shared/api/client';
import {
  Badge,
  Button,
  CopyButton,
  Dialog,
  Disclosure,
  Field,
  Input,
  Select,
  StatusDot,
  Tabs,
  Textarea,
} from '../../shared/components/ui';
import { shortRepoLabel } from '../../shared/lib/format';
import { brainApi } from '../api';
import {
  formatRelativeAgo,
  formatUnixActivityAgo,
  getGitHubStateMeta,
  getWSStateMeta,
  workspacePillClass,
} from '../format';
import type {
  GitHubAccountStatusItem,
  GitHubStatusResponse,
  GitHubUserInfo,
  SlackChannel,
  SlackStatusResponse,
  UpdateGitHubAccountPatch,
  UpdateWorkspacePatch,
  WhoAmIResult,
  WorkspaceStatusItem,
} from '../types';

export type BrainSlackStatus = SlackStatusResponse;
export type BrainGitHubStatus = GitHubStatusResponse;

export type ThreadSourceProviderFilter = 'all' | 'slack' | 'github';

export interface ThreadSourcesTabProps {
  slackStatus: BrainSlackStatus | null;
  githubStatus: BrainGitHubStatus | null;
  onSlackStatusUpdated: (next: BrainSlackStatus) => void;
  onGitHubStatusUpdated: (next: BrainGitHubStatus) => void;
  onOpenBrainInbox?: () => void;
  onOpenCredentialsSettings?: () => void;
  initialProvider?: ThreadSourceProviderFilter;
  inModal?: boolean;
}

type ActiveProviderTab = 'slack' | 'github';
type ConnectMethod = 'auto' | 'curl' | 'tokens';
type TokenAuthKind = 'browser' | 'app';
type SlackBrowseFilter = 'all' | 'channels' | 'dms';
type GitHubPresetId = 'prs_reviews_ci' | 'everything' | 'reviews_mentions';
type SlackPresetId = 'dms_mentions_channels' | 'mentions_channels' | 'channels_only';

interface HubProjectRepoSummary {
  repo_url?: string;
  repos?: Array<{ url?: string }>;
}

const CHANNEL_PAGE_STEP = 50;
const MISSING_CLI_PROBE_COOLDOWN_MS = 2000;
const STANDARD_GITHUB_POLL_INTERVALS = [15, 30, 60, 120, 300];
const STANDARD_SLACK_DEBOUNCE_OPTIONS: Array<{ ms: number; label: string }> = [
  { ms: 1000, label: 'Live (1s)' },
  { ms: 5000, label: '5s' },
  { ms: 15000, label: '15s' },
  { ms: 20000, label: '20s' },
  { ms: 30000, label: '30s' },
  { ms: 60000, label: '60s' },
];

let lastMissingSlackCliProbeAtMs = 0;

const GITHUB_PRESETS: Array<{
  id: GitHubPresetId;
  title: string;
  description: string;
  recommended?: boolean;
  patch: Pick<
    GitHubAccountStatusItem,
    | 'capture_authored_prs'
    | 'capture_review_requests'
    | 'capture_ci_events'
    | 'capture_notifications'
    | 'capture_branches'
  >;
}> = [
  {
    id: 'prs_reviews_ci',
    title: 'My PRs, Reviews & CI',
    description: 'PRs you open, review requests, comments, and CI failures.',
    recommended: true,
    patch: {
      capture_authored_prs: true,
      capture_review_requests: true,
      capture_ci_events: true,
      capture_notifications: true,
      capture_branches: false,
    },
  },
  {
    id: 'everything',
    title: 'Everything (PRs + Active Branches)',
    description:
      'All PR activity plus pushes and CI on your active branches before opening a PR.',
    patch: {
      capture_authored_prs: true,
      capture_review_requests: true,
      capture_ci_events: true,
      capture_notifications: true,
      capture_branches: true,
    },
  },
  {
    id: 'reviews_mentions',
    title: 'Review Requests & Mentions Only',
    description: 'Quiet mode: only when your review is requested or someone @mentions you.',
    patch: {
      capture_authored_prs: false,
      capture_review_requests: true,
      capture_ci_events: false,
      capture_notifications: true,
      capture_branches: false,
    },
  },
];

const SLACK_PRESETS: Array<{
  id: SlackPresetId;
  title: string;
  description: string;
  recommended?: boolean;
  patch: Pick<
    WorkspaceStatusItem,
    'realtime_enabled' | 'capture_all_dms' | 'capture_mentions' | 'ignore_bot_dms'
  >;
}> = [
  {
    id: 'dms_mentions_channels',
    title: 'DMs, @Mentions & Followed Channels',
    description:
      'Direct messages, threads where you are @mentioned, and channels you follow below.',
    recommended: true,
    patch: {
      realtime_enabled: true,
      capture_all_dms: true,
      capture_mentions: true,
      ignore_bot_dms: true,
    },
  },
  {
    id: 'mentions_channels',
    title: '@Mentions & Followed Channels Only',
    description:
      'Focus mode: skips general DMs unless you are @mentioned or follow the person/channel.',
    patch: {
      realtime_enabled: true,
      capture_all_dms: false,
      capture_mentions: true,
      ignore_bot_dms: true,
    },
  },
  {
    id: 'channels_only',
    title: 'Followed Channels Only',
    description:
      'Strict mode: only channels or DMs you explicitly follow below create threads.',
    patch: {
      realtime_enabled: true,
      capture_all_dms: false,
      capture_mentions: false,
      ignore_bot_dms: true,
    },
  },
];

export function detectGitHubPreset(
  acc: Pick<
    GitHubAccountStatusItem,
    | 'capture_authored_prs'
    | 'capture_review_requests'
    | 'capture_ci_events'
    | 'capture_notifications'
    | 'capture_branches'
  >,
): GitHubPresetId | 'custom' {
  for (const preset of GITHUB_PRESETS) {
    const p = preset.patch;
    if (
      acc.capture_authored_prs === p.capture_authored_prs &&
      acc.capture_review_requests === p.capture_review_requests &&
      acc.capture_ci_events === p.capture_ci_events &&
      acc.capture_notifications === p.capture_notifications &&
      acc.capture_branches === p.capture_branches
    ) {
      return preset.id;
    }
  }
  return 'custom';
}

export function detectSlackPreset(
  ws: Pick<
    WorkspaceStatusItem,
    'realtime_enabled' | 'capture_all_dms' | 'capture_mentions' | 'ignore_bot_dms'
  >,
): SlackPresetId | 'custom' {
  for (const preset of SLACK_PRESETS) {
    const p = preset.patch;
    if (
      ws.realtime_enabled === p.realtime_enabled &&
      ws.capture_all_dms === p.capture_all_dms &&
      ws.capture_mentions === p.capture_mentions &&
      ws.ignore_bot_dms === p.ignore_bot_dms
    ) {
      return preset.id;
    }
  }
  return 'custom';
}

function normalizeOwnerRepo(raw: string): string | null {
  const trimmed = raw.trim();
  if (!trimmed) return null;
  const candidate = trimmed.includes('://') || trimmed.startsWith('git@')
    ? shortRepoLabel(trimmed)
    : trimmed.replace(/^\/+|\/+$/g, '').replace(/\.git$/i, '');
  if (!/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(candidate)) {
    return null;
  }
  return candidate;
}

function parseOwnerRepoTokens(raw: string): { valid: string[]; invalid: string[] } {
  const valid: string[] = [];
  const invalid: string[] = [];
  const seen = new Set<string>();
  for (const token of raw.split(/[\s,]+/)) {
    const clean = token.trim();
    if (!clean) continue;
    const normalized = normalizeOwnerRepo(clean);
    if (!normalized) {
      invalid.push(clean);
      continue;
    }
    const lower = normalized.toLowerCase();
    if (!seen.has(lower)) {
      seen.add(lower);
      valid.push(normalized);
    }
  }
  return { valid, invalid };
}

function isDmChannel(ch: Pick<SlackChannel, 'kind' | 'channel_id'>): boolean {
  return ch.kind === 'dm' || ch.kind === 'mpim' || ch.channel_id.startsWith('D');
}

function buildVirtualGitHubAccount(
  status: BrainGitHubStatus | null,
): GitHubAccountStatusItem {
  const login = status?.detected_user?.login?.trim() ?? '';
  const profile = login ? `github:${login.toLowerCase()}` : 'github';
  return {
    profile,
    login,
    name: status?.detected_user?.name,
    api_base: '',
    auth_source: 'auto',
    enabled: false,
    poll_interval_sec: 30,
    capture_notifications: true,
    capture_authored_prs: true,
    capture_review_requests: true,
    capture_ci_events: true,
    capture_branches: false,
    watched_repos: [],
    ignored_repos: [],
    mark_read_on_github: false,
    runtime: {
      state: 'disabled',
      resolved_auth: status?.detected_auth,
      login: login || undefined,
      polls_completed: 0,
      threads_synced: 0,
      active_prs_tracked: 0,
    },
  };
}

export function ThreadSourcesTab({
  slackStatus,
  githubStatus,
  onSlackStatusUpdated,
  onGitHubStatusUpdated,
  onOpenBrainInbox,
  onOpenCredentialsSettings,
  initialProvider = 'all',
  inModal = false,
}: ThreadSourcesTabProps): JSX.Element {
  const [nowMs, setNowMs] = useState(() => Date.now());
  useEffect(() => {
    const tick = () => {
      if (typeof document !== 'undefined' && document.hidden) return;
      setNowMs(Date.now());
    };
    const onVisibility = () => {
      if (typeof document !== 'undefined' && !document.hidden) {
        setNowMs(Date.now());
      }
    };
    const timer = window.setInterval(tick, 15000);
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, []);

  const slackWorkspaces = useMemo(
    () => slackStatus?.workspaces ?? [],
    [slackStatus],
  );
  const enabledSlackWorkspaces = useMemo(
    () => slackWorkspaces.filter((w) => w.enabled),
    [slackWorkspaces],
  );
  const githubAccounts = useMemo(
    () => githubStatus?.accounts ?? [],
    [githubStatus],
  );
  const enabledGitHubAccounts = useMemo(
    () => githubAccounts.filter((a) => a.enabled),
    [githubAccounts],
  );

  // Resolve initial provider view cleanly
  const [activeProvider, setActiveProvider] = useState<ActiveProviderTab>(() => {
    if (initialProvider === 'github') return 'github';
    if (initialProvider === 'slack') return 'slack';
    if (
      (slackStatus?.workspaces.length ?? 0) === 0 &&
      ((githubStatus?.accounts.length ?? 0) > 0 || Boolean(githubStatus?.detected_user?.login))
    ) {
      return 'github';
    }
    return 'slack';
  });

  useEffect(() => {
    if (initialProvider === 'slack' || initialProvider === 'github') {
      setActiveProvider(initialProvider);
    }
  }, [initialProvider]);

  // Global feedback & Sync All state
  const [errorBanner, setErrorBanner] = useState<string | null>(null);
  const [noticeBanner, setNoticeBanner] = useState<string | null>(null);
  const [syncingAll, setSyncingAll] = useState(false);

  // Discovered Open Litchi project repos (owner/repo) for 1-click GitHub repo chips
  const [fetchedProjectRepos, setFetchedProjectRepos] = useState<string[]>([]);
  useEffect(() => {
    let cancelled = false;
    void request<HubProjectRepoSummary[]>('/api/v1/projects')
      .then((projects) => {
        if (cancelled || !Array.isArray(projects)) return;
        const seen = new Set<string>();
        const list: string[] = [];
        const addUrl = (url?: string) => {
          if (!url) return;
          const norm = normalizeOwnerRepo(url);
          if (!norm) return;
          const lower = norm.toLowerCase();
          if (!seen.has(lower)) {
            seen.add(lower);
            list.push(norm);
          }
        };
        for (const p of projects) {
          addUrl(p.repo_url);
          if (Array.isArray(p.repos)) {
            for (const r of p.repos) {
              addUrl(r.url);
            }
          }
        }
        setFetchedProjectRepos(list);
      })
      .catch(() => {
        // Optional project repo discovery; ignore errors silently
      });
    return () => {
      cancelled = true;
    };
  }, []);

  const projectRepos = useMemo(() => {
    const fromStatus = (
      githubStatus as (BrainGitHubStatus & { project_repos?: string[] }) | null
    )?.project_repos;
    const seen = new Set<string>();
    const combined: string[] = [];
    for (const candidate of [...(Array.isArray(fromStatus) ? fromStatus : []), ...fetchedProjectRepos]) {
      const norm = normalizeOwnerRepo(candidate);
      if (!norm) continue;
      const lower = norm.toLowerCase();
      if (!seen.has(lower)) {
        seen.add(lower);
        combined.push(norm);
      }
    }
    return combined;
  }, [githubStatus, fetchedProjectRepos]);

  // ---------------------------------------------------------------------------
  // Slack State & Handlers
  // ---------------------------------------------------------------------------
  const [selectedSlackProfile, setSelectedSlackProfile] = useState<string>('');
  useEffect(() => {
    if (
      selectedSlackProfile &&
      slackWorkspaces.some((w) => w.profile === selectedSlackProfile)
    ) {
      return;
    }
    if (enabledSlackWorkspaces.length > 0) {
      setSelectedSlackProfile(enabledSlackWorkspaces[0].profile);
    } else if (slackWorkspaces.length > 0) {
      setSelectedSlackProfile(slackWorkspaces[0].profile);
    } else if (selectedSlackProfile) {
      setSelectedSlackProfile('');
    }
  }, [slackWorkspaces, enabledSlackWorkspaces, selectedSlackProfile]);

  const activeSlackWorkspace: WorkspaceStatusItem | null = useMemo(
    () =>
      slackWorkspaces.find((w) => w.profile === selectedSlackProfile) ??
      enabledSlackWorkspaces[0] ??
      slackWorkspaces[0] ??
      null,
    [slackWorkspaces, enabledSlackWorkspaces, selectedSlackProfile],
  );

  const [busySlackProfile, setBusySlackProfile] = useState<string | null>(null);
  const [verifyingSlackProfile, setVerifyingSlackProfile] = useState<string | null>(null);
  const [whoamiByProfile, setWhoamiByProfile] = useState<Record<string, WhoAmIResult>>({});
  const [confirmRemoveSlackProfile, setConfirmRemoveSlackProfile] = useState<string | null>(
    null,
  );
  const [checkingSlackCli, setCheckingSlackCli] = useState(false);

  // Slack Connect / Re-authenticate modal state
  const [connectOpen, setConnectOpen] = useState(false);
  const [reauthTargetName, setReauthTargetName] = useState<string | null>(null);
  const [connectMethod, setConnectMethod] = useState<ConnectMethod>('auto');
  const [tokenKind, setTokenKind] = useState<TokenAuthKind>('browser');
  const [autoWorkspaceUrl, setAutoWorkspaceUrl] = useState('');
  const [curlInput, setCurlInput] = useState('');
  const [browserWsUrl, setBrowserWsUrl] = useState('');
  const [browserWsName, setBrowserWsName] = useState('');
  const [browserProfile, setBrowserProfile] = useState('');
  const [xoxcInput, setXoxcInput] = useState('');
  const [xoxdInput, setXoxdInput] = useState('');
  const [appTokenInput, setAppTokenInput] = useState('');
  const [connectSaving, setConnectSaving] = useState(false);
  const [connectError, setConnectError] = useState<string | null>(null);

  // Slack Channel Catalog state
  const [channels, setChannels] = useState<SlackChannel[]>([]);
  const [channelsLoading, setChannelsLoading] = useState(false);
  const [syncingCatalog, setSyncingCatalog] = useState(false);
  const [channelQuery, setChannelQuery] = useState('');
  const [browseChannelsOpen, setBrowseChannelsOpen] = useState(false);
  const [slackBrowseFilter, setSlackBrowseFilter] = useState<SlackBrowseFilter>('all');
  const [visibleChannelCount, setVisibleChannelCount] = useState(CHANNEL_PAGE_STEP);
  const [busyChannelIds, setBusyChannelIds] = useState<Record<string, boolean>>({});
  const [manualId, setManualId] = useState('');
  const [manualName, setManualName] = useState('');
  const [addingManual, setAddingManual] = useState(false);

  const refreshSlackStatus = useCallback(
    async (forceRefresh = false) => {
      try {
        const fresh = await brainApi.getSlackStatus(forceRefresh);
        onSlackStatusUpdated(fresh);
      } catch (err) {
        setErrorBanner(
          err instanceof Error ? err.message : 'Failed to refresh Slack status.',
        );
      }
    },
    [onSlackStatusUpdated],
  );

  const refreshSlackStatusRef = useRef(refreshSlackStatus);
  refreshSlackStatusRef.current = refreshSlackStatus;

  const slackCliInstalled = Boolean(slackStatus?.cli.installed);
  const isSlackCliKnownMissing = slackStatus !== null && !slackCliInstalled;

  useEffect(() => {
    if (!isSlackCliKnownMissing) return;
    const probeIfDue = () => {
      const now = Date.now();
      if (now - lastMissingSlackCliProbeAtMs < MISSING_CLI_PROBE_COOLDOWN_MS) {
        return;
      }
      lastMissingSlackCliProbeAtMs = now;
      void refreshSlackStatusRef.current(true);
    };
    probeIfDue();

    const handleVisibility = () => {
      if (document.visibilityState === 'visible') {
        probeIfDue();
      }
    };
    window.addEventListener('focus', probeIfDue);
    document.addEventListener('visibilitychange', handleVisibility);
    return () => {
      window.removeEventListener('focus', probeIfDue);
      document.removeEventListener('visibilitychange', handleVisibility);
    };
  }, [isSlackCliKnownMissing]);

  useEffect(() => {
    if (!slackStatus?.login_job.running) return;
    const timer = window.setInterval(() => {
      void refreshSlackStatus();
    }, 2500);
    return () => window.clearInterval(timer);
  }, [slackStatus?.login_job.running, refreshSlackStatus]);

  const loadChannels = useCallback(async (profile: string) => {
    if (!profile) {
      setChannels([]);
      return;
    }
    setChannelsLoading(true);
    try {
      const res = await brainApi.listChannels(profile);
      const list = Array.isArray(res.channels) ? res.channels : [];
      setChannels(list);
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to load workspace channels.',
      );
    } finally {
      setChannelsLoading(false);
    }
  }, []);

  const lastAutoCatalogLoadKeyRef = useRef<string>('');

  useEffect(() => {
    lastAutoCatalogLoadKeyRef.current = '';
    if (activeSlackWorkspace?.profile) {
      void loadChannels(activeSlackWorkspace.profile);
    } else {
      setChannels([]);
    }
  }, [activeSlackWorkspace?.profile, loadChannels]);

  useEffect(() => {
    const profile = activeSlackWorkspace?.profile;
    const catalogCount = activeSlackWorkspace?.catalog_channels_count ?? 0;
    if (!profile || catalogCount <= 0 || channels.length > 0 || channelsLoading) {
      return;
    }
    const autoKey = `${profile}:${catalogCount}`;
    if (lastAutoCatalogLoadKeyRef.current === autoKey) {
      return;
    }
    lastAutoCatalogLoadKeyRef.current = autoKey;
    void loadChannels(profile);
  }, [
    activeSlackWorkspace?.profile,
    activeSlackWorkspace?.catalog_channels_count,
    channels.length,
    channelsLoading,
    loadChannels,
  ]);

  useEffect(() => {
    setWhoamiByProfile((prev) => {
      let changed = false;
      const next = { ...prev };
      for (const ws of slackWorkspaces) {
        if (
          ws.runtime.state === 'connected' &&
          next[ws.profile] &&
          next[ws.profile].status !== 'ok'
        ) {
          delete next[ws.profile];
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  }, [slackWorkspaces]);

  useEffect(() => {
    setVisibleChannelCount(CHANNEL_PAGE_STEP);
  }, [slackBrowseFilter, channelQuery, activeSlackWorkspace?.profile]);

  const handleManualCheckSlackCli = async () => {
    setCheckingSlackCli(true);
    setErrorBanner(null);
    try {
      await refreshSlackStatus(true);
    } finally {
      setCheckingSlackCli(false);
    }
  };

  const handlePatchSlackWorkspace = async (
    profile: string,
    patch: UpdateWorkspacePatch,
    notice?: string,
  ) => {
    setBusySlackProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.updateWorkspace(profile, patch);
      onSlackStatusUpdated(updated);
      if (patch.enabled === true) {
        setSelectedSlackProfile(profile);
      }
      if (notice) setNoticeBanner(notice);
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to update Slack workspace settings.',
      );
    } finally {
      setBusySlackProfile(null);
    }
  };

  const handleVerifySlackWorkspace = async (profile: string) => {
    setVerifyingSlackProfile(profile);
    setErrorBanner(null);
    try {
      const res = await brainApi.verifyWorkspace(profile);
      setWhoamiByProfile((prev) => ({ ...prev, [profile]: res.whoami }));
      if (res.whoami.status !== 'ok') {
        setErrorBanner(
          `Session check failed for ${res.whoami.workspace_name || profile}: ${
            res.whoami.error || res.whoami.status
          }`,
        );
      } else {
        setNoticeBanner(
          `Verified Slack session for ${res.whoami.workspace_name || profile}${
            res.whoami.user ? ` (@${res.whoami.user})` : ''
          }.`,
        );
      }
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Slack workspace verification failed.',
      );
    } finally {
      setVerifyingSlackProfile(null);
    }
  };

  const handleReconnectSlackWorkspace = async (profile: string) => {
    setBusySlackProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.reconnectWorkspace(profile);
      onSlackStatusUpdated(updated);
      setNoticeBanner('Reconnecting Slack WebSocket…');
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to reconnect Slack WebSocket.',
      );
    } finally {
      setBusySlackProfile(null);
    }
  };

  const handleRemoveSlackWorkspace = async (profile: string, removeCreds: boolean) => {
    setBusySlackProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.deleteWorkspace(profile, removeCreds);
      onSlackStatusUpdated(updated);
      setConfirmRemoveSlackProfile(null);
      setNoticeBanner('Disconnected Slack workspace.');
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to disconnect Slack workspace.',
      );
    } finally {
      setBusySlackProfile(null);
    }
  };

  const handleSyncSlackCatalog = async () => {
    if (!activeSlackWorkspace) return;
    setSyncingCatalog(true);
    setErrorBanner(null);
    try {
      const res = await brainApi.syncChannels(activeSlackWorkspace.profile);
      setChannels(Array.isArray(res.channels) ? res.channels : []);
      setNoticeBanner(
        `Refreshed ${res.counts.channels} channels and ${res.counts.dms} DMs from ${
          activeSlackWorkspace.workspace_name || activeSlackWorkspace.profile
        }.`,
      );
      await refreshSlackStatus();
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to refresh Slack channels.',
      );
    } finally {
      setSyncingCatalog(false);
    }
  };

  const handleToggleSlackChannel = async (
    ch: SlackChannel,
    nextFollowed: boolean | null,
  ) => {
    if (!activeSlackWorkspace) return;
    setBusyChannelIds((prev) => ({ ...prev, [ch.channel_id]: true }));
    setErrorBanner(null);
    try {
      const res = await brainApi.setChannelFollowed(
        activeSlackWorkspace.profile,
        ch.channel_id,
        {
          followed: nextFollowed,
          name: ch.name,
          display_name: ch.display_name,
          kind: ch.kind,
        },
      );
      setChannels((prev) => {
        const idx = prev.findIndex((item) => item.channel_id === ch.channel_id);
        if (idx === -1) return [res.channel, ...prev];
        const copy = [...prev];
        copy[idx] = res.channel;
        return copy;
      });
      await refreshSlackStatus();
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to update channel.');
    } finally {
      setBusyChannelIds((prev) => ({ ...prev, [ch.channel_id]: false }));
    }
  };

  const handleAddManualChannel = async (e: FormEvent) => {
    e.preventDefault();
    if (!activeSlackWorkspace) return;
    const cleanId = manualId.trim().toUpperCase();
    if (!/^[CGD][A-Z0-9]{5,}$/.test(cleanId)) {
      setErrorBanner('Enter a valid Slack Channel or DM ID (starts with C, G, or D).');
      return;
    }
    setAddingManual(true);
    setErrorBanner(null);
    try {
      const isDm = cleanId.startsWith('D');
      const cleanName = manualName.trim().replace(/^#/, '') || cleanId;
      const res = await brainApi.setChannelFollowed(activeSlackWorkspace.profile, cleanId, {
        followed: true,
        name: cleanName,
        display_name:
          isDm && !cleanName.startsWith('DM:') ? `DM: ${cleanName}` : cleanName,
        kind: isDm ? 'dm' : cleanId.startsWith('G') ? 'private_channel' : 'public_channel',
      });
      setChannels((prev) => [
        res.channel,
        ...prev.filter((item) => item.channel_id !== cleanId),
      ]);
      setManualId('');
      setManualName('');
      setNoticeBanner(`Following ${res.channel.display_name || res.channel.name}.`);
      await refreshSlackStatus();
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to add channel by ID.');
    } finally {
      setAddingManual(false);
    }
  };

  const openConnectModal = (reauthWs?: WorkspaceStatusItem) => {
    setActiveProvider('slack');
    if (isSlackCliKnownMissing) {
      return;
    }
    setReauthTargetName(
      reauthWs ? reauthWs.workspace_name || reauthWs.profile : null,
    );
    setConnectMethod('auto');
    setTokenKind('browser');
    setAutoWorkspaceUrl(reauthWs?.workspace_url ?? '');
    setCurlInput('');
    setBrowserWsUrl(reauthWs?.workspace_url ?? '');
    setBrowserWsName(reauthWs?.workspace_name ?? '');
    setBrowserProfile(reauthWs?.profile ?? '');
    setXoxcInput('');
    setXoxdInput('');
    setAppTokenInput('');
    setConnectError(null);
    setConnectOpen(true);
  };

  const handleConnectSubmit = async (e: FormEvent) => {
    e.preventDefault();
    setConnectSaving(true);
    setConnectError(null);
    try {
      if (connectMethod === 'auto') {
        await brainApi.startLoginAuto(autoWorkspaceUrl.trim());
        await refreshSlackStatus();
        setConnectOpen(false);
        setNoticeBanner(
          'Browser sign-in launched. Complete sign-in in the opened browser window — your workspace will appear automatically.',
        );
        return;
      }
      if (connectMethod === 'curl') {
        if (!curlInput.trim()) {
          setConnectError('Paste the Copy as cURL command from Slack Web DevTools.');
          setConnectSaving(false);
          return;
        }
        const next = await brainApi.loginParseCurl(curlInput.trim());
        onSlackStatusUpdated(next);
        setConnectOpen(false);
        setNoticeBanner('Slack browser session imported.');
        return;
      }
      if (tokenKind === 'browser') {
        const next = await brainApi.loginBrowserTokens({
          workspace_url: browserWsUrl.trim(),
          workspace_name: browserWsName.trim() || undefined,
          profile: browserProfile.trim() || undefined,
          xoxc_token: xoxcInput.trim(),
          xoxd_token: xoxdInput.trim(),
        });
        onSlackStatusUpdated(next);
        setConnectOpen(false);
        setNoticeBanner('Slack browser tokens saved and verified.');
      } else {
        const next = await brainApi.loginAppToken({
          token: appTokenInput.trim(),
          workspace_name: browserWsName.trim() || undefined,
          profile: browserProfile.trim() || undefined,
        });
        onSlackStatusUpdated(next);
        setConnectOpen(false);
        setNoticeBanner('Slack token profile added.');
      }
    } catch (err) {
      setConnectError(
        err instanceof Error ? err.message : 'Failed to authenticate Slack workspace.',
      );
    } finally {
      setConnectSaving(false);
    }
  };

  // ---------------------------------------------------------------------------
  // GitHub State & Handlers
  // ---------------------------------------------------------------------------
  const ghCliInstalled = Boolean(githubStatus?.cli.installed);
  const ghCliLoggedIn = Boolean(githubStatus?.cli.logged_in);
  const ghVaultConfigured = Boolean(githubStatus?.vault_configured);
  const anyGitHubAuthAvailable =
    ghCliLoggedIn || ghVaultConfigured || Boolean(githubStatus?.detected_user?.login);

  const [selectedGitHubProfile, setSelectedGitHubProfile] = useState<string>('');
  useEffect(() => {
    if (
      selectedGitHubProfile &&
      githubAccounts.some((a) => a.profile === selectedGitHubProfile)
    ) {
      return;
    }
    if (enabledGitHubAccounts.length > 0) {
      setSelectedGitHubProfile(enabledGitHubAccounts[0].profile);
    } else if (githubAccounts.length > 0) {
      setSelectedGitHubProfile(githubAccounts[0].profile);
    } else if (selectedGitHubProfile) {
      setSelectedGitHubProfile('');
    }
  }, [githubAccounts, enabledGitHubAccounts, selectedGitHubProfile]);

  const activeGitHubAccount: GitHubAccountStatusItem = useMemo(
    () =>
      githubAccounts.find((a) => a.profile === selectedGitHubProfile) ??
      enabledGitHubAccounts[0] ??
      githubAccounts[0] ??
      buildVirtualGitHubAccount(githubStatus),
    [githubAccounts, enabledGitHubAccounts, selectedGitHubProfile, githubStatus],
  );
  const hasPersistedGitHubAccount = githubAccounts.length > 0;

  const [busyGitHubProfile, setBusyGitHubProfile] = useState<string | null>(null);
  const [syncingGitHubProfile, setSyncingGitHubProfile] = useState<string | null>(null);
  const [verifyingGitHubProfile, setVerifyingGitHubProfile] = useState<string | null>(
    null,
  );
  const [refreshingGitHubDiscovery, setRefreshingGitHubDiscovery] = useState(false);
  const [confirmRemoveGitHubProfile, setConfirmRemoveGitHubProfile] = useState<
    string | null
  >(null);
  const [verifiedGitHubByProfile, setVerifiedGitHubByProfile] = useState<
    Record<string, { user: GitHubUserInfo; resolved_auth?: string }>
  >({});

  const refreshGitHubStatus = useCallback(
    async (forceRefresh = false) => {
      setRefreshingGitHubDiscovery(true);
      setErrorBanner(null);
      try {
        const fresh = await brainApi.getGitHubStatus(forceRefresh);
        onGitHubStatusUpdated(fresh);
      } catch (err) {
        setErrorBanner(
          err instanceof Error ? err.message : 'Failed to refresh GitHub status.',
        );
      } finally {
        setRefreshingGitHubDiscovery(false);
      }
    },
    [onGitHubStatusUpdated],
  );

  const handlePatchGitHubAccount = async (
    profile: string,
    patch: UpdateGitHubAccountPatch,
    notice?: string,
  ) => {
    setBusyGitHubProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.updateGitHubAccount(profile, patch);
      onGitHubStatusUpdated(updated);
      if (patch.enabled === true) {
        setSelectedGitHubProfile(profile);
      }
      if (notice) setNoticeBanner(notice);
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to update GitHub settings.',
      );
    } finally {
      setBusyGitHubProfile(null);
    }
  };

  const handleVerifyGitHubAccount = async (profile: string) => {
    setVerifyingGitHubProfile(profile);
    setErrorBanner(null);
    try {
      const res = await brainApi.verifyGitHubAccount(profile);
      setVerifiedGitHubByProfile((prev) => ({ ...prev, [profile]: res }));
      setNoticeBanner(
        `Verified GitHub account @${res.user.login}${
          res.resolved_auth ? ` (${res.resolved_auth})` : ''
        }.`,
      );
      await refreshGitHubStatus(false);
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'GitHub verification failed.',
      );
    } finally {
      setVerifyingGitHubProfile(null);
    }
  };

  const handleSyncGitHubAccount = async (profile: string) => {
    setSyncingGitHubProfile(profile);
    setErrorBanner(null);
    try {
      const res = await brainApi.syncGitHubAccount(profile);
      setNoticeBanner(
        res.threads_synced > 0
          ? `Synced ${res.threads_synced} GitHub thread${
              res.threads_synced === 1 ? '' : 's'
            }.`
          : 'GitHub is up to date.',
      );
      await refreshGitHubStatus(false);
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to sync GitHub threads.',
      );
    } finally {
      setSyncingGitHubProfile(null);
    }
  };

  const handleDeleteGitHubAccount = async (profile: string) => {
    setBusyGitHubProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.deleteGitHubAccount(profile);
      onGitHubStatusUpdated(updated);
      setConfirmRemoveGitHubProfile(null);
      setNoticeBanner('Removed GitHub account.');
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to remove GitHub account.',
      );
    } finally {
      setBusyGitHubProfile(null);
    }
  };

  // Sync All action (top overview bar)
  const handleSyncAll = async () => {
    setSyncingAll(true);
    setErrorBanner(null);
    try {
      let syncedThreads = 0;
      const tasks: Array<Promise<void>> = [];

      if (enabledSlackWorkspaces.length > 0) {
        tasks.push(
          brainApi.syncRecent().then((res) => {
            syncedThreads += res.threads_synced ?? 0;
          }),
        );
      }
      if (enabledGitHubAccounts.length > 0) {
        tasks.push(
          brainApi.syncGitHubRecent().then((res) => {
            syncedThreads += res.threads_synced ?? 0;
          }),
        );
      }

      if (tasks.length > 0) {
        await Promise.all(tasks);
      }

      await Promise.all([
        brainApi.getSlackStatus(true).then(onSlackStatusUpdated),
        brainApi.getGitHubStatus(true).then(onGitHubStatusUpdated),
      ]);

      if (tasks.length > 0) {
        setNoticeBanner(
          syncedThreads > 0
            ? `Synced ${syncedThreads} recent thread${syncedThreads === 1 ? '' : 's'}.`
            : 'All active sources synced — no new updates.',
        );
      } else {
        setNoticeBanner('Refreshed Slack and GitHub connection status.');
      }
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to sync active thread sources.',
      );
    } finally {
      setSyncingAll(false);
    }
  };

  // Derived Slack channel lists
  const { explicitFollowedChannels, mutedDmChannels, pickerChannels } = useMemo(() => {
    const followedList: SlackChannel[] = [];
    const mutedList: SlackChannel[] = [];
    const baseList: SlackChannel[] = [];

    for (const ch of channels) {
      const dm = isDmChannel(ch);
      if (ch.followed === true) {
        followedList.push(ch);
      } else if (dm && ch.followed === false) {
        mutedList.push(ch);
      }

      if (slackBrowseFilter === 'channels' && dm) continue;
      if (slackBrowseFilter === 'dms' && !dm) continue;
      baseList.push(ch);
    }

    const q = channelQuery.trim().toLowerCase();
    const filtered = q
      ? baseList.filter((c) =>
          `${c.display_name} ${c.name} ${c.channel_id} ${c.topic} ${c.purpose}`
            .toLowerCase()
            .includes(q),
        )
      : baseList;

    return {
      explicitFollowedChannels: followedList,
      mutedDmChannels: mutedList,
      pickerChannels: filtered,
    };
  }, [channels, slackBrowseFilter, channelQuery]);

  const displayedPickerChannels = useMemo(
    () => pickerChannels.slice(0, visibleChannelCount),
    [pickerChannels, visibleChannelCount],
  );

  // Derived summary card states
  const primarySlackWs = activeSlackWorkspace;
  const primarySlackAuthExpired = Boolean(
    primarySlackWs &&
      (primarySlackWs.runtime.state === 'auth_expired' ||
        (whoamiByProfile[primarySlackWs.profile] &&
          whoamiByProfile[primarySlackWs.profile].status !== 'ok') ||
        /invalid_auth|session expired|no longer valid/i.test(
          primarySlackWs.runtime.last_error ?? '',
        )),
  );

  const slackCardStatus = useMemo(() => {
    if (slackStatus?.login_job.running) {
      return {
        tone: 'info' as const,
        pulse: true,
        text: 'Signing in via browser…',
      };
    }
    if (enabledSlackWorkspaces.length > 0) {
      const names = enabledSlackWorkspaces
        .map((w) => w.workspace_name || w.profile)
        .join(', ');
      const anyConnected = enabledSlackWorkspaces.some(
        (w) => w.runtime.state === 'connected',
      );
      const anyError = enabledSlackWorkspaces.some(
        (w) => w.runtime.state === 'error' || w.runtime.state === 'auth_expired',
      );
      return {
        tone: anyError ? ('attention' as const) : anyConnected ? ('success' as const) : ('info' as const),
        pulse: !anyConnected && !anyError,
        text: `${enabledSlackWorkspaces.length} workspace${
          enabledSlackWorkspaces.length === 1 ? '' : 's'
        } active · ${names}`,
      };
    }
    if (slackWorkspaces.length > 0) {
      const first = slackWorkspaces[0];
      return {
        tone: 'neutral' as const,
        pulse: false,
        text: `Paused · ${first.workspace_name || first.profile}`,
      };
    }
    return {
      tone: 'neutral' as const,
      pulse: false,
      text: 'Not connected',
    };
  }, [slackStatus?.login_job.running, enabledSlackWorkspaces, slackWorkspaces]);

  const githubDisplayLogin =
    activeGitHubAccount.login ||
    activeGitHubAccount.runtime.login ||
    verifiedGitHubByProfile[activeGitHubAccount.profile]?.user.login ||
    githubStatus?.detected_user?.login ||
    '';

  const githubCardStatus = useMemo(() => {
    if (activeGitHubAccount.enabled) {
      const ghMeta = getGitHubStateMeta(activeGitHubAccount.runtime.state);
      if (
        activeGitHubAccount.runtime.state === 'auth_missing' ||
        activeGitHubAccount.runtime.state === 'error'
      ) {
        return {
          tone: ghMeta.tone,
          pulse: false,
          text: ghMeta.label,
        };
      }
      const prs = activeGitHubAccount.runtime.active_prs_tracked ?? 0;
      return {
        tone: 'success' as const,
        pulse: activeGitHubAccount.runtime.state === 'polling',
        text: `Capturing · ${prs} PR${prs === 1 ? '' : 's'} tracked`,
      };
    }
    if (anyGitHubAuthAvailable) {
      return {
        tone: 'info' as const,
        pulse: false,
        text: 'Ready to enable',
      };
    }
    return {
      tone: 'attention' as const,
      pulse: false,
      text: 'Connect token',
    };
  }, [activeGitHubAccount, anyGitHubAuthAvailable]);

  const activeSourcesTotal =
    (enabledSlackWorkspaces.length > 0 ? 1 : 0) +
    (enabledGitHubAccounts.length > 0 ? 1 : 0);

  return (
    <div className="space-y-5">
      {/* Top Overview Header */}
      <div className="flex flex-wrap items-center justify-between gap-3">
        <div className="min-w-0 space-y-0.5">
          {!inModal && (
            <div className="flex flex-wrap items-center gap-2">
              <h2 className="text-[15px] font-semibold tracking-tight text-ink">
                Thread Sources
              </h2>
              {activeSourcesTotal > 0 && (
                <Badge size="sm" tone="success" dot>
                  {activeSourcesTotal === 2 ? 'Slack & GitHub active' : '1 source active'}
                </Badge>
              )}
            </div>
          )}
          <p className="text-[12.5px] text-ink-secondary">
            Connect Slack and GitHub in one click and choose what creates threads in your Inbox.
          </p>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          <Button
            variant="secondary"
            size="sm"
            loading={syncingAll}
            icon={<RefreshCw className="h-3.5 w-3.5" />}
            onClick={() => void handleSyncAll()}
          >
            Sync All
          </Button>
          {!inModal && onOpenBrainInbox && (
            <Button
              variant="secondary"
              size="sm"
              icon={<ArrowUpRight className="h-3.5 w-3.5" />}
              onClick={onOpenBrainInbox}
            >
              Open Inbox
            </Button>
          )}
        </div>
      </div>

      {/* Feedback Banners */}
      {errorBanner && (
        <div className="flex items-center justify-between gap-2 rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
          <span>{errorBanner}</span>
          <button
            type="button"
            onClick={() => setErrorBanner(null)}
            className="shrink-0 text-[11.5px] underline cursor-pointer"
          >
            Dismiss
          </button>
        </div>
      )}

      {noticeBanner && (
        <div className="flex items-center justify-between gap-2 rounded-lg border border-status-success/30 bg-status-success-soft px-3.5 py-2 text-[12.5px] text-status-success">
          <span>{noticeBanner}</span>
          <button
            type="button"
            onClick={() => setNoticeBanner(null)}
            className="shrink-0 text-[11.5px] underline cursor-pointer"
          >
            Dismiss
          </button>
        </div>
      )}

      {/* Side-by-Side Source Summary & Selector Cards */}
      <div className="grid grid-cols-1 gap-3 md:grid-cols-2">
        {/* Slack Summary Card */}
        <div
          role="button"
          tabIndex={0}
          onClick={() => setActiveProvider('slack')}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') {
              e.preventDefault();
              setActiveProvider('slack');
            }
          }}
          className={`group relative flex flex-col justify-between gap-3 rounded-xl border p-4 text-left transition-all cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
            activeProvider === 'slack'
              ? 'border-line-strong bg-surface ring-1 ring-accent/35'
              : 'border-line bg-surface/65 hover:border-line-strong hover:bg-surface'
          }`}
        >
          <div className="flex items-start justify-between gap-3">
            <div className="flex min-w-0 items-center gap-2.5">
              <span
                className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border transition-colors ${
                  activeProvider === 'slack'
                    ? 'border-accent/35 bg-accent-soft text-accent'
                    : 'border-line bg-rail text-ink-secondary'
                }`}
              >
                <Hash className="h-4 w-4" />
              </span>
              <div className="min-w-0">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="text-[13.5px] font-semibold text-ink">Slack</span>
                  {activeProvider === 'slack' && (
                    <Badge size="sm" tone="neutral">
                      Selected
                    </Badge>
                  )}
                </div>
                <div className="mt-0.5 flex items-center gap-1.5 text-[12px] text-ink-secondary">
                  <StatusDot
                    tone={slackCardStatus.tone}
                    pulse={slackCardStatus.pulse}
                    size="sm"
                  />
                  <span className="truncate">{slackCardStatus.text}</span>
                </div>
              </div>
            </div>

            <div
              onClick={(e) => e.stopPropagation()}
              onKeyDown={(e) => e.stopPropagation()}
              className="shrink-0"
            >
              {primarySlackWs ? (
                <CaptureToggleSwitch
                  checked={primarySlackWs.enabled}
                  busy={busySlackProfile === primarySlackWs.profile}
                  ariaLabel={`Toggle Slack capture for ${
                    primarySlackWs.workspace_name || primarySlackWs.profile
                  }`}
                  onToggle={() => {
                    setActiveProvider('slack');
                    void handlePatchSlackWorkspace(
                      primarySlackWs.profile,
                      { enabled: !primarySlackWs.enabled },
                      !primarySlackWs.enabled
                        ? `Capturing threads from ${
                            primarySlackWs.workspace_name || primarySlackWs.profile
                          }.`
                        : `Paused Slack capture for ${
                            primarySlackWs.workspace_name || primarySlackWs.profile
                          }.`,
                    );
                  }}
                />
              ) : (
                <Button
                  variant="primary"
                  size="xs"
                  icon={<Plus className="h-3.5 w-3.5" />}
                  onClick={() => openConnectModal()}
                >
                  Connect Slack
                </Button>
              )}
            </div>
          </div>
        </div>

        {/* GitHub Summary Card */}
        <div
          role="button"
          tabIndex={0}
          onClick={() => setActiveProvider('github')}
          onKeyDown={(e) => {
            if (e.key === 'Enter' || e.key === ' ') {
              e.preventDefault();
              setActiveProvider('github');
            }
          }}
          className={`group relative flex flex-col justify-between gap-3 rounded-xl border p-4 text-left transition-all cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 ${
            activeProvider === 'github'
              ? 'border-line-strong bg-surface ring-1 ring-accent/35'
              : 'border-line bg-surface/65 hover:border-line-strong hover:bg-surface'
          }`}
        >
          <div className="flex items-start justify-between gap-3">
            <div className="flex min-w-0 items-center gap-2.5">
              <span
                className={`flex h-9 w-9 shrink-0 items-center justify-center rounded-lg border transition-colors ${
                  activeProvider === 'github'
                    ? 'border-accent/35 bg-accent-soft text-accent'
                    : 'border-line bg-rail text-ink-secondary'
                }`}
              >
                <Github className="h-4 w-4" />
              </span>
              <div className="min-w-0">
                <div className="flex flex-wrap items-center gap-1.5">
                  <span className="text-[13.5px] font-semibold text-ink">GitHub</span>
                  {githubDisplayLogin && (
                    <span className="truncate font-mono text-[11.5px] text-ink-secondary">
                      @{githubDisplayLogin}
                    </span>
                  )}
                  {activeProvider === 'github' && (
                    <Badge size="sm" tone="neutral">
                      Selected
                    </Badge>
                  )}
                </div>
                <div className="mt-0.5 flex items-center gap-1.5 text-[12px] text-ink-secondary">
                  <StatusDot
                    tone={githubCardStatus.tone}
                    pulse={githubCardStatus.pulse}
                    size="sm"
                  />
                  <span className="truncate">{githubCardStatus.text}</span>
                </div>
              </div>
            </div>

            <div
              onClick={(e) => e.stopPropagation()}
              onKeyDown={(e) => e.stopPropagation()}
              className="shrink-0"
            >
              {activeGitHubAccount.enabled || anyGitHubAuthAvailable ? (
                <CaptureToggleSwitch
                  checked={activeGitHubAccount.enabled}
                  busy={busyGitHubProfile === activeGitHubAccount.profile}
                  ariaLabel={`Toggle GitHub capture${
                    githubDisplayLogin ? ` for @${githubDisplayLogin}` : ''
                  }`}
                  onToggle={() => {
                    setActiveProvider('github');
                    void handlePatchGitHubAccount(
                      activeGitHubAccount.profile,
                      {
                        enabled: !activeGitHubAccount.enabled,
                        auth_source: activeGitHubAccount.auth_source || 'auto',
                      },
                      !activeGitHubAccount.enabled
                        ? `Capturing GitHub activity${
                            githubDisplayLogin ? ` for @${githubDisplayLogin}` : ''
                          }.`
                        : 'Paused GitHub capture.',
                    );
                  }}
                />
              ) : (
                <Button
                  variant="primary"
                  size="xs"
                  icon={<KeyRound className="h-3.5 w-3.5" />}
                  onClick={() => {
                    setActiveProvider('github');
                    onOpenCredentialsSettings?.();
                  }}
                >
                  Set up GitHub Token
                </Button>
              )}
            </div>
          </div>

          {!anyGitHubAuthAvailable && !activeGitHubAccount.enabled && (
            <div className="flex items-center justify-between gap-2 rounded-lg border border-line-subtle bg-rail/60 px-2.5 py-1.5 text-[11.5px] text-ink-secondary">
              <span>
                Or authenticate in terminal:{' '}
                <code className="font-mono text-ink">gh auth login</code>
              </span>
              <span
                onClick={(e) => e.stopPropagation()}
                onKeyDown={(e) => e.stopPropagation()}
              >
                <CopyButton value="gh auth login" />
              </span>
            </div>
          )}
        </div>
      </div>

      {/* =====================================================================
          SLACK CONFIGURATION PANEL
         ===================================================================== */}
      {activeProvider === 'slack' && (
        <div className="space-y-4">
          {/* CLI install guide ONLY when slackcli is missing */}
          {isSlackCliKnownMissing && (
            <div className="rounded-xl border border-status-attention/35 bg-status-attention-soft p-4 space-y-2.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div className="flex items-center gap-2 text-[13px] font-semibold text-status-attention">
                  <AlertTriangle className="h-4 w-4 shrink-0" />
                  <span>Install slackcli to connect Slack</span>
                </div>
                <Button
                  variant="secondary"
                  size="xs"
                  loading={checkingSlackCli}
                  icon={<RefreshCw className="h-3.5 w-3.5" />}
                  onClick={() => void handleManualCheckSlackCli()}
                >
                  Check Again
                </Button>
              </div>
              <p className="text-[12px] text-ink-secondary">
                Open Litchi uses <code className="font-mono text-ink">slackcli</code> to stream
                Slack threads in real time without installing a custom Slack app.
              </p>
              <div className="flex items-center justify-between gap-2 rounded-lg border border-line bg-canvas px-3 py-2 font-mono text-[12px] text-ink">
                <span className="truncate">brew install shaharia-lab/tap/slackcli</span>
                <CopyButton value="brew install shaharia-lab/tap/slackcli" />
              </div>
            </div>
          )}

          {/* Active browser sign-in banner */}
          {slackStatus?.login_job.running && (
            <div className="flex items-center gap-2.5 rounded-xl border border-status-info/35 bg-status-info-soft px-4 py-3 text-[12.5px] text-status-info">
              <Loader2 className="h-4 w-4 shrink-0 animate-spin" />
              <span>
                Waiting for browser sign-in… Complete sign-in in the opened browser window and your
                workspace will appear automatically.
              </span>
            </div>
          )}

          {slackStatus?.login_job.error && !slackStatus.login_job.running && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
              Browser sign-in error: {slackStatus.login_job.error}
            </div>
          )}

          {/* Empty state when no workspace is connected yet */}
          {slackWorkspaces.length === 0 ? (
            <div className="rounded-xl border border-line bg-surface p-6 text-center space-y-3">
              <div className="mx-auto flex h-10 w-10 items-center justify-center rounded-xl border border-line bg-rail text-ink-secondary">
                <Radio className="h-4 w-4" />
              </div>
              <div className="space-y-1">
                <h3 className="text-[13.5px] font-semibold text-ink">
                  Connect your Slack workspace
                </h3>
                <p className="mx-auto max-w-md text-[12px] text-ink-secondary">
                  Sign in once with your browser session to stream DMs, @mentions, and followed
                  channels straight into your Inbox.
                </p>
              </div>
              {slackCliInstalled && (
                <div className="pt-1">
                  <Button
                    variant="primary"
                    size="sm"
                    icon={<Plus className="h-3.5 w-3.5" />}
                    onClick={() => openConnectModal()}
                  >
                    Connect Slack
                  </Button>
                </div>
              )}
            </div>
          ) : (
            activeSlackWorkspace && (
              <>
                {/* Multi-workspace switcher pills (shown only when >1 workspace exists) */}
                {slackWorkspaces.length > 1 && (
                  <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-line bg-surface px-3.5 py-2.5">
                    <div className="flex flex-wrap items-center gap-1.5">
                      <span className="mr-1 text-[11.5px] font-medium text-ink-muted">
                        Workspace:
                      </span>
                      {slackWorkspaces.map((ws) => {
                        const isSelected = ws.profile === activeSlackWorkspace.profile;
                        const wsMeta = getWSStateMeta(ws.runtime.state);
                        return (
                          <button
                            key={ws.profile}
                            type="button"
                            onClick={() => setSelectedSlackProfile(ws.profile)}
                            className={`inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-[12px] font-medium transition-colors cursor-pointer ${
                              isSelected
                                ? 'border-line-strong bg-elevated text-ink'
                                : 'border-line-subtle bg-canvas/50 text-ink-secondary hover:text-ink'
                            }`}
                          >
                            <StatusDot
                              tone={ws.enabled ? wsMeta.tone : 'neutral'}
                              size="sm"
                            />
                            <span>{ws.workspace_name || ws.profile}</span>
                          </button>
                        );
                      })}
                    </div>

                    <div className="flex items-center gap-2">
                      <CaptureToggleSwitch
                        checked={activeSlackWorkspace.enabled}
                        busy={busySlackProfile === activeSlackWorkspace.profile}
                        ariaLabel={`Toggle capture for ${
                          activeSlackWorkspace.workspace_name || activeSlackWorkspace.profile
                        }`}
                        onToggle={() =>
                          void handlePatchSlackWorkspace(activeSlackWorkspace.profile, {
                            enabled: !activeSlackWorkspace.enabled,
                          })
                        }
                      />
                      <Button
                        variant="ghost"
                        size="xs"
                        disabled={!slackCliInstalled}
                        icon={<Plus className="h-3.5 w-3.5" />}
                        onClick={() => openConnectModal()}
                      >
                        Add workspace
                      </Button>
                    </div>
                  </div>
                )}

                {/* Actionable session warning if expired or missing browser WS tokens */}
                {(primarySlackAuthExpired ||
                  (activeSlackWorkspace.enabled && !activeSlackWorkspace.ws_capable)) && (
                  <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-status-attention/35 bg-status-attention-soft px-4 py-3">
                    <div className="flex items-center gap-2.5 text-[12.5px] text-ink">
                      <AlertTriangle className="h-4 w-4 shrink-0 text-status-attention" />
                      <span>
                        {primarySlackAuthExpired
                          ? `Slack session expired for ${
                              activeSlackWorkspace.workspace_name || activeSlackWorkspace.profile
                            }. Re-authenticate to resume live thread capture.`
                          : `Realtime streaming requires a browser session for ${
                              activeSlackWorkspace.workspace_name || activeSlackWorkspace.profile
                            }.`}
                      </span>
                    </div>
                    <Button
                      variant="primary"
                      size="xs"
                      disabled={!slackCliInstalled || slackStatus?.login_job.running}
                      icon={<KeyRound className="h-3.5 w-3.5" />}
                      onClick={() => openConnectModal(activeSlackWorkspace)}
                    >
                      Re-authenticate
                    </Button>
                  </div>
                )}

                {/* Slack Section 1: What creates threads? (3 Presets) */}
                <section className="rounded-xl border border-line bg-surface p-4 space-y-3">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div>
                      <div className="flex items-center gap-2">
                        <h3 className="text-[13.5px] font-semibold text-ink">
                          What creates threads?
                        </h3>
                        {detectSlackPreset(activeSlackWorkspace) === 'custom' && (
                          <Badge size="sm" tone="neutral">
                            Custom
                          </Badge>
                        )}
                      </div>
                      <p className="text-[12px] text-ink-secondary">
                        Choose which Slack conversations automatically appear in your Inbox.
                      </p>
                    </div>

                    {!activeSlackWorkspace.enabled && (
                      <Badge size="sm" tone="neutral">
                        Paused
                      </Badge>
                    )}
                  </div>

                  <div className="grid grid-cols-1 gap-2.5 md:grid-cols-3">
                    {SLACK_PRESETS.map((preset) => {
                      const activePreset = detectSlackPreset(activeSlackWorkspace);
                      const selected = activePreset === preset.id;
                      return (
                        <PresetRadioCard
                          key={preset.id}
                          title={preset.title}
                          description={preset.description}
                          recommended={preset.recommended}
                          selected={selected}
                          disabled={busySlackProfile === activeSlackWorkspace.profile}
                          onSelect={() =>
                            void handlePatchSlackWorkspace(
                              activeSlackWorkspace.profile,
                              preset.patch,
                            )
                          }
                        />
                      );
                    })}
                  </div>
                </section>

                {/* Slack Section 2: Followed Channels & People */}
                <section className="rounded-xl border border-line bg-surface p-4 space-y-3.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div>
                      <div className="flex items-center gap-2">
                        <h3 className="text-[13.5px] font-semibold text-ink">
                          Followed Channels & People
                        </h3>
                        {explicitFollowedChannels.length > 0 && (
                          <Badge size="sm" tone="neutral">
                            {explicitFollowedChannels.length}
                          </Badge>
                        )}
                      </div>
                      <p className="text-[12px] text-ink-secondary">
                        Every new thread in followed channels or DMs enters your Inbox.
                      </p>
                    </div>

                    <Button
                      variant="ghost"
                      size="xs"
                      loading={syncingCatalog}
                      icon={<RefreshCw className="h-3.5 w-3.5" />}
                      onClick={() => void handleSyncSlackCatalog()}
                    >
                      Refresh list
                    </Button>
                  </div>

                  {/* Currently Followed Chips */}
                  {explicitFollowedChannels.length > 0 ? (
                    <div className="flex flex-wrap gap-1.5">
                      {explicitFollowedChannels.map((ch) => {
                        const busy = Boolean(busyChannelIds[ch.channel_id]);
                        return (
                          <span
                            key={ch.channel_id}
                            className="inline-flex items-center gap-1.5 rounded-lg border border-line bg-elevated/60 pl-2.5 pr-1.5 py-1 text-[12px] font-medium text-ink"
                          >
                            <SlackChannelIcon channel={ch} className="h-3 w-3 text-ink-secondary" />
                            <span className="max-w-[200px] truncate">
                              {ch.display_name || ch.name}
                            </span>
                            <button
                              type="button"
                              disabled={busy}
                              title={`Unfollow ${ch.display_name || ch.name}`}
                              aria-label={`Unfollow ${ch.display_name || ch.name}`}
                              onClick={() => void handleToggleSlackChannel(ch, null)}
                              className="inline-flex h-4 w-4 items-center justify-center rounded text-ink-muted transition-colors hover:bg-surface hover:text-ink cursor-pointer disabled:opacity-50"
                            >
                              {busy ? (
                                <Loader2 className="h-3 w-3 animate-spin" />
                              ) : (
                                <X className="h-3 w-3" />
                              )}
                            </button>
                          </span>
                        );
                      })}
                    </div>
                  ) : (
                    <p className="rounded-lg border border-dashed border-line px-3 py-2 text-[12px] text-ink-muted">
                      No channels explicitly followed yet. Search below to follow channels or
                      people.
                    </p>
                  )}

                  {/* Muted DM overrides (if any exist) */}
                  {mutedDmChannels.length > 0 && (
                    <div className="flex flex-wrap items-center gap-1.5 pt-0.5">
                      <span className="text-[11.5px] font-medium text-ink-muted">
                        Muted DMs:
                      </span>
                      {mutedDmChannels.map((ch) => {
                        const busy = Boolean(busyChannelIds[ch.channel_id]);
                        return (
                          <span
                            key={ch.channel_id}
                            className="inline-flex items-center gap-1.5 rounded-lg border border-line-subtle bg-rail px-2 py-0.5 text-[11.5px] text-ink-secondary"
                          >
                            <span className="max-w-[180px] truncate">
                              {ch.display_name || ch.name}
                            </span>
                            <button
                              type="button"
                              disabled={busy}
                              title={`Unmute ${ch.display_name || ch.name}`}
                              aria-label={`Unmute ${ch.display_name || ch.name}`}
                              onClick={() => void handleToggleSlackChannel(ch, null)}
                              className="inline-flex h-4 w-4 items-center justify-center rounded text-ink-muted hover:text-ink cursor-pointer"
                            >
                              {busy ? (
                                <Loader2 className="h-2.5 w-2.5 animate-spin" />
                              ) : (
                                <X className="h-3 w-3" />
                              )}
                            </button>
                          </span>
                        );
                      })}
                    </div>
                  )}

                  {/* Unified Search + Filter Pills */}
                  <div className="space-y-2.5 pt-1">
                    <div className="flex flex-wrap items-center gap-2">
                      <div className="relative min-w-[220px] flex-1">
                        <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-ink-muted" />
                        <Input
                          value={channelQuery}
                          onFocus={() => setBrowseChannelsOpen(true)}
                          onChange={(e) => {
                            setChannelQuery(e.target.value);
                            if (e.target.value.trim()) {
                              setBrowseChannelsOpen(true);
                            }
                          }}
                          placeholder="Search channels or people to follow..."
                          className="pl-8 pr-8"
                        />
                        {channelQuery && (
                          <button
                            type="button"
                            aria-label="Clear channel search"
                            onClick={() => setChannelQuery('')}
                            className="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-ink-muted hover:text-ink cursor-pointer"
                          >
                            <X className="h-3.5 w-3.5" />
                          </button>
                        )}
                      </div>

                      <div className="flex items-center gap-1 rounded-lg border border-line bg-rail p-0.5">
                        {(
                          [
                            { id: 'all', label: 'All' },
                            { id: 'channels', label: 'Channels' },
                            { id: 'dms', label: 'DMs' },
                          ] as const
                        ).map((tab) => {
                          const active = browseChannelsOpen && slackBrowseFilter === tab.id;
                          return (
                            <button
                              key={tab.id}
                              type="button"
                              onClick={() => {
                                setSlackBrowseFilter(tab.id);
                                setBrowseChannelsOpen(true);
                              }}
                              className={`rounded-md px-2.5 py-1 text-[11.5px] font-medium transition-colors cursor-pointer ${
                                active
                                  ? 'bg-surface text-ink shadow-xs'
                                  : 'text-ink-secondary hover:text-ink'
                              }`}
                            >
                              {tab.label}
                            </button>
                          );
                        })}
                      </div>

                      {browseChannelsOpen && !channelQuery && (
                        <Button
                          variant="ghost"
                          size="xs"
                          onClick={() => setBrowseChannelsOpen(false)}
                        >
                          Hide list
                        </Button>
                      )}
                    </div>

                    {/* Channel Picker Results */}
                    {(browseChannelsOpen ||
                      Boolean(channelQuery.trim()) ||
                      explicitFollowedChannels.length === 0) && (
                      <div className="overflow-hidden rounded-lg border border-line-subtle bg-canvas/45">
                        {channelsLoading ? (
                          <div className="flex items-center justify-center gap-2 py-8 text-[12px] text-ink-muted">
                            <Loader2 className="h-4 w-4 animate-spin" />
                            <span>Loading channels…</span>
                          </div>
                        ) : channels.length === 0 ? (
                          <div className="flex flex-wrap items-center justify-between gap-3 px-3.5 py-3 text-[12px] text-ink-secondary">
                            <span>
                              Sync channels and DMs from{' '}
                              <strong className="font-medium text-ink">
                                {activeSlackWorkspace.workspace_name ||
                                  activeSlackWorkspace.profile}
                              </strong>{' '}
                              to pick conversations.
                            </span>
                            <Button
                              variant="secondary"
                              size="xs"
                              loading={syncingCatalog}
                              icon={<RefreshCw className="h-3.5 w-3.5" />}
                              onClick={() => void handleSyncSlackCatalog()}
                            >
                              Load channels
                            </Button>
                          </div>
                        ) : displayedPickerChannels.length === 0 ? (
                          <div className="px-4 py-6 text-center text-[12px] text-ink-muted">
                            No channels or people matching &ldquo;{channelQuery.trim()}&rdquo;.
                          </div>
                        ) : (
                          <div className="max-h-72 divide-y divide-line-subtle overflow-y-auto">
                            {displayedPickerChannels.map((ch) => {
                              const dm = isDmChannel(ch);
                              const rowBusy = Boolean(busyChannelIds[ch.channel_id]);
                              const activityAgo = formatUnixActivityAgo(
                                ch.last_activity_at,
                                nowMs,
                              );
                              const inheritedActiveDm =
                                dm &&
                                ch.followed === null &&
                                activeSlackWorkspace.capture_all_dms &&
                                !(ch.is_bot && activeSlackWorkspace.ignore_bot_dms);

                              return (
                                <div
                                  key={ch.channel_id}
                                  className="flex items-center justify-between gap-3 px-3.5 py-2 transition-colors hover:bg-elevated/35"
                                >
                                  <div className="flex min-w-0 items-center gap-2.5">
                                    <span className="flex h-6 w-6 shrink-0 items-center justify-center rounded-md border border-line-subtle bg-rail text-ink-secondary">
                                      <SlackChannelIcon channel={ch} className="h-3.5 w-3.5" />
                                    </span>
                                    <div className="min-w-0">
                                      <div className="flex flex-wrap items-center gap-1.5">
                                        <span className="truncate text-[12.5px] font-medium text-ink">
                                          {ch.display_name || ch.name}
                                        </span>
                                        {ch.is_bot && (
                                          <Badge size="sm" tone="neutral">
                                            Bot
                                          </Badge>
                                        )}
                                        {ch.followed === false && (
                                          <Badge size="sm" tone="paused">
                                            Muted
                                          </Badge>
                                        )}
                                        {activityAgo && (
                                          <span className="text-[11px] text-ink-muted">
                                            · {activityAgo}
                                          </span>
                                        )}
                                      </div>
                                      {(ch.topic || ch.purpose) && (
                                        <p className="truncate text-[11px] text-ink-muted">
                                          {ch.topic || ch.purpose}
                                        </p>
                                      )}
                                    </div>
                                  </div>

                                  <div className="flex shrink-0 items-center gap-1.5">
                                    {dm ? (
                                      ch.followed === false ? (
                                        <Button
                                          variant="secondary"
                                          size="xs"
                                          loading={rowBusy}
                                          onClick={() =>
                                            void handleToggleSlackChannel(ch, null)
                                          }
                                        >
                                          Unmute
                                        </Button>
                                      ) : ch.followed === true ? (
                                        <>
                                          {activeSlackWorkspace.capture_all_dms && (
                                            <Button
                                              variant="ghost"
                                              size="xs"
                                              disabled={rowBusy}
                                              onClick={() =>
                                                void handleToggleSlackChannel(ch, false)
                                              }
                                            >
                                              Mute
                                            </Button>
                                          )}
                                          <Button
                                            variant="primary"
                                            size="xs"
                                            loading={rowBusy}
                                            icon={<CheckCircle2 className="h-3.5 w-3.5" />}
                                            onClick={() =>
                                              void handleToggleSlackChannel(ch, null)
                                            }
                                          >
                                            Following
                                          </Button>
                                        </>
                                      ) : (
                                        <>
                                          {inheritedActiveDm && (
                                            <Button
                                              variant="ghost"
                                              size="xs"
                                              disabled={rowBusy}
                                              onClick={() =>
                                                void handleToggleSlackChannel(ch, false)
                                              }
                                            >
                                              Mute
                                            </Button>
                                          )}
                                          <Button
                                            variant="secondary"
                                            size="xs"
                                            loading={rowBusy}
                                            onClick={() =>
                                              void handleToggleSlackChannel(ch, true)
                                            }
                                          >
                                            Follow
                                          </Button>
                                        </>
                                      )
                                    ) : ch.followed === true ? (
                                      <Button
                                        variant="primary"
                                        size="xs"
                                        loading={rowBusy}
                                        icon={<CheckCircle2 className="h-3.5 w-3.5" />}
                                        onClick={() =>
                                          void handleToggleSlackChannel(ch, null)
                                        }
                                      >
                                        Following
                                      </Button>
                                    ) : (
                                      <Button
                                        variant="secondary"
                                        size="xs"
                                        loading={rowBusy}
                                        onClick={() =>
                                          void handleToggleSlackChannel(ch, true)
                                        }
                                      >
                                        Follow
                                      </Button>
                                    )}
                                  </div>
                                </div>
                              );
                            })}

                            {pickerChannels.length > displayedPickerChannels.length && (
                              <div className="px-3.5 py-2 text-center">
                                <Button
                                  variant="ghost"
                                  size="xs"
                                  onClick={() =>
                                    setVisibleChannelCount(
                                      (prev) => prev + CHANNEL_PAGE_STEP,
                                    )
                                  }
                                >
                                  Show more (
                                  {pickerChannels.length - displayedPickerChannels.length}{' '}
                                  more)
                                </Button>
                              </div>
                            )}
                          </div>
                        )}
                      </div>
                    )}
                  </div>
                </section>

                {/* Slack Section 3: Collapsible Advanced Settings */}
                <SlackAdvancedSection
                  workspace={activeSlackWorkspace}
                  nowMs={nowMs}
                  cliInstalled={slackCliInstalled}
                  loginJobRunning={Boolean(slackStatus?.login_job.running)}
                  isBusy={busySlackProfile === activeSlackWorkspace.profile}
                  isVerifying={verifyingSlackProfile === activeSlackWorkspace.profile}
                  whoami={whoamiByProfile[activeSlackWorkspace.profile]}
                  isConfirmingRemove={
                    confirmRemoveSlackProfile === activeSlackWorkspace.profile
                  }
                  manualId={manualId}
                  manualName={manualName}
                  addingManual={addingManual}
                  onManualIdChange={setManualId}
                  onManualNameChange={setManualName}
                  onAddManualChannel={(e) => void handleAddManualChannel(e)}
                  onPatch={(patch) =>
                    void handlePatchSlackWorkspace(activeSlackWorkspace.profile, patch)
                  }
                  onVerify={() =>
                    void handleVerifySlackWorkspace(activeSlackWorkspace.profile)
                  }
                  onReconnect={() =>
                    void handleReconnectSlackWorkspace(activeSlackWorkspace.profile)
                  }
                  onReauthenticate={() => openConnectModal(activeSlackWorkspace)}
                  onConnectAnother={() => openConnectModal()}
                  onAskRemove={() =>
                    setConfirmRemoveSlackProfile(activeSlackWorkspace.profile)
                  }
                  onCancelRemove={() => setConfirmRemoveSlackProfile(null)}
                  onConfirmRemove={() =>
                    void handleRemoveSlackWorkspace(
                      activeSlackWorkspace.profile,
                      activeSlackWorkspace.stored_in_cli,
                    )
                  }
                />
              </>
            )
          )}
        </div>
      )}

      {/* =====================================================================
          GITHUB CONFIGURATION PANEL
         ===================================================================== */}
      {activeProvider === 'github' && (
        <GitHubConfigurationPanel
          account={activeGitHubAccount}
          accounts={githubAccounts}
          hasPersistedAccount={hasPersistedGitHubAccount}
          anyAuthAvailable={anyGitHubAuthAvailable}
          cliInstalled={ghCliInstalled}
          cliLoggedIn={ghCliLoggedIn}
          vaultConfigured={ghVaultConfigured}
          projectRepos={projectRepos}
          nowMs={nowMs}
          isBusy={busyGitHubProfile === activeGitHubAccount.profile}
          isSyncing={syncingGitHubProfile === activeGitHubAccount.profile}
          isVerifying={verifyingGitHubProfile === activeGitHubAccount.profile}
          isRefreshingDiscovery={refreshingGitHubDiscovery}
          isConfirmingRemove={
            confirmRemoveGitHubProfile === activeGitHubAccount.profile
          }
          verifiedInfo={verifiedGitHubByProfile[activeGitHubAccount.profile]}
          onSelectProfile={setSelectedGitHubProfile}
          onRefreshDiscovery={() => void refreshGitHubStatus(true)}
          onPatch={(patch, notice) =>
            void handlePatchGitHubAccount(activeGitHubAccount.profile, patch, notice)
          }
          onSync={() => void handleSyncGitHubAccount(activeGitHubAccount.profile)}
          onVerify={() => void handleVerifyGitHubAccount(activeGitHubAccount.profile)}
          onAskRemove={() =>
            setConfirmRemoveGitHubProfile(activeGitHubAccount.profile)
          }
          onCancelRemove={() => setConfirmRemoveGitHubProfile(null)}
          onConfirmRemove={() =>
            void handleDeleteGitHubAccount(activeGitHubAccount.profile)
          }
          onOpenCredentialsSettings={onOpenCredentialsSettings}
        />
      )}

      {/* Connect / Re-authenticate Slack Workspace Modal */}
      <Dialog
        open={connectOpen}
        onClose={() => !connectSaving && setConnectOpen(false)}
        size="md"
        title={
          reauthTargetName ? `Re-authenticate ${reauthTargetName}` : 'Connect Slack Workspace'
        }
        description={
          reauthTargetName
            ? `Refresh ${reauthTargetName}'s browser session. Brain will reconnect live streaming automatically.`
            : 'Sign into Slack once to stream live incoming threads into your Inbox.'
        }
        footer={
          <>
            <Button
              variant="secondary"
              size="sm"
              disabled={connectSaving}
              onClick={() => setConnectOpen(false)}
            >
              Cancel
            </Button>
            <Button
              type="submit"
              form="connect-slack-source-form"
              variant="primary"
              size="sm"
              loading={connectSaving}
            >
              {connectMethod === 'auto'
                ? 'Launch Browser Sign-In'
                : reauthTargetName
                  ? 'Save Session'
                  : 'Connect Workspace'}
            </Button>
          </>
        }
      >
        <form
          id="connect-slack-source-form"
          onSubmit={(e) => void handleConnectSubmit(e)}
          className="space-y-4"
        >
          <Tabs<ConnectMethod>
            variant="pills"
            size="sm"
            ariaLabel="Authentication method"
            value={connectMethod}
            onChange={(next) => {
              setConnectMethod(next);
              setConnectError(null);
            }}
            items={[
              { id: 'auto', label: 'Browser Sign-In (Recommended)' },
              { id: 'curl', label: 'Paste DevTools cURL' },
              { id: 'tokens', label: 'Manual Tokens' },
            ]}
          />

          {connectError && (
            <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[12.5px] text-status-danger">
              {connectError}
            </div>
          )}

          {connectMethod === 'auto' && (
            <div className="space-y-3">
              <p className="text-[12.5px] text-ink-secondary">
                Opens a dedicated browser window via{' '}
                <code className="font-mono text-ink">slackcli auth login-auto</code> where you sign
                into Slack. Signed-in workspaces appear automatically.
              </p>
              <Field
                label="Workspace URL (optional)"
                htmlFor="slack-source-auto-url"
                hint="Leave blank to choose any workspace, or enter https://yourteam.slack.com."
              >
                <Input
                  id="slack-source-auto-url"
                  type="url"
                  mono
                  value={autoWorkspaceUrl}
                  onChange={(e) => setAutoWorkspaceUrl(e.target.value)}
                  placeholder="https://myteam.slack.com"
                />
              </Field>
            </div>
          )}

          {connectMethod === 'curl' && (
            <div className="space-y-3">
              <p className="text-[12.5px] text-ink-secondary">
                Open{' '}
                <a
                  href="https://app.slack.com"
                  target="_blank"
                  rel="noreferrer"
                  className="inline-flex items-center gap-0.5 font-medium text-ink underline"
                >
                  app.slack.com <ExternalLink className="h-3 w-3" />
                </a>{' '}
                in your browser, open DevTools → Network, right-click any{' '}
                <code className="font-mono">/api/</code> request → <strong>Copy as cURL</strong>,
                and paste it below.
              </p>
              <Field label="DevTools cURL command" htmlFor="slack-source-curl" required>
                <Textarea
                  id="slack-source-curl"
                  rows={5}
                  mono
                  required
                  value={curlInput}
                  onChange={(e) => setCurlInput(e.target.value)}
                  placeholder="curl 'https://myteam.slack.com/api/client.counts' -H 'cookie: d=xoxd-...' --data-raw 'token=xoxc-...'"
                />
              </Field>
            </div>
          )}

          {connectMethod === 'tokens' && (
            <div className="space-y-3">
              <Field label="Credential type" htmlFor="slack-source-token-kind">
                <Select
                  id="slack-source-token-kind"
                  value={tokenKind}
                  onChange={(e) => setTokenKind(e.target.value as TokenAuthKind)}
                >
                  <option value="browser">
                    Browser session tokens (xoxc + xoxd · Realtime WebSocket)
                  </option>
                  <option value="app">
                    Slack App / User token (xoxp / xoxb · CLI polling only)
                  </option>
                </Select>
              </Field>

              {tokenKind === 'browser' ? (
                <>
                  <Field label="Workspace URL" htmlFor="slack-source-ws-url" required>
                    <Input
                      id="slack-source-ws-url"
                      type="url"
                      mono
                      required
                      value={browserWsUrl}
                      onChange={(e) => setBrowserWsUrl(e.target.value)}
                      placeholder="https://myteam.slack.com"
                    />
                  </Field>
                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <Field label="xoxc Token" htmlFor="slack-source-xoxc" required>
                      <Input
                        id="slack-source-xoxc"
                        type="password"
                        mono
                        required
                        value={xoxcInput}
                        onChange={(e) => setXoxcInput(e.target.value)}
                        placeholder="xoxc-..."
                        autoComplete="off"
                      />
                    </Field>
                    <Field label="xoxd Cookie Token" htmlFor="slack-source-xoxd" required>
                      <Input
                        id="slack-source-xoxd"
                        type="password"
                        mono
                        required
                        value={xoxdInput}
                        onChange={(e) => setXoxdInput(e.target.value)}
                        placeholder="xoxd-..."
                        autoComplete="off"
                      />
                    </Field>
                  </div>
                </>
              ) : (
                <Field label="Bot or User Token" htmlFor="slack-source-app-token" required>
                  <Input
                    id="slack-source-app-token"
                    type="password"
                    mono
                    required
                    value={appTokenInput}
                    onChange={(e) => setAppTokenInput(e.target.value)}
                    placeholder="xoxp-... or xoxb-..."
                    autoComplete="off"
                  />
                </Field>
              )}

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Field label="Workspace label (optional)" htmlFor="slack-source-ws-label">
                  <Input
                    id="slack-source-ws-label"
                    value={browserWsName}
                    onChange={(e) => setBrowserWsName(e.target.value)}
                    placeholder="Capim"
                  />
                </Field>
                <Field label="Profile key (optional)" htmlFor="slack-source-ws-profile">
                  <Input
                    id="slack-source-ws-profile"
                    mono
                    value={browserProfile}
                    onChange={(e) => setBrowserProfile(e.target.value)}
                    placeholder="capim-personal"
                  />
                </Field>
              </div>
            </div>
          )}
        </form>
      </Dialog>
    </div>
  );
}

/* ============================================================================
   Subcomponents
   ============================================================================ */

function CaptureToggleSwitch({
  checked,
  busy = false,
  ariaLabel,
  onToggle,
}: {
  checked: boolean;
  busy?: boolean;
  ariaLabel: string;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      role="switch"
      aria-checked={checked}
      aria-label={ariaLabel}
      disabled={busy}
      onClick={onToggle}
      className={`inline-flex items-center gap-2 rounded-full border px-2.5 py-1 text-[11.5px] font-medium transition-colors cursor-pointer disabled:opacity-60 ${
        checked
          ? 'border-status-success/35 bg-status-success-soft text-status-success'
          : 'border-line bg-rail text-ink-secondary hover:border-line-strong hover:text-ink'
      }`}
    >
      <span className="min-w-[54px] text-left">
        {busy ? 'Saving…' : checked ? 'Capturing' : 'Enable'}
      </span>
      <span
        className={`relative inline-flex h-4 w-7 shrink-0 items-center rounded-full transition-colors ${
          checked ? 'bg-status-success' : 'bg-line-strong'
        }`}
      >
        <span
          className={`inline-block h-3 w-3 rounded-full bg-white shadow-xs transition-transform ${
            checked ? 'translate-x-3.5' : 'translate-x-0.5'
          }`}
        />
      </span>
    </button>
  );
}

function PresetRadioCard({
  title,
  description,
  recommended = false,
  selected,
  disabled = false,
  onSelect,
}: {
  title: string;
  description: string;
  recommended?: boolean;
  selected: boolean;
  disabled?: boolean;
  onSelect: () => void;
}) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={selected}
      disabled={disabled}
      onClick={onSelect}
      className={`flex flex-col justify-between gap-2 rounded-xl border p-3.5 text-left transition-all cursor-pointer focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-accent/60 disabled:opacity-60 ${
        selected
          ? 'border-accent/55 bg-accent-soft/40 ring-1 ring-accent/30'
          : 'border-line bg-canvas/45 hover:border-line-strong hover:bg-elevated/35'
      }`}
    >
      <div className="space-y-1">
        <div className="flex items-start justify-between gap-2">
          <span className="text-[12.5px] font-semibold leading-snug text-ink">
            {title}
          </span>
          <span
            className={`mt-0.5 flex h-4 w-4 shrink-0 items-center justify-center rounded-full border transition-colors ${
              selected
                ? 'border-accent bg-accent text-accent-fg'
                : 'border-line-strong bg-surface'
            }`}
          >
            {selected && <Check className="h-2.5 w-2.5" />}
          </span>
        </div>
        {recommended && (
          <div>
            <Badge size="sm" tone={selected ? 'accent' : 'neutral'}>
              Recommended
            </Badge>
          </div>
        )}
      </div>
      <p className="text-[11.5px] leading-relaxed text-ink-secondary">{description}</p>
    </button>
  );
}

function PolicyCheckboxCard({
  checked,
  disabled,
  title,
  description,
  onToggle,
}: {
  checked: boolean;
  disabled?: boolean;
  title: string;
  description: string;
  onToggle: () => void;
}) {
  return (
    <label
      className={`flex cursor-pointer select-none items-start gap-2.5 rounded-lg border p-3 transition-colors ${
        checked
          ? 'border-line-strong bg-elevated/55'
          : 'border-line bg-canvas/40 hover:border-line-strong'
      } ${disabled ? 'opacity-60 pointer-events-none' : ''}`}
    >
      <input
        type="checkbox"
        checked={checked}
        disabled={disabled}
        onChange={onToggle}
        className="mt-0.5 h-3.5 w-3.5 accent-accent cursor-pointer"
      />
      <div className="min-w-0">
        <div className="text-[12.5px] font-medium text-ink">{title}</div>
        <div className="mt-0.5 text-[11.5px] text-ink-secondary">{description}</div>
      </div>
    </label>
  );
}

function SlackChannelIcon({
  channel,
  className = 'h-3.5 w-3.5',
}: {
  channel: Pick<SlackChannel, 'kind' | 'is_private' | 'channel_id'>;
  className?: string;
}) {
  if (channel.kind === 'dm' || channel.channel_id.startsWith('D')) {
    return <MessageSquare className={className} />;
  }
  if (channel.kind === 'mpim') {
    return <Users className={className} />;
  }
  if (channel.is_private) {
    return <Lock className={className} />;
  }
  return <Hash className={className} />;
}

function SlackAdvancedSection({
  workspace,
  nowMs,
  cliInstalled,
  loginJobRunning,
  isBusy,
  isVerifying,
  whoami,
  isConfirmingRemove,
  manualId,
  manualName,
  addingManual,
  onManualIdChange,
  onManualNameChange,
  onAddManualChannel,
  onPatch,
  onVerify,
  onReconnect,
  onReauthenticate,
  onConnectAnother,
  onAskRemove,
  onCancelRemove,
  onConfirmRemove,
}: {
  workspace: WorkspaceStatusItem;
  nowMs: number;
  cliInstalled: boolean;
  loginJobRunning: boolean;
  isBusy: boolean;
  isVerifying: boolean;
  whoami?: WhoAmIResult;
  isConfirmingRemove: boolean;
  manualId: string;
  manualName: string;
  addingManual: boolean;
  onManualIdChange: (next: string) => void;
  onManualNameChange: (next: string) => void;
  onAddManualChannel: (e: FormEvent) => void;
  onPatch: (patch: UpdateWorkspacePatch) => void;
  onVerify: () => void;
  onReconnect: () => void;
  onReauthenticate: () => void;
  onConnectAnother: () => void;
  onAskRemove: () => void;
  onCancelRemove: () => void;
  onConfirmRemove: () => void;
}) {
  const wsMeta = getWSStateMeta(workspace.runtime.state);

  const debounceOptions = useMemo(() => {
    const cur = workspace.debounce_ms || 4000;
    if (STANDARD_SLACK_DEBOUNCE_OPTIONS.some((o) => o.ms === cur)) {
      return STANDARD_SLACK_DEBOUNCE_OPTIONS;
    }
    return [
      ...STANDARD_SLACK_DEBOUNCE_OPTIONS,
      { ms: cur, label: `${Math.max(1, Math.round(cur / 1000))}s` },
    ].sort((a, b) => a.ms - b.ms);
  }, [workspace.debounce_ms]);

  return (
    <Disclosure
      variant="card"
      defaultOpen={false}
      title="Advanced settings"
      summary={
        workspace.enabled
          ? `${wsMeta.label} · Debounce ${Math.max(
              1,
              Math.round((workspace.debounce_ms || 1000) / 1000),
            )}s`
          : 'Signal toggles, debounce & diagnostics'
      }
      contentClassName="space-y-4"
    >
      {/* Individual policy toggles */}
      <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
        <PolicyCheckboxCard
          checked={workspace.realtime_enabled}
          disabled={isBusy}
          title="Realtime WebSocket"
          description="Keep a live outbound WebSocket open to observe incoming threads immediately."
          onToggle={() => onPatch({ realtime_enabled: !workspace.realtime_enabled })}
        />
        <PolicyCheckboxCard
          checked={workspace.capture_all_dms}
          disabled={isBusy}
          title="Capture DMs & Group DMs"
          description="Automatically capture incoming 1:1 and multi-person direct messages."
          onToggle={() => onPatch({ capture_all_dms: !workspace.capture_all_dms })}
        />
        <PolicyCheckboxCard
          checked={workspace.capture_mentions}
          disabled={isBusy}
          title="Capture @mentions anywhere"
          description="Capture threads where you are tagged, even in unfollowed channels."
          onToggle={() => onPatch({ capture_mentions: !workspace.capture_mentions })}
        />
        <PolicyCheckboxCard
          checked={workspace.ignore_bot_dms}
          disabled={isBusy}
          title="Ignore automated Bot DMs"
          description="Skip noisy app and workflow bot DMs unless explicitly followed."
          onToggle={() => onPatch({ ignore_bot_dms: !workspace.ignore_bot_dms })}
        />
      </div>

      {/* Hydration debounce + Add channel by Slack ID */}
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <Field
          label="Hydration debounce"
          htmlFor={`slack-debounce-${workspace.profile}`}
          hint="Wait window to batch rapid replies before hydrating thread history."
        >
          <Select
            id={`slack-debounce-${workspace.profile}`}
            disabled={isBusy}
            value={String(workspace.debounce_ms || 4000)}
            onChange={(e) => {
              const ms = Number(e.target.value) || 4000;
              onPatch({
                debounce_ms: ms,
                max_wait_ms: Math.max(ms * 3, 15000),
              });
            }}
          >
            {debounceOptions.map((opt) => (
              <option key={opt.ms} value={String(opt.ms)}>
                {opt.label}
              </option>
            ))}
          </Select>
        </Field>

        <form onSubmit={onAddManualChannel} className="space-y-1.5">
          <span className="block text-[12px] font-medium text-ink">
            Add channel by Slack ID
          </span>
          <div className="flex items-center gap-1.5">
            <Input
              mono
              value={manualId}
              onChange={(e) => onManualIdChange(e.target.value)}
              placeholder="C0123456789"
              className="w-32 shrink-0"
            />
            <Input
              value={manualName}
              onChange={(e) => onManualNameChange(e.target.value)}
              placeholder="Label (optional)"
            />
            <Button
              type="submit"
              variant="secondary"
              size="sm"
              loading={addingManual}
              disabled={!manualId.trim()}
            >
              Follow
            </Button>
          </div>
          <p className="text-[11px] text-ink-muted">
            Follow unlisted channels or DMs directly by ID (starts with C, G, or D).
          </p>
        </form>
      </div>

      {/* Diagnostics & Workspace Actions */}
      <div className="flex flex-wrap items-center justify-between gap-3 border-t border-line-subtle pt-3">
        <div className="flex flex-wrap items-center gap-2 text-[11.5px] text-ink-secondary">
          <span
            className={`inline-flex items-center rounded-md border px-2 py-0.5 text-[11.5px] font-semibold ${workspacePillClass(
              workspace.workspace_id || workspace.profile,
            )}`}
          >
            {workspace.workspace_name || workspace.profile}
          </span>
          <Badge
            size="sm"
            tone={workspace.enabled ? wsMeta.badgeTone : 'neutral'}
            dot
          >
            {workspace.enabled ? wsMeta.label : 'Paused'}
          </Badge>
          {workspace.runtime.last_event_at && (
            <span>
              Last event {formatRelativeAgo(workspace.runtime.last_event_at, nowMs)}
            </span>
          )}
          {whoami?.status === 'ok' && (
            <span className="text-status-success">
              Verified as @{whoami.user || whoami.user_id}
            </span>
          )}
        </div>

        <div className="flex flex-wrap items-center gap-1.5">
          <Button
            variant="ghost"
            size="xs"
            loading={isVerifying}
            disabled={isBusy}
            icon={<ShieldCheck className="h-3.5 w-3.5" />}
            onClick={onVerify}
          >
            Verify
          </Button>
          {workspace.enabled && workspace.realtime_enabled && workspace.ws_capable && (
            <Button
              variant="ghost"
              size="xs"
              disabled={isBusy}
              icon={<RefreshCw className="h-3.5 w-3.5" />}
              onClick={onReconnect}
            >
              Reconnect
            </Button>
          )}
          <Button
            variant="ghost"
            size="xs"
            disabled={!cliInstalled || loginJobRunning || isBusy}
            icon={<KeyRound className="h-3.5 w-3.5" />}
            onClick={onReauthenticate}
          >
            Re-authenticate
          </Button>
          <Button
            variant="ghost"
            size="xs"
            disabled={!cliInstalled || loginJobRunning || isBusy}
            icon={<Plus className="h-3.5 w-3.5" />}
            onClick={onConnectAnother}
          >
            Connect another workspace
          </Button>

          {isConfirmingRemove ? (
            <div className="flex items-center gap-1">
              <Button
                variant="ghost"
                size="xs"
                disabled={isBusy}
                onClick={onCancelRemove}
              >
                Cancel
              </Button>
              <Button
                variant="danger"
                size="xs"
                loading={isBusy}
                onClick={onConfirmRemove}
              >
                Confirm Logout
              </Button>
            </div>
          ) : (
            <Button
              variant="ghost"
              size="xs"
              icon={<Trash2 className="h-3.5 w-3.5" />}
              onClick={onAskRemove}
            >
              Disconnect
            </Button>
          )}
        </div>
      </div>

      {workspace.runtime.last_error && (
        <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[11.5px] text-status-danger">
          WebSocket error: {workspace.runtime.last_error}
        </div>
      )}
    </Disclosure>
  );
}

function GitHubConfigurationPanel({
  account,
  accounts,
  hasPersistedAccount,
  anyAuthAvailable,
  cliInstalled,
  cliLoggedIn,
  vaultConfigured,
  projectRepos,
  nowMs,
  isBusy,
  isSyncing,
  isVerifying,
  isRefreshingDiscovery,
  isConfirmingRemove,
  verifiedInfo,
  onSelectProfile,
  onRefreshDiscovery,
  onPatch,
  onSync,
  onVerify,
  onAskRemove,
  onCancelRemove,
  onConfirmRemove,
  onOpenCredentialsSettings,
}: {
  account: GitHubAccountStatusItem;
  accounts: GitHubAccountStatusItem[];
  hasPersistedAccount: boolean;
  anyAuthAvailable: boolean;
  cliInstalled: boolean;
  cliLoggedIn: boolean;
  vaultConfigured: boolean;
  projectRepos: string[];
  nowMs: number;
  isBusy: boolean;
  isSyncing: boolean;
  isVerifying: boolean;
  isRefreshingDiscovery: boolean;
  isConfirmingRemove: boolean;
  verifiedInfo?: { user: GitHubUserInfo; resolved_auth?: string };
  onSelectProfile: (profile: string) => void;
  onRefreshDiscovery: () => void;
  onPatch: (patch: UpdateGitHubAccountPatch, notice?: string) => void;
  onSync: () => void;
  onVerify: () => void;
  onAskRemove: () => void;
  onCancelRemove: () => void;
  onConfirmRemove: () => void;
  onOpenCredentialsSettings?: () => void;
}) {
  const watchedRepos = useMemo(
    () => account.watched_repos ?? [],
    [account.watched_repos],
  );
  const ignoredRepos = useMemo(
    () => account.ignored_repos ?? [],
    [account.ignored_repos],
  );

  const [repoScopeOverride, setRepoScopeOverride] = useState<'specific' | null>(null);
  const [addRepoInput, setAddRepoInput] = useState('');
  const [repoInputError, setRepoInputError] = useState<string | null>(null);

  const [muteOpen, setMuteOpen] = useState(false);
  const [muteRepoInput, setMuteRepoInput] = useState('');

  useEffect(() => {
    setRepoInputError(null);
    if (watchedRepos.length > 0) {
      setRepoScopeOverride('specific');
    }
  }, [account.profile, watchedRepos.length]);

  const effectiveRepoScope: 'all' | 'specific' =
    watchedRepos.length > 0 || repoScopeOverride === 'specific' ? 'specific' : 'all';

  const activePreset = detectGitHubPreset(account);
  const stateMeta = getGitHubStateMeta(account.runtime.state);
  const resolvedAuthBadge =
    account.runtime.resolved_auth ||
    verifiedInfo?.resolved_auth ||
    (cliLoggedIn ? 'gh CLI' : vaultConfigured ? 'Vault GITHUB_TOKEN' : '');

  const pollOptions = useMemo(() => {
    const cur = account.poll_interval_sec || 30;
    if (STANDARD_GITHUB_POLL_INTERVALS.includes(cur)) {
      return STANDARD_GITHUB_POLL_INTERVALS;
    }
    return [...STANDARD_GITHUB_POLL_INTERVALS, cur].sort((a, b) => a - b);
  }, [account.poll_interval_sec]);

  const handleAddWatchedRepo = () => {
    const { valid, invalid } = parseOwnerRepoTokens(addRepoInput);
    if (invalid.length > 0) {
      setRepoInputError(`Use owner/repo format (e.g. org/service). Invalid: ${invalid[0]}`);
      return;
    }
    if (valid.length === 0) return;
    setRepoInputError(null);
    const lowerExisting = new Set(watchedRepos.map((r) => r.toLowerCase()));
    const additions = valid.filter((r) => !lowerExisting.has(r.toLowerCase()));
    setAddRepoInput('');
    if (additions.length > 0) {
      onPatch({ watched_repos: [...watchedRepos, ...additions] });
    }
  };

  const handleToggleWatchedProjectRepo = (repo: string) => {
    const lower = repo.toLowerCase();
    const exists = watchedRepos.some((r) => r.toLowerCase() === lower);
    const next = exists
      ? watchedRepos.filter((r) => r.toLowerCase() !== lower)
      : [...watchedRepos, repo];
    setRepoScopeOverride('specific');
    onPatch({ watched_repos: next });
  };

  const handleRemoveWatchedRepo = (repo: string) => {
    const next = watchedRepos.filter((r) => r !== repo);
    onPatch({ watched_repos: next });
  };

  const handleAddMutedRepo = () => {
    const { valid, invalid } = parseOwnerRepoTokens(muteRepoInput);
    if (invalid.length > 0) {
      setRepoInputError(`Use owner/repo format to mute a repository. Invalid: ${invalid[0]}`);
      return;
    }
    if (valid.length === 0) return;
    setRepoInputError(null);
    const lowerExisting = new Set(ignoredRepos.map((r) => r.toLowerCase()));
    const additions = valid.filter((r) => !lowerExisting.has(r.toLowerCase()));
    setMuteRepoInput('');
    if (additions.length > 0) {
      onPatch({ ignored_repos: [...ignoredRepos, ...additions] });
    }
  };

  const handleRemoveMutedRepo = (repo: string) => {
    const next = ignoredRepos.filter((r) => r !== repo);
    onPatch({ ignored_repos: next });
  };

  const handleRepoKeyDown = (e: KeyboardEvent<HTMLInputElement>, submit: () => void) => {
    if (e.key === 'Enter') {
      e.preventDefault();
      submit();
    }
  };

  return (
    <div className="space-y-4">
      {/* Multi-account switcher (only when >1 GitHub account is configured) */}
      {accounts.length > 1 && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-line bg-surface px-3.5 py-2.5">
          <div className="flex flex-wrap items-center gap-1.5">
            <span className="mr-1 text-[11.5px] font-medium text-ink-muted">
              Account:
            </span>
            {accounts.map((acc) => {
              const isSelected = acc.profile === account.profile;
              const accMeta = getGitHubStateMeta(acc.runtime.state);
              const label = acc.login || acc.runtime.login || acc.profile;
              return (
                <button
                  key={acc.profile}
                  type="button"
                  onClick={() => onSelectProfile(acc.profile)}
                  className={`inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-[12px] font-medium transition-colors cursor-pointer ${
                    isSelected
                      ? 'border-line-strong bg-elevated text-ink'
                      : 'border-line-subtle bg-canvas/50 text-ink-secondary hover:text-ink'
                  }`}
                >
                  <StatusDot
                    tone={acc.enabled ? accMeta.tone : 'neutral'}
                    size="sm"
                  />
                  <span>{label.startsWith('@') ? label : `@${label}`}</span>
                </button>
              );
            })}
          </div>

          <CaptureToggleSwitch
            checked={account.enabled}
            busy={isBusy}
            ariaLabel={`Toggle GitHub capture for ${account.login || account.profile}`}
            onToggle={() => onPatch({ enabled: !account.enabled })}
          />
        </div>
      )}

      {/* Token setup callout when neither gh CLI nor Vault token is configured */}
      {!anyAuthAvailable && (
        <div className="rounded-xl border border-status-attention/35 bg-status-attention-soft p-4 space-y-2.5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2 text-[13px] font-semibold text-status-attention">
              <KeyRound className="h-4 w-4 shrink-0" />
              <span>Connect your GitHub account</span>
            </div>
            <div className="flex items-center gap-2">
              {onOpenCredentialsSettings && (
                <Button
                  variant="primary"
                  size="xs"
                  icon={<KeyRound className="h-3.5 w-3.5" />}
                  onClick={onOpenCredentialsSettings}
                >
                  Set up GitHub Token
                </Button>
              )}
              <Button
                variant="secondary"
                size="xs"
                loading={isRefreshingDiscovery}
                icon={<RefreshCw className="h-3.5 w-3.5" />}
                onClick={onRefreshDiscovery}
              >
                Check Again
              </Button>
            </div>
          </div>
          <p className="text-[12px] text-ink-secondary">
            Add a <code className="font-mono text-ink">GITHUB_TOKEN</code> secret in Credentials
            settings, or sign into GitHub CLI in your terminal:
          </p>
          <div className="flex items-center justify-between gap-2 rounded-lg border border-line bg-canvas px-3 py-1.5 font-mono text-[12px] text-ink">
            <span className="truncate">
              {cliInstalled ? 'gh auth login' : 'brew install gh && gh auth login'}
            </span>
            <CopyButton
              value={cliInstalled ? 'gh auth login' : 'brew install gh && gh auth login'}
            />
          </div>
        </div>
      )}

      {/* Surface runtime poll/auth error clearly if active account is failing */}
      {account.enabled && account.runtime.last_error && (
        <div className="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-status-danger/30 bg-status-danger-soft px-4 py-2.5 text-[12px] text-status-danger">
          <span>GitHub sync error: {account.runtime.last_error}</span>
          {account.runtime.state === 'auth_missing' && onOpenCredentialsSettings && (
            <Button
              variant="secondary"
              size="xs"
              icon={<KeyRound className="h-3.5 w-3.5" />}
              onClick={onOpenCredentialsSettings}
            >
              Set up GitHub Token
            </Button>
          )}
        </div>
      )}

      {/* GitHub Section 1: What creates threads? (3 Presets) */}
      <section className="rounded-xl border border-line bg-surface p-4 space-y-3">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <div className="flex items-center gap-2">
              <h3 className="text-[13.5px] font-semibold text-ink">
                What creates threads?
              </h3>
              {activePreset === 'custom' && (
                <Badge size="sm" tone="neutral">
                  Custom
                </Badge>
              )}
            </div>
            <p className="text-[12px] text-ink-secondary">
              Choose which GitHub activity creates and updates threads in your Inbox.
            </p>
          </div>

          {!account.enabled && (
            <Badge size="sm" tone="neutral">
              {anyAuthAvailable ? 'Ready to enable' : 'Not enabled'}
            </Badge>
          )}
        </div>

        <div className="grid grid-cols-1 gap-2.5 md:grid-cols-3">
          {GITHUB_PRESETS.map((preset) => (
            <PresetRadioCard
              key={preset.id}
              title={preset.title}
              description={preset.description}
              recommended={preset.recommended}
              selected={activePreset === preset.id}
              disabled={isBusy}
              onSelect={() => onPatch(preset.patch)}
            />
          ))}
        </div>
      </section>

      {/* GitHub Section 2: Repositories (Visual Scope Toggle + Chips) */}
      <section className="rounded-xl border border-line bg-surface p-4 space-y-3.5">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div>
            <h3 className="text-[13.5px] font-semibold text-ink">Repositories</h3>
            <p className="text-[12px] text-ink-secondary">
              Capture activity across all your repositories or focus on specific ones.
            </p>
          </div>

          {/* Segmented Scope Pill */}
          <div className="inline-flex items-center gap-1 rounded-lg border border-line bg-rail p-0.5">
            <button
              type="button"
              disabled={isBusy}
              onClick={() => {
                setRepoScopeOverride(null);
                setRepoInputError(null);
                if (watchedRepos.length > 0) {
                  onPatch({ watched_repos: [] });
                }
              }}
              className={`rounded-md px-3 py-1 text-[12px] font-medium transition-colors cursor-pointer ${
                effectiveRepoScope === 'all'
                  ? 'bg-surface text-ink shadow-xs'
                  : 'text-ink-secondary hover:text-ink'
              }`}
            >
              All repositories
            </button>
            <button
              type="button"
              disabled={isBusy}
              onClick={() => setRepoScopeOverride('specific')}
              className={`rounded-md px-3 py-1 text-[12px] font-medium transition-colors cursor-pointer ${
                effectiveRepoScope === 'specific'
                  ? 'bg-surface text-ink shadow-xs'
                  : 'text-ink-secondary hover:text-ink'
              }`}
            >
              Specific repositories
              {watchedRepos.length > 0 ? ` (${watchedRepos.length})` : ''}
            </button>
          </div>
        </div>

        {effectiveRepoScope === 'specific' && (
          <div className="space-y-3 rounded-lg border border-line-subtle bg-canvas/45 p-3">
            {/* Selected watched_repos chips */}
            {watchedRepos.length > 0 ? (
              <div className="flex flex-wrap gap-1.5">
                {watchedRepos.map((repo) => (
                  <span
                    key={repo}
                    className="inline-flex items-center gap-1.5 rounded-lg border border-line bg-elevated/65 pl-2.5 pr-1.5 py-1 font-mono text-[11.5px] text-ink"
                  >
                    <span>{repo}</span>
                    <button
                      type="button"
                      disabled={isBusy}
                      title={`Remove ${repo}`}
                      aria-label={`Remove ${repo}`}
                      onClick={() => handleRemoveWatchedRepo(repo)}
                      className="inline-flex h-4 w-4 items-center justify-center rounded text-ink-muted hover:bg-surface hover:text-ink cursor-pointer"
                    >
                      <X className="h-3 w-3" />
                    </button>
                  </span>
                ))}
              </div>
            ) : (
              <p className="text-[12px] text-ink-muted">
                Pick a project repository below or enter <code className="font-mono">owner/repo</code>{' '}
                to restrict GitHub threads to selected repositories.
              </p>
            )}

            {/* Quick-pick Open Litchi project repo chips */}
            {projectRepos.length > 0 && (
              <div className="space-y-1.5">
                <span className="block text-[11px] font-medium text-ink-muted">
                  Open Litchi project repositories:
                </span>
                <div className="flex flex-wrap gap-1.5">
                  {projectRepos.map((repo) => {
                    const isSelected = watchedRepos.some(
                      (r) => r.toLowerCase() === repo.toLowerCase(),
                    );
                    return (
                      <button
                        key={repo}
                        type="button"
                        disabled={isBusy}
                        onClick={() => handleToggleWatchedProjectRepo(repo)}
                        className={`inline-flex items-center gap-1 rounded-lg border px-2.5 py-1 font-mono text-[11.5px] transition-colors cursor-pointer ${
                          isSelected
                            ? 'border-accent/45 bg-accent-soft text-ink'
                            : 'border-line bg-surface text-ink-secondary hover:border-line-strong hover:text-ink'
                        }`}
                      >
                        {isSelected ? (
                          <Check className="h-3 w-3 text-accent" />
                        ) : (
                          <Plus className="h-3 w-3 text-ink-muted" />
                        )}
                        <span>{repo}</span>
                      </button>
                    );
                  })}
                </div>
              </div>
            )}

            {/* Inline + Add owner/repo input */}
            <div className="flex flex-wrap items-center gap-2">
              <div className="min-w-[220px] flex-1 sm:max-w-xs">
                <Input
                  mono
                  disabled={isBusy}
                  value={addRepoInput}
                  onChange={(e) => {
                    setAddRepoInput(e.target.value);
                    if (repoInputError) setRepoInputError(null);
                  }}
                  onKeyDown={(e) => handleRepoKeyDown(e, handleAddWatchedRepo)}
                  placeholder="Add owner/repo..."
                />
              </div>
              <Button
                variant="secondary"
                size="sm"
                disabled={isBusy || !addRepoInput.trim()}
                icon={<Plus className="h-3.5 w-3.5" />}
                onClick={handleAddWatchedRepo}
              >
                Add
              </Button>
            </div>
          </div>
        )}

        {/* Muted repositories (ignored_repos) */}
        {ignoredRepos.length > 0 || muteOpen ? (
          <div className="space-y-2 border-t border-line-subtle pt-3">
            <div className="flex items-center justify-between gap-2">
              <span className="text-[12px] font-medium text-ink-secondary">
                Muted repositories
              </span>
              {ignoredRepos.length === 0 && (
                <button
                  type="button"
                  onClick={() => setMuteOpen(false)}
                  className="text-[11.5px] text-ink-muted hover:text-ink cursor-pointer"
                >
                  Close
                </button>
              )}
            </div>

            {ignoredRepos.length > 0 && (
              <div className="flex flex-wrap gap-1.5">
                {ignoredRepos.map((repo) => (
                  <span
                    key={repo}
                    className="inline-flex items-center gap-1.5 rounded-lg border border-line-subtle bg-rail pl-2.5 pr-1.5 py-0.5 font-mono text-[11.5px] text-ink-secondary"
                  >
                    <span>{repo}</span>
                    <button
                      type="button"
                      disabled={isBusy}
                      title={`Unmute ${repo}`}
                      aria-label={`Unmute ${repo}`}
                      onClick={() => handleRemoveMutedRepo(repo)}
                      className="inline-flex h-4 w-4 items-center justify-center rounded text-ink-muted hover:text-ink cursor-pointer"
                    >
                      <X className="h-3 w-3" />
                    </button>
                  </span>
                ))}
              </div>
            )}

            <div className="flex flex-wrap items-center gap-2">
              <div className="min-w-[220px] flex-1 sm:max-w-xs">
                <Input
                  mono
                  disabled={isBusy}
                  value={muteRepoInput}
                  onChange={(e) => {
                    setMuteRepoInput(e.target.value);
                    if (repoInputError) setRepoInputError(null);
                  }}
                  onKeyDown={(e) => handleRepoKeyDown(e, handleAddMutedRepo)}
                  placeholder="Mute owner/repo..."
                />
              </div>
              <Button
                variant="secondary"
                size="sm"
                disabled={isBusy || !muteRepoInput.trim()}
                icon={<Plus className="h-3.5 w-3.5" />}
                onClick={handleAddMutedRepo}
              >
                Mute
              </Button>
            </div>
          </div>
        ) : (
          <div>
            <button
              type="button"
              onClick={() => setMuteOpen(true)}
              className="inline-flex items-center gap-1 text-[12px] font-medium text-ink-secondary hover:text-ink cursor-pointer"
            >
              <Plus className="h-3.5 w-3.5" />
              <span>Mute a noisy repository</span>
            </button>
          </div>
        )}

        {repoInputError && (
          <p className="text-[11.5px] text-status-danger">{repoInputError}</p>
        )}
      </section>

      {/* GitHub Section 3: Collapsible Advanced Settings */}
      <Disclosure
        variant="card"
        defaultOpen={false}
        title="Advanced settings"
        summary={
          account.enabled
            ? `Every ${account.poll_interval_sec || 30}s${
                resolvedAuthBadge ? ` · ${resolvedAuthBadge}` : ''
              }`
            : 'Read sync, fine-grained signals, auth source & polling'
        }
        contentClassName="space-y-4"
      >
        {/* Read-state sync toggle */}
        <PolicyCheckboxCard
          checked={account.mark_read_on_github}
          disabled={isBusy}
          title="Mark GitHub notifications as read when opened in Brain"
          description="Automatically mark the matching GitHub notification thread as read when you open it in your Inbox."
          onToggle={() =>
            onPatch({ mark_read_on_github: !account.mark_read_on_github })
          }
        />

        {/* Fine-grained 5 signal checkboxes (100% English) */}
        <div className="space-y-1.5">
          <span className="block text-[12px] font-medium text-ink">
            Individual signal rules
          </span>
          <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
            <PolicyCheckboxCard
              checked={account.capture_notifications}
              disabled={isBusy}
              title="Notifications & @mentions"
              description="Sync GitHub inbox notifications, @mentions, and threads you participate in."
              onToggle={() =>
                onPatch({ capture_notifications: !account.capture_notifications })
              }
            />
            <PolicyCheckboxCard
              checked={account.capture_authored_prs}
              disabled={isBusy}
              title="My authored Pull Requests"
              description="Track Pull Requests you open along with review comments and updates."
              onToggle={() =>
                onPatch({ capture_authored_prs: !account.capture_authored_prs })
              }
            />
            <PolicyCheckboxCard
              checked={account.capture_review_requests}
              disabled={isBusy}
              title="Review requests"
              description="Capture Pull Requests where your review is requested directly or via a team."
              onToggle={() =>
                onPatch({ capture_review_requests: !account.capture_review_requests })
              }
            />
            <PolicyCheckboxCard
              checked={account.capture_ci_events}
              disabled={isBusy}
              title="CI & GitHub Actions checks"
              description="Observe workflow failures and check run status updates on tracked PRs and branches."
              onToggle={() =>
                onPatch({ capture_ci_events: !account.capture_ci_events })
              }
            />
            <PolicyCheckboxCard
              checked={account.capture_branches}
              disabled={isBusy}
              title="Active branches without a PR"
              description="Monitor pushes and CI checks on your active branches before opening a PR."
              onToggle={() => onPatch({ capture_branches: !account.capture_branches })}
            />
          </div>
        </div>

        {/* Auth Source + Poll Interval */}
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <Field
            label="Auth source"
            htmlFor={`gh-source-auth-${account.profile}`}
            hint="How Brain authenticates requests to the GitHub API."
          >
            <Select
              id={`gh-source-auth-${account.profile}`}
              disabled={isBusy}
              value={account.auth_source || 'auto'}
              onChange={(e) => onPatch({ auth_source: e.target.value })}
            >
              <option value="auto">Automatic (gh CLI, then Vault token)</option>
              <option value="gh_cli">GitHub CLI (gh)</option>
              <option value="vault">Vault secret (GITHUB_TOKEN)</option>
            </Select>
          </Field>

          <Field
            label="Poll interval"
            htmlFor={`gh-source-poll-${account.profile}`}
            hint="How frequently Brain checks GitHub for new updates."
          >
            <Select
              id={`gh-source-poll-${account.profile}`}
              disabled={isBusy}
              value={String(account.poll_interval_sec || 30)}
              onChange={(e) =>
                onPatch({ poll_interval_sec: Number(e.target.value) || 30 })
              }
            >
              {pollOptions.map((sec) => (
                <option key={sec} value={String(sec)}>
                  {sec}s
                </option>
              ))}
            </Select>
          </Field>
        </div>

        {/* Diagnostics & Account Actions */}
        <div className="flex flex-wrap items-center justify-between gap-3 border-t border-line-subtle pt-3">
          <div className="flex flex-wrap items-center gap-2 text-[11.5px] text-ink-secondary">
            <Badge
              size="sm"
              tone={account.enabled ? stateMeta.badgeTone : 'neutral'}
              dot
            >
              {account.enabled ? stateMeta.label : 'Paused'}
            </Badge>
            {resolvedAuthBadge && (
              <Badge size="sm" tone="neutral" mono>
                {resolvedAuthBadge}
              </Badge>
            )}
            <span>
              <strong className="font-medium text-ink">
                {account.runtime.threads_synced ?? 0}
              </strong>{' '}
              synced
            </span>
            {account.runtime.last_poll_at && (
              <span>
                Last poll {formatRelativeAgo(account.runtime.last_poll_at, nowMs)}
              </span>
            )}
            {verifiedInfo?.user.login && (
              <span className="text-status-success">
                Verified as @{verifiedInfo.user.login}
              </span>
            )}
          </div>

          <div className="flex flex-wrap items-center gap-1.5">
            {onOpenCredentialsSettings && (
              <Button
                variant="ghost"
                size="xs"
                icon={<KeyRound className="h-3.5 w-3.5" />}
                onClick={onOpenCredentialsSettings}
              >
                Credentials
              </Button>
            )}
            {hasPersistedAccount && (
              <>
                <Button
                  variant="secondary"
                  size="xs"
                  loading={isSyncing}
                  disabled={isBusy}
                  icon={<RefreshCw className="h-3.5 w-3.5" />}
                  onClick={onSync}
                >
                  Sync Now
                </Button>
                <Button
                  variant="ghost"
                  size="xs"
                  loading={isVerifying}
                  disabled={isBusy}
                  icon={<ShieldCheck className="h-3.5 w-3.5" />}
                  onClick={onVerify}
                >
                  Verify
                </Button>
                {isConfirmingRemove ? (
                  <div className="flex items-center gap-1">
                    <Button
                      variant="ghost"
                      size="xs"
                      disabled={isBusy}
                      onClick={onCancelRemove}
                    >
                      Cancel
                    </Button>
                    <Button
                      variant="danger"
                      size="xs"
                      loading={isBusy}
                      onClick={onConfirmRemove}
                    >
                      Confirm Remove
                    </Button>
                  </div>
                ) : (
                  <Button
                    variant="ghost"
                    size="xs"
                    icon={<Trash2 className="h-3.5 w-3.5" />}
                    onClick={onAskRemove}
                  >
                    Remove account
                  </Button>
                )}
              </>
            )}
          </div>
        </div>

        {account.runtime.last_error && (
          <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-2 text-[11.5px] text-status-danger">
            Last poll error: {account.runtime.last_error}
          </div>
        )}
      </Disclosure>
    </div>
  );
}
