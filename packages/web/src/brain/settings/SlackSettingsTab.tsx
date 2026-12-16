import { useCallback, useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  AlertTriangle,
  ArrowUpRight,
  Check,
  CheckCircle2,
  ExternalLink,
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
} from 'lucide-react';
import {
  Badge,
  Button,
  CopyButton,
  Dialog,
  EmptyState,
  Field,
  Input,
  Select,
  StatusDot,
  Tabs,
  Textarea,
  type TabItem,
} from '../../shared/components/ui';
import { brainApi } from '../api';
import {
  formatRelativeAgo,
  formatUnixActivityAgo,
  getWSStateMeta,
  workspacePillClass,
} from '../format';
import type {
  SlackChannel,
  SlackStatusResponse,
  UpdateWorkspacePatch,
  WhoAmIResult,
  WorkspaceStatusItem,
} from '../types';

type ConnectMethod = 'auto' | 'curl' | 'tokens';
type TokenAuthKind = 'browser' | 'app';
type CatalogFilter = 'followed' | 'channels' | 'dms';

const PAGE_STEP = 60;
const MISSING_CLI_PROBE_COOLDOWN_MS = 2000;
let lastMissingCliProbeAtMs = 0;

export interface SlackSettingsTabProps {
  status: SlackStatusResponse | null;
  nowMs?: number;
  onStatusUpdated: (next: SlackStatusResponse) => void;
  onOpenBrainInbox: () => void;
}

export function SlackSettingsTab({
  status,
  nowMs: externalNowMs,
  onStatusUpdated,
  onOpenBrainInbox,
}: SlackSettingsTabProps) {
  const [localNowMs, setLocalNowMs] = useState(() => Date.now());
  useEffect(() => {
    if (typeof externalNowMs === 'number') return;
    const tick = () => {
      if (typeof document !== 'undefined' && document.hidden) return;
      setLocalNowMs(Date.now());
    };
    const onVisibility = () => {
      if (typeof document !== 'undefined' && !document.hidden) {
        setLocalNowMs(Date.now());
      }
    };
    const timer = window.setInterval(tick, 15000);
    document.addEventListener('visibilitychange', onVisibility);
    return () => {
      window.clearInterval(timer);
      document.removeEventListener('visibilitychange', onVisibility);
    };
  }, [externalNowMs]);
  const nowMs = externalNowMs ?? localNowMs;
  const workspaces = useMemo(() => status?.workspaces ?? [], [status]);
  const followedWorkspaces = useMemo(
    () => workspaces.filter((w) => w.enabled),
    [workspaces],
  );

  // Selected workspace for editing policies & followed channels
  const [selectedProfile, setSelectedProfile] = useState<string>('');
  useEffect(() => {
    if (
      selectedProfile &&
      followedWorkspaces.some((w) => w.profile === selectedProfile)
    ) {
      return;
    }
    if (followedWorkspaces.length > 0) {
      setSelectedProfile(followedWorkspaces[0].profile);
    } else if (workspaces.length > 0 && !selectedProfile) {
      setSelectedProfile('');
    }
  }, [followedWorkspaces, workspaces, selectedProfile]);

  const activeWorkspace: WorkspaceStatusItem | null = useMemo(
    () =>
      followedWorkspaces.find((w) => w.profile === selectedProfile) ??
      followedWorkspaces[0] ??
      null,
    [followedWorkspaces, selectedProfile],
  );

  // Page-level feedback & busy state
  const [errorBanner, setErrorBanner] = useState<string | null>(null);
  const [noticeBanner, setNoticeBanner] = useState<string | null>(null);
  const [busyProfile, setBusyProfile] = useState<string | null>(null);
  const [verifyingProfile, setVerifyingProfile] = useState<string | null>(null);
  const [whoamiByProfile, setWhoamiByProfile] = useState<Record<string, WhoAmIResult>>({});
  const [confirmRemoveProfile, setConfirmRemoveProfile] = useState<string | null>(null);

  // Connect / Re-authenticate Workspace modal state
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

  // Channel catalog state for activeWorkspace
  const [channels, setChannels] = useState<SlackChannel[]>([]);
  const [channelsLoading, setChannelsLoading] = useState(false);
  const [syncingCatalog, setSyncingCatalog] = useState(false);
  const [catalogFilter, setCatalogFilter] = useState<CatalogFilter>('channels');
  const [channelQuery, setChannelQuery] = useState('');
  const [visibleCount, setVisibleCount] = useState(PAGE_STEP);
  const [busyChannelIds, setBusyChannelIds] = useState<Record<string, boolean>>({});

  // Manual channel ID add bar
  const [manualOpen, setManualOpen] = useState(false);
  const [manualId, setManualId] = useState('');
  const [manualName, setManualName] = useState('');
  const [addingManual, setAddingManual] = useState(false);
  const [checkingCli, setCheckingCli] = useState(false);

  const refreshStatus = useCallback(
    async (forceRefresh = false) => {
      try {
        const fresh = await brainApi.getSlackStatus(forceRefresh);
        onStatusUpdated(fresh);
      } catch (err) {
        setErrorBanner(err instanceof Error ? err.message : 'Failed to refresh Slack status.');
      }
    },
    [onStatusUpdated],
  );

  const refreshStatusRef = useRef(refreshStatus);
  refreshStatusRef.current = refreshStatus;

  const cliInstalled = Boolean(status?.cli.installed);
  const isCliKnownMissing = status !== null && !cliInstalled;

  // Re-probe automatically when opening Slack Settings or returning focus from Terminal
  // while slackcli is reported missing (throttled to avoid reactive/focus loops).
  useEffect(() => {
    if (!isCliKnownMissing) return;
    const probeIfDue = () => {
      const now = Date.now();
      if (now - lastMissingCliProbeAtMs < MISSING_CLI_PROBE_COOLDOWN_MS) {
        return;
      }
      lastMissingCliProbeAtMs = now;
      void refreshStatusRef.current(true);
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
  }, [isCliKnownMissing]);

  const handleManualCheckCli = async () => {
    setCheckingCli(true);
    setErrorBanner(null);
    try {
      await refreshStatus(true);
    } finally {
      setCheckingCli(false);
    }
  };

  // Poll status while a browser auto-login job is running
  useEffect(() => {
    if (!status?.login_job.running) return;
    const timer = window.setInterval(() => {
      void refreshStatus();
    }, 2500);
    return () => window.clearInterval(timer);
  }, [status?.login_job.running, refreshStatus]);

  // Load channels whenever activeWorkspace changes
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
      const hasFollowed = list.some(
        (c) => c.followed === true && c.kind !== 'dm' && c.kind !== 'mpim',
      );
      setCatalogFilter(hasFollowed ? 'followed' : 'channels');
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to load workspace channels.');
    } finally {
      setChannelsLoading(false);
    }
  }, []);

  const lastAutoCatalogLoadKeyRef = useRef<string>('');

  useEffect(() => {
    lastAutoCatalogLoadKeyRef.current = '';
    if (activeWorkspace?.profile) {
      void loadChannels(activeWorkspace.profile);
    } else {
      setChannels([]);
    }
  }, [activeWorkspace?.profile, loadChannels]);

  // Reload channels automatically once per (profile, catalog_channels_count) when background
  // initial catalog sync populates SQLite — guarded by ref so API errors or empty filtered
  // responses can never re-trigger an infinite reload loop when channelsLoading flips false.
  useEffect(() => {
    const profile = activeWorkspace?.profile;
    const catalogCount = activeWorkspace?.catalog_channels_count ?? 0;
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
    activeWorkspace?.profile,
    activeWorkspace?.catalog_channels_count,
    channels.length,
    channelsLoading,
    loadChannels,
  ]);

  // Clear stale failed whoami checks once a workspace's live WebSocket connects cleanly
  useEffect(() => {
    setWhoamiByProfile((prev) => {
      let changed = false;
      const next = { ...prev };
      for (const ws of workspaces) {
        if (ws.runtime.state === 'connected' && next[ws.profile] && next[ws.profile].status !== 'ok') {
          delete next[ws.profile];
          changed = true;
        }
      }
      return changed ? next : prev;
    });
  }, [workspaces]);

  useEffect(() => {
    setVisibleCount(PAGE_STEP);
  }, [catalogFilter, channelQuery, activeWorkspace?.profile]);

  const handlePatchWorkspace = async (
    profile: string,
    patch: UpdateWorkspacePatch,
    notice?: string,
  ) => {
    setBusyProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.updateWorkspace(profile, patch);
      onStatusUpdated(updated);
      if (patch.enabled === true) {
        setSelectedProfile(profile);
      }
      if (notice) setNoticeBanner(notice);
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to update workspace settings.');
    } finally {
      setBusyProfile(null);
    }
  };

  const handleVerifyWorkspace = async (profile: string) => {
    setVerifyingProfile(profile);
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
      }
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Workspace verification failed.');
    } finally {
      setVerifyingProfile(null);
    }
  };

  const handleReconnectWorkspace = async (profile: string) => {
    setBusyProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.reconnectWorkspace(profile);
      onStatusUpdated(updated);
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to reconnect WebSocket.');
    } finally {
      setBusyProfile(null);
    }
  };

  const handleRemoveWorkspace = async (profile: string, removeCreds: boolean) => {
    setBusyProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.deleteWorkspace(profile, removeCreds);
      onStatusUpdated(updated);
      setConfirmRemoveProfile(null);
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to remove workspace.');
    } finally {
      setBusyProfile(null);
    }
  };

  const handleSyncCatalog = async () => {
    if (!activeWorkspace) return;
    setSyncingCatalog(true);
    setErrorBanner(null);
    try {
      const res = await brainApi.syncChannels(activeWorkspace.profile);
      setChannels(Array.isArray(res.channels) ? res.channels : []);
      setNoticeBanner(
        `Synced ${res.counts.channels} channels and ${res.counts.dms} DMs from ${activeWorkspace.workspace_name}.`,
      );
      await refreshStatus();
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to sync channels from Slack.');
    } finally {
      setSyncingCatalog(false);
    }
  };

  const handleToggleChannel = async (ch: SlackChannel, nextFollowed: boolean | null) => {
    if (!activeWorkspace) return;
    setBusyChannelIds((prev) => ({ ...prev, [ch.channel_id]: true }));
    setErrorBanner(null);
    try {
      const res = await brainApi.setChannelFollowed(activeWorkspace.profile, ch.channel_id, {
        followed: nextFollowed,
        name: ch.name,
        display_name: ch.display_name,
        kind: ch.kind,
      });
      setChannels((prev) => {
        const idx = prev.findIndex((item) => item.channel_id === ch.channel_id);
        if (idx === -1) return [res.channel, ...prev];
        const copy = [...prev];
        copy[idx] = res.channel;
        return copy;
      });
      await refreshStatus();
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to update channel.');
    } finally {
      setBusyChannelIds((prev) => ({ ...prev, [ch.channel_id]: false }));
    }
  };

  const handleAddManualChannel = async (e: FormEvent) => {
    e.preventDefault();
    if (!activeWorkspace) return;
    const cleanId = manualId.trim().toUpperCase();
    if (!/^[CGD][A-Z0-9]{5,}$/.test(cleanId)) {
      setErrorBanner('Enter a valid Slack Channel/DM ID (starts with C, G, or D).');
      return;
    }
    setAddingManual(true);
    setErrorBanner(null);
    try {
      const isDm = cleanId.startsWith('D');
      const cleanName = manualName.trim().replace(/^#/, '') || cleanId;
      const res = await brainApi.setChannelFollowed(activeWorkspace.profile, cleanId, {
        followed: true,
        name: cleanName,
        display_name: isDm && !cleanName.startsWith('DM:') ? `DM: ${cleanName}` : cleanName,
        kind: isDm ? 'dm' : cleanId.startsWith('G') ? 'private_channel' : 'public_channel',
      });
      setChannels((prev) => [
        res.channel,
        ...prev.filter((item) => item.channel_id !== cleanId),
      ]);
      setManualId('');
      setManualName('');
      setManualOpen(false);
      await refreshStatus();
    } catch (err) {
      setErrorBanner(err instanceof Error ? err.message : 'Failed to add channel.');
    } finally {
      setAddingManual(false);
    }
  };

  const openConnectModal = (reauthWs?: WorkspaceStatusItem) => {
    setReauthTargetName(reauthWs ? reauthWs.workspace_name || reauthWs.profile : null);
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
        await refreshStatus();
        setConnectOpen(false);
        setNoticeBanner(
          'Browser sign-in launched via slackcli. Complete sign-in in the opened browser window — your workspace(s) will appear automatically.',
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
        onStatusUpdated(next);
        setConnectOpen(false);
        setNoticeBanner('Slack browser session imported successfully.');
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
        onStatusUpdated(next);
        setConnectOpen(false);
        setNoticeBanner('Slack browser tokens saved and verified.');
      } else {
        const next = await brainApi.loginAppToken({
          token: appTokenInput.trim(),
          workspace_name: browserWsName.trim() || undefined,
          profile: browserProfile.trim() || undefined,
        });
        onStatusUpdated(next);
        setConnectOpen(false);
        setNoticeBanner('Slack token profile added.');
      }
    } catch (err) {
      setConnectError(err instanceof Error ? err.message : 'Failed to authenticate workspace.');
    } finally {
      setConnectSaving(false);
    }
  };

  // Channel catalog counts & filtering
  const { channelItems, dmItems, followedItems } = useMemo(() => {
    const chList: SlackChannel[] = [];
    const dmList: SlackChannel[] = [];
    const folList: SlackChannel[] = [];
    for (const c of channels) {
      const isDm = c.kind === 'dm' || c.kind === 'mpim' || c.channel_id.startsWith('D');
      if (isDm) {
        dmList.push(c);
        if (c.followed !== null) {
          folList.push(c);
        }
      } else {
        chList.push(c);
        if (c.followed === true) {
          folList.push(c);
        }
      }
    }
    return { channelItems: chList, dmItems: dmList, followedItems: folList };
  }, [channels]);

  const filteredChannels = useMemo(() => {
    const q = channelQuery.trim().toLowerCase();
    const base =
      catalogFilter === 'followed'
        ? followedItems
        : catalogFilter === 'dms'
          ? dmItems
          : channelItems;
    if (!q) return base;
    return base.filter((c) =>
      `${c.display_name} ${c.name} ${c.channel_id} ${c.topic} ${c.purpose}`
        .toLowerCase()
        .includes(q),
    );
  }, [catalogFilter, followedItems, dmItems, channelItems, channelQuery]);

  const displayedChannels = useMemo(
    () => filteredChannels.slice(0, visibleCount),
    [filteredChannels, visibleCount],
  );

  const catalogTabs = useMemo<TabItem<CatalogFilter>[]>(
    () => [
      { id: 'followed', label: 'Followed & Overrides', count: followedItems.length },
      { id: 'channels', label: 'Channels', count: channelItems.length },
      { id: 'dms', label: 'DMs & Groups', count: dmItems.length },
    ],
    [followedItems.length, channelItems.length, dmItems.length],
  );

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="text-[15px] font-semibold tracking-tight text-ink">
              Slack Integration (Brain Core)
            </h2>
            {cliInstalled ? (
              <Badge size="sm" tone="success" dot>
                slackcli {status?.cli.version || 'ready'}
              </Badge>
            ) : (
              <Badge size="sm" tone="attention" dot>
                slackcli missing
              </Badge>
            )}
          </div>
          <p className="text-[12.5px] text-ink-secondary">
            Connect one or multiple Slack workspaces via{' '}
            <a
              href="https://slackcli.dev"
              target="_blank"
              rel="noreferrer"
              className="font-medium text-ink underline decoration-line-strong underline-offset-2 hover:text-accent"
            >
              slackcli.dev
            </a>{' '}
            and stream live incoming threads over WebSocket into Brain Core.
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Button
            variant="secondary"
            size="sm"
            icon={<ArrowUpRight className="h-3.5 w-3.5" />}
            onClick={onOpenBrainInbox}
          >
            Open Brain Feed
          </Button>
          <Button
            variant="primary"
            size="sm"
            disabled={!cliInstalled}
            icon={<Plus className="h-3.5 w-3.5" />}
            onClick={() => openConnectModal()}
          >
            Login New Workspace
          </Button>
        </div>
      </div>

      {/* Missing slackcli install guide */}
      {status && !cliInstalled && (
        <div className="rounded-xl border border-status-attention/35 bg-status-attention-soft p-4 space-y-2.5">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="flex items-center gap-2 text-[13px] font-semibold text-status-attention">
              <AlertTriangle className="h-4 w-4 shrink-0" />
              <span>Install slackcli to connect Slack workspaces</span>
            </div>
            <Button
              variant="secondary"
              size="sm"
              loading={checkingCli}
              icon={<RefreshCw className="h-3.5 w-3.5" />}
              onClick={() => void handleManualCheckCli()}
            >
              Check Again
            </Button>
          </div>
          <p className="text-[12.5px] text-ink-secondary">
            Open Litchi uses <code className="font-mono text-ink">slackcli</code> to manage multi-workspace
            browser sessions and hydrate thread context cleanly.
          </p>
          <div className="flex items-center justify-between gap-2 rounded-lg border border-line bg-canvas px-3 py-2 font-mono text-[12px] text-ink">
            <span className="truncate">brew install shaharia-lab/tap/slackcli</span>
            <CopyButton value="brew install shaharia-lab/tap/slackcli" />
          </div>
        </div>
      )}

      {/* Active login-auto banner */}
      {status?.login_job.running && (
        <div className="flex items-center justify-between gap-3 rounded-xl border border-status-info/35 bg-status-info-soft px-4 py-3 text-[12.5px] text-status-info">
          <div className="flex items-center gap-2.5">
            <Loader2 className="h-4 w-4 shrink-0 animate-spin" />
            <span>
              Waiting for browser sign-in via <code className="font-mono">slackcli auth login-auto</code>…
              Sign into your Slack workspace(s) in the opened browser window.
            </span>
          </div>
        </div>
      )}

      {status?.login_job.error && !status.login_job.running && (
        <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
          Browser sign-in error: {status.login_job.error}
        </div>
      )}

      {errorBanner && (
        <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
          {errorBanner}
        </div>
      )}

      {noticeBanner && (
        <div className="flex items-center justify-between gap-2 rounded-lg border border-status-success/30 bg-status-success-soft px-3.5 py-2 text-[12.5px] text-status-success">
          <span>{noticeBanner}</span>
          <button
            type="button"
            onClick={() => setNoticeBanner(null)}
            className="text-[11.5px] underline cursor-pointer"
          >
            Dismiss
          </button>
        </div>
      )}

      {/* Section 1: Multi-Workspace Selector */}
      <section className="space-y-3">
        <div className="flex items-center justify-between gap-2">
          <div>
            <h3 className="text-[13.5px] font-semibold text-ink">
              Authenticated Workspaces ({followedWorkspaces.length} listening of {workspaces.length})
            </h3>
            <p className="text-[12px] text-ink-secondary">
              Workspaces logged into <code className="font-mono text-ink">slackcli</code> appear
              below. Turn on <strong>Listening</strong> for each workspace you want Brain Core to
              stream in real time.
            </p>
          </div>
        </div>

        {workspaces.length === 0 ? (
          <div className="rounded-xl border border-line bg-surface">
            <EmptyState
              compact
              icon={<Radio className="h-4 w-4" />}
              title="No Slack workspaces authenticated yet"
              description="Log into one or more Slack workspaces using 1-click Browser Sign-In or DevTools cURL."
              action={
                cliInstalled ? (
                  <Button
                    variant="primary"
                    size="sm"
                    icon={<Plus className="h-3.5 w-3.5" />}
                    onClick={() => openConnectModal()}
                  >
                    Login New Workspace
                  </Button>
                ) : undefined
              }
            />
          </div>
        ) : (
          <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line bg-surface">
            {workspaces.map((ws) => {
              const wsMeta = getWSStateMeta(ws.runtime.state);
              const isBusy = busyProfile === ws.profile;
              const isVerifying = verifyingProfile === ws.profile;
              const whoami = whoamiByProfile[ws.profile];
              const isSelected = activeWorkspace?.profile === ws.profile;
              const isConfirmingRemove = confirmRemoveProfile === ws.profile;
              const isAuthExpired =
                ws.runtime.state === 'auth_expired' ||
                Boolean(whoami && whoami.status !== 'ok') ||
                /invalid_auth|session expired|no longer valid/i.test(ws.runtime.last_error ?? '');

              return (
                <div
                  key={ws.profile}
                  className={`px-4 py-3.5 transition-colors ${
                    isSelected && ws.enabled ? 'bg-elevated/45' : 'hover:bg-elevated/25'
                  }`}
                >
                  <div className="flex flex-wrap items-center justify-between gap-3">
                    <div className="min-w-0 space-y-1">
                      <div className="flex flex-wrap items-center gap-2">
                        <span
                          className={`inline-flex items-center rounded-md border px-2 py-0.5 text-[12px] font-semibold ${workspacePillClass(
                            ws.workspace_id || ws.profile,
                          )}`}
                        >
                          {ws.workspace_name || ws.profile}
                        </span>

                        {ws.workspace_id && (
                          <span className="font-mono text-[11px] text-ink-muted">
                            {ws.workspace_id}
                          </span>
                        )}

                        {ws.profile !== ws.workspace_id && (
                          <Badge size="sm" tone="neutral" mono>
                            profile:{ws.profile}
                          </Badge>
                        )}

                        {!ws.ws_capable ? (
                          <Badge size="sm" tone="attention">
                            {ws.auth_type === 'missing'
                              ? 'Credentials missing'
                              : `${ws.auth_type} · No browser WS tokens`}
                          </Badge>
                        ) : isAuthExpired ? (
                          !ws.enabled && (
                            <Badge size="sm" tone="attention" dot>
                              Session Expired
                            </Badge>
                          )
                        ) : (
                          <Badge size="sm" tone="neutral">
                            Browser session
                          </Badge>
                        )}

                        {ws.enabled && (
                          <Badge size="sm" tone={wsMeta.badgeTone} dot>
                            {wsMeta.label}
                            {ws.runtime.events_received > 0
                              ? ` · ${ws.runtime.events_received} ev`
                              : ''}
                          </Badge>
                        )}
                      </div>

                      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11.5px] text-ink-secondary">
                        {ws.enabled ? (
                          <span>
                            Listening to {ws.followed_channels_count} channel
                            {ws.followed_channels_count === 1 ? '' : 's'}
                            {ws.capture_all_dms ? ' + DMs' : ''}
                            {ws.capture_mentions ? ' + @mentions' : ''}
                          </span>
                        ) : (
                          <span className="text-ink-muted">
                            Listening OFF — incoming events ignored
                          </span>
                        )}

                        {ws.runtime.last_event_at && (
                          <span>
                            Last event {formatRelativeAgo(ws.runtime.last_event_at, nowMs)}
                          </span>
                        )}

                        {whoami && whoami.status === 'ok' && (
                          <span className="text-status-success">
                            Verified as @{whoami.user || whoami.user_id}
                          </span>
                        )}
                      </div>

                      {isAuthExpired && (
                        <p className="text-[11.5px] text-status-attention">
                          Stored Slack browser session expired (Slack rotates browser cookies when
                          you sign out or after inactivity). Click <strong>Re-authenticate</strong>{' '}
                          to sign into {ws.workspace_name || ws.profile} again.
                        </p>
                      )}

                      {ws.enabled && !ws.ws_capable && (
                        <p className="text-[11.5px] text-status-attention">
                          Realtime WebSocket requires browser session tokens (
                          <code className="font-mono">xoxc</code> +{' '}
                          <code className="font-mono">xoxd</code> stored in file backend). Click{' '}
                          <button
                            type="button"
                            onClick={() => openConnectModal(ws)}
                            className="font-medium underline cursor-pointer"
                          >
                            Re-authenticate
                          </button>{' '}
                          and use Browser Sign-In or DevTools cURL.
                        </p>
                      )}

                      {ws.enabled && ws.runtime.last_error && !isAuthExpired && (
                        <p className="text-[11.5px] text-status-danger">
                          WS: {ws.runtime.last_error}
                        </p>
                      )}
                    </div>

                    {/* Right actions: Re-authenticate (when expired) + Listen toggle + Configure + Verify + Reconnect + Remove */}
                    <div className="flex flex-wrap items-center gap-1.5">
                      {(isAuthExpired || !ws.ws_capable) && (
                        <Button
                          variant="primary"
                          size="xs"
                          disabled={!cliInstalled || status?.login_job.running}
                          icon={<KeyRound className="h-3.5 w-3.5" />}
                          onClick={() => openConnectModal(ws)}
                        >
                          Re-authenticate
                        </Button>
                      )}

                      <Button
                        variant={ws.enabled ? (isAuthExpired ? 'secondary' : 'primary') : 'secondary'}
                        size="xs"
                        loading={isBusy}
                        icon={ws.enabled ? <Check className="h-3.5 w-3.5" /> : <Radio className="h-3.5 w-3.5" />}
                        onClick={() =>
                          void handlePatchWorkspace(
                            ws.profile,
                            { enabled: !ws.enabled },
                            !ws.enabled
                              ? `Now listening to ${ws.workspace_name || ws.profile}.`
                              : `Paused listening to ${ws.workspace_name || ws.profile}.`,
                          )
                        }
                      >
                        {ws.enabled ? 'Listening' : 'Start Listening'}
                      </Button>

                      {ws.enabled && followedWorkspaces.length > 1 && (
                        <Button
                          variant={isSelected ? 'secondary' : 'ghost'}
                          size="xs"
                          onClick={() => setSelectedProfile(ws.profile)}
                        >
                          {isSelected ? 'Configuring' : 'Configure'}
                        </Button>
                      )}

                      <Button
                        variant="ghost"
                        size="xs"
                        loading={isVerifying}
                        icon={<ShieldCheck className="h-3.5 w-3.5" />}
                        onClick={() => void handleVerifyWorkspace(ws.profile)}
                        title="Verify active identity via slackcli auth whoami"
                      >
                        Verify
                      </Button>

                      {ws.enabled && ws.realtime_enabled && ws.ws_capable && (
                        <Button
                          variant="ghost"
                          size="xs"
                          disabled={isBusy}
                          icon={<RefreshCw className="h-3.5 w-3.5" />}
                          onClick={() => void handleReconnectWorkspace(ws.profile)}
                          title="Reconnect Slack WebSocket"
                        />
                      )}

                      {isConfirmingRemove ? (
                        <div className="flex items-center gap-1">
                          <Button
                            variant="ghost"
                            size="xs"
                            disabled={isBusy}
                            onClick={() => setConfirmRemoveProfile(null)}
                          >
                            Cancel
                          </Button>
                          <Button
                            variant="danger"
                            size="xs"
                            loading={isBusy}
                            onClick={() => void handleRemoveWorkspace(ws.profile, ws.stored_in_cli)}
                          >
                            Logout
                          </Button>
                        </div>
                      ) : (
                        <Button
                          variant="ghost"
                          size="xs"
                          iconOnly
                          aria-label={`Remove workspace ${ws.workspace_name}`}
                          icon={<Trash2 className="h-3.5 w-3.5" />}
                          onClick={() => setConfirmRemoveProfile(ws.profile)}
                        />
                      )}
                    </div>
                  </div>
                </div>
              );
            })}
          </div>
        )}
      </section>

      {/* Section 2: Per-Workspace Capture Policies & Channel Selector */}
      {activeWorkspace && (
        <section className="space-y-4">
          {followedWorkspaces.length > 1 && (
            <div className="flex flex-wrap items-center gap-1.5 border-b border-line-subtle pb-3">
              <span className="mr-1 text-[11.5px] font-medium text-ink-muted">
                Configuring workspace:
              </span>
              {followedWorkspaces.map((ws) => {
                const active = ws.profile === activeWorkspace.profile;
                return (
                  <button
                    key={ws.profile}
                    type="button"
                    onClick={() => setSelectedProfile(ws.profile)}
                    className={`inline-flex items-center gap-1.5 rounded-lg border px-2.5 py-1 text-[12px] font-medium transition-colors cursor-pointer ${
                      active
                        ? 'border-line-strong bg-elevated text-ink'
                        : 'border-line bg-surface text-ink-secondary hover:text-ink'
                    }`}
                  >
                    <StatusDot
                      tone={getWSStateMeta(ws.runtime.state).tone}
                      size="sm"
                    />
                    <span>{ws.workspace_name || ws.profile}</span>
                  </button>
                );
              })}
            </div>
          )}

          {/* Capture Policies Card */}
          <div className="rounded-xl border border-line bg-surface p-4 space-y-3.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div>
                <h3 className="text-[13.5px] font-semibold text-ink">
                  Incoming Signal Policies · {activeWorkspace.workspace_name}
                </h3>
                <p className="text-[12px] text-ink-secondary">
                  Control which conversations enter Brain Core (read-only observation — zero messages
                  are ever sent).
                </p>
              </div>

              <div className="flex items-center gap-2">
                <span className="text-[11.5px] text-ink-muted">Hydration debounce:</span>
                <Select
                  aria-label="Hydration debounce"
                  value={String(activeWorkspace.debounce_ms)}
                  onChange={(e) => {
                    const ms = Number(e.target.value);
                    void handlePatchWorkspace(activeWorkspace.profile, {
                      debounce_ms: ms,
                      max_wait_ms: Math.max(ms * 3, 15000),
                    });
                  }}
                  className="w-36"
                >
                  <option value="1000">1s · Instant</option>
                  <option value="4000">4s · Fast</option>
                  <option value="10000">10s · Balanced</option>
                  <option value="20000">20s · Batch</option>
                </Select>
              </div>
            </div>

            <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
              <PolicyToggleCard
                checked={activeWorkspace.realtime_enabled}
                disabled={busyProfile === activeWorkspace.profile}
                title="Realtime WebSocket"
                description="Keep a live outbound WebSocket open to observe events immediately."
                onToggle={() =>
                  void handlePatchWorkspace(activeWorkspace.profile, {
                    realtime_enabled: !activeWorkspace.realtime_enabled,
                  })
                }
              />

              <PolicyToggleCard
                checked={activeWorkspace.capture_all_dms}
                disabled={busyProfile === activeWorkspace.profile}
                title="Capture DMs & Group DMs"
                description="Automatically observe incoming 1:1 and multi-person DMs."
                onToggle={() =>
                  void handlePatchWorkspace(activeWorkspace.profile, {
                    capture_all_dms: !activeWorkspace.capture_all_dms,
                  })
                }
              />

              <PolicyToggleCard
                checked={activeWorkspace.capture_mentions}
                disabled={busyProfile === activeWorkspace.profile}
                title="Capture @mentions anywhere"
                description="Observe threads where you are tagged, even in unfollowed channels."
                onToggle={() =>
                  void handlePatchWorkspace(activeWorkspace.profile, {
                    capture_mentions: !activeWorkspace.capture_mentions,
                  })
                }
              />

              <PolicyToggleCard
                checked={activeWorkspace.ignore_bot_dms}
                disabled={busyProfile === activeWorkspace.profile}
                title="Ignore automated Bot DMs"
                description="Filter out noisy workflow/app bot DMs unless explicitly followed."
                onToggle={() =>
                  void handlePatchWorkspace(activeWorkspace.profile, {
                    ignore_bot_dms: !activeWorkspace.ignore_bot_dms,
                  })
                }
              />
            </div>
          </div>

          {/* Lightweight Channel & DM Selector Card */}
          <div className="rounded-xl border border-line bg-surface overflow-hidden">
            <div className="border-b border-line-subtle p-4 space-y-3">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <div>
                  <h3 className="text-[13.5px] font-semibold text-ink">
                    Followed Channels & DM Overrides · {activeWorkspace.workspace_name}
                  </h3>
                  <p className="text-[12px] text-ink-secondary">
                    Pick which channels to follow continuously, or mute specific noisy DMs.
                  </p>
                </div>

                <div className="flex items-center gap-2">
                  <Button
                    variant="ghost"
                    size="xs"
                    icon={<Plus className="h-3.5 w-3.5" />}
                    onClick={() => setManualOpen((v) => !v)}
                  >
                    Add by ID
                  </Button>
                  <Button
                    variant="secondary"
                    size="xs"
                    loading={syncingCatalog}
                    icon={<RefreshCw className="h-3.5 w-3.5" />}
                    onClick={() => void handleSyncCatalog()}
                  >
                    Sync Catalog
                  </Button>
                </div>
              </div>

              {manualOpen && (
                <form
                  onSubmit={(e) => void handleAddManualChannel(e)}
                  className="flex flex-wrap items-end gap-2 rounded-lg border border-line bg-rail p-2.5"
                >
                  <div className="w-40">
                    <Field label="Channel / DM ID" htmlFor="slack-manual-id">
                      <Input
                        id="slack-manual-id"
                        mono
                        value={manualId}
                        onChange={(e) => setManualId(e.target.value)}
                        placeholder="C0123456789"
                        required
                      />
                    </Field>
                  </div>
                  <div className="min-w-[180px] flex-1">
                    <Field label="Label (optional)" htmlFor="slack-manual-name">
                      <Input
                        id="slack-manual-name"
                        value={manualName}
                        onChange={(e) => setManualName(e.target.value)}
                        placeholder="eng-backend"
                      />
                    </Field>
                  </div>
                  <Button type="submit" variant="primary" size="sm" loading={addingManual}>
                    Follow
                  </Button>
                </form>
              )}

              <div className="flex flex-wrap items-center justify-between gap-2">
                <Tabs<CatalogFilter>
                  variant="pills"
                  size="sm"
                  ariaLabel="Channel filter"
                  value={catalogFilter}
                  onChange={setCatalogFilter}
                  items={catalogTabs}
                />

                <div className="relative w-full sm:w-64">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-ink-muted" />
                  <Input
                    value={channelQuery}
                    onChange={(e) => setChannelQuery(e.target.value)}
                    placeholder="Filter channels or DMs…"
                    className="pl-8"
                  />
                </div>
              </div>
            </div>

            {channelsLoading ? (
              <div className="flex items-center justify-center gap-2 py-10 text-[12.5px] text-ink-muted">
                <Loader2 className="h-4 w-4 animate-spin" />
                Loading channels…
              </div>
            ) : channels.length === 0 ? (
              <EmptyState
                compact
                icon={<Hash className="h-4 w-4" />}
                title="Channel catalog not synced yet"
                description={`Sync ${activeWorkspace.workspace_name}'s channels and DMs from Slack to choose which ones to follow.`}
                action={
                  <Button
                    variant="secondary"
                    size="sm"
                    loading={syncingCatalog}
                    icon={<RefreshCw className="h-3.5 w-3.5" />}
                    onClick={() => void handleSyncCatalog()}
                  >
                    Sync Catalog Now
                  </Button>
                }
              />
            ) : displayedChannels.length === 0 ? (
              <div className="px-4 py-8 text-center text-[12.5px] text-ink-muted">
                {channelQuery.trim()
                  ? `No conversations matching "${channelQuery.trim()}".`
                  : catalogFilter === 'followed'
                    ? 'No explicit channels followed yet — switch to the Channels tab to follow channels.'
                    : 'No conversations in this view.'}
              </div>
            ) : (
              <div className="divide-y divide-line-subtle">
                {displayedChannels.map((ch) => {
                  const isDm =
                    ch.kind === 'dm' || ch.kind === 'mpim' || ch.channel_id.startsWith('D');
                  const rowBusy = Boolean(busyChannelIds[ch.channel_id]);
                  const activityAgo = formatUnixActivityAgo(ch.last_activity_at, nowMs);

                  const inheritedActiveDm =
                    isDm &&
                    ch.followed === null &&
                    activeWorkspace.capture_all_dms &&
                    !(ch.is_bot && activeWorkspace.ignore_bot_dms);
                  const effectivelyActive =
                    ch.followed === true || (ch.followed === null && inheritedActiveDm);

                  return (
                    <div
                      key={ch.channel_id}
                      className="flex items-center justify-between gap-3 px-4 py-2.5 transition-colors hover:bg-elevated/30"
                    >
                      <div className="flex min-w-0 items-center gap-2.5">
                        <span className="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border border-line-subtle bg-rail text-ink-secondary">
                          {ch.kind === 'dm' ? (
                            <MessageSquare className="h-3.5 w-3.5" />
                          ) : ch.kind === 'mpim' ? (
                            <Users className="h-3.5 w-3.5" />
                          ) : ch.is_private ? (
                            <Lock className="h-3.5 w-3.5" />
                          ) : (
                            <Hash className="h-3.5 w-3.5" />
                          )}
                        </span>

                        <div className="min-w-0">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span className="truncate text-[13px] font-medium text-ink">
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
                              <span className="text-[11px] text-ink-muted">· {activityAgo}</span>
                            )}
                          </div>
                          {(ch.topic || ch.purpose) && (
                            <p className="truncate text-[11.5px] text-ink-muted">
                              {ch.topic || ch.purpose}
                            </p>
                          )}
                        </div>
                      </div>

                      <div className="flex shrink-0 items-center gap-1.5">
                        {isDm ? (
                          ch.followed === false ? (
                            <Button
                              variant="secondary"
                              size="xs"
                              loading={rowBusy}
                              onClick={() => void handleToggleChannel(ch, null)}
                            >
                              Unmute
                            </Button>
                          ) : effectivelyActive ? (
                            <Button
                              variant="ghost"
                              size="xs"
                              loading={rowBusy}
                              onClick={() => void handleToggleChannel(ch, false)}
                            >
                              Mute DM
                            </Button>
                          ) : (
                            <Button
                              variant="secondary"
                              size="xs"
                              loading={rowBusy}
                              onClick={() => void handleToggleChannel(ch, true)}
                            >
                              Follow DM
                            </Button>
                          )
                        ) : ch.followed === true ? (
                          <Button
                            variant="primary"
                            size="xs"
                            loading={rowBusy}
                            icon={<CheckCircle2 className="h-3.5 w-3.5" />}
                            onClick={() => void handleToggleChannel(ch, null)}
                          >
                            Following
                          </Button>
                        ) : (
                          <Button
                            variant="secondary"
                            size="xs"
                            loading={rowBusy}
                            onClick={() => void handleToggleChannel(ch, true)}
                          >
                            Follow
                          </Button>
                        )}
                      </div>
                    </div>
                  );
                })}

                {filteredChannels.length > displayedChannels.length && (
                  <div className="px-4 py-2.5 text-center">
                    <Button
                      variant="ghost"
                      size="xs"
                      onClick={() => setVisibleCount((prev) => prev + PAGE_STEP)}
                    >
                      Show more ({filteredChannels.length - displayedChannels.length} remaining)
                    </Button>
                  </div>
                )}
              </div>
            )}
          </div>
        </section>
      )}

      {/* Connect / Re-authenticate Workspace Modal */}
      <Dialog
        open={connectOpen}
        onClose={() => !connectSaving && setConnectOpen(false)}
        size="md"
        title={
          reauthTargetName
            ? `Re-authenticate ${reauthTargetName}`
            : 'Login Slack Workspace'
        }
        description={
          reauthTargetName
            ? `Refresh ${reauthTargetName}'s browser session in slackcli. Once signed in, Brain Core will reconnect the WebSocket automatically.`
            : 'Authenticate a new Slack workspace in slackcli. Browser session login unlocks real-time WebSocket streaming across one or multiple workspaces.'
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
              form="connect-slack-form"
              variant="primary"
              size="sm"
              loading={connectSaving}
            >
              {connectMethod === 'auto'
                ? 'Launch Browser Sign-In'
                : reauthTargetName
                  ? 'Save Session'
                  : 'Login Workspace'}
            </Button>
          </>
        }
      >
        <form
          id="connect-slack-form"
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
                Runs <code className="font-mono text-ink">slackcli auth login-auto</code>, opening a
                dedicated Chromium profile where you sign into Slack. Every signed-in workspace is
                captured automatically so you can choose which ones to follow.
              </p>
              <Field
                label="Workspace URL (optional)"
                htmlFor="slack-auto-url"
                hint="Leave blank to sign into any workspace, or enter https://yourteam.slack.com to jump straight there."
              >
                <Input
                  id="slack-auto-url"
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
                in your browser, open DevTools → Network, right-click any <code className="font-mono">/api/</code>{' '}
                request → <strong>Copy as cURL</strong>, and paste it below.
              </p>
              <Field label="DevTools cURL command" htmlFor="slack-curl-input" required>
                <Textarea
                  id="slack-curl-input"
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
              <Field label="Credential type" htmlFor="slack-token-kind">
                <Select
                  id="slack-token-kind"
                  value={tokenKind}
                  onChange={(e) => setTokenKind(e.target.value as TokenAuthKind)}
                >
                  <option value="browser">Browser session tokens (xoxc + xoxd · Realtime WS)</option>
                  <option value="app">Slack App / User token (xoxp / xoxb · CLI polling only)</option>
                </Select>
              </Field>

              {tokenKind === 'browser' ? (
                <>
                  <Field label="Workspace URL" htmlFor="slack-browser-url" required>
                    <Input
                      id="slack-browser-url"
                      type="url"
                      mono
                      required
                      value={browserWsUrl}
                      onChange={(e) => setBrowserWsUrl(e.target.value)}
                      placeholder="https://myteam.slack.com"
                    />
                  </Field>
                  <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                    <Field label="xoxc Token" htmlFor="slack-xoxc" required>
                      <Input
                        id="slack-xoxc"
                        type="password"
                        mono
                        required
                        value={xoxcInput}
                        onChange={(e) => setXoxcInput(e.target.value)}
                        placeholder="xoxc-..."
                        autoComplete="off"
                      />
                    </Field>
                    <Field label="xoxd Cookie Token" htmlFor="slack-xoxd" required>
                      <Input
                        id="slack-xoxd"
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
                <Field label="Bot or User Token" htmlFor="slack-app-token" required>
                  <Input
                    id="slack-app-token"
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
                <Field label="Workspace label (optional)" htmlFor="slack-ws-label">
                  <Input
                    id="slack-ws-label"
                    value={browserWsName}
                    onChange={(e) => setBrowserWsName(e.target.value)}
                    placeholder="Capim"
                  />
                </Field>
                <Field label="Profile key (optional)" htmlFor="slack-ws-profile">
                  <Input
                    id="slack-ws-profile"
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

function PolicyToggleCard({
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
