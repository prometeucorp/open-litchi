import { useEffect, useMemo, useRef, useState, type FormEvent } from 'react';
import {
  AlertTriangle,
  ArrowDown,
  Check,
  CheckCircle2,
  Clock,
  Copy,
  Eye,
  EyeOff,
  Globe,
  KeyRound,
  Loader2,
  Radio,
  RefreshCw,
  Rocket,
  Server,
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

type WizardTab = 'ssh' | 'curl';

const CUSTOM_KEY_VALUE = '__custom__';
const MAX_LOG_LINES = 2000;

const PROVISION_STEPS = [
  { id: 'connecting', label: 'Conectando' },
  { id: 'preflight', label: 'Preflight' },
  { id: 'incus', label: 'Incus & Rede' },
  { id: 'binaries', label: 'Binários' },
  { id: 'enroll', label: 'Pareamento' },
  { id: 'base-image', label: 'Imagem VM' },
  { id: 'online', label: 'Online!' },
] as const;

interface SSHJobViewState {
  jobId: string;
  status: SSHProvisionStatus;
  step: string;
  nodeId?: string;
  error?: string;
  logs: string[];
  transport: 'sse' | 'polling';
  skippedBaseImage: boolean;
}

interface EnrollmentBaseline {
  onlineIds: Set<string>;
  createdAtMs: number;
}

interface AddNodeModalProps {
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

function deriveWsUrl(httpUrl: string): string {
  const clean = normalizeHttpUrl(httpUrl);
  if (!clean) return '';
  if (clean.startsWith('https://')) {
    return `wss://${clean.slice('https://'.length)}/ws/node`;
  }
  if (clean.startsWith('http://')) {
    return `ws://${clean.slice('http://'.length)}/ws/node`;
  }
  return '';
}

function parseTagsCsv(raw: string): string[] {
  return raw
    .split(',')
    .map((t) => t.trim())
    .filter((t) => t.length > 0);
}

function resolveStepIndex(step: string, status: string): number {
  if (status === 'succeeded') return PROVISION_STEPS.length;
  const s = (step || '').toLowerCase().trim();
  if (s === '' || s === 'connecting' || s === 'connect') return 0;
  if (s === 'preflight') return 1;
  if (s === 'incus' || s === 'network' || s === 'incus_network') return 2;
  if (s === 'binaries' || s === 'download') return 3;
  if (s === 'enroll' || s === 'pairing' || s === 'systemd') return 4;
  if (s === 'base-image' || s === 'base_image' || s === 'image') return 5;
  if (s === 'waiting_online' || s === 'waiting-online' || s === 'online' || s === 'done') return 6;
  return -1;
}

function formatCountdown(expiresAtIso: string, nowMs: number): { label: string; expired: boolean } {
  const expMs = Date.parse(expiresAtIso);
  if (Number.isNaN(expMs)) return { label: '15m', expired: false };
  const diffSec = Math.floor((expMs - nowMs) / 1000);
  if (diffSec <= 0) {
    return { label: 'Expirado', expired: true };
  }
  const mins = Math.floor(diffSec / 60);
  const secs = diffSec % 60;
  if (mins > 0) {
    return { label: `${mins}m ${secs.toString().padStart(2, '0')}s`, expired: false };
  }
  return { label: `${secs}s`, expired: false };
}

async function copyTextToClipboard(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // Fallback below for non-HTTPS LAN origins
  }
  try {
    const el = document.createElement('textarea');
    el.value = text;
    el.setAttribute('readonly', '');
    el.style.position = 'fixed';
    el.style.opacity = '0';
    document.body.appendChild(el);
    el.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(el);
    return ok;
  } catch {
    return false;
  }
}

function logLineClass(line: string): string {
  const lower = line.toLowerCase();
  if (line.includes('==> [step:') || line.startsWith('==>')) {
    return 'text-emerald-400 font-semibold';
  }
  if (lower.includes('error') || lower.includes('erro:') || lower.includes('failed') || lower.includes('fatal')) {
    return 'text-rose-400';
  }
  if (lower.includes('warn') || lower.includes('aviso')) {
    return 'text-amber-300';
  }
  return 'text-zinc-300';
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

  const [activeTab, setActiveTab] = useState<WizardTab>(() =>
    initialServerInfo && !initialServerInfo.ssh_available ? 'curl' : 'ssh',
  );

  // Shared configuration fields (preserved across tab switches and 4s node polling)
  const [serverHttpUrl, setServerHttpUrl] = useState<string>(() => {
    const firstRec = initialServerInfo?.recommended_urls?.[0]?.http_url;
    return firstRec || initialServerInfo?.public_url || '';
  });
  const [nodeName, setNodeName] = useState('');
  const [tagsInput, setTagsInput] = useState('homelab,kvm');
  const [poolSizeGb, setPoolSizeGb] = useState('50');
  const [skipBaseImage, setSkipBaseImage] = useState(false);

  // SSH tab fields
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
  const [autoScrollLogs, setAutoScrollLogs] = useState(true);
  const [copiedLogs, setCopiedLogs] = useState(false);

  // Curl / Zero-NAT tab state
  const [generatingEnroll, setGeneratingEnroll] = useState(false);
  const [enrollError, setEnrollError] = useState<string | null>(null);
  const [enrollment, setEnrollment] = useState<NodeEnrollmentResponse | null>(null);
  const [enrollmentBaseline, setEnrollmentBaseline] = useState<EnrollmentBaseline | null>(null);
  const [copiedCmd, setCopiedCmd] = useState(false);

  // Stable refs so effects never reset user form inputs when polling updates props
  const tabTouchedRef = useRef(false);
  const urlTouchedRef = useRef(false);
  const lastStepIndexRef = useRef(0);
  const autoScrollRef = useRef(true);
  const logContainerRef = useRef<HTMLDivElement | null>(null);
  const modalBodyRef = useRef<HTMLDivElement | null>(null);
  const enrollmentResultRef = useRef<HTMLDivElement | null>(null);
  const onCloseRef = useRef(onClose);
  onCloseRef.current = onClose;
  const onRefreshFleetRef = useRef(onRefreshFleet);
  onRefreshFleetRef.current = onRefreshFleet;
  const onServerInfoLoadedRef = useRef(onServerInfoLoaded);
  onServerInfoLoadedRef.current = onServerInfoLoaded;

  const isProvisioningRunning = sshJob?.status === 'running';

  // Fetch fresh GET /api/v1/server/info on open (ONLY on [open] transition)
  useEffect(() => {
    if (!open) {
      // Clear sensitive password & transient state when closed
      setSudoPassword('');
      setShowSudoPassword(false);
      setSshError(null);
      setEnrollError(null);
      setCopiedCmd(false);
      setCopiedLogs(false);
      setSshJob(null);
      setEnrollment(null);
      setEnrollmentBaseline(null);
      tabTouchedRef.current = false;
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
        if (!tabTouchedRef.current) {
          setActiveTab(info.ssh_available ? 'ssh' : 'curl');
        }
        if (!urlTouchedRef.current) {
          const preferred =
            info.recommended_urls?.[0]?.http_url ||
            info.public_url ||
            window.location.origin;
          setServerHttpUrl(preferred);
        }
      })
      .catch(() => {
        if (cancelled) return;
        if (!urlTouchedRef.current) {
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

  // Escape key closes modal unless actively provisioning via SSH
  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape' && !isProvisioningRunning && !startingSsh) {
        onCloseRef.current();
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [open, isProvisioningRunning, startingSsh]);

  // Live SSE streaming with automatic 1.5s polling fallback for SSH provisioning jobs
  const activeJobId = sshJob?.jobId ?? null;
  useEffect(() => {
    if (!open || !activeJobId) return;

    let closed = false;
    let terminal = false;
    let pollTimer: number | null = null;
    let es: EventSource | null = null;

    const handleTerminal = (status: string) => {
      terminal = true;
      if (es) {
        es.close();
        es = null;
      }
      if (pollTimer !== null) {
        window.clearInterval(pollTimer);
        pollTimer = null;
      }
      if (status === 'succeeded') {
        onRefreshFleetRef.current();
      }
    };

    const pollOnce = async () => {
      if (closed || terminal) return;
      try {
        const snap = await api.getSSHProvisionJob(activeJobId);
        if (closed) return;
        const nextStatus: SSHProvisionStatus =
          snap.status === 'succeeded' || snap.status === 'failed' ? snap.status : 'running';
        setSshJob((prev) => {
          if (!prev || prev.jobId !== activeJobId) return prev;
          return {
            ...prev,
            status: nextStatus,
            step: snap.step || prev.step,
            nodeId: snap.node_id ?? prev.nodeId,
            error: snap.error ?? prev.error,
            logs: Array.isArray(snap.logs) ? snap.logs.slice(-MAX_LOG_LINES) : prev.logs,
            transport: 'polling',
          };
        });
        if (nextStatus === 'succeeded' || nextStatus === 'failed') {
          handleTerminal(nextStatus);
        }
      } catch {
        // Keep polling transiently if server momentarily drops
      }
    };

    const switchToPolling = () => {
      if (closed || terminal || pollTimer !== null) return;
      if (es) {
        es.close();
        es = null;
      }
      setSshJob((prev) =>
        prev && prev.jobId === activeJobId ? { ...prev, transport: 'polling' } : prev,
      );
      void pollOnce();
      pollTimer = window.setInterval(() => {
        void pollOnce();
      }, 1500);
    };

    if (typeof EventSource !== 'undefined') {
      try {
        const streamUrl = buildSSHProvisionStreamUrl(activeJobId);
        const source = new EventSource(streamUrl);
        es = source;

        source.addEventListener('log', (ev: MessageEvent) => {
          if (closed || typeof ev.data !== 'string') return;
          let line = ev.data;
          try {
            const parsed = JSON.parse(ev.data) as { line?: string };
            if (typeof parsed.line === 'string') {
              line = parsed.line;
            }
          } catch {
            // Treat as raw line
          }
          setSshJob((prev) => {
            if (!prev || prev.jobId !== activeJobId) return prev;
            const nextLogs =
              prev.logs.length >= MAX_LOG_LINES
                ? [...prev.logs.slice(-(MAX_LOG_LINES - 1)), line]
                : [...prev.logs, line];
            return { ...prev, logs: nextLogs, transport: 'sse' };
          });
        });

        source.addEventListener('status', (ev: MessageEvent) => {
          if (closed || typeof ev.data !== 'string') return;
          try {
            const parsed = JSON.parse(ev.data) as {
              status?: string;
              step?: string;
              node_id?: string;
              error?: string;
            };
            const nextStatus: SSHProvisionStatus =
              parsed.status === 'succeeded' || parsed.status === 'failed'
                ? parsed.status
                : 'running';
            setSshJob((prev) => {
              if (!prev || prev.jobId !== activeJobId) return prev;
              return {
                ...prev,
                status: nextStatus,
                step: parsed.step || prev.step,
                nodeId: parsed.node_id ?? prev.nodeId,
                error: parsed.error ?? prev.error,
                transport: 'sse',
              };
            });
            if (nextStatus === 'succeeded' || nextStatus === 'failed') {
              handleTerminal(nextStatus);
            }
          } catch {
            // Ignore malformed status event
          }
        });

        source.onerror = () => {
          if (closed || terminal) {
            source.close();
            return;
          }
          switchToPolling();
        };
      } catch {
        switchToPolling();
      }
    } else {
      switchToPolling();
    }

    return () => {
      closed = true;
      if (es) es.close();
      if (pollTimer !== null) window.clearInterval(pollTimer);
    };
  }, [open, activeJobId]);

  // Auto-scroll SSH log console when new lines arrive
  const sshLogsCount = sshJob?.logs.length ?? 0;
  useEffect(() => {
    if (!autoScrollRef.current || !logContainerRef.current) return;
    logContainerRef.current.scrollTop = logContainerRef.current.scrollHeight;
  }, [sshLogsCount]);

  // Auto-scroll generated Zero-NAT install command + live detector into view on generation
  const enrollmentId = enrollment?.id ?? null;
  useEffect(() => {
    if (!open || !enrollmentId) return;
    const scrollIntoViewNow = () => {
      if (enrollmentResultRef.current) {
        enrollmentResultRef.current.scrollIntoView({ behavior: 'auto', block: 'end' });
      } else if (modalBodyRef.current) {
        modalBodyRef.current.scrollTop = modalBodyRef.current.scrollHeight;
      }
    };
    scrollIntoViewNow();
    const raf = window.requestAnimationFrame(scrollIntoViewNow);
    return () => window.cancelAnimationFrame(raf);
  }, [open, enrollmentId]);

  // Track last valid step index for failure highlighting
  const currentStepIndex = useMemo(() => {
    if (!sshJob) return 0;
    const resolved = resolveStepIndex(sshJob.step, sshJob.status);
    if (resolved >= 0) {
      lastStepIndexRef.current = resolved;
      return resolved;
    }
    return lastStepIndexRef.current;
  }, [sshJob]);

  // Live connection detector for Tab 2 (Zero-NAT curl): pure derivation from `nodes`
  const detectedCurlNode = useMemo(() => {
    if (!enrollment || !enrollmentBaseline) return null;
    const targetName = enrollment.node_name?.trim().toLowerCase() || '';
    const candidates = nodes.filter((n) => {
      if (n.status !== 'online') return false;
      if (!enrollmentBaseline.onlineIds.has(n.id)) return true;
      if (targetName && n.name.trim().toLowerCase() === targetName) {
        const createdMs = n.created_at ? Date.parse(n.created_at) : Number.NaN;
        if (!Number.isNaN(createdMs) && createdMs >= enrollmentBaseline.createdAtMs - 10_000) {
          return true;
        }
      }
      return false;
    });
    if (candidates.length === 0) return null;
    if (targetName) {
      const exact = candidates.find((n) => n.name.trim().toLowerCase() === targetName);
      if (exact) return exact;
    }
    return candidates[0];
  }, [nodes, enrollment, enrollmentBaseline]);

  // Look up newly connected node details for SSH success banner
  const connectedSshNode = useMemo(() => {
    if (!sshJob?.nodeId) return null;
    return nodes.find((n) => n.id === sshJob.nodeId) ?? null;
  }, [nodes, sshJob?.nodeId]);

  if (!open) return null;

  const effectiveServerInfo = serverInfo ?? initialServerInfo ?? null;
  const recommendedUrls = Array.isArray(effectiveServerInfo?.recommended_urls)
    ? effectiveServerInfo.recommended_urls
    : [];
  const sshHosts = Array.isArray(effectiveServerInfo?.ssh_hosts)
    ? effectiveServerInfo.ssh_hosts
    : [];
  const sshKeys = Array.isArray(effectiveServerInfo?.ssh_keys)
    ? effectiveServerInfo.ssh_keys
    : [];
  const showLoopbackWarning = Boolean(
    effectiveServerInfo?.is_loopback_only && !effectiveServerInfo.public_url,
  );
  const derivedWs = deriveWsUrl(serverHttpUrl);

  const validateServerUrl = (): string | null => {
    const clean = normalizeHttpUrl(serverHttpUrl);
    if (!clean) {
      return 'Informe o endereço HTTP/HTTPS da Control Tower alcançável pelo homelab.';
    }
    if (!clean.startsWith('http://') && !clean.startsWith('https://')) {
      return 'O endereço da Control Tower deve começar com http:// ou https://.';
    }
    return null;
  };

  const handleStartSSHProvision = async (e: FormEvent) => {
    e.preventDefault();
    const urlErr = validateServerUrl();
    if (urlErr) {
      setSshError(urlErr);
      return;
    }
    const cleanHost = sshHost.trim();
    if (!cleanHost) {
      setSshError('Informe o Host ou Alias SSH do servidor Linux.');
      return;
    }

    const parsedPort = Number.parseInt(sshPort, 10);
    const parsedPool = Number.parseInt(poolSizeGb, 10);
    const identityFile =
      sshKeyChoice === CUSTOM_KEY_VALUE ? sshCustomKey.trim() : sshKeyChoice.trim();

    const req: ProvisionSSHRequest = {
      host: cleanHost,
      server_http_url: normalizeHttpUrl(serverHttpUrl),
      tags: parseTagsCsv(tagsInput),
      pool_size_gb: Number.isFinite(parsedPool) && parsedPool >= 10 ? parsedPool : 50,
      skip_base_image: skipBaseImage,
    };
    if (sshUser.trim()) req.user = sshUser.trim();
    if (Number.isFinite(parsedPort) && parsedPort > 0 && parsedPort <= 65535) {
      req.port = parsedPort;
    }
    if (identityFile) req.identity_file = identityFile;
    if (sudoPassword) req.sudo_password = sudoPassword;
    if (nodeName.trim()) req.node_name = nodeName.trim();

    setSshError(null);
    setStartingSsh(true);
    try {
      const res = await api.provisionSSH(req);
      // Clear sudo password from client state once submitted
      setSudoPassword('');
      setShowSudoPassword(false);
      lastStepIndexRef.current = 0;
      autoScrollRef.current = true;
      setAutoScrollLogs(true);
      setSshJob({
        jobId: res.job_id,
        status:
          res.status === 'succeeded' || res.status === 'failed' ? res.status : 'running',
        step: res.step || 'connecting',
        logs: [],
        transport: 'sse',
        skippedBaseImage: skipBaseImage,
      });
    } catch (err) {
      setSshError(err instanceof Error ? err.message : 'Falha ao iniciar provisionamento via SSH.');
    } finally {
      setStartingSsh(false);
    }
  };

  const handleGenerateEnrollment = async (e: FormEvent) => {
    e.preventDefault();
    const urlErr = validateServerUrl();
    if (urlErr) {
      setEnrollError(urlErr);
      return;
    }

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
      setCopiedCmd(false);
    } catch (err) {
      setEnrollError(
        err instanceof Error ? err.message : 'Falha ao gerar comando de instalação.',
      );
    } finally {
      setGeneratingEnroll(false);
    }
  };

  const handleCopyCommand = async () => {
    if (!enrollment?.install_command) return;
    const ok = await copyTextToClipboard(enrollment.install_command);
    if (ok) {
      setCopiedCmd(true);
      window.setTimeout(() => setCopiedCmd(false), 2500);
    }
  };

  const handleCopyLogs = async () => {
    if (!sshJob || sshJob.logs.length === 0) return;
    const ok = await copyTextToClipboard(sshJob.logs.join('\n'));
    if (ok) {
      setCopiedLogs(true);
      window.setTimeout(() => setCopiedLogs(false), 2000);
    }
  };

  const handleLogScroll = () => {
    const el = logContainerRef.current;
    if (!el) return;
    const nearBottom = el.scrollHeight - el.scrollTop - el.clientHeight < 36;
    autoScrollRef.current = nearBottom;
    setAutoScrollLogs(nearBottom);
  };

  const scrollToLogBottom = () => {
    const el = logContainerRef.current;
    if (!el) return;
    el.scrollTop = el.scrollHeight;
    autoScrollRef.current = true;
    setAutoScrollLogs(true);
  };

  const countdown = enrollment ? formatCountdown(enrollment.expires_at, nowMs) : null;

  return (
    <div
      className="fixed inset-0 z-50 flex items-center justify-center bg-black/75 p-4 backdrop-blur-sm"
      onClick={() => {
        if (!isProvisioningRunning && !startingSsh) onClose();
      }}
      role="dialog"
      aria-modal="true"
      aria-label="Adicionar Node"
    >
      <div
        className="flex max-h-[92vh] w-full max-w-3xl flex-col overflow-hidden rounded-xl border border-zinc-800 bg-[#0c0d10] shadow-2xl"
        onClick={(e) => e.stopPropagation()}
      >
        {/* Header */}
        <div className="flex items-center justify-between border-b border-zinc-800/90 px-5 py-4">
          <div className="flex items-center gap-2.5">
            <div className="flex h-8 w-8 items-center justify-center rounded-lg border border-emerald-500/35 bg-emerald-500/10 text-emerald-400">
              <Server className="h-4 w-4" />
            </div>
            <div>
              <h2 className="text-sm font-semibold text-zinc-100">Adicionar Node à Frota</h2>
              <p className="text-xs text-zinc-400">
                Pareie um homelab Linux, mini-PC ou VPS com Incus via túnel Zero-NAT.
              </p>
            </div>
          </div>
          <button
            type="button"
            onClick={onClose}
            className="rounded-md p-1.5 text-zinc-400 transition hover:bg-zinc-900 hover:text-zinc-200"
            aria-label="Fechar"
            title={
              isProvisioningRunning
                ? 'Fechar janela (o provisionamento continua no servidor)'
                : 'Fechar'
            }
          >
            <X className="h-4 w-4" />
          </button>
        </div>

        {/* Scrollable Body */}
        <div ref={modalBodyRef} className="flex-1 space-y-4 overflow-y-auto p-5">
          {/* Loopback Warning Callout */}
          {showLoopbackWarning && (
            <div className="flex items-start gap-2.5 rounded-lg border border-amber-500/40 bg-amber-500/10 px-3.5 py-3 text-xs text-amber-200">
              <AlertTriangle className="mt-0.5 h-4 w-4 shrink-0 text-amber-400" />
              <div className="space-y-1 leading-relaxed">
                <div className="font-semibold text-amber-100">
                  Control Tower ouvindo apenas em{' '}
                  <code className="font-mono">
                    {effectiveServerInfo?.listen_addr || '127.0.0.1'}
                  </code>
                </div>
                <p className="text-amber-200/90">
                  Máquinas remotas não conseguirão alcançar esta Torre. Reinicie o{' '}
                  <code className="rounded bg-amber-500/15 px-1 py-0.5 font-mono text-[11px]">
                    litchi-server
                  </code>{' '}
                  com{' '}
                  <code className="rounded bg-amber-500/15 px-1 py-0.5 font-mono text-[11px]">
                    --listen 0.0.0.0:8090
                  </code>{' '}
                  (ou exponha via{' '}
                  <code className="rounded bg-amber-500/15 px-1 py-0.5 font-mono text-[11px]">
                    tailscale serve
                  </code>
                  ) para conectar homelabs remotos.
                </p>
              </div>
            </div>
          )}

          {/* Control Tower Address Selector (hidden while SSH job is active to keep screen focused) */}
          {!sshJob && (
            <div className="space-y-2.5 rounded-lg border border-zinc-800/85 bg-zinc-950/60 p-3.5">
              <div className="flex flex-wrap items-center justify-between gap-2">
                <label
                  htmlFor="add-node-server-url"
                  className="flex items-center gap-1.5 text-xs font-medium text-zinc-200"
                >
                  <Globe className="h-3.5 w-3.5 text-emerald-400" />
                  Endereço da Control Tower (alcançável pelo Homelab)
                </label>
                {loadingInfo && (
                  <span className="inline-flex items-center gap-1 text-[11px] text-zinc-500">
                    <Loader2 className="h-3 w-3 animate-spin" />
                    Detectando rede…
                  </span>
                )}
              </div>

              {recommendedUrls.length > 0 && (
                <div className="flex flex-wrap items-center gap-1.5">
                  {recommendedUrls.map((rec) => {
                    const selected =
                      normalizeHttpUrl(serverHttpUrl) === normalizeHttpUrl(rec.http_url);
                    return (
                      <button
                        key={`${rec.label}-${rec.http_url}`}
                        type="button"
                        onClick={() => {
                          urlTouchedRef.current = true;
                          setServerHttpUrl(rec.http_url);
                        }}
                        title={rec.http_url}
                        className={`inline-flex items-center gap-1.5 rounded-md border px-2.5 py-1 text-[11px] font-medium transition ${
                          selected
                            ? 'border-emerald-500/50 bg-emerald-500/15 text-emerald-200'
                            : 'border-zinc-800 bg-zinc-900/90 text-zinc-300 hover:border-zinc-700 hover:text-zinc-100'
                        }`}
                      >
                        <Radio
                          className={`h-3 w-3 ${selected ? 'text-emerald-400' : 'text-zinc-500'}`}
                        />
                        <span>{rec.label}</span>
                        <span className="hidden font-mono text-[10px] text-zinc-400 sm:inline">
                          ({rec.http_url.replace(/^https?:\/\//, '')})
                        </span>
                      </button>
                    );
                  })}
                </div>
              )}

              <div>
                <input
                  id="add-node-server-url"
                  type="url"
                  value={serverHttpUrl}
                  onChange={(e) => {
                    urlTouchedRef.current = true;
                    setServerHttpUrl(e.target.value);
                  }}
                  placeholder="http://100.x.y.z:8090 ou https://torre.seu-tailnet.ts.net"
                  className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                />
                {derivedWs && (
                  <p className="mt-1 font-mono text-[10.5px] text-zinc-500">
                    Túnel outbound do node: <span className="text-zinc-400">{derivedWs}</span>
                  </p>
                )}
              </div>
            </div>
          )}

          {/* Mode Tabs */}
          <div className="grid grid-cols-1 gap-1.5 rounded-lg border border-zinc-800 bg-zinc-950 p-1 sm:grid-cols-2">
            <button
              type="button"
              disabled={isProvisioningRunning}
              onClick={() => {
                tabTouchedRef.current = true;
                setActiveTab('ssh');
              }}
              className={`flex items-center justify-center gap-2 rounded-md px-3 py-2 text-xs font-medium transition disabled:opacity-60 ${
                activeTab === 'ssh'
                  ? 'bg-emerald-500/15 text-emerald-200 ring-1 ring-emerald-500/40'
                  : 'text-zinc-400 hover:bg-zinc-900/70 hover:text-zinc-200'
              }`}
            >
              <Rocket className="h-3.5 w-3.5 shrink-0" />
              <span>Instalar via SSH (1 clique)</span>
              <span className="rounded bg-zinc-900/90 px-1.5 py-0.5 font-mono text-[9.5px] text-zinc-400">
                Direto da Tela
              </span>
            </button>

            <button
              type="button"
              disabled={isProvisioningRunning}
              onClick={() => {
                tabTouchedRef.current = true;
                setActiveTab('curl');
              }}
              className={`flex items-center justify-center gap-2 rounded-md px-3 py-2 text-xs font-medium transition disabled:opacity-60 ${
                activeTab === 'curl'
                  ? 'bg-emerald-500/15 text-emerald-200 ring-1 ring-emerald-500/40'
                  : 'text-zinc-400 hover:bg-zinc-900/70 hover:text-zinc-200'
              }`}
            >
              <Terminal className="h-3.5 w-3.5 shrink-0" />
              <span>Comando Rápido (Zero-NAT)</span>
              <span className="rounded bg-zinc-900/90 px-1.5 py-0.5 font-mono text-[9.5px] text-zinc-400">
                curl | bash
              </span>
            </button>
          </div>

          {/* TAB 1: SSH ONE-CLICK PROVISIONING */}
          {activeTab === 'ssh' && (
            <>
              {!sshJob ? (
                <form id="ssh-provision-form" onSubmit={handleStartSSHProvision} className="space-y-4">
                  {effectiveServerInfo && !effectiveServerInfo.ssh_available && (
                    <div className="flex items-start gap-2 rounded-lg border border-amber-500/35 bg-amber-500/10 px-3 py-2.5 text-xs text-amber-200">
                      <AlertTriangle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-amber-400" />
                      <span>
                        Cliente <code className="font-mono">ssh</code> não encontrado no servidor da
                        Control Tower. Use a aba{' '}
                        <button
                          type="button"
                          onClick={() => {
                            tabTouchedRef.current = true;
                            setActiveTab('curl');
                          }}
                          className="font-semibold underline hover:text-amber-100"
                        >
                          Comando Rápido (Zero-NAT)
                        </button>{' '}
                        para instalar manualmente.
                      </span>
                    </div>
                  )}

                  {sshError && (
                    <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-200">
                      {sshError}
                    </div>
                  )}

                  {/* SSH Target Section */}
                  <div className="space-y-3 rounded-lg border border-zinc-800/80 bg-zinc-950/60 p-3.5">
                    <div className="text-[11px] font-semibold uppercase tracking-wider text-zinc-400">
                      Conexão SSH ao Homelab / VPS
                    </div>

                    {/* Host / Alias + suggestions */}
                    <div>
                      <label
                        htmlFor="ssh-host"
                        className="mb-1 block text-xs font-medium text-zinc-300"
                      >
                        Host / Alias SSH <span className="text-rose-400">*</span>
                      </label>
                      <input
                        id="ssh-host"
                        type="text"
                        required
                        value={sshHost}
                        onChange={(e) => setSshHost(e.target.value)}
                        placeholder="ex: vps, 192.168.1.50 ou homelab.tailnet.ts.net"
                        className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                      />
                      {sshHosts.length > 0 && (
                        <div className="mt-2 flex flex-wrap items-center gap-1.5">
                          <span className="text-[10.5px] text-zinc-500">
                            ~/.ssh/config:
                          </span>
                          {sshHosts.map((alias) => (
                            <button
                              key={alias}
                              type="button"
                              onClick={() => setSshHost(alias)}
                              className={`rounded border px-2 py-0.5 font-mono text-[10.5px] transition ${
                                sshHost.trim() === alias
                                  ? 'border-emerald-500/50 bg-emerald-500/15 text-emerald-300'
                                  : 'border-zinc-800 bg-zinc-900 text-zinc-300 hover:border-zinc-700 hover:text-zinc-100'
                              }`}
                            >
                              {alias}
                            </button>
                          ))}
                        </div>
                      )}
                    </div>

                    {/* User & Port */}
                    <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                      <div className="sm:col-span-2">
                        <label
                          htmlFor="ssh-user"
                          className="mb-1 block text-xs font-medium text-zinc-300"
                        >
                          Usuário <span className="text-zinc-500">(opcional se já no alias)</span>
                        </label>
                        <input
                          id="ssh-user"
                          type="text"
                          value={sshUser}
                          onChange={(e) => setSshUser(e.target.value)}
                          placeholder="ex: root, ubuntu, operator"
                          className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                        />
                      </div>

                      <div>
                        <label
                          htmlFor="ssh-port"
                          className="mb-1 block text-xs font-medium text-zinc-300"
                        >
                          Porta
                        </label>
                        <input
                          id="ssh-port"
                          type="number"
                          min={1}
                          max={65535}
                          value={sshPort}
                          onChange={(e) => setSshPort(e.target.value)}
                          className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 tabular-nums focus:border-emerald-500/60 focus:outline-none"
                        />
                      </div>
                    </div>

                    {/* SSH Identity Key */}
                    <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                      <div>
                        <label
                          htmlFor="ssh-key"
                          className="mb-1 flex items-center gap-1 text-xs font-medium text-zinc-300"
                        >
                          <KeyRound className="h-3 w-3 text-zinc-400" />
                          Chave SSH
                        </label>
                        <select
                          id="ssh-key"
                          value={sshKeyChoice}
                          onChange={(e) => setSshKeyChoice(e.target.value)}
                          className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-2 font-mono text-xs text-zinc-100 focus:border-emerald-500/60 focus:outline-none"
                        >
                          <option value="">Padrão (~/.ssh/config &amp; agent)</option>
                          {sshKeys.map((k) => (
                            <option key={k} value={k}>
                              {k}
                            </option>
                          ))}
                          <option value={CUSTOM_KEY_VALUE}>Informar caminho manualmente…</option>
                        </select>
                        {sshKeyChoice === CUSTOM_KEY_VALUE && (
                          <input
                            type="text"
                            value={sshCustomKey}
                            onChange={(e) => setSshCustomKey(e.target.value)}
                            placeholder="~/.ssh/id_ed25519"
                            className="mt-2 w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-1.5 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                          />
                        )}
                      </div>

                      {/* Sudo Password */}
                      <div>
                        <label
                          htmlFor="ssh-sudo-password"
                          className="mb-1 block text-xs font-medium text-zinc-300"
                        >
                          Senha sudo <span className="text-zinc-500">(opcional)</span>
                        </label>
                        <div className="relative">
                          <input
                            id="ssh-sudo-password"
                            type={showSudoPassword ? 'text' : 'password'}
                            autoComplete="new-password"
                            value={sudoPassword}
                            onChange={(e) => setSudoPassword(e.target.value)}
                            placeholder="••••••••"
                            className="w-full rounded-md border border-zinc-800 bg-zinc-900 py-2 pl-3 pr-9 font-mono text-xs text-zinc-100 placeholder:text-zinc-600 focus:border-emerald-500/60 focus:outline-none"
                          />
                          <button
                            type="button"
                            onClick={() => setShowSudoPassword((v) => !v)}
                            className="absolute inset-y-0 right-0 flex items-center px-2.5 text-zinc-500 hover:text-zinc-300"
                            aria-label={showSudoPassword ? 'Ocultar senha' : 'Mostrar senha'}
                          >
                            {showSudoPassword ? (
                              <EyeOff className="h-3.5 w-3.5" />
                            ) : (
                              <Eye className="h-3.5 w-3.5" />
                            )}
                          </button>
                        </div>
                        <p className="mt-1 text-[10.5px] leading-snug text-zinc-500">
                          Deixe em branco se o usuário já tem sudo sem senha ou for root.
                        </p>
                      </div>
                    </div>
                  </div>

                  {/* Node Options */}
                  <div className="space-y-3 rounded-lg border border-zinc-800/80 bg-zinc-950/60 p-3.5">
                    <div className="text-[11px] font-semibold uppercase tracking-wider text-zinc-400">
                      Configuração do Node
                    </div>

                    <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                      <div>
                        <label
                          htmlFor="ssh-node-name"
                          className="mb-1 block text-xs font-medium text-zinc-300"
                        >
                          Nome do Node
                        </label>
                        <input
                          id="ssh-node-name"
                          type="text"
                          value={nodeName}
                          onChange={(e) => setNodeName(e.target.value)}
                          placeholder="ex: homelab-01 (opcional)"
                          className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                        />
                      </div>

                      <div>
                        <label
                          htmlFor="ssh-node-tags"
                          className="mb-1 block text-xs font-medium text-zinc-300"
                        >
                          Tags
                        </label>
                        <input
                          id="ssh-node-tags"
                          type="text"
                          value={tagsInput}
                          onChange={(e) => setTagsInput(e.target.value)}
                          placeholder="homelab,kvm"
                          className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                        />
                      </div>

                      <div>
                        <label
                          htmlFor="ssh-pool-size"
                          className="mb-1 block text-xs font-medium text-zinc-300"
                        >
                          Pool Incus (GB)
                        </label>
                        <input
                          id="ssh-pool-size"
                          type="number"
                          min={10}
                          step={10}
                          value={poolSizeGb}
                          onChange={(e) => setPoolSizeGb(e.target.value)}
                          className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 tabular-nums focus:border-emerald-500/60 focus:outline-none"
                        />
                      </div>
                    </div>

                    <label className="flex cursor-pointer items-center justify-between gap-3 rounded-md border border-zinc-800/80 bg-zinc-900/50 px-3 py-2.5 transition hover:border-zinc-700">
                      <div>
                        <div className="text-xs font-medium text-zinc-200">
                          Pular imagem base agora (instalar depois)
                        </div>
                        <div className="text-[11px] text-zinc-500">
                          Finaliza o pareamento rapidamente; você pode baixar/compilar a imagem VM
                          pelo card do node depois.
                        </div>
                      </div>
                      <input
                        type="checkbox"
                        checked={skipBaseImage}
                        onChange={(e) => setSkipBaseImage(e.target.checked)}
                        className="h-4 w-4 shrink-0 rounded border-zinc-700 bg-zinc-900 accent-emerald-500"
                      />
                    </label>
                  </div>
                </form>
              ) : (
                /* SSH Live Provisioning Progress & Console */
                <div className="space-y-4">
                  {/* Visual Stepper */}
                  <div className="rounded-lg border border-zinc-800/85 bg-zinc-950/70 p-4">
                    <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
                      <div className="flex items-center gap-2 text-xs font-semibold text-zinc-100">
                        {sshJob.status === 'running' ? (
                          <Loader2 className="h-3.5 w-3.5 animate-spin text-emerald-400" />
                        ) : sshJob.status === 'succeeded' ? (
                          <CheckCircle2 className="h-3.5 w-3.5 text-emerald-400" />
                        ) : (
                          <XCircle className="h-3.5 w-3.5 text-rose-400" />
                        )}
                        <span>
                          {sshJob.status === 'running'
                            ? `Provisionando ${sshHost}…`
                            : sshJob.status === 'succeeded'
                              ? `Provisionamento concluído em ${sshHost}`
                              : `Falha ao provisionar ${sshHost}`}
                        </span>
                      </div>
                      <span className="inline-flex items-center gap-1.5 rounded-full border border-zinc-800 bg-zinc-900 px-2 py-0.5 font-mono text-[10px] text-zinc-400">
                        <span
                          className={`h-1.5 w-1.5 rounded-full ${
                            sshJob.status === 'running'
                              ? sshJob.transport === 'sse'
                                ? 'bg-emerald-400 animate-pulse'
                                : 'bg-sky-400 animate-pulse'
                              : sshJob.status === 'succeeded'
                                ? 'bg-emerald-400'
                                : 'bg-rose-400'
                          }`}
                        />
                        {sshJob.status === 'running'
                          ? sshJob.transport === 'sse'
                            ? 'SSE ao vivo'
                            : 'Polling (1.5s)'
                          : sshJob.status}
                      </span>
                    </div>

                    <div className="grid grid-cols-2 gap-2 sm:grid-cols-7">
                      {PROVISION_STEPS.map((st, idx) => {
                        const isSkippedBase =
                          st.id === 'base-image' &&
                          sshJob.skippedBaseImage &&
                          currentStepIndex > idx;
                        const isDone =
                          sshJob.status === 'succeeded' ||
                          (currentStepIndex > idx && !isSkippedBase);
                        const isFailed = sshJob.status === 'failed' && currentStepIndex === idx;
                        const isActive = sshJob.status === 'running' && currentStepIndex === idx;

                        return (
                          <div
                            key={st.id}
                            className={`flex flex-col items-center rounded-lg border px-1.5 py-2 text-center transition ${
                              isFailed
                                ? 'border-rose-500/50 bg-rose-500/10'
                                : isActive
                                  ? 'border-emerald-500/50 bg-emerald-500/10'
                                  : isDone
                                    ? 'border-emerald-500/25 bg-emerald-500/[0.04]'
                                    : 'border-zinc-800/70 bg-zinc-900/40'
                            }`}
                          >
                            <div
                              className={`flex h-6 w-6 items-center justify-center rounded-full text-[10px] font-semibold ${
                                isFailed
                                  ? 'bg-rose-500/20 text-rose-300'
                                  : isDone
                                    ? 'bg-emerald-500/20 text-emerald-300'
                                    : isActive
                                      ? 'bg-emerald-500/20 text-emerald-300'
                                      : 'bg-zinc-800 text-zinc-500'
                              }`}
                            >
                              {isFailed ? (
                                <X className="h-3.5 w-3.5" />
                              ) : isDone ? (
                                <Check className="h-3.5 w-3.5" />
                              ) : isActive ? (
                                <Loader2 className="h-3.5 w-3.5 animate-spin" />
                              ) : (
                                idx + 1
                              )}
                            </div>
                            <span
                              className={`mt-1.5 text-[10.5px] font-medium leading-tight ${
                                isFailed
                                  ? 'text-rose-200'
                                  : isDone || isActive
                                    ? 'text-zinc-100'
                                    : 'text-zinc-500'
                              }`}
                            >
                              {st.label}
                            </span>
                            {isSkippedBase && (
                              <span className="mt-0.5 text-[9px] text-zinc-500">(pulada)</span>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  </div>

                  {/* Real-time Log Console */}
                  <div className="relative overflow-hidden rounded-lg border border-zinc-800 bg-[#060709]">
                    <div className="flex items-center justify-between border-b border-zinc-800/80 bg-zinc-950/90 px-3 py-1.5">
                      <span className="flex items-center gap-1.5 font-mono text-[10.5px] text-zinc-400">
                        <Terminal className="h-3 w-3 text-emerald-400" />
                        Logs de provisionamento ({sshJob.logs.length}{' '}
                        {sshJob.logs.length === 1 ? 'linha' : 'linhas'})
                      </span>
                      <button
                        type="button"
                        onClick={() => void handleCopyLogs()}
                        disabled={sshJob.logs.length === 0}
                        className="inline-flex items-center gap-1 rounded px-2 py-0.5 text-[10.5px] text-zinc-400 transition hover:bg-zinc-800 hover:text-zinc-200 disabled:opacity-40"
                      >
                        {copiedLogs ? (
                          <>
                            <Check className="h-3 w-3 text-emerald-400" />
                            Copiado
                          </>
                        ) : (
                          <>
                            <Copy className="h-3 w-3" />
                            Copiar logs
                          </>
                        )}
                      </button>
                    </div>

                    <div
                      ref={logContainerRef}
                      onScroll={handleLogScroll}
                      className="h-64 overflow-y-auto p-3 font-mono text-[11px] leading-relaxed"
                    >
                      {sshJob.logs.length === 0 ? (
                        <div className="flex items-center gap-2 text-zinc-500">
                          <Loader2 className="h-3.5 w-3.5 animate-spin" />
                          Estabelecendo sessão SSH e aguardando saída do instalador…
                        </div>
                      ) : (
                        sshJob.logs.map((line, idx) => (
                          <div
                            key={idx}
                            className={`whitespace-pre-wrap break-all ${logLineClass(line)}`}
                          >
                            {line || '\u00a0'}
                          </div>
                        ))
                      )}
                    </div>

                    {!autoScrollLogs && sshJob.logs.length > 0 && (
                      <button
                        type="button"
                        onClick={scrollToLogBottom}
                        className="absolute bottom-3 right-3 inline-flex items-center gap-1 rounded-full border border-zinc-700 bg-zinc-900/95 px-2.5 py-1 text-[10.5px] font-medium text-zinc-200 shadow-lg transition hover:border-emerald-500/50 hover:text-emerald-300"
                      >
                        <ArrowDown className="h-3 w-3" />
                        Seguir logs
                      </button>
                    )}
                  </div>

                  {/* Success Banner */}
                  {sshJob.status === 'succeeded' && (
                    <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-4 py-3">
                      <div className="flex items-start gap-2.5">
                        <CheckCircle2 className="mt-0.5 h-5 w-5 shrink-0 text-emerald-400" />
                        <div>
                          <div className="text-xs font-semibold text-emerald-200">
                            Node conectado e online na Frota!
                          </div>
                          <div className="mt-0.5 font-mono text-[11px] text-emerald-300/80">
                            {connectedSshNode
                              ? `${connectedSshNode.name} (${connectedSshNode.id}) • ${connectedSshNode.capabilities?.cpu_cores ?? 0} vCPU • ${formatMemMB(connectedSshNode.capabilities?.memory_total_mb)}`
                              : sshJob.nodeId
                                ? `ID do node: ${sshJob.nodeId}`
                                : 'Pronto para provisionar sessões isoladas.'}
                          </div>
                        </div>
                      </div>
                      <button
                        type="button"
                        onClick={() => {
                          onRefreshFleet();
                          onClose();
                        }}
                        className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
                      >
                        <Check className="h-3.5 w-3.5 stroke-[2.5]" />
                        Concluir
                      </button>
                    </div>
                  )}

                  {/* Failure Banner */}
                  {sshJob.status === 'failed' && (
                    <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-rose-500/40 bg-rose-500/10 px-4 py-3">
                      <div className="flex items-start gap-2.5 min-w-0 flex-1">
                        <XCircle className="mt-0.5 h-5 w-5 shrink-0 text-rose-400" />
                        <div className="min-w-0">
                          <div className="text-xs font-semibold text-rose-200">
                            Provisionamento interrompido
                          </div>
                          <div className="mt-0.5 break-words text-[11px] text-rose-200/85">
                            {sshJob.error ||
                              'Verifique os logs acima, a conectividade SSH e as permissões sudo.'}
                          </div>
                        </div>
                      </div>
                      <button
                        type="button"
                        onClick={() => {
                          setSshJob(null);
                          setSshError(null);
                        }}
                        className="inline-flex items-center gap-1.5 rounded-lg border border-rose-500/40 bg-zinc-900 px-3 py-1.5 text-xs font-medium text-rose-200 transition hover:bg-rose-500/15"
                      >
                        Voltar e tentar novamente
                      </button>
                    </div>
                  )}
                </div>
              )}
            </>
          )}

          {/* TAB 2: ZERO-NAT CURL | BASH COMMAND */}
          {activeTab === 'curl' && (
            <div className="space-y-4">
              {enrollError && (
                <div className="rounded-lg border border-rose-500/40 bg-rose-500/10 px-3.5 py-2.5 text-xs text-rose-200">
                  {enrollError}
                </div>
              )}

              <form
                id="curl-enroll-form"
                onSubmit={handleGenerateEnrollment}
                className="space-y-3 rounded-lg border border-zinc-800/80 bg-zinc-950/60 p-3.5"
              >
                <div className="text-[11px] font-semibold uppercase tracking-wider text-zinc-400">
                  Parâmetros do Node
                </div>

                <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                  <div>
                    <label
                      htmlFor="curl-node-name"
                      className="mb-1 block text-xs font-medium text-zinc-300"
                    >
                      Nome do Node
                    </label>
                    <input
                      id="curl-node-name"
                      type="text"
                      value={nodeName}
                      onChange={(e) => setNodeName(e.target.value)}
                      placeholder="ex: homelab-01 (opcional)"
                      className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>

                  <div>
                    <label
                      htmlFor="curl-node-tags"
                      className="mb-1 block text-xs font-medium text-zinc-300"
                    >
                      Tags
                    </label>
                    <input
                      id="curl-node-tags"
                      type="text"
                      value={tagsInput}
                      onChange={(e) => setTagsInput(e.target.value)}
                      placeholder="homelab,kvm"
                      className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 placeholder:text-zinc-500 focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>

                  <div>
                    <label
                      htmlFor="curl-pool-size"
                      className="mb-1 block text-xs font-medium text-zinc-300"
                    >
                      Pool Incus (GB)
                    </label>
                    <input
                      id="curl-pool-size"
                      type="number"
                      min={10}
                      step={10}
                      value={poolSizeGb}
                      onChange={(e) => setPoolSizeGb(e.target.value)}
                      className="w-full rounded-md border border-zinc-800 bg-zinc-900 px-3 py-2 font-mono text-xs text-zinc-100 tabular-nums focus:border-emerald-500/60 focus:outline-none"
                    />
                  </div>
                </div>

                <label className="flex cursor-pointer items-center justify-between gap-3 rounded-md border border-zinc-800/80 bg-zinc-900/50 px-3 py-2.5 transition hover:border-zinc-700">
                  <div>
                    <div className="text-xs font-medium text-zinc-200">
                      Pular imagem base agora (instalar depois)
                    </div>
                    <div className="text-[11px] text-zinc-500">
                      Ideal para testar a conexão rapidamente e baixar a imagem VM posteriormente.
                    </div>
                  </div>
                  <input
                    type="checkbox"
                    checked={skipBaseImage}
                    onChange={(e) => setSkipBaseImage(e.target.checked)}
                    className="h-4 w-4 shrink-0 rounded border-zinc-700 bg-zinc-900 accent-emerald-500"
                  />
                </label>

                <div className="flex items-center justify-end pt-1">
                  <button
                    type="submit"
                    disabled={generatingEnroll}
                    className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
                  >
                    {generatingEnroll ? (
                      <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    ) : (
                      <Terminal className="h-3.5 w-3.5" />
                    )}
                    {enrollment ? 'Gerar Novo Comando' : 'Gerar Comando de Instalação'}
                  </button>
                </div>
              </form>

              {/* Generated Install Command & Live Connection Detector */}
              {enrollment && (
                <div ref={enrollmentResultRef} className="space-y-3 scroll-mb-5">
                  <div className="overflow-hidden rounded-lg border border-zinc-800 bg-[#060709]">
                    <div className="flex flex-wrap items-center justify-between gap-2 border-b border-zinc-800/80 bg-zinc-950/90 px-3.5 py-2">
                      <div className="flex items-center gap-2 text-[11px] text-zinc-400">
                        <Terminal className="h-3.5 w-3.5 text-emerald-400" />
                        <span>Execute no terminal do servidor Linux (Ubuntu / Debian):</span>
                      </div>
                      <div className="flex items-center gap-2">
                        {countdown && (
                          <span
                            className={`inline-flex items-center gap-1 rounded-full border px-2 py-0.5 font-mono text-[10px] tabular-nums ${
                              countdown.expired
                                ? 'border-rose-500/40 bg-rose-500/10 text-rose-300'
                                : 'border-zinc-800 bg-zinc-900 text-zinc-300'
                            }`}
                          >
                            <Clock className="h-2.5 w-2.5" />
                            {countdown.expired ? 'Token expirado' : `Expira em ${countdown.label}`}
                          </span>
                        )}
                        <button
                          type="button"
                          onClick={() => void handleCopyCommand()}
                          className={`inline-flex items-center gap-1 rounded-md border px-2.5 py-1 text-[11px] font-medium transition ${
                            copiedCmd
                              ? 'border-emerald-500/50 bg-emerald-500/15 text-emerald-300'
                              : 'border-zinc-700 bg-zinc-900 text-zinc-200 hover:border-emerald-500/50 hover:text-emerald-300'
                          }`}
                        >
                          {copiedCmd ? (
                            <>
                              <Check className="h-3 w-3" />
                              Copiado!
                            </>
                          ) : (
                            <>
                              <Copy className="h-3 w-3" />
                              Copiar
                            </>
                          )}
                        </button>
                      </div>
                    </div>

                    <pre className="overflow-x-auto whitespace-pre-wrap break-all p-3.5 font-mono text-[11.5px] leading-relaxed text-emerald-300 select-all">
                      {enrollment.install_command}
                    </pre>
                  </div>

                  {/* Live Connection Detector */}
                  {detectedCurlNode ? (
                    <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-emerald-500/40 bg-emerald-500/10 px-4 py-3">
                      <div className="flex items-start gap-2.5">
                        <CheckCircle2 className="mt-0.5 h-5 w-5 shrink-0 text-emerald-400" />
                        <div>
                          <div className="text-xs font-semibold text-emerald-200">
                            Node conectado com sucesso!
                          </div>
                          <div className="mt-0.5 font-mono text-[11px] text-emerald-300/85">
                            {detectedCurlNode.name} ({detectedCurlNode.id})
                            {detectedCurlNode.capabilities?.arch
                              ? ` • ${detectedCurlNode.capabilities.arch}`
                              : ''}
                            {' • '}
                            {detectedCurlNode.capabilities?.cpu_cores ?? 0} vCPU •{' '}
                            {formatMemMB(detectedCurlNode.capabilities?.memory_total_mb)}
                          </div>
                        </div>
                      </div>
                      <button
                        type="button"
                        onClick={onClose}
                        className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400"
                      >
                        <Check className="h-3.5 w-3.5 stroke-[2.5]" />
                        Concluir
                      </button>
                    </div>
                  ) : (
                    <div className="flex flex-wrap items-center justify-between gap-3 rounded-lg border border-sky-500/30 bg-sky-500/[0.06] px-4 py-3">
                      <div className="flex items-center gap-2.5">
                        <span className="relative flex h-2.5 w-2.5 shrink-0">
                          <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-sky-400 opacity-75" />
                          <span className="relative inline-flex h-2.5 w-2.5 rounded-full bg-sky-400" />
                        </span>
                        <div>
                          <div className="text-xs font-medium text-sky-200">
                            Aguardando conexão do homelab…
                          </div>
                          <div className="text-[11px] text-zinc-400">
                            Token de uso único. Assim que o daemon conectar, este painel confirma
                            automaticamente.
                          </div>
                        </div>
                      </div>
                      <button
                        type="button"
                        onClick={onRefreshFleet}
                        className="inline-flex items-center gap-1.5 rounded-md border border-zinc-800 bg-zinc-900 px-2.5 py-1 text-[11px] font-medium text-zinc-300 transition hover:border-zinc-700 hover:text-zinc-100"
                      >
                        <RefreshCw className="h-3 w-3" />
                        Verificar agora
                      </button>
                    </div>
                  )}
                </div>
              )}
            </div>
          )}
        </div>

        {/* Sticky Footer */}
        <div className="flex shrink-0 items-center justify-between gap-2.5 border-t border-zinc-800/80 bg-[#0b0c0f] px-5 py-3.5">
          <div className="text-[11px] text-zinc-500">
            {activeTab === 'ssh' && !sshJob
              ? 'Instala Incus, firewall seguro, binários e pareia automaticamente.'
              : activeTab === 'curl'
                ? 'Sem necessidade de abrir portas no roteador (túnel WebSocket outbound).'
                : sshJob?.status === 'running'
                  ? 'Não feche a Control Tower durante o provisionamento inicial.'
                  : ''}
          </div>
          <div className="flex items-center gap-2">
            <button
              type="button"
              onClick={onClose}
              className="rounded-lg border border-zinc-800 px-3.5 py-2 text-xs font-medium text-zinc-300 transition hover:bg-zinc-900"
            >
              {sshJob?.status === 'succeeded' || detectedCurlNode ? 'Fechar' : 'Cancelar'}
            </button>

            {activeTab === 'ssh' && !sshJob && (
              <button
                type="submit"
                form="ssh-provision-form"
                disabled={startingSsh || !sshHost.trim() || !serverHttpUrl.trim()}
                className="inline-flex items-center gap-1.5 rounded-lg bg-emerald-500 px-4 py-2 text-xs font-semibold text-zinc-950 transition hover:bg-emerald-400 disabled:opacity-50"
              >
                {startingSsh ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                ) : (
                  <Rocket className="h-3.5 w-3.5" />
                )}
                Conectar e Provisionar
              </button>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
