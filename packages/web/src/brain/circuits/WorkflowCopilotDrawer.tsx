import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type KeyboardEvent as ReactKeyboardEvent,
  type ReactNode,
} from 'react';
import {
  AlertCircle,
  BookOpen,
  Bot,
  Check,
  CheckCircle2,
  ChevronDown,
  ChevronRight,
  Cpu,
  FileText,
  History,
  Layers,
  Loader2,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Send,
  Sparkles,
  Square,
  Terminal,
  Trash2,
  Wrench,
  X,
} from 'lucide-react';
import { Button } from '../../shared/components/ui';
import { brainApi, normalizeChatStreamEvent } from '../api';
import type {
  ActionItem,
  BrainChatMessage,
  BrainChatSession,
  BrainChatStreamEvent,
  BrainChatToolCall,
  BrainDraftDiff,
  BrainWorkspaceMutation,
  FlowRun,
  FlowSpec,
  HarnessStatus,
  NodeSpec,
} from '../types';

interface CanonicalHarnessMeta {
  id: string;
  label: string;
  group: 'cli' | 'api';
  defaultModels: string[];
}

const CANONICAL_HARNESSES: CanonicalHarnessMeta[] = [
  {
    id: 'agy',
    label: 'Antigravity',
    group: 'cli',
    defaultModels: ['gemini-4-neon-high', 'gemini-4-carbon-high', 'gemini-4-hydrogen-high'],
  },
  {
    id: 'claude',
    label: 'Claude Code',
    group: 'cli',
    defaultModels: ['claude-sonnet-4-5', 'claude-opus-4-5'],
  },
  {
    id: 'codex',
    label: 'Codex',
    group: 'cli',
    defaultModels: ['gpt-5-codex', 'o3'],
  },
  {
    id: 'opencode',
    label: 'OpenCode',
    group: 'cli',
    defaultModels: [],
  },
  {
    id: 'acp',
    label: 'ACP Agent',
    group: 'cli',
    defaultModels: [],
  },
  {
    id: 'anthropic_api',
    label: 'Anthropic API',
    group: 'api',
    defaultModels: ['claude-sonnet-4-5', 'claude-3-7-sonnet-latest'],
  },
  {
    id: 'openai_api',
    label: 'OpenAI API',
    group: 'api',
    defaultModels: ['gpt-4.1', 'o3-mini'],
  },
  {
    id: 'gemini_api',
    label: 'Gemini API',
    group: 'api',
    defaultModels: ['gemini-2.5-pro', 'gemini-2.5-flash'],
  },
];

const WORKFLOW_QUICK_PROMPTS = [
  'Triar #incidents e abrir workspace em bugs críticos',
  'Monitorar DMs urgentes e sugerir resposta em Oversee',
  'Filtrar menções técnicas e salvar decisões na memória',
  'Explicar e otimizar os sinais e gates deste fluxo',
];

const RUN_QUICK_PROMPTS = [
  'Por que este nó foi inibido / caiu em fallback?',
  'Ajustar workflow para tratar este caso e re-simular nesta thread',
  'Extrair regra para calibration_rules.md',
];

function isRecord(val: unknown): val is Record<string, unknown> {
  return typeof val === 'object' && val !== null && !Array.isArray(val);
}

function isNotFoundError(err: unknown): boolean {
  if (
    err &&
    typeof err === 'object' &&
    'status' in err &&
    (err as { status?: unknown }).status === 404
  ) {
    return true;
  }
  const msg =
    err instanceof Error ? err.message.toLowerCase() : String(err ?? '').toLowerCase();
  return msg.includes('not found') || msg.includes('404');
}

function canonicalizeToolName(raw?: string): string {
  const clean = (raw || '').trim();
  if (!clean) return 'tool';
  return clean
    .replace(/^mcp__?[^_]+(?:_[^_]+)*?__?(?=workflow_)/i, '')
    .replace(/^mcp__?litchi_workflow__?/i, '')
    .replace(/^litchi_workflow(?:__|\.|\/|:|_)/i, '');
}

function unwrapToolCall(tc: BrainChatToolCall): {
  canonical: string;
  input: Record<string, unknown>;
} {
  let canonical = canonicalizeToolName(tc.tool_name || tc.name);
  let inp = isRecord(tc.input) ? tc.input : {};
  if (canonical.toLowerCase() === 'call_mcp_tool') {
    const innerTool =
      typeof inp.ToolName === 'string'
        ? inp.ToolName
        : typeof inp.toolName === 'string'
          ? inp.toolName
          : typeof inp.tool_name === 'string'
            ? inp.tool_name
            : '';
    if (innerTool) {
      canonical = canonicalizeToolName(innerTool);
      if (isRecord(inp.Arguments)) {
        inp = inp.Arguments;
      } else if (isRecord(inp.arguments)) {
        inp = inp.arguments;
      }
    }
  }
  return { canonical, input: inp };
}

interface ToolDisplayMeta {
  label: string;
  detail?: string;
  icon: ReactNode;
}

function describeToolCall(tc: BrainChatToolCall): ToolDisplayMeta {
  const { canonical, input: inp } = unwrapToolCall(tc);

  switch (canonical) {
    case 'workflow_get_context':
      return {
        label: 'Lendo contexto do workflow',
        icon: <Layers className="h-3 w-3" />,
      };
    case 'workflow_inspect_run': {
      const rid = typeof inp.run_id === 'string' && inp.run_id ? inp.run_id.slice(0, 8) : '';
      return {
        label: 'Inspecionando execução e thread',
        detail: rid ? `#${rid}` : undefined,
        icon: <History className="h-3 w-3" />,
      };
    }
    case 'workflow_apply_draft':
      return {
        label: 'Atualizando rascunho no canvas',
        icon: <Sparkles className="h-3 w-3" />,
      };
    case 'workflow_simulate': {
      const ch =
        isRecord(inp.test_input) && typeof inp.test_input.channel_name === 'string'
          ? inp.test_input.channel_name
          : typeof inp.thread_id === 'string' && inp.thread_id
            ? 'thread real'
            : undefined;
      return {
        label: 'Simulando dry-run do workflow',
        detail: ch,
        icon: <Play className="h-3 w-3" />,
      };
    }
    case 'workflow_get_agent': {
      const aid =
        typeof inp.id === 'string'
          ? inp.id
          : typeof inp.agent_id === 'string'
            ? inp.agent_id
            : undefined;
      return {
        label: 'Lendo agente',
        detail: aid ? `${aid}.yaml` : undefined,
        icon: <Terminal className="h-3 w-3" />,
      };
    }
    case 'workflow_upsert_agent': {
      const aid =
        typeof inp.id === 'string'
          ? inp.id
          : isRecord(inp.agent) && typeof inp.agent.id === 'string'
            ? inp.agent.id
            : undefined;
      return {
        label: 'Atualizando agente',
        detail: aid ? `agents/${aid}.yaml` : undefined,
        icon: <Terminal className="h-3 w-3" />,
      };
    }
    case 'workflow_get_context_doc': {
      const fn = typeof inp.filename === 'string' ? inp.filename : undefined;
      return {
        label: 'Lendo documento de contexto',
        detail: fn,
        icon: <BookOpen className="h-3 w-3" />,
      };
    }
    case 'workflow_upsert_context_doc': {
      const fn = typeof inp.filename === 'string' ? inp.filename : undefined;
      return {
        label: 'Atualizando documento de contexto',
        detail: fn ? `context/${fn}` : undefined,
        icon: <FileText className="h-3 w-3" />,
      };
    }
    case 'ToolSearch':
      return {
        label: 'Carregando ferramentas do workflow',
        icon: <Wrench className="h-3 w-3" />,
      };
    default:
      return {
        label: canonical,
        icon: <Wrench className="h-3 w-3" />,
      };
  }
}

function formatJsonCompact(val: unknown): string {
  if (val === undefined || val === null) return '';
  if (typeof val === 'string') {
    const trimmed = val.trim();
    if (
      (trimmed.startsWith('{') && trimmed.endsWith('}')) ||
      (trimmed.startsWith('[') && trimmed.endsWith(']'))
    ) {
      try {
        return JSON.stringify(JSON.parse(trimmed), null, 2);
      } catch {
        return val;
      }
    }
    return val;
  }
  try {
    return JSON.stringify(val, null, 2);
  } catch {
    return String(val);
  }
}

function formatSessionTimestamp(iso: string): string {
  if (!iso) return '';
  const ts = Date.parse(iso);
  if (Number.isNaN(ts)) return '';
  const d = new Date(ts);
  const now = new Date();
  const sameDay =
    d.getFullYear() === now.getFullYear() &&
    d.getMonth() === now.getMonth() &&
    d.getDate() === now.getDate();
  const hh = String(d.getHours()).padStart(2, '0');
  const mm = String(d.getMinutes()).padStart(2, '0');
  if (sameDay) return `${hh}:${mm}`;
  const dd = String(d.getDate()).padStart(2, '0');
  const mo = String(d.getMonth() + 1).padStart(2, '0');
  return `${dd}/${mo} ${hh}:${mm}`;
}

export function formatPinnedRunChipLabel(run: FlowRun, fallbackTotalNodes = 0): string {
  const traces = run.node_traces || [];
  const total = traces.length || fallbackTotalNodes;
  const fired = traces.filter((t) => t.status === 'activated').length;
  const modeLabel = run.mode === 'live' ? 'Run Live' : 'Run Teste';
  return `${modeLabel} · ${run.duration_ms}ms · ${fired}/${total} nós`;
}

function renderInlineMarkdown(text: string, keyPrefix: string): ReactNode[] {
  const tokens = text.split(/(`[^`]+`|\*\*[^*]+\*\*)/g);
  return tokens.map((tok, i) => {
    if (tok.startsWith('`') && tok.endsWith('`') && tok.length >= 2) {
      return (
        <code
          key={`${keyPrefix}-c-${i}`}
          className="rounded border border-line-subtle bg-canvas px-1 py-0.5 font-mono text-[11px] text-ink"
        >
          {tok.slice(1, -1)}
        </code>
      );
    }
    if (tok.startsWith('**') && tok.endsWith('**') && tok.length >= 4) {
      return (
        <strong key={`${keyPrefix}-b-${i}`} className="font-semibold text-ink">
          {tok.slice(2, -2)}
        </strong>
      );
    }
    return <span key={`${keyPrefix}-t-${i}`}>{tok}</span>;
  });
}

function FormattedAssistantText({
  content,
  streaming,
}: {
  content: string;
  streaming?: boolean;
}) {
  const blocks = useMemo(() => {
    const parts = content.split(/(```[\s\S]*?```)/g);
    return parts.filter((p) => p.length > 0);
  }, [content]);

  return (
    <div className="flex flex-col gap-2 text-[12.5px] leading-[1.58] text-ink break-words">
      {blocks.map((part, idx) => {
        if (part.startsWith('```') && part.endsWith('```')) {
          const inner = part.slice(3, -3);
          const firstNl = inner.indexOf('\n');
          const lang =
            firstNl >= 0 && firstNl < 24 ? inner.slice(0, firstNl).trim() : '';
          const code = firstNl >= 0 && firstNl < 24 ? inner.slice(firstNl + 1) : inner;
          return (
            <div
              key={`cb-${idx}`}
              className="overflow-hidden rounded-lg border border-line-subtle bg-canvas"
            >
              {lang && (
                <div className="border-b border-line-subtle bg-rail/60 px-2.5 py-1 font-mono text-[10px] text-ink-muted">
                  {lang}
                </div>
              )}
              <pre className="overflow-x-auto p-2.5 font-mono text-[11.2px] leading-relaxed text-ink">
                <code>{code.replace(/\n$/, '')}</code>
              </pre>
            </div>
          );
        }

        const lines = part.split('\n');
        return (
          <div key={`tb-${idx}`} className="flex flex-col gap-1">
            {lines.map((line, lIdx) => {
              const trimmed = line.trim();
              if (!trimmed) {
                return <div key={`sp-${lIdx}`} className="h-1" />;
              }
              const bulletMatch = /^[-*•]\s+(.*)$/.exec(trimmed);
              if (bulletMatch) {
                return (
                  <div key={`li-${lIdx}`} className="flex items-start gap-2 pl-1">
                    <span className="mt-[7px] h-1 w-1 shrink-0 rounded-full bg-ink-muted" />
                    <span className="min-w-0 flex-1">
                      {renderInlineMarkdown(bulletMatch[1], `${idx}-${lIdx}`)}
                    </span>
                  </div>
                );
              }
              const numMatch = /^(\d+)\.\s+(.*)$/.exec(trimmed);
              if (numMatch) {
                return (
                  <div key={`ol-${lIdx}`} className="flex items-start gap-1.5 pl-0.5">
                    <span className="shrink-0 font-mono text-[11px] text-ink-muted tabular-nums">
                      {numMatch[1]}.
                    </span>
                    <span className="min-w-0 flex-1">
                      {renderInlineMarkdown(numMatch[2], `${idx}-${lIdx}`)}
                    </span>
                  </div>
                );
              }
              if (trimmed.startsWith('### ')) {
                return (
                  <div
                    key={`h3-${lIdx}`}
                    className="pt-1 text-[12.5px] font-semibold text-ink"
                  >
                    {renderInlineMarkdown(trimmed.slice(4), `${idx}-${lIdx}`)}
                  </div>
                );
              }
              if (trimmed.startsWith('## ') || trimmed.startsWith('# ')) {
                const cleanHeading = trimmed.replace(/^#+\s+/, '');
                return (
                  <div
                    key={`h2-${lIdx}`}
                    className="pt-1 text-[13px] font-semibold text-ink"
                  >
                    {renderInlineMarkdown(cleanHeading, `${idx}-${lIdx}`)}
                  </div>
                );
              }
              return (
                <p key={`p-${lIdx}`} className="whitespace-pre-wrap">
                  {renderInlineMarkdown(line, `${idx}-${lIdx}`)}
                </p>
              );
            })}
          </div>
        );
      })}
      {streaming && (
        <span className="inline-block h-3.5 w-1.5 animate-pulse rounded-xs bg-accent align-middle" />
      )}
    </div>
  );
}

function ThoughtCollapsible({
  thought,
  activelyThinking,
}: {
  thought: string;
  activelyThinking: boolean;
}) {
  const [open, setOpen] = useState(false);

  return (
    <div className="overflow-hidden rounded-lg border border-line-subtle bg-canvas/60">
      <button
        type="button"
        onClick={() => setOpen((v) => !v)}
        className="flex w-full items-center justify-between gap-2 px-2.5 py-1.5 text-left text-[11px] text-ink-secondary transition-colors hover:bg-elevated/45 hover:text-ink cursor-pointer"
      >
        <div className="flex items-center gap-1.5">
          {activelyThinking ? (
            <Loader2 className="h-3 w-3 shrink-0 animate-spin text-accent" />
          ) : (
            <Cpu className="h-3 w-3 shrink-0 text-ink-muted" />
          )}
          <span className="font-medium">
            {activelyThinking ? 'Pensando…' : 'Pensamento'}
          </span>
        </div>
        {open ? (
          <ChevronDown className="h-3 w-3 shrink-0 text-ink-muted" />
        ) : (
          <ChevronRight className="h-3 w-3 shrink-0 text-ink-muted" />
        )}
      </button>

      {open && (
        <div className="max-h-44 overflow-y-auto overscroll-contain border-t border-line-subtle px-2.5 py-2 font-mono text-[11px] leading-relaxed whitespace-pre-wrap text-ink-secondary">
          {thought}
        </div>
      )}
    </div>
  );
}

function ToolCallCard({ tc }: { tc: BrainChatToolCall }) {
  const [expanded, setExpanded] = useState(false);
  const meta = useMemo(() => describeToolCall(tc), [tc]);
  const unwrappedInput = useMemo(() => {
    const { canonical, input } = unwrapToolCall(tc);
    if ((tc.tool_name || tc.name || '').toLowerCase() === 'call_mcp_tool' && canonical !== 'call_mcp_tool') {
      return input;
    }
    return tc.input;
  }, [tc]);
  const isRunning = tc.status === 'running';
  const isError = Boolean(tc.is_error) || tc.status === 'error';

  const inputFormatted = useMemo(() => formatJsonCompact(unwrappedInput), [unwrappedInput]);
  const outputFormatted = useMemo(
    () => formatJsonCompact(tc.error || tc.output),
    [tc.error, tc.output],
  );
  const hasDetails = Boolean(inputFormatted || outputFormatted);

  return (
    <div
      className={`overflow-hidden rounded-lg border text-[11.5px] transition-colors ${
        isError
          ? 'border-status-danger/35 bg-status-danger-soft/45'
          : 'border-line-subtle bg-canvas/75'
      }`}
    >
      <button
        type="button"
        disabled={!hasDetails}
        onClick={() => hasDetails && setExpanded((v) => !v)}
        className={`flex w-full items-center justify-between gap-2 px-2.5 py-1.5 text-left ${
          hasDetails ? 'hover:bg-elevated/45 cursor-pointer' : 'cursor-default'
        }`}
      >
        <div className="flex min-w-0 items-center gap-1.5">
          {isRunning ? (
            <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-accent" />
          ) : isError ? (
            <AlertCircle className="h-3.5 w-3.5 shrink-0 text-status-danger" />
          ) : (
            <CheckCircle2 className="h-3.5 w-3.5 shrink-0 text-status-success" />
          )}

          <span className="shrink-0 text-ink-muted">{meta.icon}</span>

          <span
            className={`truncate font-medium ${
              isError ? 'text-status-danger' : 'text-ink'
            }`}
          >
            {meta.label}
          </span>

          {meta.detail && (
            <span className="shrink-0 rounded border border-line-subtle bg-surface px-1.5 py-0.2 font-mono text-[10px] text-ink-secondary">
              {meta.detail}
            </span>
          )}
        </div>

        {hasDetails && (
          <span className="shrink-0 text-ink-muted">
            {expanded ? (
              <ChevronDown className="h-3 w-3" />
            ) : (
              <ChevronRight className="h-3 w-3" />
            )}
          </span>
        )}
      </button>

      {expanded && hasDetails && (
        <div className="flex flex-col gap-1.5 border-t border-line-subtle bg-canvas p-2.5">
          {inputFormatted && (
            <div>
              <div className="mb-0.5 font-mono text-[9.5px] font-semibold tracking-wider text-ink-muted uppercase">
                Entrada
              </div>
              <pre className="max-h-36 overflow-auto rounded border border-line-subtle bg-rail/60 p-2 font-mono text-[10.5px] leading-relaxed text-ink-secondary">
                {inputFormatted}
              </pre>
            </div>
          )}
          {outputFormatted && (
            <div>
              <div className="mb-0.5 font-mono text-[9.5px] font-semibold tracking-wider text-ink-muted uppercase">
                {isError ? 'Erro' : 'Resultado'}
              </div>
              <pre
                className={`max-h-40 overflow-auto rounded border p-2 font-mono text-[10.5px] leading-relaxed ${
                  isError
                    ? 'border-status-danger/30 bg-status-danger-soft text-status-danger'
                    : 'border-line-subtle bg-rail/60 text-ink-secondary'
                }`}
              >
                {outputFormatted}
              </pre>
            </div>
          )}
        </div>
      )}
    </div>
  );
}

export interface DraftUpdateMeta {
  mode?: 'live_ai' | 'session_load';
  sessionUpdatedAt?: string;
  sessionTitle?: string;
  serverDraftRev?: number;
}

export interface PendingCanvasDraftBanner {
  kind: 'merge_conflict' | 'session_restore';
  incomingFlow: FlowSpec;
  incomingDiff?: BrainDraftDiff;
  conflicts?: string[];
  sessionTitle?: string;
}

function extractLatestDraftDiff(msgs: BrainChatMessage[]): BrainDraftDiff | undefined {
  for (let i = msgs.length - 1; i >= 0; i--) {
    if (msgs[i].role !== 'user' && msgs[i].draft_diff) {
      return msgs[i].draft_diff;
    }
  }
  return undefined;
}

export interface WorkflowCopilotDrawerProps {
  open: boolean;
  wsConnected?: boolean;
  openFlow: FlowSpec;
  draftRev: number;
  selectedNode: NodeSpec | null;
  pinnedRun: FlowRun | null;
  harnesses: HarnessStatus[];
  focusNonce: number;
  startFreshNonce: number;
  canUndoDraft?: boolean;
  pendingDraftConflict?: PendingCanvasDraftBanner | null;
  onUndoDraft?: () => void;
  onAcceptDraftConflict?: () => void;
  onDismissDraftConflict?: () => void;
  onTurnDispatched?: (sentDraftFlow: FlowSpec) => void;
  onRestorePinnedRun?: (run: FlowRun | null) => void;
  onClose: () => void;
  onClearPinnedRun: () => void;
  onClearSelectedNode: () => void;
  onRefreshBrainConfig?: () => void | Promise<void>;
  subscribeChatEvents?: (cb: (ev: BrainChatStreamEvent) => void) => () => void;
  onDraftUpdated: (
    draftFlow: FlowSpec,
    draftDiff?: BrainDraftDiff,
    meta?: DraftUpdateMeta,
  ) => void;
  onSimulationCompleted: (run: FlowRun, proposedActions: ActionItem[]) => void;
  onWorkspaceMutated: (mutation: BrainWorkspaceMutation) => void;
  onWorkspaceReverted: (kind: 'agent' | 'context', targetId: string) => void;
  onRunningChange?: (running: boolean) => void;
  onNotice?: (message: string, tone?: 'info' | 'success' | 'danger') => void;
}

export function WorkflowCopilotDrawer({
  open,
  wsConnected = true,
  openFlow,
  draftRev,
  selectedNode,
  pinnedRun,
  harnesses,
  focusNonce,
  startFreshNonce,
  canUndoDraft = false,
  pendingDraftConflict = null,
  onUndoDraft,
  onAcceptDraftConflict,
  onDismissDraftConflict,
  onTurnDispatched,
  onRestorePinnedRun,
  onClose,
  onClearPinnedRun,
  onClearSelectedNode,
  onRefreshBrainConfig,
  subscribeChatEvents,
  onDraftUpdated,
  onSimulationCompleted,
  onWorkspaceMutated,
  onWorkspaceReverted,
  onRunningChange,
  onNotice,
}: WorkflowCopilotDrawerProps) {
  const [sessions, setSessions] = useState<BrainChatSession[]>([]);
  const [activeSession, setActiveSession] = useState<BrainChatSession | null>(null);
  const [messages, setMessages] = useState<BrainChatMessage[]>([]);
  const [loadingSessions, setLoadingSessions] = useState(false);
  const [loadingThread, setLoadingThread] = useState(false);
  const [isRunning, setIsRunning] = useState(false);
  const [stopping, setStopping] = useState(false);
  const [streamError, setStreamError] = useState<string | null>(null);

  const [selectedHarness, setSelectedHarness] = useState<string>('');
  const [selectedModel, setSelectedModel] = useState<string>('');
  const [userPickedHarness, setUserPickedHarness] = useState(false);
  const [refreshingHarnesses, setRefreshingHarnesses] = useState(false);

  const [sessionMenuOpen, setSessionMenuOpen] = useState(false);
  const [agentMenuOpen, setAgentMenuOpen] = useState(false);
  const [deletingSessionId, setDeletingSessionId] = useState<string | null>(null);
  const [revertingKey, setRevertingKey] = useState<string | null>(null);

  const [inputValue, setInputValue] = useState('');

  const textareaRef = useRef<HTMLTextAreaElement | null>(null);
  const feedRef = useRef<HTMLDivElement | null>(null);
  const stickToBottomRef = useRef(true);
  const activeSessionIdRef = useRef<string | null>(null);
  const openFlowIdRef = useRef<string>(openFlow.id);
  openFlowIdRef.current = openFlow.id;
  const loadedForFlowIdRef = useRef<string | null>(null);
  const lastFreshNonceRef = useRef<number>(0);
  const listSeqRef = useRef<number>(0);
  const threadSeqRef = useRef<number>(0);
  const lastStreamActivityRef = useRef<number>(0);
  const prevWsConnectedRef = useRef<boolean>(wsConnected);
  const lastSyncedDraftRevBySessionRef = useRef<Map<string, number>>(new Map());
  const pinnedRunRef = useRef<FlowRun | null>(pinnedRun);
  pinnedRunRef.current = pinnedRun;
  const loadSessionByIdRef = useRef<
    (id: string, opts?: { preserveExistingPinnedRun?: boolean }) => Promise<void>
  >(async () => {});

  const onDraftUpdatedRef = useRef(onDraftUpdated);
  onDraftUpdatedRef.current = onDraftUpdated;
  const onTurnDispatchedRef = useRef(onTurnDispatched);
  onTurnDispatchedRef.current = onTurnDispatched;
  const onRestorePinnedRunRef = useRef(onRestorePinnedRun);
  onRestorePinnedRunRef.current = onRestorePinnedRun;
  const onDismissDraftConflictRef = useRef(onDismissDraftConflict);
  onDismissDraftConflictRef.current = onDismissDraftConflict;
  const onSimulationCompletedRef = useRef(onSimulationCompleted);
  onSimulationCompletedRef.current = onSimulationCompleted;
  const onWorkspaceMutatedRef = useRef(onWorkspaceMutated);
  onWorkspaceMutatedRef.current = onWorkspaceMutated;
  const onRunningChangeRef = useRef(onRunningChange);
  onRunningChangeRef.current = onRunningChange;
  const onNoticeRef = useRef(onNotice);
  onNoticeRef.current = onNotice;

  useEffect(() => {
    onRunningChangeRef.current?.(isRunning);
  }, [isRunning]);

  // Merge live detected harnesses with canonical Coding Agent catalog
  const resolvedHarnesses = useMemo(() => {
    const byId = new Map<string, HarnessStatus>();
    for (const h of harnesses) {
      if (h && h.id) {
        byId.set(h.id, h);
      }
    }

    const out: Array<HarnessStatus & { displayLabel: string; group: 'cli' | 'api'; presetModels: string[] }> = [];
    const seen = new Set<string>();

    for (const meta of CANONICAL_HARNESSES) {
      const live = byId.get(meta.id);
      if (!live && meta.id === 'acp') {
        continue;
      }
      seen.add(meta.id);
      out.push({
        id: meta.id,
        label: live?.label || meta.label,
        displayLabel: live?.label || meta.label,
        protocol: live?.protocol,
        installed: live?.installed ?? false,
        binary_path: live?.binary_path,
        auth_source: live?.auth_source,
        ready: live?.ready ?? false,
        models: live?.models,
        group: meta.group,
        presetModels:
          live?.models && live.models.length > 0 ? live.models : meta.defaultModels,
      });
    }

    for (const h of harnesses) {
      if (!h?.id || seen.has(h.id)) continue;
      seen.add(h.id);
      out.push({
        ...h,
        displayLabel: h.label || h.id,
        group: h.id.endsWith('_api') || h.protocol === 'http-api' ? 'api' : 'cli',
        presetModels: h.models || [],
      });
    }

    return out;
  }, [harnesses]);

  // Auto-select best ready harness if user hasn't explicitly chosen one
  useEffect(() => {
    if (userPickedHarness || activeSession?.harness) return;
    const readyCli = resolvedHarnesses.find((h) => h.group === 'cli' && h.ready);
    const readyAny = readyCli ?? resolvedHarnesses.find((h) => h.ready);
    if (readyAny) {
      setSelectedHarness(readyAny.id);
    } else if (!selectedHarness) {
      setSelectedHarness(resolvedHarnesses[0]?.id || 'agy');
    }
  }, [resolvedHarnesses, userPickedHarness, activeSession?.harness, selectedHarness]);

  const currentHarnessMeta = useMemo(
    () =>
      resolvedHarnesses.find((h) => h.id === selectedHarness) ??
      resolvedHarnesses[0] ?? {
        id: selectedHarness || 'claude',
        displayLabel: selectedHarness || 'Claude Code',
        installed: false,
        ready: false,
        group: 'cli' as const,
        presetModels: [] as string[],
      },
    [resolvedHarnesses, selectedHarness],
  );

  // Auto-focus textarea when drawer opens or focusNonce increments
  useEffect(() => {
    if (!open) return;
    const timer = window.setTimeout(() => {
      textareaRef.current?.focus();
    }, 30);
    return () => window.clearTimeout(timer);
  }, [open, focusNonce]);

  // Keep message feed scrolled to bottom while streaming (unless user scrolled up)
  useEffect(() => {
    if (!open) return;
    const el = feedRef.current;
    if (!el || !stickToBottomRef.current) return;
    el.scrollTop = el.scrollHeight;
  }, [messages, isRunning, streamError, open]);

  const handleFeedScroll = () => {
    const el = feedRef.current;
    if (!el) return;
    const distFromBottom = el.scrollHeight - el.scrollTop - el.clientHeight;
    stickToBottomRef.current = distFromBottom < 64;
  };

  const resetToFreshConversation = useCallback(() => {
    threadSeqRef.current += 1;
    activeSessionIdRef.current = null;
    setActiveSession(null);
    setMessages([]);
    setIsRunning(false);
    setStreamError(null);
    setSessionMenuOpen(false);
    stickToBottomRef.current = true;
    onDismissDraftConflictRef.current?.();
  }, []);

  const pruneSessionLocally = useCallback(
    (sessionId: string) => {
      setSessions((prev) => {
        const remaining = prev.filter((s) => s.id !== sessionId);
        if (activeSessionIdRef.current === sessionId) {
          const nextId = remaining[0]?.id;
          queueMicrotask(() => {
            if (activeSessionIdRef.current !== sessionId) return;
            if (nextId) {
              void loadSessionByIdRef.current(nextId);
            } else {
              resetToFreshConversation();
            }
          });
        }
        return remaining;
      });
    },
    [resetToFreshConversation],
  );

  // Reset state when openFlow.id changes
  useEffect(() => {
    loadedForFlowIdRef.current = null;
    listSeqRef.current += 1;
    threadSeqRef.current += 1;
    activeSessionIdRef.current = null;
    lastSyncedDraftRevBySessionRef.current.clear();
    setSessions([]);
    setActiveSession(null);
    setMessages([]);
    setIsRunning(false);
    setStreamError(null);
    setInputValue('');
    setSessionMenuOpen(false);
    setAgentMenuOpen(false);
  }, [openFlow.id]);

  const syncRecoveredDraftIfNewer = useCallback(
    (detail: { session: BrainChatSession; messages: BrainChatMessage[] }) => {
      const sid = detail.session.id;
      if (!sid || !detail.session.draft_flow) return;
      if (
        detail.session.flow_id &&
        detail.session.flow_id !== openFlowIdRef.current
      ) {
        return;
      }
      const prevRev = lastSyncedDraftRevBySessionRef.current.get(sid) ?? 0;
      const nextRev = detail.session.draft_rev ?? 0;
      if (nextRev > prevRev) {
        lastSyncedDraftRevBySessionRef.current.set(sid, nextRev);
        onDraftUpdatedRef.current(
          detail.session.draft_flow,
          extractLatestDraftDiff(detail.messages),
          {
            mode: 'live_ai',
            sessionUpdatedAt: detail.session.updated_at,
            sessionTitle: detail.session.title,
            serverDraftRev: nextRev,
          },
        );
      }
    },
    [],
  );

  const loadSessionById = useCallback(
    async (
      sessionId: string,
      opts?: { preserveExistingPinnedRun?: boolean },
    ) => {
      const seq = ++threadSeqRef.current;
      setLoadingThread(true);
      setStreamError(null);
      setSessionMenuOpen(false);
      activeSessionIdRef.current = sessionId;
      try {
        const detail = await brainApi.getChatSession(sessionId);
        if (seq !== threadSeqRef.current) return;
        if (
          detail.session.flow_id &&
          detail.session.flow_id !== openFlowIdRef.current
        ) {
          return;
        }
        activeSessionIdRef.current = detail.session.id;
        setActiveSession(detail.session);
        setMessages(detail.messages);
        setIsRunning(detail.session.status === 'running');
        if (detail.session.harness) {
          setSelectedHarness(detail.session.harness);
        }
        setSelectedModel(detail.session.model || '');
        stickToBottomRef.current = true;

        const savedRev = detail.session.draft_rev ?? 0;
        lastSyncedDraftRevBySessionRef.current.set(detail.session.id, savedRev);
        if (detail.session.draft_flow && savedRev > 0) {
          onDraftUpdatedRef.current(
            detail.session.draft_flow,
            extractLatestDraftDiff(detail.messages),
            {
              mode: 'session_load',
              sessionUpdatedAt: detail.session.updated_at,
              sessionTitle: detail.session.title,
              serverDraftRev: savedRev,
            },
          );
        } else {
          onDismissDraftConflictRef.current?.();
        }

        const savedRunId = (detail.session.flow_run_id || '').trim();
        if (savedRunId) {
          if (!opts?.preserveExistingPinnedRun || !pinnedRunRef.current) {
            if (!pinnedRunRef.current || pinnedRunRef.current.id !== savedRunId) {
              const optimisticRun: FlowRun = {
                id: savedRunId,
                thread_id: '',
                flow_id: detail.session.flow_id || openFlowIdRef.current,
                flow_name: '',
                mode: 'dry_run',
                status: 'completed',
                node_traces: [],
                duration_ms: 0,
                created_at: detail.session.created_at,
              };
              pinnedRunRef.current = optimisticRun;
              onRestorePinnedRunRef.current?.(optimisticRun);
            }
            void brainApi
              .getRun(savedRunId)
              .then((runDetail) => {
                if (
                  activeSessionIdRef.current === detail.session.id &&
                  pinnedRunRef.current?.id === savedRunId
                ) {
                  onRestorePinnedRunRef.current?.(runDetail.run);
                }
              })
              .catch(() => {});
          }
        } else if (!opts?.preserveExistingPinnedRun && pinnedRunRef.current) {
          pinnedRunRef.current = null;
          onRestorePinnedRunRef.current?.(null);
        }
      } catch (err) {
        if (seq !== threadSeqRef.current) return;
        if (isNotFoundError(err)) {
          pruneSessionLocally(sessionId);
          return;
        }
        onNoticeRef.current?.(
          err instanceof Error ? err.message : 'Falha ao carregar conversa.',
          'danger',
        );
      } finally {
        if (seq === threadSeqRef.current) {
          setLoadingThread(false);
        }
      }
    },
    [pruneSessionLocally],
  );
  loadSessionByIdRef.current = loadSessionById;

  const refreshSessionsList = useCallback(
    async (opts?: { autoLoadFirst?: boolean; showSpinner?: boolean }) => {
      const flowId = openFlowIdRef.current;
      const seq = ++listSeqRef.current;
      if (opts?.showSpinner) {
        setLoadingSessions(true);
      }
      try {
        const res = await brainApi.listChatSessions({ flow_id: flowId, limit: 30 });
        if (seq !== listSeqRef.current || openFlowIdRef.current !== flowId) return;
        setSessions(res.sessions);
        if (opts?.autoLoadFirst && !activeSessionIdRef.current && res.sessions.length > 0) {
          void loadSessionById(res.sessions[0].id, { preserveExistingPinnedRun: true });
        }
      } catch {
        // Non-fatal on list refresh
      } finally {
        if (seq === listSeqRef.current) {
          setLoadingSessions(false);
        }
      }
    },
    [loadSessionById],
  );

  // Load sessions for current flow when flow opens (even before drawer opens so saved AI drafts
  // and still-running background turns restore immediately upon returning to Circuits)
  useEffect(() => {
    const wantsFresh = startFreshNonce > lastFreshNonceRef.current;
    if (wantsFresh) {
      lastFreshNonceRef.current = startFreshNonce;
      resetToFreshConversation();
    }

    if (loadedForFlowIdRef.current === openFlow.id) {
      return;
    }
    loadedForFlowIdRef.current = openFlow.id;
    void refreshSessionsList({ autoLoadFirst: !wantsFresh, showSpinner: open });
  }, [open, openFlow.id, startFreshNonce, resetToFreshConversation, refreshSessionsList]);

  // Ref-based lossless WebSocket chat_event subscription
  useEffect(() => {
    if (!subscribeChatEvents) return;

    const ensureAssistantSlot = (
      prev: BrainChatMessage[],
      sessionId: string,
      msgId?: string,
    ): { list: BrainChatMessage[]; idx: number } => {
      let lastUserIdx = -1;
      for (let i = prev.length - 1; i >= 0; i--) {
        if (prev[i].role === 'user') {
          lastUserIdx = i;
          break;
        }
      }

      for (let i = prev.length - 1; i > lastUserIdx; i--) {
        const m = prev[i];
        if (
          m.role === 'assistant' &&
          (m.status === 'streaming' ||
            m.id === '__streaming__' ||
            (Boolean(msgId) && m.id === msgId))
        ) {
          const list = [...prev];
          if (msgId && list[i].id === '__streaming__') {
            list[i] = { ...list[i], id: msgId };
          }
          return { list, idx: i };
        }
      }

      const placeholder: BrainChatMessage = {
        id: msgId || '__streaming__',
        session_id: sessionId,
        role: 'assistant',
        content: '',
        status: 'streaming',
        created_at: new Date().toISOString(),
      };
      return {
        list: [...prev, placeholder],
        idx: prev.length,
      };
    };

    const unsubscribe = subscribeChatEvents((rawEv) => {
      const ev = normalizeChatStreamEvent(rawEv) ?? rawEv;
      if (!ev || !ev.session_id) return;

      if (ev.type === 'session_deleted') {
        pruneSessionLocally(ev.session_id);
        return;
      }

      if (ev.session) {
        const incomingSess = ev.session;
        if (!incomingSess.flow_id || incomingSess.flow_id === openFlowIdRef.current) {
          setSessions((prev) => {
            const exists = prev.some((s) => s.id === incomingSess.id);
            return exists
              ? prev.map((s) => (s.id === incomingSess.id ? { ...s, ...incomingSess } : s))
              : [incomingSess, ...prev];
          });
        }
      }

      const curSid = activeSessionIdRef.current;
      if (!curSid || ev.session_id !== curSid) {
        return;
      }

      lastStreamActivityRef.current = Date.now();

      if (ev.session) {
        setActiveSession((prev) => (prev ? { ...prev, ...ev.session! } : ev.session!));
      }

      switch (ev.type) {
        case 'turn_started': {
          setIsRunning(true);
          setStreamError(null);
          stickToBottomRef.current = true;
          setMessages((prev) => ensureAssistantSlot(prev, curSid, ev.message_id).list);
          break;
        }

        case 'thought_delta': {
          const chunk = ev.delta ?? '';
          if (!chunk) break;
          setIsRunning(true);
          setMessages((prev) => {
            const { list, idx } = ensureAssistantSlot(prev, curSid, ev.message_id);
            const cur = list[idx];
            list[idx] = {
              ...cur,
              thought: (cur.thought || '') + chunk,
            };
            return list;
          });
          break;
        }

        case 'assistant_delta': {
          const chunk = ev.delta ?? '';
          if (!chunk) break;
          setIsRunning(true);
          setMessages((prev) => {
            const { list, idx } = ensureAssistantSlot(prev, curSid, ev.message_id);
            const cur = list[idx];
            list[idx] = {
              ...cur,
              content: (cur.content || '') + chunk,
            };
            return list;
          });
          break;
        }

        case 'tool_call': {
          if (!ev.tool_call) break;
          const incomingTc = ev.tool_call;
          setIsRunning(true);
          setMessages((prev) => {
            const { list, idx } = ensureAssistantSlot(prev, curSid, ev.message_id);
            const cur = list[idx];
            const existing = cur.tool_calls ? [...cur.tool_calls] : [];
            const matchIdx = existing.findIndex(
              (t) =>
                (Boolean(t.call_id) && t.call_id === incomingTc.call_id) ||
                (Boolean(t.id) && t.id === incomingTc.id),
            );
            if (matchIdx >= 0) {
              existing[matchIdx] = { ...existing[matchIdx], ...incomingTc };
            } else {
              existing.push(incomingTc);
            }
            list[idx] = { ...cur, tool_calls: existing };
            return list;
          });
          break;
        }

        case 'tool_result': {
          if (!ev.tool_call) break;
          const resTc = ev.tool_call;
          setMessages((prev) => {
            const { list, idx } = ensureAssistantSlot(prev, curSid, ev.message_id);
            const cur = list[idx];
            const existing = cur.tool_calls ? [...cur.tool_calls] : [];
            let matchIdx = existing.findIndex(
              (t) =>
                (Boolean(resTc.call_id) && t.call_id === resTc.call_id) ||
                (Boolean(resTc.id) && t.id === resTc.id),
            );
            if (matchIdx < 0) {
              const targetCanon = canonicalizeToolName(resTc.tool_name || resTc.name);
              for (let i = existing.length - 1; i >= 0; i--) {
                if (
                  existing[i].status === 'running' &&
                  (targetCanon === 'tool' ||
                    canonicalizeToolName(existing[i].tool_name || existing[i].name) ===
                      targetCanon)
                ) {
                  matchIdx = i;
                  break;
                }
              }
            }
            const nextStatus = resTc.is_error ? 'error' : 'completed';
            if (matchIdx >= 0) {
              const prevTc = existing[matchIdx];
              existing[matchIdx] = {
                ...prevTc,
                ...resTc,
                id: prevTc.id || resTc.id,
                call_id: prevTc.call_id || resTc.call_id,
                name:
                  prevTc.name && prevTc.name !== 'tool' ? prevTc.name : resTc.name,
                tool_name:
                  prevTc.tool_name && prevTc.tool_name !== 'tool'
                    ? prevTc.tool_name
                    : resTc.tool_name,
                input: resTc.input !== undefined ? resTc.input : prevTc.input,
                output: resTc.output !== undefined ? resTc.output : prevTc.output,
                status: nextStatus,
                is_error: Boolean(resTc.is_error),
              };
            } else {
              existing.push({
                ...resTc,
                status: nextStatus,
              });
            }
            list[idx] = { ...cur, tool_calls: existing };
            return list;
          });
          break;
        }

        case 'draft_updated': {
          if (ev.flow_id && ev.flow_id !== openFlowIdRef.current) {
            break;
          }
          const nextSrvRev =
            typeof ev.session?.draft_rev === 'number'
              ? ev.session.draft_rev
              : (lastSyncedDraftRevBySessionRef.current.get(curSid) ?? 0) + 1;
          lastSyncedDraftRevBySessionRef.current.set(curSid, nextSrvRev);
          if (ev.draft_flow) {
            onDraftUpdatedRef.current(ev.draft_flow, ev.draft_diff, {
              mode: 'live_ai',
              sessionUpdatedAt: ev.session?.updated_at,
              sessionTitle: ev.session?.title,
              serverDraftRev: nextSrvRev,
            });
          }
          if (ev.draft_diff) {
            setMessages((prev) => {
              const { list, idx } = ensureAssistantSlot(prev, curSid, ev.message_id);
              list[idx] = { ...list[idx], draft_diff: ev.draft_diff };
              return list;
            });
          }
          break;
        }

        case 'simulation_completed': {
          if (ev.simulation?.run) {
            onSimulationCompletedRef.current(
              ev.simulation.run,
              ev.simulation.proposed_actions || [],
            );
          }
          break;
        }

        case 'workspace_mutated': {
          if (ev.workspace_mutation) {
            const mut = ev.workspace_mutation;
            onWorkspaceMutatedRef.current(mut);
            setMessages((prev) => {
              const { list, idx } = ensureAssistantSlot(prev, curSid, ev.message_id);
              const cur = list[idx];
              const muts = cur.workspace_mutations ? [...cur.workspace_mutations] : [];
              const existIdx = muts.findIndex(
                (m) => m.kind === mut.kind && m.target_id === mut.target_id,
              );
              if (existIdx >= 0) {
                muts[existIdx] = { ...muts[existIdx], ...mut };
              } else {
                muts.push(mut);
              }
              list[idx] = { ...cur, workspace_mutations: muts };
              return list;
            });
          }
          break;
        }

        case 'turn_complete': {
          setIsRunning(false);
          setStopping(false);
          let needsSync = false;

          setMessages((prev) => {
            if (ev.message) {
              const finalMsg = ev.message;
              const { list, idx } = ensureAssistantSlot(
                prev,
                curSid,
                finalMsg.id || ev.message_id,
              );
              const cur = list[idx];
              const mergedTools = (
                finalMsg.tool_calls && finalMsg.tool_calls.length > 0
                  ? finalMsg.tool_calls
                  : cur.tool_calls
              )?.map((tc) =>
                tc.status === 'running' ? { ...tc, status: 'completed' } : tc,
              );
              list[idx] = {
                ...cur,
                ...finalMsg,
                id: finalMsg.id || cur.id,
                content: finalMsg.content || cur.content,
                thought: finalMsg.thought || cur.thought,
                tool_calls: mergedTools,
                draft_diff: finalMsg.draft_diff || cur.draft_diff,
                workspace_mutations:
                  finalMsg.workspace_mutations && finalMsg.workspace_mutations.length > 0
                    ? finalMsg.workspace_mutations
                    : cur.workspace_mutations,
                status: 'completed',
              };
              return list;
            }

            return prev.map((m) => {
              if (m.role !== 'assistant') return m;
              if (m.id === '__streaming__' || m.status === 'streaming') {
                if (m.id === '__streaming__' && !ev.message_id) {
                  needsSync = true;
                }
                return {
                  ...m,
                  id: ev.message_id && m.id === '__streaming__' ? ev.message_id : m.id,
                  status: 'completed',
                  tool_calls: m.tool_calls?.map((tc) =>
                    tc.status === 'running' ? { ...tc, status: 'completed' } : tc,
                  ),
                };
              }
              return m;
            });
          });

          if (needsSync || !ev.session) {
            void brainApi
              .getChatSession(curSid)
              .then((detail) => {
                if (activeSessionIdRef.current !== curSid) return;
                setActiveSession(detail.session);
                if (
                  !detail.session.flow_id ||
                  detail.session.flow_id === openFlowIdRef.current
                ) {
                  setSessions((prev) =>
                    prev.some((s) => s.id === detail.session.id)
                      ? prev.map((s) => (s.id === detail.session.id ? detail.session : s))
                      : [detail.session, ...prev],
                  );
                }
                if (detail.messages.length > 0) {
                  setMessages(detail.messages);
                }
                syncRecoveredDraftIfNewer(detail);
              })
              .catch(() => {});
          }
          break;
        }

        case 'error': {
          setIsRunning(false);
          setStopping(false);
          const errMsg = ev.error || 'Falha durante a execução do agente.';
          setStreamError(errMsg);
          setMessages((prev) =>
            prev.map((m) => {
              if (
                m.role === 'assistant' &&
                (m.status === 'streaming' || m.id === '__streaming__')
              ) {
                return {
                  ...m,
                  status: 'error',
                  error: errMsg,
                  tool_calls: m.tool_calls?.map((tc) =>
                    tc.status === 'running'
                      ? { ...tc, status: 'error', is_error: true }
                      : tc,
                  ),
                };
              }
              return m;
            }),
          );
          break;
        }
      }
    });

    return unsubscribe;
  }, [subscribeChatEvents, pruneSessionLocally]);

  // Recover missed messages & saved drafts immediately when WebSocket reconnects
  useEffect(() => {
    const wasConnected = prevWsConnectedRef.current;
    prevWsConnectedRef.current = wsConnected;
    if (!wasConnected && wsConnected) {
      const sid = activeSessionIdRef.current;
      if (!sid) return;
      void brainApi
        .getChatSession(sid)
        .then((detail) => {
          if (activeSessionIdRef.current !== sid) return;
          setActiveSession(detail.session);
          setIsRunning(detail.session.status === 'running');
          if (detail.session.status !== 'running') {
            setStopping(false);
          }
          if (detail.messages.length > 0) {
            setMessages(detail.messages);
          }
          syncRecoveredDraftIfNewer(detail);
        })
        .catch(() => {});
    }
  }, [wsConnected, syncRecoveredDraftIfNewer]);

  // Reconnect / missed turn_complete & missed draft_updated safety net
  useEffect(() => {
    if (!isRunning) return;
    const timer = window.setInterval(() => {
      const sid = activeSessionIdRef.current;
      if (!sid) return;
      if (Date.now() - lastStreamActivityRef.current < 8000) return;
      void brainApi
        .getChatSession(sid)
        .then((detail) => {
          if (activeSessionIdRef.current !== sid) return;
          syncRecoveredDraftIfNewer(detail);
          if (detail.session.status !== 'running') {
            setIsRunning(false);
            setStopping(false);
            setActiveSession(detail.session);
            if (
              !detail.session.flow_id ||
              detail.session.flow_id === openFlowIdRef.current
            ) {
              setSessions((prev) =>
                prev.some((s) => s.id === detail.session.id)
                  ? prev.map((s) => (s.id === detail.session.id ? detail.session : s))
                  : [detail.session, ...prev],
              );
            }
            if (detail.messages.length > 0) {
              setMessages(detail.messages);
            }
            if (detail.session.last_error) {
              setStreamError(detail.session.last_error);
            }
          }
        })
        .catch((err) => {
          if (isNotFoundError(err) && activeSessionIdRef.current === sid) {
            pruneSessionLocally(sid);
          }
        });
    }, 5000);
    return () => window.clearInterval(timer);
  }, [isRunning, pruneSessionLocally, syncRecoveredDraftIfNewer]);

  const handleSendMessage = useCallback(
    async (overridePrompt?: string) => {
      const content = (overridePrompt ?? inputValue).trim();
      if (!content || isRunning) return;

      threadSeqRef.current += 1;
      lastStreamActivityRef.current = Date.now();
      if (overridePrompt === undefined) {
        setInputValue('');
      }
      setStreamError(null);
      setSessionMenuOpen(false);
      setAgentMenuOpen(false);
      stickToBottomRef.current = true;

      const cleanDraft: FlowSpec = { ...openFlow, raw_yaml: undefined };
      const harnessToUse = selectedHarness || currentHarnessMeta.id || 'claude';
      const trimmedModel = selectedModel.trim();
      const activeRunIdToSend = pinnedRun?.id ?? '';

      let sessionId = activeSessionIdRef.current;
      const wasExistingSession = Boolean(sessionId);
      let tempUserId = '';
      setIsRunning(true);

      const createAndBindFreshSession = async (): Promise<string> => {
        const created = await brainApi.createChatSession({
          flow_id: openFlow.id,
          flow_run_id: activeRunIdToSend || undefined,
          title: content.slice(0, 64),
          harness: harnessToUse,
          model: trimmedModel || undefined,
          draft_flow: cleanDraft,
        });
        const newId = created.session.id;
        activeSessionIdRef.current = newId;
        lastSyncedDraftRevBySessionRef.current.set(
          newId,
          created.session.draft_rev ?? 0,
        );
        setActiveSession(created.session);
        setSessions((prev) => [
          created.session,
          ...prev.filter((s) => s.id !== created.session.id),
        ]);
        return newId;
      };

      try {
        if (!sessionId) {
          sessionId = await createAndBindFreshSession();
        }

        tempUserId = `temp_user_${Date.now()}`;
        const optimisticUserMsg: BrainChatMessage = {
          id: tempUserId,
          session_id: sessionId,
          role: 'user',
          content,
          created_at: new Date().toISOString(),
        };

        setMessages((prev) => [...prev, optimisticUserMsg]);
        onTurnDispatchedRef.current?.(cleanDraft);

        let sent: Awaited<ReturnType<typeof brainApi.sendChatMessage>>;
        try {
          sent = await brainApi.sendChatMessage(sessionId, {
            content,
            harness: harnessToUse,
            model: trimmedModel,
            draft_flow: cleanDraft,
            draft_rev: draftRev,
            active_run_id: activeRunIdToSend,
            selected_node_id: selectedNode?.id || undefined,
          });
        } catch (sendErr) {
          if (wasExistingSession && isNotFoundError(sendErr)) {
            const staleId = sessionId;
            setSessions((prev) => prev.filter((s) => s.id !== staleId));
            sessionId = await createAndBindFreshSession();
            setMessages([{ ...optimisticUserMsg, session_id: sessionId }]);
            sent = await brainApi.sendChatMessage(sessionId, {
              content,
              harness: harnessToUse,
              model: trimmedModel,
              draft_flow: cleanDraft,
              draft_rev: draftRev,
              active_run_id: activeRunIdToSend,
              selected_node_id: selectedNode?.id || undefined,
            });
          } else {
            throw sendErr;
          }
        }

        if (sent.session?.id) {
          if (typeof sent.session.draft_rev === 'number') {
            lastSyncedDraftRevBySessionRef.current.set(
              sent.session.id,
              sent.session.draft_rev,
            );
          }
          setActiveSession(sent.session);
          setSessions((prev) =>
            prev.some((s) => s.id === sent.session.id)
              ? prev.map((s) => (s.id === sent.session.id ? sent.session : s))
              : [sent.session, ...prev],
          );
        }

        if (sent.user_message?.id) {
          setMessages((prev) =>
            prev.map((m) => (m.id === tempUserId ? sent.user_message : m)),
          );
        }
      } catch (err) {
        setIsRunning(false);
        if (tempUserId) {
          setMessages((prev) => prev.filter((m) => m.id !== tempUserId));
        }
        if (overridePrompt === undefined) {
          setInputValue(content);
        }
        const msg =
          err instanceof Error ? err.message : 'Falha ao enviar mensagem ao Copilot.';
        setStreamError(msg);
        onNoticeRef.current?.(msg, 'danger');
      }
    },
    [
      inputValue,
      isRunning,
      openFlow,
      selectedHarness,
      currentHarnessMeta.id,
      selectedModel,
      pinnedRun,
      draftRev,
      selectedNode,
    ],
  );

  const handleStopSession = async () => {
    const sid = activeSessionIdRef.current;
    if (!sid || stopping) return;
    setStopping(true);
    try {
      const res = await brainApi.stopChatSession(sid);
      setIsRunning(false);
      if (res.session) {
        setActiveSession(res.session);
      }
    } catch (err) {
      onNoticeRef.current?.(
        err instanceof Error ? err.message : 'Falha ao interromper sessão.',
        'danger',
      );
    } finally {
      setStopping(false);
    }
  };

  const handleDeleteSession = async (sessionId: string) => {
    if (deletingSessionId) return;
    setDeletingSessionId(sessionId);
    try {
      await brainApi.deleteChatSession(sessionId);
      pruneSessionLocally(sessionId);
    } catch (err) {
      if (isNotFoundError(err)) {
        pruneSessionLocally(sessionId);
        return;
      }
      onNoticeRef.current?.(
        err instanceof Error ? err.message : 'Falha ao excluir conversa.',
        'danger',
      );
    } finally {
      setDeletingSessionId(null);
    }
  };

  const handleRevertMutation = async (
    messageId: string,
    mut: BrainWorkspaceMutation,
  ) => {
    const sid = activeSessionIdRef.current;
    if (!sid || !messageId || messageId === '__streaming__') return;
    const key = `${messageId}:${mut.kind}:${mut.target_id}`;
    setRevertingKey(key);
    try {
      await brainApi.revertChatMutation(sid, {
        message_id: messageId,
        kind: mut.kind,
        target_id: mut.target_id,
      });
      setMessages((prev) =>
        prev.map((m) => {
          if (m.id !== messageId || !m.workspace_mutations) return m;
          return {
            ...m,
            workspace_mutations: m.workspace_mutations.map((wm) =>
              wm.kind === mut.kind && wm.target_id === mut.target_id
                ? { ...wm, reverted: true }
                : wm,
            ),
          };
        }),
      );
      onWorkspaceReverted(mut.kind, mut.target_id);
      onNoticeRef.current?.(
        `Alteração em ${
          mut.kind === 'agent' ? `agents/${mut.target_id}.yaml` : `context/${mut.target_id}`
        } revertida.`,
        'success',
      );
    } catch (err) {
      onNoticeRef.current?.(
        err instanceof Error ? err.message : 'Falha ao reverter alteração.',
        'danger',
      );
    } finally {
      setRevertingKey(null);
    }
  };

  const handleRefreshHarnesses = async () => {
    if (!onRefreshBrainConfig || refreshingHarnesses) return;
    setRefreshingHarnesses(true);
    try {
      await onRefreshBrainConfig();
    } finally {
      setRefreshingHarnesses(false);
    }
  };

  const handleKeyDown = (ev: ReactKeyboardEvent<HTMLTextAreaElement>) => {
    if (ev.key === 'Enter' && !ev.shiftKey && !ev.nativeEvent.isComposing) {
      ev.preventDefault();
      void handleSendMessage();
    }
  };

  const dropdownSessions = useMemo(() => {
    const filtered = sessions.filter(
      (s) => !s.flow_id || s.flow_id === openFlow.id,
    );
    if (
      activeSession &&
      (!activeSession.flow_id || activeSession.flow_id === openFlow.id) &&
      !filtered.some((s) => s.id === activeSession.id)
    ) {
      return [activeSession, ...filtered];
    }
    return filtered;
  }, [sessions, activeSession, openFlow.id]);

  const latestDraftDiffMsgIdx = useMemo(() => {
    for (let i = messages.length - 1; i >= 0; i--) {
      if (messages[i].role !== 'user' && messages[i].draft_diff) {
        return i;
      }
    }
    return -1;
  }, [messages]);

  const latestActiveMutationMsgIdxByTarget = useMemo(() => {
    const map = new Map<string, number>();
    messages.forEach((m, idx) => {
      if (m.role === 'user' || !m.workspace_mutations) return;
      for (const mut of m.workspace_mutations) {
        if (!mut.reverted) {
          map.set(`${mut.kind}:${mut.target_id}`, idx);
        }
      }
    });
    return map;
  }, [messages]);

  const harnessTooltip = useMemo(() => {
    const statusText = currentHarnessMeta.ready
      ? 'Pronto'
      : currentHarnessMeta.installed
        ? 'Instalado (sem credencial)'
        : 'Não detectado';
    const authPart = currentHarnessMeta.auth_source
      ? ` · Auth: ${currentHarnessMeta.auth_source}`
      : '';
    const binPart = currentHarnessMeta.binary_path
      ? ` · ${currentHarnessMeta.binary_path}`
      : '';
    return `${currentHarnessMeta.displayLabel} — ${statusText}${authPart}${binPart}`;
  }, [currentHarnessMeta]);

  return (
    <aside
      data-no-drag="1"
      data-no-wheel="1"
      onPointerDown={(e) => e.stopPropagation()}
      onWheel={(e) => e.stopPropagation()}
      className={
        open
          ? 'relative z-20 flex h-full w-[380px] shrink-0 flex-col border-l border-line-subtle bg-surface text-ink sm:w-[410px]'
          : 'hidden'
      }
    >
      {/* Top Header: Title + Session Switcher + New Chat + Close */}
      <div className="flex h-10 shrink-0 items-center justify-between gap-1.5 border-b border-line-subtle bg-rail/75 px-3">
        <div className="relative flex min-w-0 flex-1 items-center gap-1.5">
          <Sparkles className="h-3.5 w-3.5 shrink-0 text-accent" />

          <button
            type="button"
            onClick={() => {
              setAgentMenuOpen(false);
              setSessionMenuOpen((prev) => {
                const next = !prev;
                if (next) {
                  void refreshSessionsList();
                }
                return next;
              });
            }}
            title="Alternar conversa deste fluxo"
            className="inline-flex max-w-[235px] min-w-0 items-center gap-1 rounded-md px-1.5 py-1 text-left text-[12.5px] font-semibold text-ink transition-colors hover:bg-elevated cursor-pointer"
          >
            <span className="truncate">
              {activeSession ? activeSession.title : 'Nova conversa'}
            </span>
            <ChevronDown className="h-3 w-3 shrink-0 text-ink-muted" />
          </button>

          {sessionMenuOpen && (
            <div className="absolute top-9 left-0 z-40 w-[320px] overflow-hidden rounded-xl border border-line bg-surface shadow-elevated">
              <div className="border-b border-line-subtle p-1.5">
                <button
                  type="button"
                  onClick={() => {
                    resetToFreshConversation();
                    textareaRef.current?.focus();
                  }}
                  className="flex w-full items-center gap-2 rounded-lg px-2.5 py-2 text-left text-[12px] font-semibold text-accent transition-colors hover:bg-accent-soft cursor-pointer"
                >
                  <Plus className="h-3.5 w-3.5" />
                  <span>Nova conversa</span>
                </button>
              </div>

              <div className="max-h-64 divide-y divide-line-subtle overflow-y-auto overscroll-contain">
                {loadingSessions && dropdownSessions.length === 0 ? (
                  <div className="flex items-center justify-center gap-2 py-6 text-[11.5px] text-ink-muted">
                    <Loader2 className="h-3.5 w-3.5 animate-spin" />
                    <span>Carregando conversas…</span>
                  </div>
                ) : dropdownSessions.length === 0 ? (
                  <div className="px-3 py-5 text-center text-[11.5px] text-ink-muted">
                    Nenhuma conversa anterior para este fluxo.
                  </div>
                ) : (
                  dropdownSessions.map((sess) => {
                    const isCurrent = activeSession?.id === sess.id;
                    const isDeleting = deletingSessionId === sess.id;
                    return (
                      <div
                        key={sess.id}
                        className={`group flex items-center justify-between gap-2 px-2.5 py-2 transition-colors ${
                          isCurrent ? 'bg-elevated/85' : 'hover:bg-elevated/45'
                        }`}
                      >
                        <button
                          type="button"
                          onClick={() => void loadSessionById(sess.id)}
                          className="min-w-0 flex-1 text-left cursor-pointer"
                        >
                          <div className="truncate text-[12px] font-medium text-ink">
                            {sess.title || 'Conversa sem título'}
                          </div>
                          <div className="mt-0.5 flex items-center gap-1.5 font-mono text-[10px] text-ink-muted">
                            <span>{sess.harness}</span>
                            {sess.updated_at && (
                              <>
                                <span>·</span>
                                <span>{formatSessionTimestamp(sess.updated_at)}</span>
                              </>
                            )}
                          </div>
                        </button>

                        <button
                          type="button"
                          disabled={isDeleting}
                          title="Excluir conversa"
                          aria-label="Excluir conversa"
                          onClick={(e) => {
                            e.stopPropagation();
                            void handleDeleteSession(sess.id);
                          }}
                          className={`inline-flex h-6 w-6 shrink-0 items-center justify-center rounded-md text-ink-muted transition-all hover:bg-status-danger-soft hover:text-status-danger disabled:opacity-40 cursor-pointer ${
                            isDeleting ? 'opacity-100' : 'opacity-0 group-hover:opacity-100'
                          }`}
                        >
                          {isDeleting ? (
                            <Loader2 className="h-3 w-3 animate-spin" />
                          ) : (
                            <Trash2 className="h-3 w-3" />
                          )}
                        </button>
                      </div>
                    );
                  })
                )}
              </div>
            </div>
          )}
        </div>

        <div className="flex shrink-0 items-center gap-0.5">
          <button
            type="button"
            title="Nova conversa"
            aria-label="Nova conversa"
            onClick={() => {
              resetToFreshConversation();
              textareaRef.current?.focus();
            }}
            className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
          >
            <Plus className="h-3.5 w-3.5" />
          </button>

          <button
            type="button"
            title="Fechar Copilot (⌘J)"
            aria-label="Fechar Copilot"
            onClick={onClose}
            className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
          >
            <X className="h-3.5 w-3.5" />
          </button>
        </div>
      </div>

      {/* Subheader: Coding Agent (Harness) + Readiness Dot + Auth Tooltip + Model Selector */}
      <div className="relative flex shrink-0 items-center justify-between gap-2 border-b border-line-subtle bg-rail/35 px-3 py-1.5">
        <button
          type="button"
          title={harnessTooltip}
          onClick={() => {
            setSessionMenuOpen(false);
            setAgentMenuOpen((v) => !v);
          }}
          className="inline-flex min-w-0 items-center gap-1.5 rounded-md border border-line bg-canvas px-2 py-1 text-[11.5px] font-medium text-ink transition-colors hover:border-line-strong hover:bg-elevated cursor-pointer"
        >
          <span
            className={`h-2 w-2 shrink-0 rounded-full ${
              currentHarnessMeta.ready
                ? 'bg-status-success'
                : currentHarnessMeta.installed
                  ? 'bg-status-attention'
                  : 'bg-ink-muted'
            }`}
          />
          <span className="truncate">{currentHarnessMeta.displayLabel}</span>
          {currentHarnessMeta.auth_source && (
            <span className="hidden max-w-[105px] truncate font-mono text-[10px] text-ink-muted sm:inline">
              · {currentHarnessMeta.auth_source}
            </span>
          )}
          <ChevronDown className="h-3 w-3 shrink-0 text-ink-muted" />
        </button>

        <input
          type="text"
          value={selectedModel}
          onChange={(e) => setSelectedModel(e.target.value)}
          placeholder="Modelo (padrão)"
          aria-label="Modelo opcional"
          title="Modelo opcional (ex: claude-sonnet-4-5, gemini-2.5-pro, gpt-5-codex). Pode ser trocado no meio da conversa."
          className="h-[26px] w-[132px] shrink-0 rounded-md border border-line-subtle bg-canvas px-2 font-mono text-[10.5px] text-ink placeholder:text-ink-muted outline-none transition-colors focus:border-accent"
        />

        {agentMenuOpen && (
          <div className="absolute top-9 right-3 left-3 z-40 overflow-hidden rounded-xl border border-line bg-surface shadow-elevated">
            <div className="flex items-center justify-between border-b border-line-subtle bg-rail/55 px-3 py-2">
              <span className="font-mono text-[10.5px] font-semibold tracking-wider text-ink-secondary uppercase">
                Coding Agent
              </span>
              {onRefreshBrainConfig && (
                <button
                  type="button"
                  onClick={() => void handleRefreshHarnesses()}
                  title="Re-detectar agentes instalados no host"
                  className="inline-flex items-center gap-1 rounded px-1.5 py-0.5 text-[10.5px] text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                >
                  <RefreshCw
                    className={`h-3 w-3 ${refreshingHarnesses ? 'animate-spin' : ''}`}
                  />
                  <span>Atualizar</span>
                </button>
              )}
            </div>

            <div className="max-h-64 divide-y divide-line-subtle overflow-y-auto overscroll-contain">
              {resolvedHarnesses.map((h) => {
                const active = h.id === currentHarnessMeta.id;
                return (
                  <button
                    key={h.id}
                    type="button"
                    title={
                      h.binary_path
                        ? `${h.displayLabel} (${h.binary_path})${
                            h.auth_source ? ` · ${h.auth_source}` : ''
                          }`
                        : h.auth_source || h.displayLabel
                    }
                    onClick={() => {
                      setUserPickedHarness(true);
                      setSelectedHarness(h.id);
                      if (
                        selectedModel &&
                        h.presetModels.length > 0 &&
                        !h.presetModels.includes(selectedModel)
                      ) {
                        setSelectedModel('');
                      }
                      setAgentMenuOpen(false);
                    }}
                    className={`flex w-full items-center justify-between gap-2 px-3 py-2 text-left transition-colors cursor-pointer ${
                      active ? 'bg-elevated/85' : 'hover:bg-elevated/45'
                    }`}
                  >
                    <div className="min-w-0 flex-1">
                      <div className="flex items-center gap-2">
                        <span
                          className={`h-2 w-2 shrink-0 rounded-full ${
                            h.ready
                              ? 'bg-status-success'
                              : h.installed
                                ? 'bg-status-attention'
                                : 'bg-ink-muted'
                          }`}
                        />
                        <span className="truncate text-[12px] font-medium text-ink">
                          {h.displayLabel}
                        </span>
                        <span className="rounded bg-canvas px-1 py-0.2 font-mono text-[9.5px] text-ink-muted">
                          {h.group === 'api' ? 'API' : 'CLI'}
                        </span>
                      </div>

                      <div className="mt-0.5 flex items-center gap-1.5 pl-4 font-mono text-[10px] text-ink-muted">
                        <span>
                          {h.ready
                            ? h.auth_source || 'pronto'
                            : h.installed
                              ? 'sem credencial'
                              : 'não detectado'}
                        </span>
                      </div>
                    </div>

                    {active && <Check className="h-3.5 w-3.5 shrink-0 text-accent" />}
                  </button>
                );
              })}
            </div>

            {currentHarnessMeta.presetModels.length > 0 && (
              <div className="border-t border-line-subtle bg-rail/40 px-3 py-2">
                <div className="mb-1.5 font-mono text-[9.5px] tracking-wider text-ink-muted uppercase">
                  Presets de modelo ({currentHarnessMeta.displayLabel})
                </div>
                <div className="flex flex-wrap gap-1">
                  <button
                    type="button"
                    onClick={() => {
                      setSelectedModel('');
                      setAgentMenuOpen(false);
                    }}
                    className={`rounded-md border px-2 py-0.5 font-mono text-[10px] transition-colors cursor-pointer ${
                      !selectedModel
                        ? 'border-accent/45 bg-accent-soft text-accent'
                        : 'border-line-subtle bg-canvas text-ink-secondary hover:text-ink'
                    }`}
                  >
                    padrão
                  </button>
                  {currentHarnessMeta.presetModels.map((m) => (
                    <button
                      key={m}
                      type="button"
                      onClick={() => {
                        setSelectedModel(m);
                        setAgentMenuOpen(false);
                      }}
                      className={`rounded-md border px-2 py-0.5 font-mono text-[10px] transition-colors cursor-pointer ${
                        selectedModel === m
                          ? 'border-accent/45 bg-accent-soft text-accent'
                          : 'border-line-subtle bg-canvas text-ink-secondary hover:text-ink'
                      }`}
                    >
                      {m}
                    </button>
                  ))}
                </div>
              </div>
            )}
          </div>
        )}
      </div>

      {/* Scrollable Transcript Area */}
      <div
        ref={feedRef}
        onScroll={handleFeedScroll}
        onClick={() => {
          if (sessionMenuOpen) setSessionMenuOpen(false);
          if (agentMenuOpen) setAgentMenuOpen(false);
        }}
        className="min-h-0 flex-1 overflow-y-auto overscroll-contain px-3.5 py-3.5"
      >
        {loadingThread ? (
          <div className="flex h-full items-center justify-center gap-2 text-[12px] text-ink-muted">
            <Loader2 className="h-4 w-4 animate-spin" />
            <span>Carregando histórico…</span>
          </div>
        ) : messages.length === 0 ? (
          <div className="flex h-full flex-col justify-between gap-4">
            <div className="mt-4 flex flex-col items-start gap-2.5">
              <div className="flex h-9 w-9 items-center justify-center rounded-xl border border-accent/25 bg-accent-soft text-accent">
                {pinnedRun ? <Bot className="h-4 w-4" /> : <Sparkles className="h-4 w-4" />}
              </div>

              <div>
                <div className="text-[13.5px] font-semibold text-ink">
                  {pinnedRun
                    ? 'Analisar execução com IA'
                    : 'Copilot de Workflows do Brain'}
                </div>
                <p className="mt-1 text-[12px] leading-relaxed text-ink-secondary">
                  {pinnedRun
                    ? 'Inspecione sinais, descubra por que um nó foi inibido ou caiu em fallback, ajuste o grafo ao vivo e re-simule nesta mesma thread.'
                    : 'Descreva o fluxo que deseja criar ou ajustar. Você pode editar os nós manualmente no canvas a qualquer momento enquanto conversa com a IA.'}
                </p>
              </div>
            </div>

            <div className="flex flex-col gap-1.5">
              <div className="font-mono text-[10px] font-semibold tracking-wider text-ink-muted uppercase">
                {pinnedRun ? 'Sugestões para esta execução' : 'Começar rápido'}
              </div>
              {(pinnedRun ? RUN_QUICK_PROMPTS : WORKFLOW_QUICK_PROMPTS).map((prompt) => (
                <button
                  key={prompt}
                  type="button"
                  disabled={isRunning}
                  onClick={() => void handleSendMessage(prompt)}
                  className="flex w-full items-center justify-between gap-2 rounded-xl border border-line-subtle bg-canvas/85 px-3 py-2 text-left text-[12px] text-ink transition-all hover:border-accent/45 hover:bg-elevated/65 disabled:opacity-50 cursor-pointer"
                >
                  <span className="leading-snug">{prompt}</span>
                  <Sparkles className="h-3 w-3 shrink-0 text-accent" />
                </button>
              ))}
            </div>
          </div>
        ) : (
          <div className="flex flex-col gap-3.5">
            {messages.map((msg, msgIdx) => {
              const isUser = msg.role === 'user';
              const isLast = msgIdx === messages.length - 1;
              const isStreamingMsg =
                !isUser &&
                (msg.status === 'streaming' ||
                  msg.id === '__streaming__' ||
                  (isRunning && isLast));

              if (isUser) {
                return (
                  <div key={msg.id || msgIdx} className="flex justify-end">
                    <div className="max-w-[88%] rounded-2xl rounded-br-md border border-line bg-elevated px-3 py-2 text-[12.5px] leading-relaxed whitespace-pre-wrap text-ink break-words">
                      {msg.content}
                    </div>
                  </div>
                );
              }

              const activelyThinking = Boolean(
                isStreamingMsg && msg.thought && !msg.content && !msg.tool_calls?.length,
              );

              return (
                <div key={msg.id || msgIdx} className="flex flex-col gap-2">
                  {/* Collapsible Pensamento */}
                  {msg.thought && (
                    <ThoughtCollapsible
                      thought={msg.thought}
                      activelyThinking={activelyThinking}
                    />
                  )}

                  {/* Tool Call Cards */}
                  {msg.tool_calls && msg.tool_calls.length > 0 && (
                    <div className="flex flex-col gap-1.5">
                      {msg.tool_calls.map((tc, tcIdx) => (
                        <ToolCallCard
                          key={tc.call_id || tc.id || `${msg.id}-tc-${tcIdx}`}
                          tc={tc}
                        />
                      ))}
                    </div>
                  )}

                  {/* Assistant Text */}
                  {msg.content ? (
                    <div className="px-0.5">
                      <FormattedAssistantText
                        content={msg.content}
                        streaming={isStreamingMsg}
                      />
                    </div>
                  ) : isStreamingMsg && !msg.thought && !msg.tool_calls?.length ? (
                    <div className="flex items-center gap-2 px-0.5 py-1 text-[12px] text-ink-muted">
                      <Loader2 className="h-3.5 w-3.5 animate-spin text-accent" />
                      <span>Gerando resposta…</span>
                    </div>
                  ) : null}

                  {/* Inline Canvas Diff Summary Card with 1-Click Desfazer */}
                  {msg.draft_diff && (
                    <div className="flex items-center justify-between gap-2 rounded-xl border border-status-success/35 bg-status-success-soft/45 px-2.5 py-2 text-[11.5px]">
                      <div className="flex min-w-0 items-center gap-2">
                        <span className="flex h-6 w-6 shrink-0 items-center justify-center rounded-md bg-status-success-soft text-status-success">
                          <Sparkles className="h-3.5 w-3.5" />
                        </span>
                        <div className="min-w-0">
                          <div className="truncate text-[11.5px] font-semibold text-ink">
                            Canvas atualizado
                          </div>
                          {msg.draft_diff.summary && (
                            <div className="truncate text-[11px] text-ink-secondary">
                              {msg.draft_diff.summary}
                            </div>
                          )}
                        </div>
                      </div>

                      {msgIdx === latestDraftDiffMsgIdx && canUndoDraft && onUndoDraft && (
                        <button
                          type="button"
                          disabled={isRunning}
                          title={
                            isRunning
                              ? 'Aguarde o fim do turno para desfazer'
                              : 'Desfazer última atualização da IA no canvas'
                          }
                          onClick={onUndoDraft}
                          className="inline-flex h-6 shrink-0 items-center gap-1 rounded-md border border-line bg-surface px-2 text-[11px] font-medium text-ink-secondary transition-colors hover:border-line-strong hover:bg-elevated hover:text-ink disabled:opacity-45 cursor-pointer"
                        >
                          <RotateCcw className="h-3 w-3" />
                          <span>Desfazer</span>
                        </button>
                      )}
                    </div>
                  )}

                  {/* Inline Workspace Mutation Cards (`agents/*.yaml` & `context/*.md`) with 1-Click Reverter */}
                  {msg.workspace_mutations && msg.workspace_mutations.length > 0 && (
                    <div className="flex flex-col gap-1.5">
                      {msg.workspace_mutations.map((mut, mutIdx) => {
                        const mutKey = `${msg.id}:${mut.kind}:${mut.target_id}`;
                        const isReverting = revertingKey === mutKey;
                        const filePath =
                          mut.kind === 'agent'
                            ? `agents/${mut.target_id.replace(/\.ya?ml$/i, '')}.yaml`
                            : `context/${mut.target_id}`;
                        const actionLabel =
                          mut.action === 'created'
                            ? 'Criado'
                            : mut.action === 'deleted'
                              ? 'Removido'
                              : 'Atualizado';
                        const latestTargetMsgIdx =
                          latestActiveMutationMsgIdxByTarget.get(
                            `${mut.kind}:${mut.target_id}`,
                          );
                        const isSupersededByNewerEdit =
                          !mut.reverted &&
                          latestTargetMsgIdx !== undefined &&
                          latestTargetMsgIdx > msgIdx;
                        const canRevert =
                          !mut.reverted &&
                          !isSupersededByNewerEdit &&
                          Boolean(msg.id) &&
                          msg.id !== '__streaming__' &&
                          !isRunning;

                        return (
                          <div
                            key={`${mutKey}-${mutIdx}`}
                            className="flex items-center justify-between gap-2 rounded-xl border border-line bg-canvas/90 px-2.5 py-2 text-[11.5px]"
                          >
                            <div className="flex min-w-0 items-center gap-2">
                              <span className="flex h-6 w-6 shrink-0 items-center justify-center rounded-md bg-elevated text-ink-secondary">
                                {mut.kind === 'agent' ? (
                                  <Terminal className="h-3.5 w-3.5" />
                                ) : (
                                  <BookOpen className="h-3.5 w-3.5" />
                                )}
                              </span>
                              <div className="min-w-0">
                                <div className="flex items-center gap-1.5">
                                  <span className="truncate font-mono text-[11px] font-semibold text-ink">
                                    {filePath}
                                  </span>
                                  <span
                                    className={`shrink-0 rounded px-1.5 py-0.2 font-mono text-[9.5px] font-semibold ${
                                      mut.reverted
                                        ? 'bg-elevated text-ink-muted'
                                        : 'bg-status-info-soft text-status-info'
                                    }`}
                                  >
                                    {mut.reverted ? 'Revertido' : actionLabel}
                                  </span>
                                </div>
                                {mut.summary && (
                                  <div className="truncate text-[11px] text-ink-secondary">
                                    {mut.summary}
                                  </div>
                                )}
                              </div>
                            </div>

                            {!mut.reverted && (
                              <button
                                type="button"
                                disabled={!canRevert || isReverting}
                                title={
                                  msg.id === '__streaming__' || isRunning
                                    ? 'Aguarde o fim do turno para reverter'
                                    : isSupersededByNewerEdit
                                      ? 'Arquivo alterado novamente em mensagem posterior — reverta a alteração mais recente primeiro'
                                      : 'Reverter alteração neste arquivo'
                                }
                                onClick={() => void handleRevertMutation(msg.id, mut)}
                                className="inline-flex h-6 shrink-0 items-center gap-1 rounded-md border border-line bg-surface px-2 text-[11px] font-medium text-ink-secondary transition-colors hover:border-line-strong hover:bg-elevated hover:text-ink disabled:opacity-45 cursor-pointer"
                              >
                                {isReverting ? (
                                  <Loader2 className="h-3 w-3 animate-spin" />
                                ) : (
                                  <RotateCcw className="h-3 w-3" />
                                )}
                                <span>Reverter</span>
                              </button>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}

        {streamError && (
          <div className="mt-3 flex items-start gap-2 rounded-xl border border-status-danger/35 bg-status-danger-soft px-3 py-2 text-[11.5px] text-status-danger">
            <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0" />
            <span className="min-w-0 flex-1 break-words">{streamError}</span>
            <button
              type="button"
              onClick={() => setStreamError(null)}
              className="shrink-0 text-status-danger/80 hover:text-status-danger cursor-pointer"
            >
              <X className="h-3.5 w-3.5" />
            </button>
          </div>
        )}
      </div>

      {/* Pending Draft Conflict / Saved Session Draft Offer Banner */}
      {pendingDraftConflict && (
        <div className="shrink-0 border-t border-status-attention/35 bg-status-attention-soft/55 px-3 py-2.5 text-[11.5px]">
          <div className="flex items-start gap-2">
            <AlertCircle className="mt-0.5 h-3.5 w-3.5 shrink-0 text-status-attention" />
            <div className="min-w-0 flex-1">
              <div className="font-semibold text-ink">
                {pendingDraftConflict.kind === 'merge_conflict'
                  ? 'Conflito entre edição manual e atualização da IA'
                  : 'Rascunho salvo encontrado nesta conversa'}
              </div>
              <div className="mt-0.5 text-[11px] leading-snug text-ink-secondary">
                {pendingDraftConflict.kind === 'merge_conflict'
                  ? `O canvas foi alterado durante o turno da IA${
                      pendingDraftConflict.conflicts &&
                      pendingDraftConflict.conflicts.length > 0
                        ? ` (${pendingDraftConflict.conflicts.join(', ')})`
                        : ''
                    }.`
                  : 'Esta conversa possui alterações salvas que diferem do canvas atual.'}
              </div>
              <div className="mt-2 flex flex-wrap items-center gap-1.5">
                {onAcceptDraftConflict && (
                  <button
                    type="button"
                    onClick={onAcceptDraftConflict}
                    className="inline-flex h-6 items-center gap-1 rounded-md border border-accent/45 bg-accent-soft px-2 text-[11px] font-semibold text-accent transition-colors hover:bg-accent/20 cursor-pointer"
                  >
                    <Sparkles className="h-3 w-3" />
                    <span>
                      {pendingDraftConflict.kind === 'merge_conflict'
                        ? 'Aplicar versão da IA'
                        : 'Restaurar rascunho'}
                    </span>
                  </button>
                )}
                {onDismissDraftConflict && (
                  <button
                    type="button"
                    onClick={onDismissDraftConflict}
                    className="inline-flex h-6 items-center rounded-md border border-line bg-surface px-2 text-[11px] font-medium text-ink-secondary transition-colors hover:border-line-strong hover:bg-elevated hover:text-ink cursor-pointer"
                  >
                    Manter meu canvas
                  </button>
                )}
              </div>
            </div>
          </div>
        </div>
      )}

      {/* Run-aware Quick Prompts Strip (even when thread already has messages!) */}
      {messages.length > 0 && pinnedRun && !isRunning && (
        <div className="flex shrink-0 flex-wrap gap-1 border-t border-line-subtle bg-rail/30 px-3 py-2">
          {RUN_QUICK_PROMPTS.map((prompt) => (
            <button
              key={prompt}
              type="button"
              onClick={() => void handleSendMessage(prompt)}
              className="inline-flex max-w-full items-center gap-1 rounded-full border border-line bg-canvas px-2.5 py-1 text-left text-[10.8px] text-ink-secondary transition-colors hover:border-accent/45 hover:bg-elevated hover:text-ink cursor-pointer"
            >
              <Sparkles className="h-2.5 w-2.5 shrink-0 text-accent" />
              <span className="truncate">{prompt}</span>
            </button>
          ))}
        </div>
      )}

      {/* Bottom Composer with Removable Context Pills */}
      <div className="shrink-0 border-t border-line-subtle bg-rail/55 p-3">
        {(pinnedRun || selectedNode) && (
          <div className="mb-2 flex flex-wrap items-center gap-1.5">
            {pinnedRun && (
              <span className="inline-flex max-w-full items-center gap-1.5 rounded-full border border-accent/35 bg-accent-soft px-2.5 py-0.5 text-[10.8px] font-medium text-accent">
                <span className="truncate">
                  Run anexada: {formatPinnedRunChipLabel(pinnedRun, openFlow.nodes.length)}
                </span>
                <button
                  type="button"
                  title="Remover run anexada"
                  aria-label="Remover run anexada"
                  onClick={() => {
                    pinnedRunRef.current = null;
                    onClearPinnedRun();
                  }}
                  className="inline-flex h-3.5 w-3.5 shrink-0 items-center justify-center rounded-full hover:bg-accent/20 cursor-pointer"
                >
                  <X className="h-2.5 w-2.5" />
                </button>
              </span>
            )}

            {selectedNode && (
              <span className="inline-flex max-w-full items-center gap-1.5 rounded-full border border-line bg-surface px-2.5 py-0.5 text-[10.8px] font-medium text-ink-secondary">
                <span className="truncate">Nó em foco: {selectedNode.label}</span>
                <button
                  type="button"
                  title="Limpar seleção de nó"
                  aria-label="Limpar seleção de nó"
                  onClick={onClearSelectedNode}
                  className="inline-flex h-3.5 w-3.5 shrink-0 items-center justify-center rounded-full hover:bg-elevated hover:text-ink cursor-pointer"
                >
                  <X className="h-2.5 w-2.5" />
                </button>
              </span>
            )}
          </div>
        )}

        <div className="overflow-hidden rounded-xl border border-line bg-canvas transition-colors focus-within:border-accent">
          <textarea
            ref={textareaRef}
            rows={2}
            value={inputValue}
            onChange={(e) => setInputValue(e.target.value)}
            onKeyDown={handleKeyDown}
            placeholder={
              pinnedRun
                ? 'Pergunte sobre esta execução ou peça ajustes no workflow…'
                : 'Peça para criar nós, ajustar sinais, testar ou calibrar…'
            }
            className="max-h-32 min-h-[54px] w-full resize-none overscroll-contain bg-transparent px-3 pt-2.5 pb-1.5 text-[12.5px] leading-relaxed text-ink placeholder:text-ink-muted outline-none"
          />

          <div className="flex items-center justify-between gap-2 px-2.5 pb-2">
            <span className="truncate text-[10.5px] text-ink-muted">
              Enter envia · Shift+Enter nova linha
            </span>

            {isRunning ? (
              <Button
                variant="danger"
                size="xs"
                loading={stopping}
                icon={<Square className="h-2.5 w-2.5 fill-current" />}
                onClick={() => void handleStopSession()}
              >
                Parar
              </Button>
            ) : (
              <Button
                variant="primary"
                size="xs"
                disabled={!inputValue.trim()}
                icon={<Send className="h-3 w-3" />}
                onClick={() => void handleSendMessage()}
              >
                Enviar
              </Button>
            )}
          </div>
        </div>
      </div>
    </aside>
  );
}
