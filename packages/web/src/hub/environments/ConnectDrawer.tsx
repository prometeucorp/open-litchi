import { useEffect, useState } from 'react';
import {
  Code2,
  ExternalLink,
  FolderGit2,
  Globe,
  Loader2,
  Moon,
  Play,
  ShieldCheck,
  Terminal,
} from 'lucide-react';
import { PreviewCard } from '../../shared/components/PreviewCard';
import {
  Badge,
  Button,
  CopyButton,
  Drawer,
  Tabs,
  type TabItem,
} from '../../shared/components/ui';
import { hubApi } from '../api';
import { environmentDisplayName } from '../format';
import type { Environment, EnvironmentConnectionInfo } from '../types';

type ConnectTab = 'ssh' | 'editors' | 'cli';

export interface ConnectDrawerProps {
  open: boolean;
  environment: Environment | null;
  hasAuthToken: boolean;
  onClose: () => void;
  onResume: (envId: string) => Promise<void>;
}

export function ConnectDrawer({
  open,
  environment,
  hasAuthToken,
  onClose,
  onResume,
}: ConnectDrawerProps) {
  const [tab, setTab] = useState<ConnectTab>('ssh');
  const [conn, setConn] = useState<EnvironmentConnectionInfo | null>(null);
  const [loading, setLoading] = useState(false);
  const [resuming, setResuming] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const envId = environment?.id ?? null;
  const envState = environment?.state;

  useEffect(() => {
    if (!open || !envId) {
      setConn(null);
      setError(null);
      return;
    }
    let cancelled = false;
    setLoading(true);
    setError(null);
    void hubApi
      .getEnvironmentConnection(envId)
      .then((info) => {
        if (!cancelled) setConn(info);
      })
      .catch((err) => {
        if (!cancelled) {
          setError(err instanceof Error ? err.message : 'Failed to load connection details.');
        }
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [open, envId, envState]);

  const handleWake = async () => {
    if (!environment) return;
    setResuming(true);
    setError(null);
    try {
      await onResume(environment.id);
    } catch (err) {
      setError(err instanceof Error ? err.message : 'Failed to resume environment.');
    } finally {
      setResuming(false);
    }
  };

  const tabs: TabItem<ConnectTab>[] = [
    { id: 'ssh', label: 'SSH', icon: <Terminal className="h-3.5 w-3.5" /> },
    { id: 'editors', label: 'Editors', icon: <Code2 className="h-3.5 w-3.5" /> },
    { id: 'cli', label: 'CLI / Automation', icon: <FolderGit2 className="h-3.5 w-3.5" /> },
  ];

  const isHibernated = environment?.state === 'hibernated';
  const requiresAuthUrl = hasAuthToken && !environment?.public_previews;

  const handleMintAuthUrl = async (previewId: string): Promise<string> => {
    if (!environment) return '';
    const res = await hubApi.mintPreviewAuthUrl(environment.id, previewId);
    return res.url;
  };

  const envTarget = environment?.slug || environment?.id || '';

  return (
    <Drawer
      open={open}
      onClose={onClose}
      size="lg"
      title={environment ? `Connect to ${environmentDisplayName(environment)}` : 'Connect'}
      description="Zero-NAT SSH tunnel over Open Litchi — no inbound firewall ports required."
      footer={
        <Button variant="secondary" size="sm" onClick={onClose}>
          Close
        </Button>
      }
    >
      <div className="space-y-5">
        {isHibernated && (
          <div className="flex flex-wrap items-center justify-between gap-3 rounded-xl border border-status-paused/35 bg-status-paused-soft px-4 py-3">
            <div className="flex items-start gap-2.5 text-[12.5px]">
              <Moon className="mt-0.5 h-4 w-4 shrink-0 text-status-paused" />
              <div>
                <div className="font-medium text-ink">Environment is hibernated (0 MB RAM)</div>
                <p className="mt-0.5 text-[12px] text-ink-secondary">
                  Wake it now, or connect with{' '}
                  <code className="font-mono text-ink">litchi env ssh-proxy --auto-resume</code> to
                  wake automatically.
                </p>
              </div>
            </div>
            <Button
              variant="primary"
              size="xs"
              loading={resuming}
              onClick={() => void handleWake()}
              icon={<Play className="h-3 w-3 fill-current" />}
            >
              Wake environment
            </Button>
          </div>
        )}

        <Tabs
          variant="segmented"
          size="md"
          value={tab}
          onChange={setTab}
          items={tabs}
          ariaLabel="Connection method"
          className="w-full [&>button]:flex-1 [&>button]:justify-center"
        />

        {error && (
          <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12.5px] text-status-danger">
            {error}
          </div>
        )}

        {loading && !conn ? (
          <div className="flex items-center justify-center gap-2 py-12 text-[12.5px] text-ink-muted">
            <Loader2 className="h-4 w-4 animate-spin" />
            Loading connection parameters…
          </div>
        ) : conn ? (
          <>
            {/* TAB 1: SSH */}
            {tab === 'ssh' && (
              <div className="space-y-4">
                <div className="space-y-2">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-[12.5px] font-medium text-ink">Quick SSH (via litchi CLI)</span>
                    <CopyButton
                      value={conn.ssh_command}
                      label="Copy"
                      copiedLabel="Copied"
                      size="xs"
                      variant="secondary"
                    />
                  </div>
                  <div
                    data-theme="dark"
                    className="rounded-lg border border-line bg-canvas px-3.5 py-2.5 font-mono text-[12px] text-ink select-all"
                  >
                    {conn.ssh_command}
                  </div>
                </div>

                <div className="space-y-2">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-[12.5px] font-medium text-ink">OpenSSH ProxyCommand</span>
                    <CopyButton
                      value={conn.openssh_command}
                      label="Copy"
                      copiedLabel="Copied"
                      size="xs"
                      variant="ghost"
                    />
                  </div>
                  <pre
                    data-theme="dark"
                    className="overflow-x-auto whitespace-pre-wrap break-all rounded-lg border border-line bg-canvas px-3.5 py-2.5 font-mono text-[11.5px] leading-relaxed text-ink-secondary"
                  >
                    {conn.openssh_command}
                  </pre>
                </div>

                <div className="space-y-2">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-[12.5px] font-medium text-ink">~/.ssh/config block</span>
                    <CopyButton
                      value={conn.ssh_config_block}
                      label="Copy config"
                      copiedLabel="Copied"
                      size="xs"
                      variant="ghost"
                    />
                  </div>
                  <pre
                    data-theme="dark"
                    className="overflow-x-auto rounded-lg border border-line bg-canvas p-3 font-mono text-[11.5px] leading-relaxed text-ink-secondary"
                  >
                    {conn.ssh_config_block}
                  </pre>
                </div>

                {conn.ssh_host_public_key && (
                  <div className="space-y-1.5">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-[12px] font-medium text-ink-secondary">
                        Ephemeral host public key (StrictHostKeyChecking=yes)
                      </span>
                      <CopyButton
                        value={`${conn.ssh_host} ${conn.ssh_host_public_key}`}
                        label="Copy known_hosts line"
                        copiedLabel="Copied"
                        size="xs"
                        variant="ghost"
                      />
                    </div>
                    <div className="truncate rounded-lg border border-line-subtle bg-rail/60 px-3 py-2 font-mono text-[11px] text-ink-muted">
                      {conn.ssh_host_public_key}
                    </div>
                  </div>
                )}

                {conn.previews && conn.previews.length > 0 && (
                  <div className="space-y-2">
                    <div className="flex items-center gap-1.5 text-[12.5px] font-medium text-ink">
                      <Globe className="h-3.5 w-3.5 text-ink-muted" />
                      <span>Review App URLs</span>
                    </div>
                    <div className="space-y-2">
                      {conn.previews.map((prev) => (
                        <PreviewCard
                          key={prev.id || `${prev.environment_id}-${prev.vm_port}`}
                          preview={prev}
                          requiresAuthUrl={requiresAuthUrl}
                          onMintAuthUrl={handleMintAuthUrl}
                        />
                      ))}
                    </div>
                  </div>
                )}

                <div className="flex items-start gap-2.5 rounded-lg border border-line-subtle bg-rail/60 px-3.5 py-2.5 text-[12px] text-ink-secondary">
                  <ShieldCheck className="mt-0.5 h-4 w-4 shrink-0 text-status-success" />
                  <p className="leading-relaxed">
                    <code className="font-mono text-ink">sshd</code> listens strictly on{' '}
                    <code className="font-mono text-ink">127.0.0.1:22</code> inside the VM,
                    tunneled via <code className="font-mono text-ink">{conn.ssh_proxy_command}</code>.
                    Keys live in RAM-only tmpfs and are never stored in Golden Snapshots.
                  </p>
                </div>
              </div>
            )}

            {/* TAB 2: EDITORS */}
            {tab === 'editors' && (
              <div className="space-y-4">
                <p className="text-[12.5px] leading-relaxed text-ink-secondary">
                  Open this environment from any Remote-SSH editor or desktop IDE. Add the{' '}
                  <code className="font-mono text-ink">~/.ssh/config</code> block from the SSH tab
                  and make sure <code className="font-mono text-ink">litchi</code> is on your PATH.
                </p>

                <div className="grid grid-cols-1 gap-2.5 sm:grid-cols-2">
                  {conn.vscode_uri && (
                    <a
                      href={conn.vscode_uri}
                      className="flex items-center justify-between gap-3 rounded-xl border border-line bg-surface p-3.5 transition-colors hover:border-line-strong hover:bg-elevated/40"
                    >
                      <div className="min-w-0">
                        <div className="text-[13px] font-medium text-ink">Open in VS Code</div>
                        <div className="mt-0.5 truncate font-mono text-[11px] text-ink-muted">
                          {conn.ssh_host_alias}
                        </div>
                      </div>
                      <ExternalLink className="h-4 w-4 shrink-0 text-ink-muted" />
                    </a>
                  )}

                  {conn.cursor_uri && (
                    <a
                      href={conn.cursor_uri}
                      className="flex items-center justify-between gap-3 rounded-xl border border-line bg-surface p-3.5 transition-colors hover:border-line-strong hover:bg-elevated/40"
                    >
                      <div className="min-w-0">
                        <div className="text-[13px] font-medium text-ink">Open in Cursor</div>
                        <div className="mt-0.5 truncate font-mono text-[11px] text-ink-muted">
                          {conn.ssh_host_alias}
                        </div>
                      </div>
                      <ExternalLink className="h-4 w-4 shrink-0 text-ink-muted" />
                    </a>
                  )}
                </div>

                {/* Generic SSH Target details for any editor/client */}
                <div className="rounded-xl border border-line bg-surface p-3.5 space-y-2.5">
                  <div className="flex items-center justify-between gap-2">
                    <span className="text-[12.5px] font-semibold text-ink">SSH target parameters</span>
                    <Badge tone="neutral" size="sm" mono>
                      {conn.project_root || conn.workspace_root || '/workspace'}
                    </Badge>
                  </div>

                  <dl className="space-y-1.5 text-[12px]">
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-ink-secondary">Host</dt>
                      <dd className="flex items-center gap-1.5 font-mono text-[11.5px] text-ink">
                        <span>{conn.ssh_host}</span>
                        <CopyButton value={conn.ssh_host} size="xs" variant="ghost" />
                      </dd>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-ink-secondary">Host alias</dt>
                      <dd className="flex items-center gap-1.5 font-mono text-[11.5px] text-ink">
                        <span>{conn.ssh_host_alias}</span>
                        <CopyButton value={conn.ssh_host_alias} size="xs" variant="ghost" />
                      </dd>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-ink-secondary">User · Port</dt>
                      <dd className="font-mono text-[11.5px] text-ink">
                        {conn.ssh_user} · {conn.ssh_port || 22}
                      </dd>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <dt className="shrink-0 text-ink-secondary">ProxyCommand</dt>
                      <dd className="flex min-w-0 items-center gap-1.5 font-mono text-[11px] text-ink">
                        <span className="truncate">{conn.ssh_proxy_command}</span>
                        <CopyButton value={conn.ssh_proxy_command} size="xs" variant="ghost" />
                      </dd>
                    </div>
                    <div className="flex items-center justify-between gap-2">
                      <dt className="text-ink-secondary">Project root</dt>
                      <dd className="flex items-center gap-1.5 font-mono text-[11.5px] text-ink">
                        <span>{conn.project_root || conn.workspace_root || '/workspace'}</span>
                        <CopyButton
                          value={conn.project_root || conn.workspace_root || '/workspace'}
                          size="xs"
                          variant="ghost"
                        />
                      </dd>
                    </div>
                  </dl>

                  {conn.repos && conn.repos.length > 1 && (
                    <div className="border-t border-line-subtle pt-2.5">
                      <div className="mb-1.5 flex items-center gap-1.5 text-[11.5px] font-medium text-ink-secondary">
                        <FolderGit2 className="h-3 w-3 text-ink-muted" />
                        Multi-repo workspace mounts
                      </div>
                      <div className="flex flex-wrap gap-1.5">
                        {conn.repos.map((r) => (
                          <Badge key={r.name} tone="neutral" size="sm" mono>
                            {r.path || `/workspace/${r.name}`} ({r.branch})
                          </Badge>
                        ))}
                      </div>
                    </div>
                  )}
                </div>
              </div>
            )}

            {/* TAB 3: CLI / AUTOMATION */}
            {tab === 'cli' && (
              <div className="space-y-4">
                <p className="text-[12.5px] leading-relaxed text-ink-secondary">
                  Provision, resume, suspend, and connect to environments from scripts or external
                  tools using the <code className="font-mono text-ink">litchi</code> CLI with
                  machine-readable <code className="font-mono text-ink">--json</code> output.
                </p>

                {conn.cli_create_command && (
                  <div className="space-y-2">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-[12.5px] font-medium text-ink">
                        Create / attach (JSON output)
                      </span>
                      <CopyButton
                        value={conn.cli_create_command}
                        label="Copy"
                        copiedLabel="Copied"
                        size="xs"
                        variant="secondary"
                      />
                    </div>
                    <div
                      data-theme="dark"
                      className="rounded-lg border border-line bg-canvas px-3.5 py-2.5 font-mono text-[12px] text-ink select-all"
                    >
                      {conn.cli_create_command}
                    </div>
                    <p className="text-[11.5px] text-ink-muted">
                      Pass <code className="font-mono text-ink-secondary">--external-id &lt;key&gt;</code>{' '}
                      for idempotent create/resume, or{' '}
                      <code className="font-mono text-ink-secondary">--sync-local-auth</code> to
                      forward local CLI credentials transiently to tmpfs.
                    </p>
                  </div>
                )}

                {envTarget && (
                  <div className="space-y-2">
                    <div className="flex items-center justify-between gap-2">
                      <span className="text-[12.5px] font-medium text-ink">Lifecycle commands</span>
                    </div>
                    <pre
                      data-theme="dark"
                      className="overflow-x-auto rounded-lg border border-line bg-canvas p-3 font-mono text-[11.5px] leading-relaxed text-ink-secondary"
                    >
                      {[
                        `litchi env urls ${envTarget} --auth`,
                        `litchi env suspend ${envTarget}`,
                        `litchi env resume ${envTarget} --json`,
                        `litchi env destroy ${envTarget}`,
                      ].join('\n')}
                    </pre>
                  </div>
                )}
              </div>
            )}
          </>
        ) : null}
      </div>
    </Drawer>
  );
}
