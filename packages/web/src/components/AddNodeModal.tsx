import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  AlertTriangle,
  ArrowDown,
  Check,
  CheckCircle2,
  Clock,
  Eye,
  EyeOff,
  Loader2,
  RefreshCw,
  Rocket,
  Terminal,
  X,
  XCircle,
} from 'lucide-react';
import type {
  Node,
  NodeEnrollmentResponse,
  ProvisionSSHRequest,
  SSHProvisionStatus,
  ServerInfo,
} from '../types/api';
import { api, buildSSHProvisionStreamUrl } from '../lib/api';
import { formatMemMB } from '../lib/format';
import {
  Badge,
  Button,
  CopyButton,
  Disclosure,
  Drawer,
  Field,
  Input,
  Select,
  StatusDot,
  Tabs,
  type TabItem,
} from './ui';

type SetupMethod = 'curl' | 'ssh';

const CUSTOM_KEY_VALUE = '__custom__';
const MAX_LOG_LINES = 2000;

const PROVISION_STEPS = [
  { id: 'connecting', label: 'Connect' },
  { id: 'preflight', label: 'Preflight' },
  { id: 'runtime', label: 'Runtime' },
  { id: 'binaries', label: 'Binaries' },
  { id: 'enroll', label: 'Pair' },
  { id: 'base-image', label: 'VM Image' },
  { id: 'online', label: 'Online' },
] as const;

interface SSHJobViewState {
  jobId: string;
  status: SSHProvisionStatus;
  step: string;
  nodeId?: string;
  error?: string;
  logs: string[];
  skippedBaseImage: boolean;
}

interface EnrollmentBaseline {
  onlineIds: Set<string>;
  createdAtMs: number;
}

export interface AddNodeModalProps {
  open: boolean;
  nodes: Node[];
  nowMs: number;
  initialServerInfo?: ServerInfo | null;
  onClose: () => void;
  onRefreshFleet: () => void;
  onServerInfoLoaded?: (info: ServerInfo) => void;
}

function normalizeHttpUrl(raw: string): string {
  return raw.trim().replace(/\/+$/, '');
}

function parseTagsCsv(raw: string): string[] {
  return raw.split(',').map((t) => t.trim()).filter(Boolean);
}

function resolveStepIndex(step: string, status: string): number {
  if (status === 'succeeded') return PROVISION_STEPS.length;
  const s = (step || '').toLowerCase().trim();
  if (!s || s === 'connecting' || s === 'connect') return 0;
  if (s === 'preflight') return 1;
  if (s === 'incus' || s === 'network' || s === 'incus_network' || s === 'runtime') return 2;
  if (s === 'binaries' || s === 'download') return 3;
  if (s === 'enroll' || s === 'pairing' || s === 'systemd') return 4;
  if (s === 'base-image' || s === 'base_image' || s === 'image') return 5;
  if (s === 'waiting_online' || s === 'waiting-online' || s === 'online' || s === 'done') return 6;
  return -1;
}

function formatCountdown(expiresAtIso: string, nowMs: number): { label: string; expired: boolean } {
  const expMs = Date.parse(expiresAtIso);
  if (Number.isNaN(expMs)) return { label: '15:00', expired: false };
  const diffSec = Math.floor((expMs - nowMs) / 1000);
  if (diffSec <= 0) return { label: 'Expired', expired: true };
  return { label: `${Math.floor(diffSec / 60)}:${(diffSec % 60).toString().padStart(2, '0')}`, expired: false };
}

function logLineClass(line: string): string {
  const lower = line.toLowerCase();
  if (line.includes('==> [step:') || line.startsWith('==>')) return 'text-status-success font-medium';
  if (lower.includes('error') || lower.includes('failed') || lower.includes('fatal')) return 'text-status-danger';
  if (lower.includes('warn')) return 'text-status-attention';
  return 'text-ink-secondary';
}

interface SshLiveViewProps {
  host: string;
  job: SSHJobViewState;
  currentStepIndex: number;
  connectedNode: Node | null;
}

function SshLiveView({ host, job, currentStepIndex, connectedNode }: SshLiveViewProps) {
  const [autoScroll, setAutoScroll] = useState(true);
  const autoScrollRef = useRef(true);
  const logRef = useRef<HTMLDivElement | null>(null);

  useEffect(() => {
    if (autoScrollRef.current && logRef.current) {
      logRef.current.scrollTop = logRef.current.scrollHeight;
    }
  }, [job.logs.length]);

  const onScroll = () => {
    const el = logRef.current;
    if (!el) return;
    const nearBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 36;
    autoScrollRef.current = nearBottom;
    setAutoScroll(nearBottom);
  };

  const followLogs = () => {
    if (!logRef.current) return;
    logRef.current.scrollTop = logRef.current.scrollHeight;
    autoScrollRef.current = true;
    setAutoScroll(true);
  };

  return (
    <div className="space-y-4">
      {/* Compact Step Progress */}
      <div className="rounded-lg border border-line bg-rail/60 p-3.5">
        <div className="mb-3 flex items-center gap-2 text-[13px] font-semibold text-ink">
          {job.status === 'running' ? (
            <Loader2 className="h-4 w-4 shrink-0 animate-spin text-status-info" />
          ) : job.status === 'succeeded' ? (
            <CheckCircle2 className="h-4 w-4 shrink-0 text-status-success" />
          ) : (
            <XCircle className="h-4 w-4 shrink-0 text-status-danger" />
          )}
          <span className="truncate">
            {job.status === 'running'
              ? `Setting up ${host}…`
              : job.status === 'succeeded'
                ? `${host} is online`
                : `Setup failed on ${host}`}
          </span>
        </div>

        <div className="grid grid-cols-7 gap-1.5">
          {PROVISION_STEPS.map((st, idx) => {
            const skipped = st.id === 'base-image' && job.skippedBaseImage && currentStepIndex > idx;
            const done = job.status === 'succeeded' || (currentStepIndex > idx && !skipped);
            const failed = job.status === 'failed' && currentStepIndex === idx;
            const active = job.status === 'running' && currentStepIndex === idx;

            return (
              <div
                key={st.id}
                className={`flex flex-col items-center rounded-md border px-1 py-2 text-center ${
                  failed
                    ? 'border-status-danger/40 bg-status-danger-soft'
                    : active
                      ? 'border-status-info/40 bg-status-info-soft'
                      : done
                        ? 'border-status-success/30 bg-status-success-soft'
                        : 'border-line-subtle bg-surface/60'
                }`}
              >
                <div
                  className={`flex h-5 w-5 items-center justify-center text-[10px] font-semibold ${
                    failed
                      ? 'text-status-danger'
                      : done
                        ? 'text-status-success'
                        : active
                          ? 'text-status-info'
                          : 'text-ink-muted'
                  }`}
                >
                  {failed ? (
                    <X className="h-3.5 w-3.5" />
                  ) : done ? (
                    <Check className="h-3.5 w-3.5" />
                  ) : active ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  ) : (
                    idx + 1
                  )}
                </div>
                <span
                  className={`mt-1 text-[10.5px] font-medium leading-tight ${
                    failed ? 'text-status-danger' : done || active ? 'text-ink' : 'text-ink-muted'
                  }`}
                >
                  {st.label}
                </span>
              </div>
            );
          })}
        </div>
      </div>

      {/* Dark Monospace Log Console */}
      <div data-theme="dark" className="relative overflow-hidden rounded-lg border border-line bg-canvas text-ink">
        <div className="flex items-center justify-between border-b border-line-subtle bg-rail px-3 py-1.5">
          <span className="flex items-center gap-1.5 font-mono text-[11px] text-ink-secondary">
            <Terminal className="h-3.5 w-3.5 text-ink-muted" />
            Setup log ({job.logs.length})
          </span>
          <CopyButton value={job.logs.join('\n')} label="Copy logs" copiedLabel="Copied" size="xs" variant="ghost" />
        </div>

        <div ref={logRef} onScroll={onScroll} className="h-64 overflow-y-auto px-3 py-2.5 font-mono text-[11.5px] leading-relaxed">
          {job.logs.length === 0 ? (
            <div className="flex items-center gap-2 text-ink-muted">
              <Loader2 className="h-3.5 w-3.5 animate-spin" />
              Connecting over SSH…
            </div>
          ) : (
            job.logs.map((line, idx) => (
              <div key={idx} className={`whitespace-pre-wrap break-all ${logLineClass(line)}`}>
                {line || '\u00a0'}
              </div>
            ))
          )}
        </div>

        {!autoScroll && job.logs.length > 0 && (
          <button
            type="button"
            onClick={followLogs}
            className="absolute bottom-3 right-3 inline-flex items-center gap-1 rounded-full border border-line bg-elevated px-2.5 py-1 text-[11px] font-medium text-ink shadow-popover transition-colors hover:border-line-strong cursor-pointer"
          >
            <ArrowDown className="h-3 w-3" />
            Follow logs
          </button>
        )}
      </div>

      {/* Terminal Outcome Banner */}
      {job.status === 'succeeded' && (
        <div className="flex items-center gap-3 rounded-lg border border-status-success/30 bg-status-success-soft px-3.5 py-3">
          <CheckCircle2 className="h-4 w-4 shrink-0 text-status-success" />
          <div className="min-w-0">
            <div className="text-[12.5px] font-semibold text-status-success">Connected!</div>
            <div className="mt-0.5 truncate font-mono text-[11.5px] text-ink-secondary">
              {connectedNode
                ? `${connectedNode.name} · ${connectedNode.capabilities?.cpu_cores ?? 0} vCPU · ${formatMemMB(connectedNode.capabilities?.memory_total_mb)}`
                : job.nodeId
                  ? `Machine ID: ${job.nodeId}`
                  : 'Ready to run isolated environments.'}
            </div>
          </div>
        </div>
      )}

      {job.status === 'failed' && (
        <div className="flex items-start gap-2.5 rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-3 text-[12px] text-status-danger">
          <XCircle className="mt-0.5 h-4 w-4 shrink-0" />
          <div className="min-w-0">
            <div className="font-semibold">Setup failed</div>
            <p className="mt-0.5 break-words leading-snug">
              {job.error || 'Check the setup log above and verify SSH access.'}
            </p>
          </div>
        </div>
      )}
    </div>
  );
}

export function AddNodeModal({
  open,
  nodes,
  nowMs,
  initialServerInfo,
  onClose,
  onRefreshFleet,
  onServerInfoLoaded,
}: AddNodeModalProps) {
  const [serverInfo, setServerInfo] = useState<ServerInfo | null>(initialServerInfo ?? null);
  const [loadingInfo, setLoadingInfo] = useState(false);
  const [activeTab, setActiveTab] = useState<SetupMethod>('curl');

  // Shared machine config (preserved across tab switches and 4s fleet refreshes)
  const [serverHttpUrl, setServerHttpUrl] = useState<string>(
    () => initialServerInfo?.recommended_urls?.[0]?.http_url || initialServerInfo?.public_url || '',
  );
  const [nodeName, setNodeName] = useState('');
  const [tagsInput, setTagsInput] = useState('');
  const [poolSizeGb, setPoolSizeGb] = useState('50');
  const [skipBaseImage, setSkipBaseImage] = useState(false);

  // Install script state
  const [generatingEnroll, setGeneratingEnroll] = useState(false);
  const [enrollError, setEnrollError] = useState<string | null>(null);
  const [enrollment, setEnrollment] = useState<NodeEnrollmentResponse | null>(null);
  const [enrollmentBaseline, setEnrollmentBaseline] = useState<EnrollmentBaseline | null>(null);

  // SSH setup state
  const [sshHost, setSshHost] = useState('');
  const [sshUser, setSshUser] = useState('');
  const [sshPort, setSshPort] = useState('22');
  const [sshKeyChoice, setSshKeyChoice] = useState('');
  const [sshCustomKey, setSshCustomKey] = useState('');
  const [sudoPassword, setSudoPassword] = useState('');
  const [showSudoPassword, setShowSudoPassword] = useState(false);
  const [startingSsh, setStartingSsh] = useState(false);
  const [sshError, setSshError] = useState<string | null>(null);
  const [sshJob, setSshJob] = useState<SSHJobViewState | null>(null);

  const urlTouchedRef = useRef(false);
  const lastStepIndexRef = useRef(0);
  const enrollResultRef = useRef<HTMLDivElement | null>(null);
  const onRefreshFleetRef = useRef(onRefreshFleet);
  onRefreshFleetRef.current = onRefreshFleet;
  const onServerInfoLoadedRef = useRef(onServerInfoLoaded);
  onServerInfoLoadedRef.current = onServerInfoLoaded;

  const isProvisioningRunning = sshJob?.status === 'running';

  // Fetch server info ONLY on [open] transition (never on nodes refresh)
  useEffect(() => {
    if (!open) {
      setSudoPassword('');
      setShowSudoPassword(false);
      setSshError(null);
      setEnrollError(null);
      setSshJob(null);
      setEnrollment(null);
      setEnrollmentBaseline(null);
      urlTouchedRef.current = false;
      lastStepIndexRef.current = 0;
      return;
    }

    let cancelled = false;
    setLoadingInfo(true);
    void api
      .getServerInfo()
      .then((info) => {
        if (cancelled) return;
        setServerInfo(info);
        onServerInfoLoadedRef.current?.(info);
        if (!info.ssh_available) setActiveTab('curl');
        if (!urlTouchedRef.current) {
          setServerHttpUrl(
            info.recommended_urls?.[0]?.http_url || info.public_url || window.location.origin,
          );
        }
      })
      .catch(() => {
        if (!cancelled && !urlTouchedRef.current) {
          setServerHttpUrl((prev) => prev || window.location.origin);
        }
      })
      .finally(() => {
        if (!cancelled) setLoadingInfo(false);
      });

    return () => {
      cancelled = true;
    };
  }, [open]);

  // Live SSE streaming with automatic 1.5s fallback for SSH setup jobs
  const activeJobId = sshJob?.jobId ?? null;
  useEffect(() => {
    if (!open || !activeJobId) return;

    let closed = false;
    let terminal = false;
    let pollTimer: number | null = null;
    let es: EventSource | null = null;

    const finish = (status: string) => {
      terminal = true;
      if (es) {
        es.close();
        es = null;
      }
      if (pollTimer !== null) {
        window.clearInterval(pollTimer);
        pollTimer = null;
      }
      if (status === 'succeeded') onRefreshFleetRef.current();
    };

    const pollOnce = async () => {
      if (closed || terminal) return;
      try {
        const snap = await api.getSSHProvisionJob(activeJobId);
        if (closed) return;
        const nextStatus: SSHProvisionStatus =
          snap.status === 'succeeded' || snap.status === 'failed' ? snap.status : 'running';
        setSshJob((prev) =>
          prev && prev.jobId === activeJobId
            ? {
                ...prev,
                status: nextStatus,
                step: snap.step || prev.step,
                nodeId: snap.node_id ?? prev.nodeId,
                error: snap.error ?? prev.error,
                logs: Array.isArray(snap.logs) ? snap.logs.slice(-MAX_LOG_LINES) : prev.logs,
              }
            : prev,
        );
        if (nextStatus === 'succeeded' || nextStatus === 'failed') finish(nextStatus);
      } catch {
        // Retry on next tick
      }
    };

    const startFallback = () => {
      if (closed || terminal || pollTimer !== null) return;
      if (es) {
        es.close();
        es = null;
      }
      void pollOnce();
      pollTimer = window.setInterval(() => void pollOnce(), 1500);
    };

    if (typeof EventSource !== 'undefined') {
      try {
        const source = new EventSource(buildSSHProvisionStreamUrl(activeJobId));
        es = source;

        source.addEventListener('log', (ev: MessageEvent) => {
          if (closed || typeof ev.data !== 'string') return;
          let line = ev.data;
          try {
            const parsed = JSON.parse(ev.data) as { line?: string };
            if (typeof parsed.line === 'string') line = parsed.line;
          } catch {
            // Raw line
          }
          setSshJob((prev) =>
            prev && prev.jobId === activeJobId
              ? {
                  ...prev,
                  logs:
                    prev.logs.length >= MAX_LOG_LINES
                      ? [...prev.logs.slice(-(MAX_LOG_LINES - 1)), line]
                      : [...prev.logs, line],
                }
              : prev,
          );
        });

        source.addEventListener('status', (ev: MessageEvent) => {
          if (closed || typeof ev.data !== 'string') return;
          try {
            const p = JSON.parse(ev.data) as {
              status?: string;
              step?: string;
              node_id?: string;
              error?: string;
            };
            const nextStatus: SSHProvisionStatus =
              p.status === 'succeeded' || p.status === 'failed' ? p.status : 'running';
            setSshJob((prev) =>
              prev && prev.jobId === activeJobId
                ? {
                    ...prev,
                    status: nextStatus,
                    step: p.step || prev.step,
                    nodeId: p.node_id ?? prev.nodeId,
                    error: p.error ?? prev.error,
                  }
                : prev,
            );
            if (nextStatus === 'succeeded' || nextStatus === 'failed') finish(nextStatus);
          } catch {
            // Ignore malformed status
          }
        });

        source.onerror = () => {
          if (closed || terminal) source.close();
          else startFallback();
        };
      } catch {
        startFallback();
      }
    } else {
      startFallback();
    }

    return () => {
      closed = true;
      if (es) es.close();
      if (pollTimer !== null) window.clearInterval(pollTimer);
    };
  }, [open, activeJobId]);

  const enrollmentId = enrollment?.id ?? null;
  useEffect(() => {
    if (!open || !enrollmentId) return;
    const raf = window.requestAnimationFrame(() => {
      enrollResultRef.current?.scrollIntoView({ behavior: 'smooth', block: 'nearest' });
    });
    return () => window.cancelAnimationFrame(raf);
  }, [open, enrollmentId]);

  const currentStepIndex = useMemo(() => {
    if (!sshJob) return 0;
    const resolved = resolveStepIndex(sshJob.step, sshJob.status);
    if (resolved >= 0) {
      lastStepIndexRef.current = resolved;
      return resolved;
    }
    return lastStepIndexRef.current;
  }, [sshJob]);

  const detectedCurlNode = useMemo(() => {
    if (!enrollment || !enrollmentBaseline) return null;
    const targetName = enrollment.node_name?.trim().toLowerCase() || '';
    const matches = nodes.filter((n) => {
      if (n.status !== 'online') return false;
      if (!enrollmentBaseline.onlineIds.has(n.id)) return true;
      if (targetName && n.name.trim().toLowerCase() === targetName && n.created_at) {
        const createdMs = Date.parse(n.created_at);
        if (!Number.isNaN(createdMs) && createdMs >= enrollmentBaseline.createdAtMs - 10_000) return true;
      }
      return false;
    });
    if (matches.length === 0) return null;
    return (targetName && matches.find((n) => n.name.trim().toLowerCase() === targetName)) || matches[0];
  }, [nodes, enrollment, enrollmentBaseline]);

  const connectedSshNode = useMemo(
    () => (sshJob?.nodeId ? nodes.find((n) => n.id === sshJob.nodeId) ?? null : null),
    [nodes, sshJob?.nodeId],
  );

  const info = serverInfo ?? initialServerInfo ?? null;
  const sshAvailable = Boolean(info?.ssh_available);
  const recommendedUrls = Array.isArray(info?.recommended_urls) ? info.recommended_urls : [];
  const sshHosts = Array.isArray(info?.ssh_hosts) ? info.ssh_hosts : [];
  const sshKeys = Array.isArray(info?.ssh_keys) ? info.ssh_keys : [];
  const showLoopbackWarning = Boolean(info?.is_loopback_only && !info.public_url);

  const methodTabs: TabItem<SetupMethod>[] = [
    { id: 'curl', label: 'Install script', icon: <Terminal className="h-3.5 w-3.5" /> },
    { id: 'ssh', label: 'SSH setup', icon: <Rocket className="h-3.5 w-3.5" />, disabled: isProvisioningRunning },
  ];

  const validateServerUrl = (): string | null => {
    const clean = normalizeHttpUrl(serverHttpUrl);
    if (!clean) return 'Enter a server address reachable by the machine.';
    if (!clean.startsWith('http://') && !clean.startsWith('https://')) {
      return 'Server address must start with http:// or https://.';
    }
    return null;
  };

  const handleGenerateEnrollment = async (e: FormEvent) => {
    e.preventDefault();
    const urlErr = validateServerUrl();
    if (urlErr) return setEnrollError(urlErr);
    const parsedPool = Number.parseInt(poolSizeGb, 10);
    setEnrollError(null);
    setGeneratingEnroll(true);
    try {
      const res = await api.createNodeEnrollment({
        node_name: nodeName.trim() || undefined,
        tags: parseTagsCsv(tagsInput),
        server_http_url: normalizeHttpUrl(serverHttpUrl),
        pool_size_gb: Number.isFinite(parsedPool) && parsedPool >= 10 ? parsedPool : 50,
        skip_base_image: skipBaseImage,
      });
      setEnrollmentBaseline({
        onlineIds: new Set(nodes.filter((n) => n.status === 'online').map((n) => n.id)),
        createdAtMs: Date.now(),
      });
      setEnrollment(res);
    } catch (err) {
      setEnrollError(err instanceof Error ? err.message : 'Failed to generate install command.');
    } finally {
      setGeneratingEnroll(false);
    }
  };

  const handleStartSSHProvision = async (e: FormEvent) => {
    e.preventDefault();
    const urlErr = validateServerUrl();
    if (urlErr) return setSshError(urlErr);
    const cleanHost = sshHost.trim();
    if (!cleanHost) return setSshError('Enter an SSH host or alias.');

    const parsedPort = Number.parseInt(sshPort, 10);
    const parsedPool = Number.parseInt(poolSizeGb, 10);
    const identityFile = sshKeyChoice === CUSTOM_KEY_VALUE ? sshCustomKey.trim() : sshKeyChoice.trim();

    const req: ProvisionSSHRequest = {
      host: cleanHost,
      server_http_url: normalizeHttpUrl(serverHttpUrl),
      tags: parseTagsCsv(tagsInput),
      pool_size_gb: Number.isFinite(parsedPool) && parsedPool >= 10 ? parsedPool : 50,
      skip_base_image: skipBaseImage,
    };
    if (sshUser.trim()) req.user = sshUser.trim();
    if (Number.isFinite(parsedPort) && parsedPort > 0 && parsedPort <= 65535) req.port = parsedPort;
    if (identityFile) req.identity_file = identityFile;
    if (sudoPassword) req.sudo_password = sudoPassword;
    if (nodeName.trim()) req.node_name = nodeName.trim();

    setSshError(null);
    setStartingSsh(true);
    try {
      const res = await api.provisionSSH(req);
      setSudoPassword('');
      setShowSudoPassword(false);
      lastStepIndexRef.current = 0;
      setSshJob({
        jobId: res.job_id,
        status: res.status === 'succeeded' || res.status === 'failed' ? res.status : 'running',
        step: res.step || 'connecting',
        logs: [],
        skippedBaseImage: skipBaseImage,
      });
    } catch (err) {
      setSshError(err instanceof Error ? err.message : 'Failed to start SSH setup.');
    } finally {
      setStartingSsh(false);
    }
  };

  const countdown = enrollment ? formatCountdown(enrollment.expires_at, nowMs) : null;
  const tagCount = parseTagsCsv(tagsInput).length;
  const advParts = [
    tagCount > 0 ? `${tagCount} ${tagCount === 1 ? 'tag' : 'tags'}` : '',
    poolSizeGb && poolSizeGb !== '50' ? `${poolSizeGb} GB` : '',
    skipBaseImage ? 'Skip VM image' : '',
  ].filter(Boolean);

  const drawerFooter =
    activeTab === 'ssh' && !sshJob ? (
      <>
        <Button variant="secondary" size="sm" onClick={onClose} disabled={startingSsh}>
          Cancel
        </Button>
        <Button
          variant="primary"
          size="sm"
          type="submit"
          form="ssh-provision-form"
          loading={startingSsh}
          disabled={!sshHost.trim() || !serverHttpUrl.trim()}
          icon={<Rocket className="h-3.5 w-3.5" />}
        >
          Connect &amp; Install
        </Button>
      </>
    ) : sshJob?.status === 'succeeded' || detectedCurlNode ? (
      <Button
        variant="primary"
        size="sm"
        onClick={() => {
          onRefreshFleet();
          onClose();
        }}
        icon={<Check className="h-3.5 w-3.5" />}
      >
        Done
      </Button>
    ) : sshJob?.status === 'failed' ? (
      <>
        <Button variant="secondary" size="sm" onClick={onClose}>Close</Button>
        <Button variant="primary" size="sm" onClick={() => { setSshJob(null); setSshError(null); }}>
          Back &amp; retry
        </Button>
      </>
    ) : (
      <Button variant="secondary" size="sm" onClick={onClose}>Close</Button>
    );

  return (
    <Drawer
      open={open}
      onClose={onClose}
      title="Add Machine"
      description="Connect any Linux machine — cloud VM, workstation, or home server."
      size="lg"
      closeOnBackdrop={!isProvisioningRunning && !startingSsh}
      footer={drawerFooter}
    >
      <div className="space-y-5">
        {!sshJob && showLoopbackWarning && (
          <div className="flex items-start gap-2.5 rounded-lg border border-status-attention/35 bg-status-attention-soft px-3.5 py-2.5 text-[12px] leading-relaxed text-status-attention">
            <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0" />
            <p>
              Server is listening on localhost only. Start with{' '}
              <code className="font-mono text-[11.5px]">--listen 0.0.0.0:8090</code> or expose via a
              reverse proxy / VPN for remote machines.
            </p>
          </div>
        )}

        {/* Shared Server Address */}
        {!sshJob && (
          <Field
            label="Server address (reachable by the machine)"
            htmlFor="add-node-server-url"
            labelRight={loadingInfo ? 'Detecting…' : undefined}
          >
            {recommendedUrls.length > 0 && (
              <div className="mb-2 flex flex-wrap items-center gap-1.5">
                {recommendedUrls.map((rec) => {
                  const selected = normalizeHttpUrl(serverHttpUrl) === normalizeHttpUrl(rec.http_url);
                  return (
                    <button
                      key={`${rec.label}-${rec.http_url}`}
                      type="button"
                      onClick={() => {
                        urlTouchedRef.current = true;
                        setServerHttpUrl(rec.http_url);
                      }}
                      title={rec.http_url}
                      className={`inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-[11.5px] font-medium transition-colors cursor-pointer ${
                        selected
                          ? 'border-line-strong bg-elevated text-ink'
                          : 'border-line bg-surface text-ink-secondary hover:border-line-strong hover:text-ink'
                      }`}
                    >
                      <span>{rec.label}</span>
                      <span className="font-mono text-[10.5px] text-ink-muted">
                        {rec.http_url.replace(/^https?:\/\//, '')}
                      </span>
                    </button>
                  );
                })}
              </div>
            )}
            <Input
              id="add-node-server-url"
              type="url"
              mono
              value={serverHttpUrl}
              onChange={(e) => {
                urlTouchedRef.current = true;
                setServerHttpUrl(e.target.value);
              }}
              placeholder="https://litchi.example.com or http://10.0.0.5:8090"
            />
          </Field>
        )}

        {/* Method Switcher */}
        {sshAvailable && !sshJob && (
          <Tabs
            items={methodTabs}
            value={activeTab}
            onChange={setActiveTab}
            variant="segmented"
            size="md"
            ariaLabel="Setup method"
            className="w-full [&>button]:flex-1 [&>button]:justify-center"
          />
        )}

        {/* Shared Machine Settings (once for both methods) */}
        {!sshJob && (
          <div className="space-y-3">
            <Field label="Machine name" htmlFor="add-node-name" hint="Optional — defaults to hostname.">
              <Input
                id="add-node-name"
                type="text"
                value={nodeName}
                onChange={(e) => setNodeName(e.target.value)}
                placeholder="e.g. linux-worker-01"
              />
            </Field>

            <Disclosure title="Advanced options" summary={advParts.length > 0 ? advParts.join(' · ') : undefined}>
              <div className="space-y-3">
                <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                  <Field label="Tags" htmlFor="add-node-tags" hint="Comma-separated (optional)">
                    <Input
                      id="add-node-tags"
                      type="text"
                      mono
                      value={tagsInput}
                      onChange={(e) => setTagsInput(e.target.value)}
                      placeholder="gpu, arm64"
                    />
                  </Field>
                  <Field label="Storage limit (GB)" htmlFor="add-node-storage">
                    <Input
                      id="add-node-storage"
                      type="number"
                      mono
                      min={10}
                      step={10}
                      value={poolSizeGb}
                      onChange={(e) => setPoolSizeGb(e.target.value)}
                    />
                  </Field>
                </div>

                <label className="flex cursor-pointer items-start gap-2.5 rounded-md border border-line-subtle bg-surface px-3 py-2.5 text-[12.5px]">
                  <input
                    type="checkbox"
                    checked={skipBaseImage}
                    onChange={(e) => setSkipBaseImage(e.target.checked)}
                    className="mt-0.5 h-4 w-4 shrink-0 rounded border-line accent-accent"
                  />
                  <span className="min-w-0">
                    <span className="block font-medium text-ink">Skip VM image download during setup</span>
                    <span className="mt-0.5 block text-[11.5px] text-ink-muted">
                      Connect faster and download the VM image later from the machine card.
                    </span>
                  </span>
                </label>
              </div>
            </Disclosure>
          </div>
        )}

        {/* TAB 1: INSTALL SCRIPT */}
        {activeTab === 'curl' && (
          <div className="space-y-4">
            {enrollError && (
              <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12px] text-status-danger">
                {enrollError}
              </div>
            )}

            <form onSubmit={handleGenerateEnrollment}>
              <Button
                type="submit"
                variant="primary"
                size="md"
                loading={generatingEnroll}
                icon={<Terminal className="h-4 w-4" />}
                className="w-full"
              >
                {enrollment ? 'Regenerate install command' : 'Generate install command'}
              </Button>
            </form>

            {enrollment && (
              <div ref={enrollResultRef} className="space-y-3">
                <div data-theme="dark" className="overflow-hidden rounded-lg border border-line bg-canvas text-ink">
                  <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line-subtle bg-rail px-3 py-2">
                    <span className="text-[11.5px] font-medium text-ink-secondary">
                      Run on your Linux machine
                    </span>
                    <div className="flex items-center gap-2">
                      {countdown && (
                        <Badge tone={countdown.expired ? 'danger' : 'neutral'} size="sm" mono>
                          <Clock className="h-3 w-3" />
                          {countdown.expired ? 'Expired' : `Expires in ${countdown.label}`}
                        </Badge>
                      )}
                      <CopyButton value={enrollment.install_command} label="Copy" copiedLabel="Copied" size="xs" variant="secondary" />
                    </div>
                  </div>
                  <pre className="overflow-x-auto whitespace-pre-wrap break-all px-3.5 py-3 font-mono text-[12px] leading-relaxed text-ink select-all">
                    {enrollment.install_command}
                  </pre>
                </div>

                {detectedCurlNode ? (
                  <div className="flex items-center gap-3 rounded-lg border border-status-success/30 bg-status-success-soft px-3.5 py-3">
                    <CheckCircle2 className="h-4 w-4 shrink-0 text-status-success" />
                    <div className="min-w-0 flex-1">
                      <div className="text-[12.5px] font-semibold text-status-success">Connected!</div>
                      <div className="mt-0.5 truncate font-mono text-[11.5px] text-ink-secondary">
                        {detectedCurlNode.name}
                        {detectedCurlNode.capabilities?.arch ? ` · ${detectedCurlNode.capabilities.arch}` : ''}
                        {` · ${detectedCurlNode.capabilities?.cpu_cores ?? 0} vCPU · ${formatMemMB(detectedCurlNode.capabilities?.memory_total_mb)}`}
                      </div>
                    </div>
                  </div>
                ) : (
                  <div className="flex items-center justify-between gap-3 rounded-lg border border-line-subtle bg-rail/60 px-3.5 py-2.5">
                    <div className="flex items-center gap-2.5 text-[12.5px] text-ink-secondary">
                      <StatusDot tone="info" size="md" />
                      <span>Waiting for machine to connect…</span>
                    </div>
                    <Button variant="ghost" size="xs" onClick={onRefreshFleet} icon={<RefreshCw className="h-3 w-3" />}>
                      Check now
                    </Button>
                  </div>
                )}
              </div>
            )}
          </div>
        )}

        {/* TAB 2: SSH SETUP */}
        {activeTab === 'ssh' && (
          !sshJob ? (
            <form id="ssh-provision-form" onSubmit={handleStartSSHProvision} className="space-y-3.5 border-t border-line-subtle pt-4">
              {sshError && (
                <div className="rounded-lg border border-status-danger/30 bg-status-danger-soft px-3.5 py-2.5 text-[12px] text-status-danger">
                  {sshError}
                </div>
              )}

              <Field label="Host" htmlFor="ssh-host" required>
                <Input
                  id="ssh-host"
                  type="text"
                  required
                  mono
                  value={sshHost}
                  onChange={(e) => setSshHost(e.target.value)}
                  placeholder="e.g. 203.0.113.10 or linux-box"
                />
                {sshHosts.length > 0 && (
                  <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
                    <span className="font-mono text-[11px] text-ink-muted">~/.ssh/config:</span>
                    {sshHosts.map((alias) => (
                      <button
                        key={alias}
                        type="button"
                        onClick={() => setSshHost(alias)}
                        className={`rounded-md border px-2 py-0.5 font-mono text-[11px] transition-colors cursor-pointer ${
                          sshHost.trim() === alias
                            ? 'border-line-strong bg-elevated text-ink'
                            : 'border-line bg-surface text-ink-secondary hover:border-line-strong hover:text-ink'
                        }`}
                      >
                        {alias}
                      </button>
                    ))}
                  </div>
                )}
              </Field>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                <Field label="User" htmlFor="ssh-user" labelRight="Optional" className="sm:col-span-2">
                  <Input id="ssh-user" type="text" mono value={sshUser} onChange={(e) => setSshUser(e.target.value)} placeholder="root, ubuntu" />
                </Field>
                <Field label="Port" htmlFor="ssh-port">
                  <Input id="ssh-port" type="number" mono min={1} max={65535} value={sshPort} onChange={(e) => setSshPort(e.target.value)} />
                </Field>
              </div>

              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <Field label="SSH key" htmlFor="ssh-key">
                  <Select id="ssh-key" value={sshKeyChoice} onChange={(e) => setSshKeyChoice(e.target.value)} className="font-mono text-[12px]">
                    <option value="">Default (~/.ssh/config &amp; agent)</option>
                    {sshKeys.map((k) => (
                      <option key={k} value={k}>{k}</option>
                    ))}
                    <option value={CUSTOM_KEY_VALUE}>Custom path…</option>
                  </Select>
                  {sshKeyChoice === CUSTOM_KEY_VALUE && (
                    <Input
                      type="text"
                      mono
                      value={sshCustomKey}
                      onChange={(e) => setSshCustomKey(e.target.value)}
                      placeholder="~/.ssh/id_ed25519"
                      className="mt-2"
                    />
                  )}
                </Field>

                <Field label="Sudo password" htmlFor="ssh-sudo-password" labelRight="Optional" hint="Blank for root or passwordless sudo.">
                  <div className="relative">
                    <Input
                      id="ssh-sudo-password"
                      type={showSudoPassword ? 'text' : 'password'}
                      autoComplete="new-password"
                      mono
                      value={sudoPassword}
                      onChange={(e) => setSudoPassword(e.target.value)}
                      placeholder="••••••••"
                      className="pr-9"
                    />
                    <button
                      type="button"
                      onClick={() => setShowSudoPassword((v) => !v)}
                      className="absolute inset-y-0 right-0 flex items-center px-2.5 text-ink-muted transition-colors hover:text-ink cursor-pointer"
                      aria-label={showSudoPassword ? 'Hide password' : 'Show password'}
                    >
                      {showSudoPassword ? <EyeOff className="h-3.5 w-3.5" /> : <Eye className="h-3.5 w-3.5" />}
                    </button>
                  </div>
                </Field>
              </div>
            </form>
          ) : (
            <SshLiveView
              host={sshHost}
              job={sshJob}
              currentStepIndex={currentStepIndex}
              connectedNode={connectedSshNode}
            />
          )
        )}
      </div>
    </Drawer>
  );
}
