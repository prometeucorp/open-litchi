import { useCallback, useEffect, useMemo, useState } from 'react';
import {
  AlertTriangle,
  ArrowUpRight,
  Check,
  Github,
  KeyRound,
  Plus,
  RefreshCw,
  ShieldCheck,
  Trash2,
} from 'lucide-react';
import {
  Badge,
  Button,
  CopyButton,
  EmptyState,
  Field,
  Input,
  Select,
  StatusDot,
} from '../../shared/components/ui';
import { brainApi } from '../api';
import {
  formatRelativeAgo,
  getGitHubStateMeta,
  workspacePillClass,
} from '../format';
import type {
  GitHubAccountStatusItem,
  GitHubStatusResponse,
  GitHubUserInfo,
  UpdateGitHubAccountPatch,
} from '../types';

const STANDARD_POLL_INTERVALS = [15, 30, 60, 120];

function parseRepoCsv(raw: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const part of raw.split(',')) {
    const clean = part.trim();
    if (clean && !seen.has(clean)) {
      seen.add(clean);
      out.push(clean);
    }
  }
  return out;
}

function sameStringList(a: string[], b: string[]): boolean {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i] !== b[i]) return false;
  }
  return true;
}

export interface GitHubSettingsTabProps {
  status: GitHubStatusResponse | null;
  nowMs?: number;
  onStatusUpdated: (next: GitHubStatusResponse) => void;
  onOpenBrainInbox: () => void;
  onOpenCredentialsSettings?: () => void;
}

export function GitHubSettingsTab({
  status,
  nowMs: externalNowMs,
  onStatusUpdated,
  onOpenBrainInbox,
  onOpenCredentialsSettings,
}: GitHubSettingsTabProps) {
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

  const accounts = useMemo(() => status?.accounts ?? [], [status]);
  const hasAnyAccount = accounts.length > 0;

  const cliInstalled = Boolean(status?.cli.installed);
  const cliLoggedIn = Boolean(status?.cli.logged_in);
  const vaultConfigured = Boolean(status?.vault_configured);
  const anyAuthAvailable = cliLoggedIn || vaultConfigured;

  const [refreshingDiscovery, setRefreshingDiscovery] = useState(false);
  const [busyProfile, setBusyProfile] = useState<string | null>(null);
  const [syncingProfile, setSyncingProfile] = useState<string | null>(null);
  const [verifyingProfile, setVerifyingProfile] = useState<string | null>(null);
  const [confirmRemoveProfile, setConfirmRemoveProfile] = useState<string | null>(null);
  const [verifiedByProfile, setVerifiedByProfile] = useState<
    Record<string, { user: GitHubUserInfo; resolved_auth?: string }>
  >({});
  const [errorBanner, setErrorBanner] = useState<string | null>(null);
  const [noticeBanner, setNoticeBanner] = useState<string | null>(null);

  const refreshStatus = useCallback(
    async (forceRefresh = false) => {
      setRefreshingDiscovery(true);
      setErrorBanner(null);
      try {
        const fresh = await brainApi.getGitHubStatus(forceRefresh);
        onStatusUpdated(fresh);
      } catch (err) {
        setErrorBanner(
          err instanceof Error ? err.message : 'Failed to refresh GitHub status.',
        );
      } finally {
        setRefreshingDiscovery(false);
      }
    },
    [onStatusUpdated],
  );

  const handlePatchAccount = async (
    profile: string,
    patch: UpdateGitHubAccountPatch,
    notice?: string,
  ) => {
    setBusyProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.updateGitHubAccount(profile, patch);
      onStatusUpdated(updated);
      if (notice) {
        setNoticeBanner(notice);
      }
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to update GitHub account settings.',
      );
    } finally {
      setBusyProfile(null);
    }
  };

  const handleVerifyAccount = async (profile: string) => {
    setVerifyingProfile(profile);
    setErrorBanner(null);
    try {
      const res = await brainApi.verifyGitHubAccount(profile);
      setVerifiedByProfile((prev) => ({ ...prev, [profile]: res }));
      setNoticeBanner(
        `Verified GitHub identity @${res.user.login}${
          res.resolved_auth ? ` via ${res.resolved_auth}` : ''
        }.`,
      );
      await refreshStatus(false);
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'GitHub account verification failed.',
      );
    } finally {
      setVerifyingProfile(null);
    }
  };

  const handleSyncAccount = async (profile: string) => {
    setSyncingProfile(profile);
    setErrorBanner(null);
    try {
      const res = await brainApi.syncGitHubAccount(profile);
      setNoticeBanner(
        res.threads_synced > 0
          ? `Synced ${res.threads_synced} GitHub thread${
              res.threads_synced === 1 ? '' : 's'
            }.`
          : 'GitHub sync completed — no new updates.',
      );
      await refreshStatus(false);
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to sync GitHub threads.',
      );
    } finally {
      setSyncingProfile(null);
    }
  };

  const handleDeleteAccount = async (profile: string) => {
    setBusyProfile(profile);
    setErrorBanner(null);
    try {
      const updated = await brainApi.deleteGitHubAccount(profile);
      onStatusUpdated(updated);
      setConfirmRemoveProfile(null);
      setNoticeBanner(`Removed GitHub profile "${profile}".`);
    } catch (err) {
      setErrorBanner(
        err instanceof Error ? err.message : 'Failed to remove GitHub profile.',
      );
    } finally {
      setBusyProfile(null);
    }
  };

  return (
    <div className="space-y-6">
      {/* Header */}
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="space-y-1">
          <div className="flex flex-wrap items-center gap-2">
            <h2 className="text-[15px] font-semibold tracking-tight text-ink">
              GitHub Integration (Brain Core)
            </h2>
            {anyAuthAvailable ? (
              <Badge size="sm" tone="success" dot>
                {cliLoggedIn ? 'gh CLI ready' : 'Vault token ready'}
              </Badge>
            ) : (
              <Badge size="sm" tone="attention" dot>
                Auth required
              </Badge>
            )}
          </div>
          <p className="text-[12.5px] text-ink-secondary">
            Poll GitHub notifications, authored Pull Requests, review requests, CI check runs,
            and active branches into Brain Core using your local{' '}
            <code className="font-mono text-ink">gh</code> CLI or Vault{' '}
            <code className="font-mono text-ink">GITHUB_TOKEN</code>.
          </p>
        </div>

        <div className="flex flex-wrap items-center gap-2">
          <Button
            variant="ghost"
            size="sm"
            loading={refreshingDiscovery}
            icon={<RefreshCw className="h-3.5 w-3.5" />}
            onClick={() => void refreshStatus(true)}
          >
            Refresh
          </Button>
          <Button
            variant="secondary"
            size="sm"
            icon={<ArrowUpRight className="h-3.5 w-3.5" />}
            onClick={onOpenBrainInbox}
          >
            Open Brain Feed
          </Button>
          {!hasAnyAccount && (
            <Button
              variant="primary"
              size="sm"
              loading={busyProfile === 'github'}
              icon={<Plus className="h-3.5 w-3.5" />}
              onClick={() =>
                void handlePatchAccount(
                  status?.detected_user?.login
                    ? `github:${status.detected_user.login.toLowerCase()}`
                    : 'github',
                  {
                    enabled: true,
                    auth_source: 'auto',
                  },
                  'Enabled GitHub profile.',
                )
              }
            >
              Enable GitHub Profile
            </Button>
          )}
        </div>
      </div>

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

      {/* Section 1: Authentication Discovery Card */}
      <section className="rounded-xl border border-line bg-surface p-4 space-y-3.5">
        <div className="flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 className="text-[13.5px] font-semibold text-ink">
              Authentication Discovery
            </h3>
            <p className="text-[12px] text-ink-secondary">
              Brain resolves GitHub credentials automatically from your local{' '}
              <code className="font-mono text-ink">gh</code> CLI session or the encrypted
              Hub Vault.
            </p>
          </div>

          {status?.detected_user?.login && (
            <Badge size="sm" tone="info" dot>
              Detected @{status.detected_user.login}
              {status.detected_auth ? ` (${status.detected_auth})` : ''}
            </Badge>
          )}
        </div>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          {/* gh CLI status */}
          <div className="rounded-lg border border-line-subtle bg-canvas/55 p-3 space-y-1.5">
            <div className="flex items-center justify-between gap-2">
              <div className="flex items-center gap-2 text-[12.5px] font-medium text-ink">
                <Github className="h-3.5 w-3.5 text-ink-secondary" />
                <span>GitHub CLI (gh)</span>
              </div>
              {cliLoggedIn ? (
                <Badge size="sm" tone="success" dot>
                  Logged in
                </Badge>
              ) : cliInstalled ? (
                <Badge size="sm" tone="attention" dot>
                  Not logged in
                </Badge>
              ) : (
                <Badge size="sm" tone="neutral">
                  Not installed
                </Badge>
              )}
            </div>
            <p className="text-[11.5px] text-ink-secondary">
              {cliLoggedIn
                ? `Authenticated${
                    status?.cli.version ? ` · ${status.cli.version}` : ''
                  }${
                    status?.cli.binary_path ? ` (${status.cli.binary_path})` : ''
                  }`
                : cliInstalled
                  ? 'gh binary detected, but no active session was found. Run gh auth login in your terminal.'
                  : 'Install GitHub CLI (brew install gh) and run gh auth login for zero-config authentication.'}
            </p>
          </div>

          {/* Vault GITHUB_TOKEN status */}
          <div className="rounded-lg border border-line-subtle bg-canvas/55 p-3 space-y-1.5">
            <div className="flex items-center justify-between gap-2">
              <div className="flex items-center gap-2 text-[12.5px] font-medium text-ink">
                <KeyRound className="h-3.5 w-3.5 text-ink-secondary" />
                <span>Vault Secret (GITHUB_TOKEN)</span>
              </div>
              {vaultConfigured ? (
                <Badge size="sm" tone="success" dot>
                  Configured
                </Badge>
              ) : (
                <Badge size="sm" tone="neutral">
                  Not set
                </Badge>
              )}
            </div>
            <div className="flex flex-wrap items-center justify-between gap-2">
              <p className="text-[11.5px] text-ink-secondary">
                {vaultConfigured
                  ? 'Encrypted GITHUB_TOKEN secret is available in Hub Credentials.'
                  : 'Store a Personal Access Token as GITHUB_TOKEN in Hub Credentials.'}
              </p>
              {!vaultConfigured && onOpenCredentialsSettings && (
                <Button
                  variant="ghost"
                  size="xs"
                  icon={<ArrowUpRight className="h-3 w-3" />}
                  onClick={onOpenCredentialsSettings}
                >
                  Credentials
                </Button>
              )}
            </div>
          </div>
        </div>

        {/* Warning callout when neither gh CLI nor Vault is configured */}
        {status !== null && !anyAuthAvailable && (
          <div className="rounded-lg border border-status-attention/35 bg-status-attention-soft p-3.5 space-y-2.5">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <div className="flex items-center gap-2 text-[12.5px] font-semibold text-status-attention">
                <AlertTriangle className="h-4 w-4 shrink-0" />
                <span>No GitHub credentials detected yet</span>
              </div>
              {onOpenCredentialsSettings && (
                <Button
                  variant="primary"
                  size="xs"
                  icon={<KeyRound className="h-3.5 w-3.5" />}
                  onClick={onOpenCredentialsSettings}
                >
                  Configure GITHUB_TOKEN in Credentials
                </Button>
              )}
            </div>
            <p className="text-[12px] text-ink-secondary">
              Authenticate via <code className="font-mono text-ink">gh auth login</code> in your
              terminal or add a <code className="font-mono text-ink">GITHUB_TOKEN</code> secret in
              Credentials settings, then click <strong>Refresh</strong>.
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
      </section>

      {/* Section 2: Configured / Discovered GitHub Accounts */}
      <section className="space-y-3">
        <div className="flex items-center justify-between gap-2">
          <div>
            <h3 className="text-[13.5px] font-semibold text-ink">
              GitHub Accounts ({accounts.filter((a) => a.enabled).length} active of{' '}
              {accounts.length})
            </h3>
            <p className="text-[12px] text-ink-secondary">
              Configure polling cadence, captured GitHub signals, and repository filters.
            </p>
          </div>
        </div>

        {accounts.length === 0 ? (
          <div className="rounded-xl border border-line bg-surface">
            <EmptyState
              compact
              icon={<Github className="h-4 w-4" />}
              title={
                status?.detected_user?.login
                  ? `GitHub account @${status.detected_user.login} discovered`
                  : 'No GitHub profile configured yet'
              }
              description={
                status?.detected_user?.login
                  ? 'Enable the default "github" profile to start syncing PRs, reviews, CI checks, and active branches into Brain.'
                  : 'Add the default "github" profile now to configure capture policies and start polling as soon as credentials are ready.'
              }
              action={
                <div className="flex flex-wrap items-center justify-center gap-2">
                  <Button
                    variant="primary"
                    size="sm"
                    loading={busyProfile === 'github'}
                    icon={<Plus className="h-3.5 w-3.5" />}
                    onClick={() =>
                      void handlePatchAccount(
                        'github',
                        { enabled: true, auth_source: 'auto' },
                        'Enabled default "github" profile.',
                      )
                    }
                  >
                    Enable Default &ldquo;github&rdquo; Profile
                  </Button>
                  {!anyAuthAvailable && onOpenCredentialsSettings && (
                    <Button
                      variant="secondary"
                      size="sm"
                      icon={<KeyRound className="h-3.5 w-3.5" />}
                      onClick={onOpenCredentialsSettings}
                    >
                      Open Credentials Settings
                    </Button>
                  )}
                </div>
              }
            />
          </div>
        ) : (
          <div className="space-y-4">
            {accounts.map((acc) => (
              <GitHubAccountCard
                key={acc.profile}
                account={acc}
                detectedUser={status?.detected_user}
                nowMs={nowMs}
                isBusy={busyProfile === acc.profile}
                isSyncing={syncingProfile === acc.profile}
                isVerifying={verifyingProfile === acc.profile}
                isConfirmingRemove={confirmRemoveProfile === acc.profile}
                verifiedInfo={verifiedByProfile[acc.profile]}
                onPatch={(patch, notice) =>
                  void handlePatchAccount(acc.profile, patch, notice)
                }
                onSync={() => void handleSyncAccount(acc.profile)}
                onVerify={() => void handleVerifyAccount(acc.profile)}
                onAskRemove={() => setConfirmRemoveProfile(acc.profile)}
                onCancelRemove={() => setConfirmRemoveProfile(null)}
                onConfirmRemove={() => void handleDeleteAccount(acc.profile)}
                onOpenCredentialsSettings={onOpenCredentialsSettings}
              />
            ))}
          </div>
        )}
      </section>
    </div>
  );
}

function GitHubAccountCard({
  account,
  detectedUser,
  nowMs,
  isBusy,
  isSyncing,
  isVerifying,
  isConfirmingRemove,
  verifiedInfo,
  onPatch,
  onSync,
  onVerify,
  onAskRemove,
  onCancelRemove,
  onConfirmRemove,
  onOpenCredentialsSettings,
}: {
  account: GitHubAccountStatusItem;
  detectedUser?: GitHubUserInfo;
  nowMs: number;
  isBusy: boolean;
  isSyncing: boolean;
  isVerifying: boolean;
  isConfirmingRemove: boolean;
  verifiedInfo?: { user: GitHubUserInfo; resolved_auth?: string };
  onPatch: (patch: UpdateGitHubAccountPatch, notice?: string) => void;
  onSync: () => void;
  onVerify: () => void;
  onAskRemove: () => void;
  onCancelRemove: () => void;
  onConfirmRemove: () => void;
  onOpenCredentialsSettings?: () => void;
}) {
  const displayLogin =
    account.login ||
    account.runtime.login ||
    verifiedInfo?.user.login ||
    detectedUser?.login ||
    '';
  const stateMeta = getGitHubStateMeta(account.runtime.state);

  const [watchedInput, setWatchedInput] = useState(() =>
    (account.watched_repos ?? []).join(', '),
  );
  const [ignoredInput, setIgnoredInput] = useState(() =>
    (account.ignored_repos ?? []).join(', '),
  );

  const watchedJoined = (account.watched_repos ?? []).join(', ');
  const ignoredJoined = (account.ignored_repos ?? []).join(', ');

  useEffect(() => {
    setWatchedInput(watchedJoined);
  }, [watchedJoined]);

  useEffect(() => {
    setIgnoredInput(ignoredJoined);
  }, [ignoredJoined]);

  const commitWatchedRepos = () => {
    const next = parseRepoCsv(watchedInput);
    if (!sameStringList(next, account.watched_repos ?? [])) {
      onPatch({ watched_repos: next });
    }
  };

  const commitIgnoredRepos = () => {
    const next = parseRepoCsv(ignoredInput);
    if (!sameStringList(next, account.ignored_repos ?? [])) {
      onPatch({ ignored_repos: next });
    }
  };

  const pollOptions = useMemo(() => {
    const cur = account.poll_interval_sec || 30;
    if (STANDARD_POLL_INTERVALS.includes(cur)) {
      return STANDARD_POLL_INTERVALS;
    }
    return [...STANDARD_POLL_INTERVALS, cur].sort((a, b) => a - b);
  }, [account.poll_interval_sec]);

  return (
    <div className="rounded-xl border border-line bg-surface overflow-hidden">
      {/* Top Account Summary & Actions */}
      <div className="border-b border-line-subtle px-4 py-3.5 space-y-2">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div className="min-w-0 space-y-1">
            <div className="flex flex-wrap items-center gap-2">
              <StatusDot
                tone={account.enabled ? stateMeta.tone : 'neutral'}
                pulse={account.enabled && account.runtime.state === 'polling'}
                size="sm"
              />
              <span
                className={`inline-flex items-center gap-1.5 rounded-md border px-2 py-0.5 text-[12px] font-semibold ${workspacePillClass(
                  displayLogin || account.profile,
                )}`}
              >
                <Github className="h-3.5 w-3.5" />
                <span>{displayLogin ? `@${displayLogin}` : account.profile}</span>
              </span>

              {(account.name || verifiedInfo?.user.name) && (
                <span className="text-[12px] text-ink-secondary">
                  {account.name || verifiedInfo?.user.name}
                </span>
              )}

              {account.profile !== 'github' && (
                <Badge size="sm" tone="neutral" mono>
                  profile:{account.profile}
                </Badge>
              )}

              <Badge
                size="sm"
                tone={account.enabled ? stateMeta.badgeTone : 'neutral'}
                dot
              >
                {account.enabled ? stateMeta.label : 'Disabled'}
              </Badge>

              {(account.runtime.resolved_auth || verifiedInfo?.resolved_auth) && (
                <Badge size="sm" tone="neutral" mono>
                  {account.runtime.resolved_auth || verifiedInfo?.resolved_auth}
                </Badge>
              )}
            </div>

            <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[11.5px] text-ink-secondary">
              <span>
                <strong className="font-medium text-ink">
                  {account.runtime.active_prs_tracked ?? 0}
                </strong>{' '}
                active PR{account.runtime.active_prs_tracked === 1 ? '' : 's'} tracked
              </span>
              <span>
                <strong className="font-medium text-ink">
                  {account.runtime.threads_synced ?? 0}
                </strong>{' '}
                thread{account.runtime.threads_synced === 1 ? '' : 's'} synced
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
          </div>

          <div className="flex flex-wrap items-center gap-1.5">
            {account.runtime.state === 'auth_missing' && onOpenCredentialsSettings && (
              <Button
                variant="secondary"
                size="xs"
                icon={<KeyRound className="h-3.5 w-3.5" />}
                onClick={onOpenCredentialsSettings}
              >
                Credentials
              </Button>
            )}

            <Button
              variant={account.enabled ? 'primary' : 'secondary'}
              size="xs"
              loading={isBusy}
              icon={
                account.enabled ? (
                  <Check className="h-3.5 w-3.5" />
                ) : (
                  <Github className="h-3.5 w-3.5" />
                )
              }
              onClick={() =>
                onPatch(
                  { enabled: !account.enabled },
                  !account.enabled
                    ? `Enabled GitHub polling for ${
                        displayLogin ? `@${displayLogin}` : account.profile
                      }.`
                    : `Paused GitHub polling for ${
                        displayLogin ? `@${displayLogin}` : account.profile
                      }.`,
                )
              }
            >
              {account.enabled ? 'Enabled' : 'Enable'}
            </Button>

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
                  Remove
                </Button>
              </div>
            ) : (
              <Button
                variant="ghost"
                size="xs"
                iconOnly
                aria-label={`Remove GitHub profile ${account.profile}`}
                icon={<Trash2 className="h-3.5 w-3.5" />}
                onClick={onAskRemove}
              />
            )}
          </div>
        </div>

        {account.runtime.last_error && (
          <p className="text-[11.5px] text-status-danger">
            Error: {account.runtime.last_error}
          </p>
        )}
      </div>

      {/* Controls: Auth Source, Poll Interval, Signal Checkboxes & Repo Filters */}
      <div className="p-4 space-y-4">
        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <Field
            label="Auth Source"
            htmlFor={`gh-auth-source-${account.profile}`}
            hint="Choose how Brain authenticates with GitHub API."
          >
            <Select
              id={`gh-auth-source-${account.profile}`}
              disabled={isBusy}
              value={account.auth_source || 'auto'}
              onChange={(e) => onPatch({ auth_source: e.target.value })}
            >
              <option value="auto">Auto (gh CLI → Vault)</option>
              <option value="gh_cli">GitHub CLI (gh)</option>
              <option value="vault">Vault (GITHUB_TOKEN)</option>
            </Select>
          </Field>

          <Field
            label="Poll Interval"
            htmlFor={`gh-poll-interval-${account.profile}`}
            hint="How often Brain polls GitHub notifications, PRs, and CI status."
          >
            <Select
              id={`gh-poll-interval-${account.profile}`}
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

        <div className="grid grid-cols-1 gap-2 sm:grid-cols-2">
          <PolicyToggleCard
            checked={account.capture_notifications}
            disabled={isBusy}
            title="Notificações da conta"
            description="Sincroniza menções, threads participadas e notificações da caixa de entrada do GitHub."
            onToggle={() =>
              onPatch({ capture_notifications: !account.capture_notifications })
            }
          />

          <PolicyToggleCard
            checked={account.capture_authored_prs}
            disabled={isBusy}
            title="Meus PRs abertos & comentários"
            description="Acompanha seus Pull Requests abertos, reviews, inline comments e conversas."
            onToggle={() =>
              onPatch({ capture_authored_prs: !account.capture_authored_prs })
            }
          />

          <PolicyToggleCard
            checked={account.capture_review_requests}
            disabled={isBusy}
            title="Pedidos de Code Review"
            description="Captura PRs onde sua revisão foi solicitada diretamente ou via time."
            onToggle={() =>
              onPatch({ capture_review_requests: !account.capture_review_requests })
            }
          />

          <PolicyToggleCard
            checked={account.capture_ci_events}
            disabled={isBusy}
            title="Eventos de CI / GitHub Actions"
            description="Observa falhas e status de check runs / GitHub Actions nos PRs e branches."
            onToggle={() => onPatch({ capture_ci_events: !account.capture_ci_events })}
          />

          <PolicyToggleCard
            checked={account.capture_branches}
            disabled={isBusy}
            title="Minhas branches ativas sem PR"
            description="Monitora pushes e CI em branches recentes suas antes mesmo de abrir PR."
            onToggle={() => onPatch({ capture_branches: !account.capture_branches })}
          />

          <PolicyToggleCard
            checked={account.mark_read_on_github}
            disabled={isBusy}
            title="Marcar como lida no GitHub ao ler no Brain"
            description="Sincroniza leitura de notificações no GitHub quando você abre a thread no Brain."
            onToggle={() =>
              onPatch({ mark_read_on_github: !account.mark_read_on_github })
            }
          />
        </div>

        <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
          <Field
            label="Watched repositories (optional)"
            htmlFor={`gh-watched-${account.profile}`}
            hint="Comma-separated owner/repo allowlist. Leave empty to allow all."
          >
            <Input
              id={`gh-watched-${account.profile}`}
              mono
              disabled={isBusy}
              value={watchedInput}
              onChange={(e) => setWatchedInput(e.target.value)}
              onBlur={commitWatchedRepos}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault();
                  commitWatchedRepos();
                }
              }}
              placeholder="org/repo-a, org/repo-b"
            />
          </Field>

          <Field
            label="Ignored repositories (optional)"
            htmlFor={`gh-ignored-${account.profile}`}
            hint="Comma-separated owner/repo denylist to exclude noisy repos."
          >
            <Input
              id={`gh-ignored-${account.profile}`}
              mono
              disabled={isBusy}
              value={ignoredInput}
              onChange={(e) => setIgnoredInput(e.target.value)}
              onBlur={commitIgnoredRepos}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault();
                  commitIgnoredRepos();
                }
              }}
              placeholder="org/legacy-repo"
            />
          </Field>
        </div>
      </div>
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
