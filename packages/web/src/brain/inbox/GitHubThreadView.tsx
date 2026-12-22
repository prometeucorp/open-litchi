import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  Activity,
  AlertCircle,
  ArrowLeft,
  ArrowUpDown,
  Bot,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  CircleDot,
  ExternalLink,
  FileCode2,
  FileText,
  GitBranch,
  GitCommitHorizontal,
  Github,
  GitMerge,
  GitPullRequest,
  GitPullRequestClosed,
  Loader2,
  MessageSquare,
  MoreHorizontal,
  Play,
  Plus,
  RefreshCw,
  Slash,
  Sparkles,
  Trash2,
  XCircle,
} from 'lucide-react';
import { Button } from '../../shared/components/ui';
import { brainApi } from '../api';
import { JevSignalGrid } from '../components/JevSignalGrid';
import { authorInitials, formatReactionEmoji } from '../format';
import {
  decodeHtmlEntities,
  GitHubMarkdown,
  sanitizeSafeLinkUrl,
} from './GitHubMarkdown';
import {
  getEffectiveWorkspacePhase,
  isSafeExternalUrl,
  LiveWorkspaceRunCard,
} from './LiveWorkspaceRunCard';
import type {
  BrainProjectOption,
  BrainWorkspaceLiveStatus,
  FlowRun,
  GitHubCICheck,
  IncomingThread,
  ThreadDetailResponse,
  ThreadMessage,
  ThreadWorkspace,
} from '../types';

export interface GitHubThreadViewProps {
  thread: IncomingThread;
  messages: ThreadMessage[] | null;
  detailLoading: boolean;
  hydrating: boolean;
  processingThread: boolean;
  latestRun: FlowRun | null;
  workspaceLink: ThreadWorkspace | null;
  liveWorkspaceStatus: BrainWorkspaceLiveStatus | null;
  projects: BrainProjectOption[];
  nowMs: number;
  onBack: () => void;
  onRefreshThread: () => void | Promise<void>;
  onProcessThread: () => void | Promise<void>;
  onSimulateInCanvas: (threadId: string, flowId?: string | null) => void;
  onDeleteThread?: (threadId: string) => void | Promise<void>;
  onOpenEnvironment?: (envId: string) => void;
  onOpenRun?: (runId: string) => void;
  onWorkspaceStatusUpdated?: (
    threadId: string,
    workspaceStatus: BrainWorkspaceLiveStatus | null,
    activeWorkspacesTotal?: number,
    workspace?: ThreadWorkspace | null,
  ) => void;
  onThreadHydrated: (
    thread: IncomingThread,
    messages: ThreadMessage[],
    removedThreadIds?: string[],
  ) => void;
  onThreadDetailLoaded: (detail: ThreadDetailResponse) => void;
}

type CommentFilterTab = 'all' | 'humans' | 'bots';

const KNOWN_BOT_HANDLES = new Set<string>([
  'github-actions',
  'github-ci',
  'kody',
  'kody-ai',
  'coderabbitai',
  'coderabbit',
  'dependabot',
  'renovate',
  'codecov',
  'sonarcloud',
  'sonarqube',
  'vercel',
  'linear',
  'claude',
  'copilot',
  'copilot-pull-request-reviewer',
  'gemini-code-assist',
  'cursor',
  'bugbot',
  'sentry',
  'datadog',
  'netlify',
  'railway',
]);

function normalizeDisplayHandle(raw?: string): string {
  const clean = (raw || '').trim().replace(/^@/, '');
  if (!clean) return 'github';
  return clean.replace(/\[bot\]$/i, '').trim() || clean;
}

function isBotAuthor(msg: ThreadMessage): boolean {
  if (msg.is_bot) return true;
  const idRaw = (msg.author_id || '').trim();
  const nameRaw = (msg.author_name || '').trim();
  if (/\[bot\]$|-bot$/i.test(idRaw) || /\[bot\]$|-bot$/i.test(nameRaw)) {
    return true;
  }
  const normId = normalizeDisplayHandle(idRaw).toLowerCase();
  const normName = normalizeDisplayHandle(nameRaw).toLowerCase();
  return KNOWN_BOT_HANDLES.has(normId) || KNOWN_BOT_HANDLES.has(normName);
}

function isSyntheticCIMessage(msg: ThreadMessage): boolean {
  const src = (msg.source || '').trim().toLowerCase();
  if (src === 'gh_ci_failure' || src === 'gh_ci_success') return true;
  const idLower = (msg.author_id || '').trim().toLowerCase();
  const nameLower = (msg.author_name || '').trim().toLowerCase();
  if (idLower === 'github-ci' || nameLower === 'github ci') return true;
  const text = (msg.rendered_text || msg.raw_text || '').trim();
  const firstNl = text.indexOf('\n');
  const firstLine = (firstNl === -1 ? text : text.slice(0, firstNl)).trim();
  return /^(?:(?:❌|✅)\s*)?CI\s+(?:failed|passed)\s+on\s+commit\s+/i.test(firstLine);
}

interface ExtractedRootDescription {
  messageId: number;
  messageTs: string;
  envelopeTitle?: string;
  envelopeNumber?: number;
  envelopeHeadBranch?: string;
  envelopeBaseBranch?: string;
  envelopeSha?: string;
  body: string;
}

function extractRootDescription(
  messages: ThreadMessage[],
): ExtractedRootDescription | null {
  for (const msg of messages) {
    const src = (msg.source || '').trim().toLowerCase();
    const ts = (msg.message_ts || '').trim();
    const raw = (msg.rendered_text || msg.raw_text || '').replace(/\r\n?/g, '\n').trim();

    const firstNl = raw.indexOf('\n');
    const firstLine = (firstNl === -1 ? raw : raw.slice(0, firstNl)).trim();
    const rest = firstNl === -1 ? '' : raw.slice(firstNl + 1).trim();

    const prMatch = firstLine.match(
      /^\[PR\s+#(\d+)\s*·\s*(.+?)\s*(?:→|->|&rarr;)\s*(.+?)\]\s+(.+)$/i,
    );
    if (prMatch) {
      return {
        messageId: msg.id,
        messageTs: ts,
        envelopeNumber: Number.parseInt(prMatch[1], 10) || undefined,
        envelopeHeadBranch: decodeHtmlEntities(prMatch[2].trim()),
        envelopeBaseBranch: decodeHtmlEntities(prMatch[3].trim()),
        envelopeTitle: decodeHtmlEntities(prMatch[4].trim()),
        body: rest,
      };
    }

    const issueMatch = firstLine.match(/^\[Issue\s+#(\d+)\]\s+(.+)$/i);
    if (issueMatch) {
      return {
        messageId: msg.id,
        messageTs: ts,
        envelopeNumber: Number.parseInt(issueMatch[1], 10) || undefined,
        envelopeTitle: decodeHtmlEntities(issueMatch[2].trim()),
        body: rest,
      };
    }

    const branchMatch = firstLine.match(
      /^\[Branch\s+(.+?)\s*·\s*([0-9a-fA-F]{4,40}|HEAD)\]\s+(.+)$/i,
    );
    if (branchMatch) {
      return {
        messageId: msg.id,
        messageTs: ts,
        envelopeHeadBranch: decodeHtmlEntities(branchMatch[1].trim()),
        envelopeSha: branchMatch[2].trim(),
        envelopeTitle: decodeHtmlEntities(branchMatch[3].trim()),
        body: rest,
      };
    }

    if (
      src === 'gh_pr_opened' ||
      src === 'gh_issue_opened' ||
      src === 'gh_branch_push' ||
      ts.endsWith(':body') ||
      ts.endsWith(':opened')
    ) {
      return {
        messageId: msg.id,
        messageTs: ts,
        body: raw,
      };
    }
  }
  return null;
}

function stripMeaninglessHtmlNoise(raw: string): string {
  return (raw || '')
    .replace(/<!--[\s\S]*?-->/g, '')
    .replace(/<!--[\s\S]*?->/g, '')
    .replace(/&#8203;|&#x200b;|&ZeroWidthSpace;|\u200B|\uFEFF/gi, '')
    .trim();
}

type CheckBucket = 'failure' | 'pending' | 'success' | 'skipped';

function classifyCICheck(check: GitHubCICheck): CheckBucket {
  const status = (check.status || '').trim().toLowerCase();
  const conc = (check.conclusion || '').trim().toLowerCase();

  if (
    status === 'in_progress' ||
    status === 'queued' ||
    status === 'waiting' ||
    status === 'pending' ||
    status === 'requested' ||
    conc === 'pending'
  ) {
    return 'pending';
  }
  if (status && status !== 'completed' && !conc) {
    return 'pending';
  }

  if (
    conc === 'failure' ||
    conc === 'timed_out' ||
    conc === 'action_required' ||
    conc === 'error' ||
    conc === 'startup_failure'
  ) {
    return 'failure';
  }

  if (conc === 'skipped' || conc === 'neutral' || conc === 'cancelled') {
    return 'skipped';
  }

  return 'success';
}

function checkBucketOrder(b: CheckBucket): number {
  switch (b) {
    case 'failure':
      return 0;
    case 'pending':
      return 1;
    case 'success':
      return 2;
    case 'skipped':
      return 3;
  }
}

interface ParsedFallbackCI {
  status: 'failure' | 'success';
  sha?: string;
  totalCount?: number;
  failedCount?: number;
  checks: GitHubCICheck[];
}

function parseFallbackCIFromMessages(messages: ThreadMessage[]): ParsedFallbackCI | null {
  const ciMessages = messages.filter(isSyntheticCIMessage);
  if (ciMessages.length === 0) return null;
  const latest = ciMessages[ciMessages.length - 1];
  const raw = (latest.rendered_text || latest.raw_text || '').replace(/\r\n?/g, '\n').trim();
  if (!raw) return null;

  const firstNl = raw.indexOf('\n');
  const firstLine = (firstNl === -1 ? raw : raw.slice(0, firstNl)).trim();
  const rest = firstNl === -1 ? '' : raw.slice(firstNl + 1).trim();

  const headerMatch = firstLine.match(
    /^(?:(?:❌|✅)\s*)?CI\s+(failed|passed)\s+on\s+commit\s+`?([0-9a-fA-F]{4,40}|head)`?(?:\s+\(([^)]+)\))?\s*$/i,
  );
  const status: 'failure' | 'success' =
    headerMatch?.[1]?.toLowerCase() === 'passed' || latest.source === 'gh_ci_success'
      ? 'success'
      : 'failure';
  const sha = headerMatch?.[2];
  const statsStr = headerMatch?.[3] || '';

  let totalCount: number | undefined;
  let failedCount: number | undefined;
  const failOfTotal = statsStr.match(/(\d+)\s+failed\s+of\s+(\d+)/i);
  if (failOfTotal) {
    failedCount = Number.parseInt(failOfTotal[1], 10);
    totalCount = Number.parseInt(failOfTotal[2], 10);
  } else {
    const totalOnly = statsStr.match(/(\d+)\s+checks?/i);
    if (totalOnly) {
      totalCount = Number.parseInt(totalOnly[1], 10);
    }
  }

  const checks: GitHubCICheck[] = [];
  if (rest) {
    for (const line of rest.split('\n')) {
      const trimmed = line.trim();
      if (!trimmed.startsWith('- **')) continue;
      let working = trimmed;
      let detailsUrl: string | undefined;
      const urlTail = working.match(/\s+\((?:\[[^\]]*\]\()?(https?:\/\/[^\s)]+)\)?\)\s*$/);
      if (urlTail) {
        detailsUrl = sanitizeSafeLinkUrl(urlTail[1]) ?? undefined;
        working = working.slice(0, urlTail.index).trim();
      }
      const itemMatch = working.match(
        /^-\s+\*\*(.+?)\*\*(?:\s+\(`?([^)`]+)`?\))?(?:\s*:\s*([\s\S]+))?$/,
      );
      if (itemMatch) {
        checks.push({
          name: decodeHtmlEntities(itemMatch[1].trim()),
          status: 'completed',
          conclusion: decodeHtmlEntities((itemMatch[2] || 'failure').trim()),
          title: itemMatch[3] ? decodeHtmlEntities(itemMatch[3].trim()) : undefined,
          details_url: detailsUrl,
          completed_at: latest.message_time,
        });
      }
    }
  }

  return {
    status,
    sha,
    totalCount,
    failedCount: failedCount ?? (status === 'failure' ? Math.max(1, checks.length) : 0),
    checks,
  };
}

function formatDurationPtBr(check: GitHubCICheck): string {
  let sec =
    typeof check.duration_sec === 'number' && check.duration_sec > 0
      ? Math.round(check.duration_sec)
      : 0;
  if (sec <= 0 && check.started_at && check.completed_at) {
    const s = Date.parse(check.started_at);
    const e = Date.parse(check.completed_at);
    if (Number.isFinite(s) && Number.isFinite(e) && e > s) {
      sec = Math.round((e - s) / 1000);
    }
  }
  if (sec <= 0) return '';
  if (sec < 60) return `${sec} s`;
  const min = Math.floor(sec / 60);
  const remSec = sec % 60;
  if (min < 60) {
    return remSec > 0 ? `${min} min ${remSec} s` : `${min} min`;
  }
  const hr = Math.floor(min / 60);
  const remMin = min % 60;
  return remMin > 0 ? `${hr} h ${remMin} min` : `${hr} h`;
}

function formatRelativePtBr(iso: string | undefined | null, nowMs: number): string {
  if (!iso) return '';
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return '';
  const diffSec = Math.max(0, Math.floor((nowMs - ts) / 1000));
  if (diffSec < 45) return 'agora';
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) return `há ${diffMin} min.`;
  const diffHr = Math.floor(diffMin / 60);
  if (diffHr < 24) return `há ${diffHr} h`;
  const diffDays = Math.floor(diffHr / 24);
  if (diffDays < 30) return `há ${diffDays} d`;
  return new Date(ts).toLocaleDateString('pt-BR', {
    day: '2-digit',
    month: 'short',
  });
}

function formatFullPtBrTimestamp(iso: string | undefined | null): string {
  if (!iso) return '';
  const ts = Date.parse(iso);
  if (!Number.isFinite(ts)) return '';
  return new Date(ts).toLocaleString('pt-BR', {
    day: '2-digit',
    month: '2-digit',
    year: 'numeric',
    hour: '2-digit',
    minute: '2-digit',
    second: '2-digit',
  });
}

interface ParsedCommentPresentation {
  reviewVerdict?: 'APPROVED' | 'CHANGES_REQUESTED' | 'COMMENTED' | 'DISMISSED';
  inlineFilePath?: string;
  inlineLineNumber?: string;
  markdownBody: string;
}

function parseCommentPresentation(msg: ThreadMessage): ParsedCommentPresentation {
  const raw = (msg.rendered_text || msg.raw_text || '').replace(/\r\n?/g, '\n').trim();
  if (!raw) {
    return { markdownBody: '' };
  }
  const firstNl = raw.indexOf('\n');
  const firstLine = (firstNl === -1 ? raw : raw.slice(0, firstNl)).trim();
  const rest = firstNl === -1 ? '' : raw.slice(firstNl + 1).trim();
  const src = (msg.source || '').trim().toLowerCase();
  const isReviewSrc =
    src.startsWith('gh_review_') && src !== 'gh_review_comment';

  if (
    /^✅\s*Approved(?:\s+PR)?\s*$/i.test(firstLine) ||
    (isReviewSrc && /^Approved(?:\s+PR)?\s*$/i.test(firstLine))
  ) {
    return { reviewVerdict: 'APPROVED', markdownBody: rest };
  }
  if (
    /^⚠️\s*Changes\s+requested\s*$/i.test(firstLine) ||
    (isReviewSrc && /^Changes\s+requested\s*$/i.test(firstLine))
  ) {
    return { reviewVerdict: 'CHANGES_REQUESTED', markdownBody: rest };
  }
  if (/^💬\s*Reviewed\s+PR\s*$/i.test(firstLine)) {
    return { reviewVerdict: 'COMMENTED', markdownBody: rest };
  }
  if (/^💬\s*Review\s+dismissed\s*$/i.test(firstLine)) {
    return { reviewVerdict: 'DISMISSED', markdownBody: rest };
  }

  const fileMatch = firstLine.match(/^📄\s*`([^`]+)`\s*$/);
  if (fileMatch) {
    const rawPath = fileMatch[1].trim();
    const colonMatch = rawPath.match(/^(.+):(\d+)$/);
    if (colonMatch) {
      return {
        inlineFilePath: colonMatch[1],
        inlineLineNumber: colonMatch[2],
        markdownBody: rest,
      };
    }
    return {
      inlineFilePath: rawPath,
      markdownBody: rest,
    };
  }

  return { markdownBody: raw };
}

export function normalizeGitHubOwnerRepo(
  raw: string | undefined,
): string | null {
  if (!raw) return null;
  const trimmed = raw.trim();
  if (!trimmed || /[\s\u0000-\u001f\u007f]/.test(trimmed)) return null;

  let owner = '';
  let rawRepo = '';

  if (trimmed.includes('://')) {
    try {
      const parsed = new URL(trimmed.replace(/^git\+/i, ''));
      const host = parsed.hostname.toLowerCase();
      if (
        !['https:', 'http:', 'ssh:', 'git:'].includes(parsed.protocol) ||
        (host !== 'github.com' && host !== 'www.github.com') ||
        parsed.search ||
        parsed.hash
      ) {
        return null;
      }
      const cleanPath = parsed.pathname.replace(/^\/+|\/+$/g, '');
      if (!cleanPath) return null;
      const segments = cleanPath.split('/');
      if (segments.length !== 2) return null;
      owner = segments[0];
      rawRepo = segments[1];
    } catch {
      return null;
    }
  } else {
    const scpSshMatch = trimmed.match(
      /^(?:[A-Za-z0-9_.-]+@)?(?:www\.)?github\.com:\/?([^/]+)\/([^/]+)\/?$/i,
    );
    if (scpSshMatch) {
      owner = scpSshMatch[1];
      rawRepo = scpSshMatch[2];
    } else {
      const bareHostMatch = trimmed.match(
        /^(?:www\.)?github\.com\/([^/]+)\/([^/]+)\/?$/i,
      );
      if (bareHostMatch) {
        owner = bareHostMatch[1];
        rawRepo = bareHostMatch[2];
      } else {
        if (trimmed.includes(':') || trimmed.includes('@')) return null;
        const cleanPath = trimmed.replace(/^\/+|\/+$/g, '');
        if (!cleanPath) return null;
        const segments = cleanPath.split('/');
        if (segments.length !== 2) return null;
        owner = segments[0];
        rawRepo = segments[1];
      }
    }
  }

  const cleanOwner = owner.trim();
  const cleanRepo = rawRepo.trim().replace(/\.git$/i, '');
  if (
    !cleanOwner ||
    !cleanRepo ||
    cleanOwner === '.' ||
    cleanOwner === '..' ||
    cleanRepo === '.' ||
    cleanRepo === '..' ||
    cleanOwner.toLowerCase() === 'github.com' ||
    cleanOwner.toLowerCase() === 'www.github.com' ||
    !/^[A-Za-z0-9_.-]+$/.test(cleanOwner) ||
    !/^[A-Za-z0-9_.-]+$/.test(cleanRepo)
  ) {
    return null;
  }

  return `${cleanOwner.toLowerCase()}/${cleanRepo.toLowerCase()}`;
}

export function resolveMatchingProjectId(
  repoFullName: string | undefined,
  projects: BrainProjectOption[],
): string | undefined {
  if (!repoFullName || projects.length === 0) return undefined;
  const targetOwnerRepo = normalizeGitHubOwnerRepo(repoFullName);
  if (!targetOwnerRepo) return undefined;

  const primaryMatch = projects.find(
    (p) => normalizeGitHubOwnerRepo(p.repo_url) === targetOwnerRepo,
  );
  if (primaryMatch) return primaryMatch.id;

  const multiRepoMatch = projects.find(
    (p) =>
      Array.isArray(p.repos) &&
      p.repos.some((r) => normalizeGitHubOwnerRepo(r?.url) === targetOwnerRepo),
  );
  return multiRepoMatch?.id;
}

export function GitHubThreadView({
  thread,
  messages,
  detailLoading,
  hydrating,
  processingThread,
  latestRun,
  workspaceLink,
  liveWorkspaceStatus,
  projects,
  nowMs,
  onBack,
  onRefreshThread,
  onProcessThread,
  onSimulateInCanvas,
  onDeleteThread,
  onOpenEnvironment,
  onOpenRun,
  onWorkspaceStatusUpdated,
  onThreadHydrated,
  onThreadDetailLoaded,
}: GitHubThreadViewProps) {
  const meta = thread.github;

  // Track silent 1-time auto-hydration for existing threads missing individual `ci_checks`
  const autoHydratedIdsRef = useRef<Set<string>>(new Set());
  const [autoHydrating, setAutoHydrating] = useState(false);

  // Header `⋯` menu state
  const [moreMenuOpen, setMoreMenuOpen] = useState(false);
  const [moreSignalsExpanded, setMoreSignalsExpanded] = useState(false);
  const moreMenuRef = useRef<HTMLDivElement | null>(null);

  // Workspace launch / delete / agent action states
  const [workspaceBusyAction, setWorkspaceBusyAction] = useState<
    null | 'launch' | 'fix_ci' | 'fix_all_comments' | string
  >(null);
  const [confirmingDeleteWs, setConfirmingDeleteWs] = useState(false);
  const [deletingWs, setDeletingWs] = useState(false);
  const [localError, setLocalError] = useState<string | null>(null);

  // Collapsible sections
  const [ciExpanded, setCiExpanded] = useState(false);
  const [descriptionExpanded, setDescriptionExpanded] = useState(false);

  // Comments filter, sort & composer state
  const [commentTab, setCommentTab] = useState<CommentFilterTab>('all');
  const [commentsNewestFirst, setCommentsNewestFirst] = useState(false);
  const [composerOpen, setComposerOpen] = useState(false);
  const [commentDraft, setCommentDraft] = useState('');
  const [postingComment, setPostingComment] = useState(false);
  const composerInputRef = useRef<HTMLTextAreaElement | null>(null);

  useEffect(() => {
    setMoreMenuOpen(false);
    setMoreSignalsExpanded(false);
    setConfirmingDeleteWs(false);
    setLocalError(null);
    setComposerOpen(false);
    setCommentDraft('');
    setCommentTab('all');
    setDescriptionExpanded(thread.channel_kind === 'github_issue');
  }, [thread.id, thread.channel_kind]);

  useEffect(() => {
    if (!moreMenuOpen) return;
    const handlePointerDown = (e: MouseEvent) => {
      if (moreMenuRef.current && !moreMenuRef.current.contains(e.target as Node)) {
        setMoreMenuOpen(false);
      }
    };
    const handleKeyDown = (e: KeyboardEvent) => {
      if (e.key === 'Escape') {
        e.stopPropagation();
        setMoreMenuOpen(false);
      }
    };
    document.addEventListener('mousedown', handlePointerDown);
    window.addEventListener('keydown', handleKeyDown);
    return () => {
      document.removeEventListener('mousedown', handlePointerDown);
      window.removeEventListener('keydown', handleKeyDown);
    };
  }, [moreMenuOpen]);

  useEffect(() => {
    if (composerOpen) {
      composerInputRef.current?.focus();
    }
  }, [composerOpen]);

  // Silent 1-time auto-hydrate when ci_status is set and ci_checks isn't populated yet
  const ciStatusRaw = (meta?.ci_status || '').trim().toLowerCase();
  const hasStructuredChecks = Boolean(meta?.ci_checks && meta.ci_checks.length > 0);

  useEffect(() => {
    if (
      (ciStatusRaw === 'success' ||
        ciStatusRaw === 'failure' ||
        ciStatusRaw === 'pending') &&
      !hasStructuredChecks &&
      !autoHydratedIdsRef.current.has(thread.id)
    ) {
      autoHydratedIdsRef.current.add(thread.id);
      let cancelled = false;
      setAutoHydrating(true);
      void brainApi
        .hydrateThread(thread.id)
        .then((res) => {
          if (!cancelled && res?.thread) {
            onThreadHydrated(res.thread, res.messages || [], res.removed_thread_ids);
          }
        })
        .catch(() => {
          // Silent fallback — synthetic CI message parser covers offline / rate-limited state
        })
        .finally(() => {
          if (!cancelled) setAutoHydrating(false);
        });
      return () => {
        cancelled = true;
      };
    }
    return undefined;
  }, [thread.id, ciStatusRaw, hasStructuredChecks, onThreadHydrated]);

  const safeMessages = useMemo(() => messages ?? [], [messages]);

  // Extract root PR / Issue / Branch description message
  const rootDescription = useMemo(
    () => extractRootDescription(safeMessages),
    [safeMessages],
  );
  const cleanDescriptionBody = useMemo(() => {
    if (!rootDescription?.body) return '';
    return stripMeaninglessHtmlNoise(rootDescription.body) ? rootDescription.body.trim() : '';
  }, [rootDescription]);

  // Resolve PR / Issue / Branch metadata
  const subjectKind: 'pr' | 'issue' | 'branch' = useMemo(() => {
    if (
      thread.channel_kind === 'github_branch' ||
      meta?.subject_type === 'Branch'
    ) {
      return 'branch';
    }
    if (
      thread.channel_kind === 'github_issue' ||
      meta?.subject_type === 'Issue'
    ) {
      return 'issue';
    }
    return 'pr';
  }, [thread.channel_kind, meta?.subject_type]);

  const repoFullName = (meta?.repo_full_name || thread.channel_id || '').trim();
  const repoShortName = useMemo(() => {
    if (!repoFullName) return '';
    const idx = repoFullName.lastIndexOf('/');
    return idx >= 0 ? repoFullName.slice(idx + 1) : repoFullName;
  }, [repoFullName]);

  const itemNumber = useMemo(() => {
    if (meta?.number && meta.number > 0) return meta.number;
    if (rootDescription?.envelopeNumber) return rootDescription.envelopeNumber;
    const tsMatch = (thread.thread_ts || '').match(/^(?:pr|issue):(\d+)$/i);
    if (tsMatch) return Number.parseInt(tsMatch[1], 10);
    const chanMatch = (thread.channel_name || '').match(/#(\d+)\b/);
    if (chanMatch) return Number.parseInt(chanMatch[1], 10);
    return undefined;
  }, [meta?.number, rootDescription?.envelopeNumber, thread.thread_ts, thread.channel_name]);

  const fullTitle = useMemo(() => {
    if (meta?.title && meta.title.trim()) return meta.title.trim();
    if (rootDescription?.envelopeTitle) return rootDescription.envelopeTitle;
    const chan = (thread.channel_name || '').trim();
    const stripped = chan.replace(/^[^#]+#\d+\s*·\s*/, '').trim();
    return stripped || chan || 'GitHub Thread';
  }, [meta?.title, rootDescription?.envelopeTitle, thread.channel_name]);

  const headBranch =
    meta?.head_branch?.trim() || rootDescription?.envelopeHeadBranch || '';
  const baseBranch =
    meta?.base_branch?.trim() || rootDescription?.envelopeBaseBranch || '';
  const shortSha = useMemo(() => {
    const raw = meta?.head_sha?.trim() || rootDescription?.envelopeSha || '';
    return raw ? raw.slice(0, 7) : '';
  }, [meta?.head_sha, rootDescription?.envelopeSha]);

  const githubUrl = useMemo(() => {
    if (meta?.html_url && isSafeExternalUrl(meta.html_url)) {
      return meta.html_url.trim();
    }
    if (thread.permalink && isSafeExternalUrl(thread.permalink)) {
      return thread.permalink.trim();
    }
    if (repoFullName && itemNumber) {
      const seg = subjectKind === 'issue' ? 'issues' : 'pull';
      return `https://github.com/${repoFullName}/${seg}/${itemNumber}`;
    }
    if (repoFullName && headBranch) {
      return `https://github.com/${repoFullName}/tree/${encodeURIComponent(headBranch)}`;
    }
    return '';
  }, [meta?.html_url, thread.permalink, repoFullName, itemNumber, subjectKind, headBranch]);

  const normalizedState = useMemo(() => {
    if (subjectKind === 'branch') return 'active';
    const st = (meta?.state || '').trim().toLowerCase();
    if (st === 'merged' || Boolean(meta?.merged_at)) return 'merged';
    if (st === 'closed') return 'closed';
    if (meta?.draft) return 'draft';
    return 'open';
  }, [subjectKind, meta?.state, meta?.merged_at, meta?.draft]);

  const reviewDecision = (meta?.review_decision || '').trim().toUpperCase();

  // Resolve CI Checks & Counts (structured `meta.ci_checks` with fallback to synthetic `GitHub CI` messages)
  const fallbackCI = useMemo(
    () => (hasStructuredChecks ? null : parseFallbackCIFromMessages(safeMessages)),
    [hasStructuredChecks, safeMessages],
  );

  const sortedChecks = useMemo<GitHubCICheck[]>(() => {
    const sourceChecks = hasStructuredChecks
      ? meta?.ci_checks ?? []
      : fallbackCI?.checks ?? [];
    if (sourceChecks.length === 0) return [];
    return [...sourceChecks].sort((a, b) => {
      const oa = checkBucketOrder(classifyCICheck(a));
      const ob = checkBucketOrder(classifyCICheck(b));
      if (oa !== ob) return oa - ob;
      return (a.name || '').localeCompare(b.name || '');
    });
  }, [hasStructuredChecks, meta?.ci_checks, fallbackCI?.checks]);

  const ciSummary = useMemo(() => {
    let bucketFailed = 0;
    let bucketPending = 0;
    let bucketPassed = 0;
    for (const c of sortedChecks) {
      const b = classifyCICheck(c);
      if (b === 'failure') bucketFailed++;
      else if (b === 'pending') bucketPending++;
      else bucketPassed++;
    }

    const failedCount =
      typeof meta?.ci_failed_count === 'number' && meta.ci_failed_count > 0
        ? Math.max(meta.ci_failed_count, bucketFailed)
        : bucketFailed > 0
          ? bucketFailed
          : fallbackCI?.failedCount ?? (ciStatusRaw === 'failure' ? 1 : 0);

    const pendingCount =
      typeof meta?.ci_pending_count === 'number' && meta.ci_pending_count > 0
        ? Math.max(meta.ci_pending_count, bucketPending)
        : bucketPending;

    const totalFromMeta =
      typeof meta?.ci_total_count === 'number' && meta.ci_total_count > 0
        ? meta.ci_total_count
        : fallbackCI?.totalCount ?? sortedChecks.length;

    const passedCount =
      typeof meta?.ci_passed_count === 'number' && meta.ci_passed_count > 0
        ? meta.ci_passed_count
        : bucketPassed > 0
          ? Math.max(bucketPassed, totalFromMeta - failedCount - pendingCount)
          : Math.max(0, totalFromMeta - failedCount - pendingCount);

    const totalCount = Math.max(
      totalFromMeta,
      failedCount + pendingCount + passedCount,
      sortedChecks.length,
    );

    let effectiveStatus: 'failure' | 'pending' | 'success' | '' = '';
    if (failedCount > 0 || ciStatusRaw === 'failure' || fallbackCI?.status === 'failure') {
      effectiveStatus = 'failure';
    } else if (pendingCount > 0 || ciStatusRaw === 'pending') {
      effectiveStatus = 'pending';
    } else if (
      ciStatusRaw === 'success' ||
      fallbackCI?.status === 'success' ||
      totalCount > 0
    ) {
      effectiveStatus = 'success';
    }

    return {
      effectiveStatus,
      totalCount,
      passedCount,
      failedCount,
      pendingCount,
    };
  }, [
    sortedChecks,
    meta?.ci_failed_count,
    meta?.ci_pending_count,
    meta?.ci_total_count,
    meta?.ci_passed_count,
    fallbackCI,
    ciStatusRaw,
  ]);

  // Default expand CI checks on failure or pending; default collapse when 100% green
  const ciDefaultSignature = `${thread.id}:${ciSummary.effectiveStatus}`;
  const lastCiSigRef = useRef<string>('');
  useEffect(() => {
    if (lastCiSigRef.current !== ciDefaultSignature) {
      lastCiSigRef.current = ciDefaultSignature;
      setCiExpanded(
        ciSummary.effectiveStatus === 'failure' ||
          ciSummary.effectiveStatus === 'pending',
      );
    }
  }, [ciDefaultSignature, ciSummary.effectiveStatus]);

  // Filter real comments (excluding synthetic GitHub CI messages and extracted PR/Issue root description)
  const realComments = useMemo(() => {
    return safeMessages.filter((msg) => {
      if (isSyntheticCIMessage(msg)) return false;
      if (
        rootDescription &&
        (msg.id === rootDescription.messageId ||
          (rootDescription.messageTs && msg.message_ts === rootDescription.messageTs))
      ) {
        return false;
      }
      const text = stripMeaninglessHtmlNoise(msg.rendered_text || msg.raw_text || '');
      return Boolean(text) || (msg.files?.length ?? 0) > 0;
    });
  }, [safeMessages, rootDescription]);

  const humanComments = useMemo(
    () => realComments.filter((m) => !isBotAuthor(m)),
    [realComments],
  );
  const botComments = useMemo(
    () => realComments.filter((m) => isBotAuthor(m)),
    [realComments],
  );

  const visibleComments = useMemo(() => {
    const base =
      commentTab === 'humans'
        ? humanComments
        : commentTab === 'bots'
          ? botComments
          : realComments;
    return commentsNewestFirst ? [...base].reverse() : base;
  }, [commentTab, humanComments, botComments, realComments, commentsNewestFirst]);

  // Workspace status helpers
  const hasLinkedWorkspace = Boolean(
    (liveWorkspaceStatus &&
      getEffectiveWorkspacePhase(liveWorkspaceStatus) !== 'inactive') ||
      workspaceLink?.environment_id ||
      workspaceLink?.last_run_id,
  );

  const sendAgentInstruction = useCallback(
    async (actionKey: string, promptText: string) => {
      const cleanPrompt = promptText.trim();
      if (!cleanPrompt || workspaceBusyAction !== null) return;
      setWorkspaceBusyAction(actionKey);
      setLocalError(null);
      try {
        const matchedProjectId =
          liveWorkspaceStatus?.project_id ||
          workspaceLink?.project_id ||
          resolveMatchingProjectId(repoFullName, projects);

        const res = await brainApi.sendWorkspaceFollowup(thread.id, {
          message: cleanPrompt,
          prompt: cleanPrompt,
          cli_adapter: liveWorkspaceStatus?.cli_adapter || undefined,
          project_id: matchedProjectId,
        });

        if (res.workspace_status) {
          onWorkspaceStatusUpdated?.(
            thread.id,
            res.workspace_status,
            res.active_workspaces_total,
            res.workspace,
          );
        } else {
          const nowIso = new Date().toISOString();
          const nextPhase =
            res.mode === 'launched' || !liveWorkspaceStatus
              ? 'provisioning'
              : 'running';
          const matchedProjectSlug = matchedProjectId
            ? projects.find((p) => p.id === matchedProjectId)?.slug
            : undefined;
          onWorkspaceStatusUpdated?.(
            thread.id,
            {
              thread_id: thread.id,
              project_id: res.workspace?.project_id || matchedProjectId,
              project_slug:
                res.workspace?.project_slug ||
                liveWorkspaceStatus?.project_slug ||
                workspaceLink?.project_slug ||
                matchedProjectSlug ||
                repoShortName ||
                'workspace',
              environment_id:
                res.environment_id ||
                res.workspace?.environment_id ||
                liveWorkspaceStatus?.environment_id ||
                workspaceLink?.environment_id ||
                '',
              branch: liveWorkspaceStatus?.branch || headBranch || undefined,
              run_id:
                res.run_id ||
                res.workspace?.last_run_id ||
                liveWorkspaceStatus?.run_id,
              cli_adapter: liveWorkspaceStatus?.cli_adapter,
              phase: nextPhase,
              is_active: true,
              is_working: true,
              activity_summary:
                nextPhase === 'provisioning'
                  ? 'Subindo VM e iniciando execução no branch...'
                  : 'Instrução enviada ao agente...',
              started_at: nowIso,
              updated_at: nowIso,
            },
            res.active_workspaces_total,
            res.workspace,
          );
        }
      } catch (err) {
        setLocalError(
          err instanceof Error
            ? err.message
            : 'Falha ao iniciar tarefa no espaço de trabalho.',
        );
      } finally {
        setWorkspaceBusyAction(null);
      }
    },
    [
      workspaceBusyAction,
      liveWorkspaceStatus,
      workspaceLink,
      repoFullName,
      repoShortName,
      projects,
      thread.id,
      headBranch,
      onWorkspaceStatusUpdated,
    ],
  );

  const handleLaunchWorkspace = useCallback(() => {
    const failedChecks = sortedChecks.filter(
      (c) => classifyCICheck(c) === 'failure',
    );
    let prompt: string;
    if (subjectKind === 'pr') {
      const refLabel = itemNumber ? `PR #${itemNumber}` : 'este Pull Request';
      const branchClause = headBranch ? ` (branch \`${headBranch}\`)` : '';
      if (failedChecks.length > 0) {
        const names = failedChecks.map((c) => c.name).join(', ');
        prompt = `Inspecione o ${refLabel}${branchClause}: "${fullTitle}". As verificações de CI [${names}] falharam. Diagnostique a causa raiz, corrija o código, rode os testes relevantes e valide a solução.`;
      } else if (reviewDecision === 'CHANGES_REQUESTED' || realComments.length > 0) {
        prompt = `Inspecione o ${refLabel}${branchClause}: "${fullTitle}". Revise as alterações do branch e os comentários recentes de code review, preparando os ajustes necessários.`;
      } else {
        prompt = `Prepare o espaço de trabalho para o ${refLabel}${branchClause}: "${fullTitle}". Inspecione o diff em relação a \`${baseBranch || 'main'}\` e resuma o estado atual.`;
      }
    } else if (subjectKind === 'issue') {
      const refLabel = itemNumber ? `Issue #${itemNumber}` : 'esta Issue';
      prompt = `Investigue a ${refLabel}: "${fullTitle}". Localize os arquivos relevantes no repositório, proponha e implemente a correção com testes.`;
    } else {
      prompt = `Inspecione o branch \`${headBranch || fullTitle}\`${
        shortSha ? ` (commit ${shortSha})` : ''
      } e verifique o estado atual dos testes e alterações.`;
    }
    void sendAgentInstruction('launch', prompt);
  }, [
    sortedChecks,
    subjectKind,
    itemNumber,
    headBranch,
    fullTitle,
    reviewDecision,
    realComments.length,
    baseBranch,
    shortSha,
    sendAgentInstruction,
  ]);

  const handleFixFailingCI = useCallback(() => {
    const failedChecks = sortedChecks.filter(
      (c) => classifyCICheck(c) === 'failure',
    );
    const refLabel =
      subjectKind === 'pr' && itemNumber
        ? `PR #${itemNumber} (${fullTitle})`
        : fullTitle;
    const branchClause = headBranch ? ` no branch \`${headBranch}\`` : '';
    const checkLines =
      failedChecks.length > 0
        ? failedChecks
            .map((c) => {
              const parts = [`- ${c.name}`];
              if (c.conclusion && c.conclusion !== 'failure') {
                parts.push(`(${c.conclusion})`);
              }
              if (c.title) parts.push(`— ${c.title}`);
              if (c.details_url) parts.push(`[${c.details_url}]`);
              return parts.join(' ');
            })
            .join('\n')
        : `- CI status: failure${shortSha ? ` (commit ${shortSha})` : ''}`;

    const prompt = [
      `Corrija as verificações de CI com falha em ${refLabel}${branchClause}:`,
      checkLines,
      '',
      'Inspecione os logs/falhas, reproduza localmente os testes quebrados, aplique a correção mínima e segura e confirme que a suíte passa.',
    ].join('\n');

    void sendAgentInstruction('fix_ci', prompt);
  }, [
    sortedChecks,
    subjectKind,
    itemNumber,
    fullTitle,
    headBranch,
    shortSha,
    sendAgentInstruction,
  ]);

  const handleResolveAllCommentsWithAgent = useCallback(() => {
    if (realComments.length === 0) return;
    const recent = realComments.slice(-8);
    const snippets = recent
      .map((m) => {
        const author = normalizeDisplayHandle(m.author_id || m.author_name);
        const parsed = parseCommentPresentation(m);
        const loc = parsed.inlineFilePath
          ? ` (${parsed.inlineFilePath}${
              parsed.inlineLineNumber ? `:${parsed.inlineLineNumber}` : ''
            })`
          : '';
        const body = stripMeaninglessHtmlNoise(parsed.markdownBody).slice(0, 600);
        return `- @${author}${loc}: ${body || parsed.reviewVerdict || ''}`;
      })
      .join('\n');

    const refLabel =
      subjectKind === 'pr' && itemNumber ? `PR #${itemNumber}` : fullTitle;
    const prompt = [
      `Analise e resolva os comentários de revisão em ${refLabel}${
        headBranch ? ` (branch \`${headBranch}\`)` : ''
      }:`,
      snippets,
      '',
      'Aplique as melhorias pertinentes no código, rode os testes afetados e resuma o que foi ajustado.',
    ].join('\n');

    void sendAgentInstruction('fix_all_comments', prompt);
  }, [realComments, subjectKind, itemNumber, fullTitle, headBranch, sendAgentInstruction]);

  const handleResolveSingleCommentWithAgent = useCallback(
    (msg: ThreadMessage) => {
      const author = normalizeDisplayHandle(msg.author_id || msg.author_name);
      const parsed = parseCommentPresentation(msg);
      const loc = parsed.inlineFilePath
        ? ` no arquivo \`${parsed.inlineFilePath}${
            parsed.inlineLineNumber ? `:${parsed.inlineLineNumber}` : ''
          }\``
        : '';
      const body = stripMeaninglessHtmlNoise(parsed.markdownBody).slice(0, 1400);
      const refLabel =
        subjectKind === 'pr' && itemNumber ? `PR #${itemNumber}` : fullTitle;
      const prompt = [
        `Analise e resolva este comentário de @${author}${loc} em ${refLabel}${
          headBranch ? ` (branch \`${headBranch}\`)` : ''
        }:`,
        '',
        body || parsed.reviewVerdict || '(sem texto adicional)',
        '',
        'Verifique se o apontamento procede, implemente a correção necessária e valide com os testes.',
      ].join('\n');

      void sendAgentInstruction(`comment:${msg.id}`, prompt);
    },
    [subjectKind, itemNumber, fullTitle, headBranch, sendAgentInstruction],
  );

  const handleConfirmDeleteWorkspace = useCallback(async () => {
    if (deletingWs) return;
    setDeletingWs(true);
    setLocalError(null);
    try {
      const res = await brainApi.deleteThreadWorkspace(thread.id);
      setConfirmingDeleteWs(false);
      onWorkspaceStatusUpdated?.(thread.id, null, res.active_workspaces_total, null);
    } catch (err) {
      setLocalError(
        err instanceof Error
          ? err.message
          : 'Falha ao excluir espaço de trabalho.',
      );
    } finally {
      setDeletingWs(false);
    }
  }, [deletingWs, thread.id, onWorkspaceStatusUpdated]);

  const handlePostComment = useCallback(async () => {
    const cleanBody = commentDraft.trim();
    if (!cleanBody || postingComment) return;
    setPostingComment(true);
    setLocalError(null);
    try {
      const detail = await brainApi.postGitHubComment(thread.id, {
        body: cleanBody,
      });
      setCommentDraft('');
      setComposerOpen(false);
      onThreadDetailLoaded(detail);
    } catch (err) {
      setLocalError(
        err instanceof Error
          ? err.message
          : 'Falha ao publicar comentário no GitHub.',
      );
    } finally {
      setPostingComment(false);
    }
  }, [commentDraft, postingComment, thread.id, onThreadDetailLoaded]);

  // Signals count for `⋯` menu
  const rawSignals = latestRun?.signals ?? {};
  const signalsCount = Object.entries(rawSignals).filter(([k, v]) => {
    if (
      (k === 'engage_mode' || k === 'action_kind') &&
      typeof rawSignals[k] === 'string'
    ) {
      const parentKey = k === 'engage_mode' ? 'needs_engage' : 'needs_action';
      if (typeof rawSignals[parentKey] === 'number') return false;
    }
    return (
      typeof v === 'number' || typeof v === 'string' || typeof v === 'boolean'
    );
  }).length;

  const updatedTimestampLabel = useMemo(() => {
    const ts = meta?.updated_at || meta?.merged_at || thread.last_event_at;
    const formatted = formatFullPtBrTimestamp(ts);
    if (!formatted) return '';
    if (subjectKind === 'issue') return `Issue atualizada ${formatted}`;
    if (subjectKind === 'branch') return `Branch atualizado ${formatted}`;
    return `PR atualizado ${formatted}`;
  }, [meta?.updated_at, meta?.merged_at, thread.last_event_at, subjectKind]);

  const canCommentOnGitHub =
    (subjectKind === 'pr' || subjectKind === 'issue') && Boolean(itemNumber);

  // State icon & pill rendering
  const renderStateIcon = () => {
    if (subjectKind === 'branch') {
      return <GitBranch className="h-[18px] w-[18px] shrink-0 text-status-info" />;
    }
    if (subjectKind === 'issue') {
      return normalizedState === 'closed' ? (
        <CircleDot className="h-[18px] w-[18px] shrink-0 text-status-danger" />
      ) : (
        <CircleDot className="h-[18px] w-[18px] shrink-0 text-status-success" />
      );
    }
    if (normalizedState === 'merged') {
      return (
        <GitMerge className="h-[18px] w-[18px] shrink-0 text-purple-600 dark:text-purple-400" />
      );
    }
    if (normalizedState === 'closed') {
      return (
        <GitPullRequestClosed className="h-[18px] w-[18px] shrink-0 text-status-danger" />
      );
    }
    if (normalizedState === 'draft') {
      return (
        <GitPullRequest className="h-[18px] w-[18px] shrink-0 text-ink-muted" />
      );
    }
    return (
      <GitPullRequest className="h-[18px] w-[18px] shrink-0 text-status-success" />
    );
  };

  const renderStatePill = () => {
    if (subjectKind === 'branch') {
      return (
        <span className="inline-flex shrink-0 items-center rounded-md border border-status-info/35 bg-status-info-soft px-2 py-0.5 text-[10.5px] font-bold tracking-wider text-status-info uppercase">
          ACTIVE
        </span>
      );
    }
    if (normalizedState === 'merged') {
      return (
        <span className="inline-flex shrink-0 items-center rounded-md border border-purple-500/35 bg-purple-500/15 px-2 py-0.5 text-[10.5px] font-bold tracking-wider text-purple-700 uppercase dark:text-purple-300">
          MERGED
        </span>
      );
    }
    if (normalizedState === 'closed') {
      return (
        <span className="inline-flex shrink-0 items-center rounded-md border border-status-danger/35 bg-status-danger-soft px-2 py-0.5 text-[10.5px] font-bold tracking-wider text-status-danger uppercase">
          CLOSED
        </span>
      );
    }
    if (normalizedState === 'draft') {
      return (
        <span className="inline-flex shrink-0 items-center rounded-md border border-line bg-elevated px-2 py-0.5 text-[10.5px] font-bold tracking-wider text-ink-secondary uppercase">
          DRAFT
        </span>
      );
    }
    return (
      <span className="inline-flex shrink-0 items-center rounded-md border border-status-success/35 bg-status-success-soft px-2 py-0.5 text-[10.5px] font-bold tracking-wider text-status-success uppercase">
        OPEN
      </span>
    );
  };

  const showCISection =
    Boolean(ciSummary.effectiveStatus) || sortedChecks.length > 0;

  return (
    <div className="flex-1 overflow-y-auto">
      {/* =====================================================================
          PART 1 — Clean PR / Issue / Branch Header Block (Zero Cramped Pills)
          ===================================================================== */}
      <div className="border-b border-line-subtle px-5 pt-4 pb-4 sm:px-7">
        <div className="mx-auto flex max-w-3xl flex-col">
          {/* Top Row: State Icon + #Number + State Pill + Review Verdict + Repo  |  ↻ ↗ ⋯ */}
          <div className="flex items-center justify-between gap-3">
            <div className="flex min-w-0 flex-wrap items-center gap-2">
              <button
                type="button"
                onClick={onBack}
                className="inline-flex h-7 items-center gap-1 rounded-md border border-line bg-surface px-2 text-[11.5px] text-ink-secondary hover:text-ink lg:hidden cursor-pointer"
                aria-label="Voltar para lista"
              >
                <ArrowLeft className="h-3.5 w-3.5" />
              </button>

              {renderStateIcon()}

              {itemNumber ? (
                githubUrl ? (
                  <a
                    href={githubUrl}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="text-[15.5px] font-bold tracking-tight text-ink transition-colors hover:text-accent hover:underline tabular-nums"
                  >
                    #{itemNumber}
                  </a>
                ) : (
                  <span className="text-[15.5px] font-bold tracking-tight text-ink tabular-nums">
                    #{itemNumber}
                  </span>
                )
              ) : headBranch ? (
                githubUrl ? (
                  <a
                    href={githubUrl}
                    target="_blank"
                    rel="noopener noreferrer"
                    className="truncate font-mono text-[13.5px] font-semibold text-ink transition-colors hover:text-accent hover:underline"
                  >
                    {headBranch}
                  </a>
                ) : (
                  <span className="truncate font-mono text-[13.5px] font-semibold text-ink">
                    {headBranch}
                  </span>
                )
              ) : null}

              {renderStatePill()}

              {subjectKind === 'pr' && reviewDecision === 'APPROVED' && (
                <span className="inline-flex shrink-0 items-center rounded-md border border-status-success/35 bg-status-success-soft px-2 py-0.5 text-[10.5px] font-bold tracking-wider text-status-success uppercase">
                  APPROVED
                </span>
              )}
              {subjectKind === 'pr' && reviewDecision === 'CHANGES_REQUESTED' && (
                <span className="inline-flex shrink-0 items-center rounded-md border border-status-attention/35 bg-status-attention-soft px-2 py-0.5 text-[10.5px] font-bold tracking-wider text-status-attention uppercase">
                  CHANGES REQUESTED
                </span>
              )}

              {repoShortName && (
                <span
                  title={repoFullName}
                  className="truncate text-[12.5px] font-medium text-ink-muted"
                >
                  {repoShortName}
                </span>
              )}
            </div>

            {/* Right Minimal Icon Buttons: ↻  ↗  ⋯ */}
            <div className="flex shrink-0 items-center gap-1">
              <button
                type="button"
                disabled={hydrating || autoHydrating}
                onClick={() => void onRefreshThread()}
                aria-label="Atualizar do GitHub"
                title="Atualizar do GitHub"
                className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink disabled:opacity-55 cursor-pointer"
              >
                <RefreshCw
                  className={`h-3.5 w-3.5 ${
                    hydrating || autoHydrating ? 'animate-spin' : ''
                  }`}
                />
              </button>

              <button
                type="button"
                disabled={!githubUrl}
                onClick={() => {
                  if (githubUrl) {
                    window.open(githubUrl, '_blank', 'noopener,noreferrer');
                  }
                }}
                aria-label="Abrir no GitHub"
                title="Abrir no GitHub"
                className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink disabled:opacity-40 cursor-pointer"
              >
                <ExternalLink className="h-3.5 w-3.5" />
              </button>

              <div ref={moreMenuRef} className="relative inline-flex">
                <button
                  type="button"
                  onClick={() => setMoreMenuOpen((v) => !v)}
                  aria-haspopup="menu"
                  aria-expanded={moreMenuOpen}
                  aria-label="Mais opções"
                  title="Mais opções"
                  className={`inline-flex h-7 w-7 items-center justify-center rounded-md transition-colors select-none cursor-pointer ${
                    moreMenuOpen
                      ? 'bg-elevated text-ink'
                      : 'text-ink-secondary hover:bg-elevated hover:text-ink'
                  }`}
                >
                  {processingThread && !moreMenuOpen ? (
                    <Loader2 className="h-3.5 w-3.5 animate-spin text-status-info" />
                  ) : (
                    <MoreHorizontal className="h-3.5 w-3.5" />
                  )}
                </button>

                {moreMenuOpen && (
                  <div
                    role="menu"
                    aria-label="Mais opções da thread"
                    className={`absolute top-full right-0 z-40 mt-1.5 rounded-lg border border-line bg-surface p-1 text-ink shadow-popover transition-[width] duration-150 ${
                      moreSignalsExpanded
                        ? 'w-[300px] sm:w-[340px]'
                        : 'w-[228px]'
                    }`}
                  >
                    <button
                      type="button"
                      role="menuitem"
                      disabled={processingThread}
                      onClick={() => {
                        if (processingThread) return;
                        setMoreMenuOpen(false);
                        void onProcessThread();
                      }}
                      className="flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-[12.5px] font-medium text-ink transition-colors hover:bg-elevated cursor-pointer disabled:pointer-events-none disabled:opacity-60"
                    >
                      {processingThread ? (
                        <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-status-info" />
                      ) : (
                        <Play className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                      )}
                      <span className="flex-1 truncate">
                        {processingThread ? 'Processando…' : 'Processar'}
                      </span>
                    </button>

                    <button
                      type="button"
                      role="menuitem"
                      onClick={() => {
                        setMoreMenuOpen(false);
                        onSimulateInCanvas(thread.id, latestRun?.flow_id);
                      }}
                      className="flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-[12.5px] font-medium text-ink transition-colors hover:bg-elevated cursor-pointer"
                    >
                      <GitBranch className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                      <span className="flex-1 truncate">Simular no Canvas</span>
                    </button>

                    <button
                      type="button"
                      role="menuitem"
                      aria-expanded={moreSignalsExpanded}
                      onClick={() => setMoreSignalsExpanded((v) => !v)}
                      className={`flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-[12.5px] font-medium transition-colors cursor-pointer ${
                        moreSignalsExpanded
                          ? 'bg-elevated/70 text-ink'
                          : 'text-ink hover:bg-elevated'
                      }`}
                    >
                      <Activity className="h-3.5 w-3.5 shrink-0 text-ink-secondary" />
                      <span className="flex-1 truncate">Sinais</span>
                      {signalsCount > 0 && (
                        <span className="rounded-full bg-elevated px-1.5 py-0 text-[10.5px] font-semibold text-ink-secondary tabular-nums">
                          {signalsCount}
                        </span>
                      )}
                      {moreSignalsExpanded ? (
                        <ChevronDown className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                      ) : (
                        <ChevronRight className="h-3.5 w-3.5 shrink-0 text-ink-muted" />
                      )}
                    </button>

                    {moreSignalsExpanded && (
                      <div className="mt-1 rounded-md border border-line-subtle bg-canvas/75 p-2.5">
                        <div className="mb-2 flex flex-wrap items-center justify-between gap-1.5 text-[11px] text-ink-muted">
                          {latestRun ? (
                            <span className="truncate font-mono">
                              Circuito:{' '}
                              <strong className="text-ink">
                                {latestRun.flow_name || latestRun.flow_id}
                              </strong>{' '}
                              · {latestRun.duration_ms}ms
                            </span>
                          ) : (
                            <span>Ainda não avaliada por um circuito.</span>
                          )}
                          <button
                            type="button"
                            disabled={processingThread}
                            onClick={() => {
                              setMoreMenuOpen(false);
                              void onProcessThread();
                            }}
                            className="shrink-0 rounded px-1.5 py-0.5 text-[11px] text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer disabled:opacity-50"
                          >
                            ↻ Reprocessar
                          </button>
                        </div>

                        <div className="max-h-[280px] overflow-y-auto pr-0.5">
                          <JevSignalGrid signals={rawSignals} compact />
                        </div>
                      </div>
                    )}

                    {onDeleteThread && (
                      <>
                        <div
                          role="separator"
                          className="my-1 border-t border-line-subtle"
                        />
                        <button
                          type="button"
                          role="menuitem"
                          onClick={() => {
                            setMoreMenuOpen(false);
                            void onDeleteThread(thread.id);
                          }}
                          className="flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-left text-[12.5px] font-medium text-status-danger transition-colors hover:bg-status-danger-soft cursor-pointer"
                        >
                          <Trash2 className="h-3.5 w-3.5 shrink-0" />
                          <span className="flex-1 truncate">
                            Excluir thread da Inbox
                          </span>
                        </button>
                      </>
                    )}
                  </div>
                )}
              </div>
            </div>
          </div>

          {/* Title Row: Full Multi-Line Untruncated Title */}
          <h1 className="mt-2.5 text-[16.5px] font-medium leading-[1.38] text-ink break-words">
            {fullTitle}
          </h1>

          {/* Subtitle Metadata Row: Timestamp + Branch Flow + Author */}
          <div className="mt-1.5 flex flex-wrap items-center gap-x-2.5 gap-y-1 text-[12px] text-ink-muted">
            {updatedTimestampLabel && (
              <span className="tabular-nums">{updatedTimestampLabel}</span>
            )}

            {headBranch && (
              <>
                {updatedTimestampLabel && <span aria-hidden="true">·</span>}
                <span className="inline-flex min-w-0 max-w-full items-center gap-1 font-mono text-[11.5px] text-ink-secondary">
                  <GitBranch className="h-3 w-3 shrink-0 text-ink-muted" />
                  <span className="break-all">{headBranch}</span>
                  {baseBranch && (
                    <>
                      <span className="shrink-0 text-ink-muted">→</span>
                      <span className="break-all">{baseBranch}</span>
                    </>
                  )}
                </span>
              </>
            )}

            {meta?.author_login && (
              <>
                <span aria-hidden="true">·</span>
                <span>@{meta.author_login.replace(/^@/, '')}</span>
              </>
            )}
          </div>

          {localError && (
            <div className="mt-3 flex items-center justify-between gap-2 rounded-lg border border-status-danger/30 bg-status-danger-soft px-3 py-1.5 text-[12px] text-status-danger">
              <span className="break-words">{localError}</span>
              <button
                type="button"
                onClick={() => setLocalError(null)}
                className="shrink-0 underline cursor-pointer"
              >
                Fechar
              </button>
            </div>
          )}

          {/* Workspace Control / Live Run Block */}
          <div className="mt-3.5 flex flex-col gap-2.5">
            {hasLinkedWorkspace && liveWorkspaceStatus ? (
              <>
                <LiveWorkspaceRunCard
                  threadId={thread.id}
                  ws={liveWorkspaceStatus}
                  nowMs={nowMs}
                  className="mt-0"
                  onOpenRun={onOpenRun}
                  onOpenEnvironment={onOpenEnvironment}
                  onWorkspaceStatusUpdated={onWorkspaceStatusUpdated}
                />

                <div className="flex flex-wrap items-center gap-2">
                  {confirmingDeleteWs ? (
                    <div className="inline-flex flex-wrap items-center gap-2 rounded-lg border border-status-danger/40 bg-status-danger-soft/45 px-3 py-1.5 text-[12px]">
                      <span className="font-medium text-status-danger">
                        Excluir VM e desvincular espaço de trabalho?
                      </span>
                      <Button
                        variant="danger"
                        size="xs"
                        loading={deletingWs}
                        onClick={() => void handleConfirmDeleteWorkspace()}
                      >
                        Confirmar exclusão
                      </Button>
                      <button
                        type="button"
                        disabled={deletingWs}
                        onClick={() => setConfirmingDeleteWs(false)}
                        className="rounded px-2 py-0.5 text-[11.5px] font-medium text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                      >
                        Cancelar
                      </button>
                    </div>
                  ) : (
                    <button
                      type="button"
                      onClick={() => setConfirmingDeleteWs(true)}
                      className="inline-flex w-fit items-center gap-2 rounded-lg border border-status-danger/35 bg-status-danger-soft/25 px-3 py-1.5 text-[12.5px] font-medium text-status-danger transition-colors hover:border-status-danger/60 hover:bg-status-danger-soft cursor-pointer"
                    >
                      <Trash2 className="h-3.5 w-3.5 shrink-0" />
                      <span>Excluir Espaço de Trabalho</span>
                    </button>
                  )}
                </div>
              </>
            ) : (
              <div className="flex items-center">
                <button
                  type="button"
                  disabled={workspaceBusyAction !== null}
                  onClick={handleLaunchWorkspace}
                  className="inline-flex items-center gap-2 rounded-lg border border-line bg-surface px-3 py-1.5 text-[12.5px] font-medium text-ink transition-colors hover:border-line-strong hover:bg-elevated disabled:opacity-60 cursor-pointer"
                >
                  {workspaceBusyAction === 'launch' ? (
                    <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-accent" />
                  ) : (
                    <Sparkles className="h-3.5 w-3.5 shrink-0 text-accent" />
                  )}
                  <span>
                    {workspaceBusyAction === 'launch'
                      ? 'Iniciando Espaço de Trabalho…'
                      : 'Iniciar Espaço de Trabalho'}
                  </span>
                </button>
              </div>
            )}
          </div>
        </div>
      </div>

      {/* =====================================================================
          PART 2 — Orca-Style CI / Verificações Section
          ===================================================================== */}
      {showCISection && (
        <div className="border-b border-line-subtle px-5 py-3.5 sm:px-7">
          <div className="mx-auto flex max-w-3xl flex-col">
            {/* Summary Row */}
            {ciSummary.effectiveStatus === 'failure' ? (
              <div className="flex items-center justify-between gap-3 py-1">
                <div className="flex min-w-0 items-center gap-3">
                  <XCircle className="h-5 w-5 shrink-0 text-status-danger" />
                  <div className="min-w-0">
                    <div className="text-[13.5px] font-semibold text-ink">
                      {ciSummary.failedCount || 1}{' '}
                      {(ciSummary.failedCount || 1) === 1
                        ? 'verificação com falha'
                        : 'verificações com falha'}
                    </div>
                    <div className="truncate text-[12px] text-ink-muted">
                      Inspecione os detalhes ou inicie uma correção...
                    </div>
                  </div>
                </div>

                <button
                  type="button"
                  disabled={workspaceBusyAction !== null}
                  onClick={handleFixFailingCI}
                  className="inline-flex shrink-0 items-center gap-1.5 rounded-full border border-line-strong bg-surface px-3.5 py-1.5 text-[12.5px] font-semibold text-ink transition-colors hover:bg-elevated disabled:opacity-60 cursor-pointer"
                >
                  {workspaceBusyAction === 'fix_ci' ? (
                    <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-accent" />
                  ) : (
                    <Sparkles className="h-3.5 w-3.5 shrink-0 text-ink" />
                  )}
                  <span>
                    {workspaceBusyAction === 'fix_ci' ? 'Corrigindo…' : 'Corrigir'}
                  </span>
                </button>
              </div>
            ) : ciSummary.effectiveStatus === 'pending' ? (
              <div className="flex items-center justify-between gap-3 py-1">
                <div className="flex min-w-0 items-center gap-2.5">
                  <Loader2 className="h-4.5 w-4.5 shrink-0 animate-spin text-status-attention" />
                  <span className="text-[13.5px] font-semibold text-ink">
                    Verificações em andamento…
                  </span>
                </div>
                {shortSha && (
                  <span className="inline-flex shrink-0 items-center gap-1 rounded border border-line-subtle bg-elevated px-1.5 py-0.5 font-mono text-[11px] text-ink-secondary">
                    <GitCommitHorizontal className="h-3 w-3 shrink-0 text-ink-muted" />
                    <span>{shortSha}</span>
                  </span>
                )}
              </div>
            ) : (
              <div className="flex items-center justify-between gap-3 py-1">
                <div className="flex min-w-0 items-center gap-2.5">
                  <CheckCircle2 className="h-4.5 w-4.5 shrink-0 text-status-success" />
                  <span className="text-[13.5px] font-semibold text-ink">
                    Todas as verificações passaram
                  </span>
                </div>
                {shortSha && (
                  <span className="inline-flex shrink-0 items-center gap-1 rounded border border-line-subtle bg-elevated px-1.5 py-0.5 font-mono text-[11px] text-ink-secondary">
                    <GitCommitHorizontal className="h-3 w-3 shrink-0 text-ink-muted" />
                    <span>{shortSha}</span>
                  </span>
                )}
              </div>
            )}

            {/* Counts & Expand/Collapse Bar */}
            {(sortedChecks.length > 0 ||
              ciSummary.totalCount > 0 ||
              autoHydrating) && (
              <button
                type="button"
                onClick={() => setCiExpanded((v) => !v)}
                aria-expanded={ciExpanded}
                className="mt-2.5 flex w-full items-center justify-between gap-3 rounded-lg py-1.5 text-left text-[12.2px] transition-colors hover:text-ink cursor-pointer"
              >
                <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-ink-secondary tabular-nums">
                  {(ciSummary.passedCount > 0 ||
                    ciSummary.effectiveStatus === 'success') && (
                    <span className="inline-flex items-center gap-1.5">
                      <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-status-success" />
                      <span>{ciSummary.passedCount} com sucesso</span>
                    </span>
                  )}

                  {ciSummary.failedCount > 0 && (
                    <span className="inline-flex items-center gap-1.5">
                      <XCircle className="h-3.5 w-3.5 shrink-0 text-status-danger" />
                      <span>{ciSummary.failedCount} com falha</span>
                    </span>
                  )}

                  {ciSummary.pendingCount > 0 && (
                    <span className="inline-flex items-center gap-1.5">
                      <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-status-attention" />
                      <span>{ciSummary.pendingCount} em andamento</span>
                    </span>
                  )}

                  {autoHydrating && sortedChecks.length === 0 && (
                    <span className="inline-flex items-center gap-1.5 text-[11.5px] text-ink-muted">
                      <Loader2 className="h-3 w-3 animate-spin" />
                      <span>Carregando verificações…</span>
                    </span>
                  )}
                </div>

                {sortedChecks.length > 0 && (
                  <ChevronDown
                    className={`h-4 w-4 shrink-0 text-ink-muted transition-transform duration-150 ${
                      ciExpanded ? 'rotate-180' : ''
                    }`}
                  />
                )}
              </button>
            )}

            {/* Individual Check Rows */}
            {ciExpanded && sortedChecks.length > 0 && (
              <div className="mt-1.5 flex flex-col divide-y divide-line-subtle/60 border-t border-line-subtle pt-1">
                {sortedChecks.map((chk, idx) => {
                  const bucket = classifyCICheck(chk);
                  const safeUrl = sanitizeSafeLinkUrl(chk.details_url);
                  const durationLabel = formatDurationPtBr(chk);
                  const relLabel = formatRelativePtBr(
                    chk.completed_at || chk.started_at,
                    nowMs,
                  );
                  const timingMeta = [durationLabel, relLabel]
                    .filter(Boolean)
                    .join(' · ');

                  const handleOpenCheck = () => {
                    if (safeUrl) {
                      window.open(safeUrl, '_blank', 'noopener,noreferrer');
                    }
                  };

                  return (
                    <div
                      key={`${chk.name}-${idx}`}
                      role={safeUrl ? 'button' : undefined}
                      tabIndex={safeUrl ? 0 : undefined}
                      onClick={safeUrl ? handleOpenCheck : undefined}
                      onKeyDown={
                        safeUrl
                          ? (e) => {
                              if (e.key === 'Enter' || e.key === ' ') {
                                e.preventDefault();
                                handleOpenCheck();
                              }
                            }
                          : undefined
                      }
                      title={
                        chk.title
                          ? `${chk.name} — ${chk.title}`
                          : chk.name
                      }
                      className={`group flex min-h-[38px] items-center justify-between gap-3 rounded-md px-1.5 py-2 text-[13px] transition-colors ${
                        safeUrl
                          ? 'hover:bg-elevated/55 cursor-pointer'
                          : ''
                      }`}
                    >
                      <div className="flex min-w-0 flex-1 items-center gap-2.5">
                        {bucket === 'failure' ? (
                          <XCircle className="h-4 w-4 shrink-0 text-status-danger" />
                        ) : bucket === 'pending' ? (
                          <Loader2 className="h-4 w-4 shrink-0 animate-spin text-status-attention" />
                        ) : bucket === 'skipped' ? (
                          <Slash className="h-4 w-4 shrink-0 text-ink-muted" />
                        ) : (
                          <CheckCircle2 className="h-4 w-4 shrink-0 text-status-success" />
                        )}
                        <span className="truncate font-medium text-ink">
                          {chk.name}
                        </span>
                      </div>

                      <div className="flex shrink-0 items-center gap-2.5 text-[12px] text-ink-muted tabular-nums">
                        {timingMeta && (
                          <span className="whitespace-nowrap">{timingMeta}</span>
                        )}
                        {safeUrl && (
                          <span className="inline-flex items-center gap-1.5 text-ink-muted transition-colors group-hover:text-ink">
                            <ExternalLink className="h-3.5 w-3.5" />
                            <ChevronRight className="h-3.5 w-3.5 opacity-70" />
                          </span>
                        )}
                      </div>
                    </div>
                  );
                })}
              </div>
            )}
          </div>
        </div>
      )}

      {/* =====================================================================
          PART 3 — Collapsible `Descrição do PR` Section (when body non-empty)
          ===================================================================== */}
      {cleanDescriptionBody && (
        <div className="border-b border-line-subtle px-5 py-3 sm:px-7">
          <div className="mx-auto flex max-w-3xl flex-col">
            <button
              type="button"
              onClick={() => setDescriptionExpanded((v) => !v)}
              aria-expanded={descriptionExpanded}
              className="flex w-full items-center justify-between gap-3 py-1 text-left cursor-pointer group"
            >
              <div className="flex min-w-0 items-center gap-2">
                <FileText className="h-4 w-4 shrink-0 text-ink-muted group-hover:text-ink" />
                <span className="text-[11.5px] font-semibold tracking-wider text-ink-secondary uppercase group-hover:text-ink">
                  {subjectKind === 'issue'
                    ? 'Descrição da Issue'
                    : subjectKind === 'branch'
                      ? 'Detalhes do Commit'
                      : 'Descrição do PR'}
                </span>
              </div>
              <ChevronDown
                className={`h-4 w-4 shrink-0 text-ink-muted transition-transform duration-150 ${
                  descriptionExpanded ? 'rotate-180' : ''
                }`}
              />
            </button>

            {descriptionExpanded && (
              <div className="mt-2.5 rounded-xl border border-line bg-surface p-4">
                <GitHubMarkdown text={cleanDescriptionBody} />
              </div>
            )}
          </div>
        </div>
      )}

      {/* =====================================================================
          PART 4 — Orca-Style `💬 COMENTÁRIOS (N)` Section & Framed Cards
          ===================================================================== */}
      <div className="px-5 pt-4 pb-12 sm:px-7">
        <div className="mx-auto flex max-w-3xl flex-col">
          {/* Header Row: 💬 COMENTÁRIOS [N]   |   ✨  ⇅  + */}
          <div className="flex items-center justify-between gap-3">
            <div className="flex items-center gap-2">
              <MessageSquare className="h-4 w-4 shrink-0 text-ink-muted" />
              <span className="text-[11.5px] font-semibold tracking-wider text-ink-secondary uppercase">
                COMENTÁRIOS
              </span>
              <span className="inline-flex min-w-[22px] items-center justify-center rounded-full bg-elevated px-2 py-0.5 text-[11px] font-semibold text-ink-secondary tabular-nums">
                {realComments.length}
              </span>
            </div>

            <div className="flex items-center gap-1">
              <button
                type="button"
                disabled={realComments.length === 0 || workspaceBusyAction !== null}
                onClick={handleResolveAllCommentsWithAgent}
                title="Resolver comentários com agente"
                aria-label="Resolver comentários com agente"
                className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink disabled:opacity-40 cursor-pointer"
              >
                {workspaceBusyAction === 'fix_all_comments' ? (
                  <Loader2 className="h-3.5 w-3.5 animate-spin text-accent" />
                ) : (
                  <Sparkles className="h-3.5 w-3.5" />
                )}
              </button>

              {realComments.length > 1 && (
                <button
                  type="button"
                  onClick={() => setCommentsNewestFirst((v) => !v)}
                  title={
                    commentsNewestFirst
                      ? 'Ordenado: mais recentes primeiro (clique para ordem cronológica)'
                      : 'Ordenado: ordem cronológica (clique para mais recentes primeiro)'
                  }
                  aria-label="Alternar ordem dos comentários"
                  className={`inline-flex h-7 w-7 items-center justify-center rounded-md transition-colors cursor-pointer ${
                    commentsNewestFirst
                      ? 'bg-elevated text-ink'
                      : 'text-ink-secondary hover:bg-elevated hover:text-ink'
                  }`}
                >
                  <ArrowUpDown className="h-3.5 w-3.5" />
                </button>
              )}

              {canCommentOnGitHub && (
                <button
                  type="button"
                  onClick={() => setComposerOpen((v) => !v)}
                  title="Novo comentário no GitHub"
                  aria-label="Novo comentário no GitHub"
                  className={`inline-flex h-7 w-7 items-center justify-center rounded-md transition-colors cursor-pointer ${
                    composerOpen
                      ? 'bg-elevated text-ink'
                      : 'text-ink-secondary hover:bg-elevated hover:text-ink'
                  }`}
                >
                  <Plus className="h-4 w-4" />
                </button>
              )}
            </div>
          </div>

          {/* Segmented Filter Bar: Todos N | Humanos H | Bots B */}
          <div
            role="tablist"
            aria-label="Filtrar comentários"
            className="mt-3 grid grid-cols-3 gap-1 rounded-xl border border-line-subtle bg-rail p-1"
          >
            <button
              type="button"
              role="tab"
              aria-selected={commentTab === 'all'}
              onClick={() => setCommentTab('all')}
              className={`inline-flex h-8 items-center justify-center rounded-lg px-2 text-[12.5px] transition-colors tabular-nums cursor-pointer ${
                commentTab === 'all'
                  ? 'bg-elevated font-semibold text-ink shadow-2xs'
                  : 'font-medium text-ink-muted hover:text-ink'
              }`}
            >
              Todos {realComments.length}
            </button>

            <button
              type="button"
              role="tab"
              aria-selected={commentTab === 'humans'}
              onClick={() => setCommentTab('humans')}
              className={`inline-flex h-8 items-center justify-center rounded-lg px-2 text-[12.5px] transition-colors tabular-nums cursor-pointer ${
                commentTab === 'humans'
                  ? 'bg-elevated font-semibold text-ink shadow-2xs'
                  : 'font-medium text-ink-muted hover:text-ink'
              }`}
            >
              Humanos {humanComments.length}
            </button>

            <button
              type="button"
              role="tab"
              aria-selected={commentTab === 'bots'}
              onClick={() => setCommentTab('bots')}
              className={`inline-flex h-8 items-center justify-center rounded-lg px-2 text-[12.5px] transition-colors tabular-nums cursor-pointer ${
                commentTab === 'bots'
                  ? 'bg-elevated font-semibold text-ink shadow-2xs'
                  : 'font-medium text-ink-muted hover:text-ink'
              }`}
            >
              Bots {botComments.length}
            </button>
          </div>

          {/* Inline New Comment Composer */}
          {composerOpen && canCommentOnGitHub && (
            <div className="mt-3.5 overflow-hidden rounded-xl border border-line bg-surface">
              <textarea
                ref={composerInputRef}
                rows={4}
                value={commentDraft}
                disabled={postingComment}
                onChange={(e) => setCommentDraft(e.target.value)}
                onKeyDown={(e) => {
                  if (
                    e.key === 'Enter' &&
                    (e.metaKey || e.ctrlKey) &&
                    !e.nativeEvent.isComposing
                  ) {
                    e.preventDefault();
                    if (commentDraft.trim()) {
                      void handlePostComment();
                    }
                  } else if (e.key === 'Escape') {
                    e.preventDefault();
                    setComposerOpen(false);
                  }
                }}
                placeholder="Escreva um comentário para o GitHub (Markdown suportado)…"
                className="w-full resize-y border-0 bg-transparent px-4 pt-3.5 pb-2 text-[13.2px] leading-[1.52] text-ink placeholder:text-ink-muted outline-none"
              />
              <div className="flex items-center justify-between gap-2 border-t border-line-subtle bg-canvas/50 px-3.5 py-2">
                <span className="text-[11px] text-ink-muted">
                  ⌘ + Enter para enviar
                </span>
                <div className="flex items-center gap-2">
                  <Button
                    variant="ghost"
                    size="xs"
                    disabled={postingComment}
                    onClick={() => {
                      setComposerOpen(false);
                      setCommentDraft('');
                    }}
                  >
                    Cancelar
                  </Button>
                  <Button
                    variant="primary"
                    size="xs"
                    loading={postingComment}
                    disabled={!commentDraft.trim()}
                    onClick={() => void handlePostComment()}
                  >
                    Comentar no GitHub
                  </Button>
                </div>
              </div>
            </div>
          )}

          {/* Comment Cards Feed */}
          <div className="mt-4 flex flex-col gap-3.5">
            {detailLoading && !messages ? (
              <div className="flex items-center justify-center gap-2 py-10 text-[12.5px] text-ink-muted">
                <Loader2 className="h-4 w-4 animate-spin" />
                <span>Carregando comentários…</span>
              </div>
            ) : visibleComments.length === 0 ? (
              <div className="rounded-xl border border-line-subtle bg-surface/60 px-4 py-8 text-center text-[12.5px] text-ink-muted">
                {realComments.length === 0
                  ? 'Nenhum comentário ainda neste item.'
                  : commentTab === 'humans'
                    ? 'Nenhum comentário de humanos.'
                    : 'Nenhum comentário de bots.'}
              </div>
            ) : (
              visibleComments.map((msg) => {
                const isBot = isBotAuthor(msg);
                const handle = normalizeDisplayHandle(
                  msg.author_id || msg.author_name,
                );
                const isGhActions = handle.toLowerCase() === 'github-actions';
                const relTime = formatRelativePtBr(msg.message_time, nowMs);
                const parsed = parseCommentPresentation(msg);

                const reviewAtt = msg.attachments?.find((att) =>
                  /^review_comment:\d+$/i.test((att.title || '').trim()),
                );
                const commentPermalink =
                  reviewAtt?.from_url && isSafeExternalUrl(reviewAtt.from_url)
                    ? reviewAtt.from_url.trim()
                    : githubUrl;

                const isResolvingThis =
                  workspaceBusyAction === `comment:${msg.id}`;

                return (
                  <article
                    key={`${msg.message_ts}-${msg.id}`}
                    className="rounded-xl border border-line bg-surface p-4 transition-colors"
                  >
                    {/* Card Header */}
                    <div className="flex items-start justify-between gap-3">
                      <div className="flex min-w-0 items-start gap-2.5">
                        {/* Avatar / Bot Icon */}
                        <div
                          className={`mt-0.5 flex h-7 w-7 shrink-0 items-center justify-center rounded-full text-[11px] font-semibold select-none ${
                            isGhActions
                              ? 'bg-ink text-canvas'
                              : isBot
                                ? 'border border-line bg-elevated text-ink-secondary'
                                : msg.is_self
                                  ? 'bg-accent text-white'
                                  : 'bg-elevated text-ink-secondary'
                          }`}
                        >
                          {isGhActions ? (
                            <Github className="h-4 w-4" />
                          ) : isBot ? (
                            <Bot className="h-3.5 w-3.5" />
                          ) : (
                            authorInitials(handle)
                          )}
                        </div>

                        <div className="min-w-0 flex-1">
                          <div className="flex flex-wrap items-center gap-2">
                            <span className="truncate text-[13.5px] font-semibold text-ink">
                              {handle}
                            </span>

                            {parsed.reviewVerdict === 'APPROVED' && (
                              <span className="inline-flex items-center gap-1 rounded-md border border-status-success/35 bg-status-success-soft px-1.5 py-0.5 text-[10px] font-bold tracking-wider text-status-success uppercase">
                                <CheckCircle2 className="h-3 w-3 shrink-0" />
                                <span>APPROVED</span>
                              </span>
                            )}
                            {parsed.reviewVerdict === 'CHANGES_REQUESTED' && (
                              <span className="inline-flex items-center gap-1 rounded-md border border-status-attention/35 bg-status-attention-soft px-1.5 py-0.5 text-[10px] font-bold tracking-wider text-status-attention uppercase">
                                <AlertCircle className="h-3 w-3 shrink-0" />
                                <span>CHANGES REQUESTED</span>
                              </span>
                            )}
                            {parsed.reviewVerdict === 'COMMENTED' && (
                              <span className="inline-flex items-center gap-1 rounded-md border border-line-subtle bg-elevated px-1.5 py-0.5 text-[10px] font-semibold tracking-wider text-ink-secondary uppercase">
                                REVIEWED
                              </span>
                            )}
                          </div>

                          <div className="mt-0.5 flex flex-wrap items-center gap-1.5 text-[11.5px] text-ink-muted">
                            {relTime && <span>{relTime}</span>}
                            {isBot && (
                              <span className="rounded border border-line bg-elevated px-1.5 py-0 text-[10px] font-bold tracking-wider text-ink-secondary uppercase">
                                BOT
                              </span>
                            )}
                            {parsed.inlineFilePath && (
                              <span className="inline-flex max-w-full items-center gap-1 rounded border border-line-subtle bg-canvas px-1.5 py-0.5 font-mono text-[11px] text-ink-secondary">
                                <FileCode2 className="h-3 w-3 shrink-0 text-ink-muted" />
                                <span className="truncate">
                                  {parsed.inlineFilePath}
                                  {parsed.inlineLineNumber
                                    ? `:${parsed.inlineLineNumber}`
                                    : ''}
                                </span>
                              </span>
                            )}
                          </div>
                        </div>
                      </div>

                      {/* Right Quick Actions: ✨ (Resolve with Agent) + ↗ (Permalink) */}
                      <div className="flex shrink-0 items-center gap-0.5">
                        <button
                          type="button"
                          disabled={workspaceBusyAction !== null}
                          onClick={() => handleResolveSingleCommentWithAgent(msg)}
                          title="Resolver este comentário com agente"
                          aria-label="Resolver este comentário com agente"
                          className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink disabled:opacity-45 cursor-pointer"
                        >
                          {isResolvingThis ? (
                            <Loader2 className="h-3.5 w-3.5 animate-spin text-accent" />
                          ) : (
                            <Sparkles className="h-3.5 w-3.5" />
                          )}
                        </button>

                        {commentPermalink && (
                          <a
                            href={commentPermalink}
                            target="_blank"
                            rel="noopener noreferrer"
                            title="Abrir comentário no GitHub"
                            aria-label="Abrir comentário no GitHub"
                            className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink"
                          >
                            <ExternalLink className="h-3.5 w-3.5" />
                          </a>
                        )}
                      </div>
                    </div>

                    {/* Card Body */}
                    {parsed.markdownBody ? (
                      <div className="mt-3">
                        <GitHubMarkdown
                          text={parsed.markdownBody}
                          messageSource={msg.source}
                        />
                      </div>
                    ) : parsed.reviewVerdict === 'APPROVED' ? (
                      <p className="mt-2.5 text-[12.5px] italic text-ink-muted">
                        Aprovou este Pull Request.
                      </p>
                    ) : null}

                    {/* Reactions */}
                    {msg.reactions && msg.reactions.length > 0 && (
                      <div className="mt-3 flex flex-wrap gap-1.5">
                        {msg.reactions.map((r) => (
                          <span
                            key={r.name}
                            className="inline-flex items-center gap-1 rounded-full border border-line-subtle bg-canvas px-2 py-0.5 text-[11.5px] text-ink-secondary"
                          >
                            <span>{formatReactionEmoji(r.name)}</span>
                            <span className="tabular-nums">{r.count}</span>
                          </span>
                        ))}
                      </div>
                    )}
                  </article>
                );
              })
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
