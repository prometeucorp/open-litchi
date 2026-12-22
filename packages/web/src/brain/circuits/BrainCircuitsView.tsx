import {
  useCallback,
  useEffect,
  useMemo,
  useRef,
  useState,
  type PointerEvent as ReactPointerEvent,
  type ReactNode,
  type WheelEvent as ReactWheelEvent,
} from 'react';
import {
  AlertCircle,
  ArrowDown,
  ArrowLeft,
  ArrowUp,
  BookOpen,
  Box,
  Check,
  ChevronUp,
  Code2,
  Cpu,
  Filter,
  Loader2,
  Maximize2,
  MessageSquare,
  Minus,
  Play,
  Plus,
  RefreshCw,
  RotateCcw,
  Save,
  Send,
  Sparkles,
  Terminal,
  Trash2,
  X,
  Zap,
} from 'lucide-react';
import { Badge, Button, EmptyState } from '../../shared/components/ui';
import { brainApi, normalizeActionItem, normalizeFlowRun, normalizeFlowSpec } from '../api';
import { BrainTopBar } from '../components/BrainTopBar';
import { JevSignalGrid } from '../components/JevSignalGrid';
import { formatChannelTitle } from '../format';
import type {
  ActionItem,
  AgentSpec,
  BrainChatStreamEvent,
  BrainDraftDiff,
  BrainNodeType,
  BrainProjectOption,
  BrainWorkspaceMutation,
  CalibrationCase,
  ContextDoc,
  FlowRun,
  FlowSpec,
  GateCondition,
  HarnessStatus,
  IncomingThread,
  NodeSpec,
  NodeTrace,
  QuestionSpec,
  SimulateTestInput,
  ThreadChannelKind,
} from '../types';
import { parseFlowYamlPreview, serializeFlowToYaml } from '../yaml';
import {
  flowsDifferIncludingPositions,
  flowsMeaningfullyDiffer,
  threeWayMergeFlows,
} from './flowDraftMerge';
import {
  WorkflowCopilotDrawer,
  type DraftUpdateMeta,
  type PendingCanvasDraftBanner,
} from './WorkflowCopilotDrawer';

const NODE_WIDTH = 228;
const PORT_Y_OFFSET = 44;

const DEFAULT_SAMPLE_MESSAGE =
  'O checkout está retornando erro 502 em produção, alguém consegue olhar?';

interface BlockMeta {
  type: BrainNodeType;
  label: string;
  color: string;
  bg: string;
  icon: ReactNode;
}

const BLOCK_META: Record<BrainNodeType, BlockMeta> = {
  trigger: {
    type: 'trigger',
    label: 'Trigger',
    color: 'var(--status-info)',
    bg: 'var(--status-info-soft)',
    icon: <Zap className="h-3.5 w-3.5" />,
  },
  context: {
    type: 'context',
    label: 'Context',
    color: 'var(--status-paused)',
    bg: 'var(--status-paused-soft)',
    icon: <BookOpen className="h-3.5 w-3.5" />,
  },
  classifier: {
    type: 'classifier',
    label: 'Classifier',
    color: 'var(--status-attention)',
    bg: 'var(--status-attention-soft)',
    icon: <Cpu className="h-3.5 w-3.5" />,
  },
  gate: {
    type: 'gate',
    label: 'Gate',
    color: 'var(--accent)',
    bg: 'var(--accent-soft)',
    icon: <Filter className="h-3.5 w-3.5" />,
  },
  agent: {
    type: 'agent',
    label: 'Agent',
    color: 'var(--status-success)',
    bg: 'var(--status-success-soft)',
    icon: <Terminal className="h-3.5 w-3.5" />,
  },
  litchi_workspace: {
    type: 'litchi_workspace',
    label: 'Workspace',
    color: '#F472B6',
    bg: 'rgba(244, 114, 182, 0.14)',
    icon: <Box className="h-3.5 w-3.5" />,
  },
  outbox: {
    type: 'outbox',
    label: 'Outbox',
    color: '#38BDF8',
    bg: 'rgba(56, 189, 248, 0.14)',
    icon: <Send className="h-3.5 w-3.5" />,
  },
};

const PALETTE_ORDER: BrainNodeType[] = [
  'trigger',
  'context',
  'classifier',
  'gate',
  'agent',
  'litchi_workspace',
  'outbox',
];

const DEFAULT_SIGNALS = [
  'is_relevant',
  'extract_knowledge',
  'needs_engage',
  'needs_action',
  'needs_followup',
  'resolves_open_item',
  'okr_impact',
  'urgency',
  'blast_radius',
  'confidence',
  'action_kind',
  'engage_mode',
];

const DEFAULT_CONTEXT_FILES = [
  'identity.md',
  'okrs.md',
  'team.md',
  'voice.md',
  'calibration_rules.md',
  'learned_memory.md',
];

function isRecord(val: unknown): val is Record<string, unknown> {
  return typeof val === 'object' && val !== null && !Array.isArray(val);
}

function makeBezierPath(x1: number, y1: number, x2: number, y2: number): string {
  const dx = Math.max(55, Math.abs(x2 - x1) * 0.5);
  return `M ${x1} ${y1} C ${x1 + dx} ${y1}, ${x2 - dx} ${y2}, ${x2} ${y2}`;
}

function canReachInFlow(flow: FlowSpec, startId: string, targetId: string): boolean {
  const visited = new Set<string>();
  const queue = [startId];
  while (queue.length > 0) {
    const curr = queue.shift()!;
    if (curr === targetId) return true;
    if (visited.has(curr)) continue;
    visited.add(curr);
    for (const e of flow.edges) {
      if (e.from === curr && !visited.has(e.to)) {
        queue.push(e.to);
      }
    }
  }
  return false;
}

function computeTopologicalLayers(flow: FlowSpec): string[][] {
  const inDegree = new Map<string, number>();
  const adj = new Map<string, string[]>();
  for (const n of flow.nodes) {
    inDegree.set(n.id, 0);
    adj.set(n.id, []);
  }
  for (const e of flow.edges) {
    if (inDegree.has(e.from) && inDegree.has(e.to)) {
      adj.get(e.from)!.push(e.to);
      inDegree.set(e.to, (inDegree.get(e.to) || 0) + 1);
    }
  }

  const layers: string[][] = [];
  let current = flow.nodes.filter((n) => (inDegree.get(n.id) || 0) === 0).map((n) => n.id);
  const visited = new Set<string>();

  while (current.length > 0) {
    layers.push(current);
    const next: string[] = [];
    for (const u of current) {
      visited.add(u);
      for (const v of adj.get(u) || []) {
        const deg = (inDegree.get(v) || 0) - 1;
        inDegree.set(v, deg);
        if (deg === 0 && !visited.has(v)) {
          next.push(v);
        }
      }
    }
    current = next;
  }

  const leftover = flow.nodes.filter((n) => !visited.has(n.id)).map((n) => n.id);
  if (leftover.length > 0) {
    layers.push(leftover);
  }
  return layers;
}

interface NormalizedQuestionItem {
  key: string;
  type: 'noul' | 'choice' | 'score';
  instructions: string;
  criteria?: Record<string, string> | string[];
}

function readQuestionsList(cfg: Record<string, unknown>): NormalizedQuestionItem[] {
  const qRaw = cfg.questions;
  if (Array.isArray(qRaw)) {
    return qRaw
      .filter((item): item is Record<string, unknown> => isRecord(item))
      .map((item, idx) => ({
        key:
          typeof item.signal === 'string'
            ? item.signal
            : typeof item.key === 'string'
              ? item.key
              : `signal_${idx + 1}`,
        type:
          item.type === 'choice' || item.kind === 'choice'
            ? 'choice'
            : item.type === 'score' || item.kind === 'score'
              ? 'score'
              : 'noul',
        instructions:
          typeof item.instructions === 'string'
            ? item.instructions
            : typeof item.prompt === 'string'
              ? item.prompt
              : '',
        criteria: isRecord(item.criteria)
          ? (item.criteria as Record<string, string>)
          : Array.isArray(item.criteria)
            ? item.criteria.map(String)
            : undefined,
      }));
  }
  if (isRecord(qRaw)) {
    return Object.entries(qRaw).map(([key, specRaw]) => {
      const spec = isRecord(specRaw) ? (specRaw as Partial<QuestionSpec>) : {};
      const t =
        spec.type === 'choice' ? 'choice' : spec.type === 'score' ? 'score' : 'noul';
      return {
        key,
        type: t,
        instructions: typeof spec.instructions === 'string' ? spec.instructions : '',
        criteria: isRecord(spec.criteria)
          ? (spec.criteria as Record<string, string>)
          : Array.isArray(spec.criteria)
            ? spec.criteria.map(String)
            : undefined,
      };
    });
  }
  return [];
}

function writeQuestionsMap(items: NormalizedQuestionItem[]): Record<string, QuestionSpec> {
  const out: Record<string, QuestionSpec> = {};
  items.forEach((item, idx) => {
    const cleanKey = item.key.trim() || `signal_${idx + 1}`;
    const entry: QuestionSpec = {
      type: item.type,
      instructions: item.instructions,
    };
    if (item.type === 'choice') {
      entry.criteria =
        item.criteria && !Array.isArray(item.criteria)
          ? item.criteria
          : { none: 'Nenhuma ação', engineering: 'Trabalho técnico' };
    } else if (item.type === 'score') {
      entry.criteria = Array.isArray(item.criteria)
        ? item.criteria
        : ['Baixo', 'Moderado', 'Alto', 'Crítico'];
    }
    out[cleanKey] = entry;
  });
  return out;
}

function readGateConditions(raw: unknown): GateCondition[] {
  if (!Array.isArray(raw)) return [];
  return raw
    .filter((item): item is Record<string, unknown> => isRecord(item))
    .map((item) => ({
      signal: typeof item.signal === 'string' ? item.signal : 'is_relevant',
      op: typeof item.op === 'string' ? item.op : '>=',
      value:
        typeof item.value === 'number' ||
        typeof item.value === 'string' ||
        typeof item.value === 'boolean'
          ? item.value
          : 0.5,
    }));
}

const GITHUB_EVENT_SHORT_LABELS: Record<string, string> = {
  ci_failure: 'CI falhou',
  changes_requested: 'Changes req.',
  review_comment: 'Review inline',
  pr_comment: 'Comentário PR',
  review_requested: 'Review pedido',
  branch_push: 'Push branch',
};

export function summarizeNodeSubtitle(node: NodeSpec): string {
  const cfg = node.config || {};
  switch (node.type) {
    case 'trigger': {
      const sources = Array.isArray(cfg.sources)
        ? cfg.sources
            .map((s) => String(s).trim().toLowerCase())
            .filter((s) => Boolean(s) && s !== '*')
        : typeof cfg.source === 'string' && cfg.source.trim() && cfg.source.trim() !== '*'
          ? [cfg.source.trim().toLowerCase()]
          : [];
      const kinds = Array.isArray(cfg.channel_kinds)
        ? cfg.channel_kinds.map(String)
        : [];
      const ghKinds = kinds.filter((k) => k.startsWith('github_'));
      const slackKinds = kinds.filter((k) => !k.startsWith('github_'));
      const ghEvents = Array.isArray(cfg.github_events)
        ? cfg.github_events.map(String).filter(Boolean)
        : [];
      const repos = Array.isArray(cfg.repos)
        ? cfg.repos.map(String).filter(Boolean)
        : [];

      const hasGhSource = sources.includes('github');
      const hasSlackSource = sources.includes('slack');
      const isGitHubOnly =
        (hasGhSource && !hasSlackSource) ||
        (sources.length === 0 &&
          slackKinds.length === 0 &&
          (ghKinds.length > 0 ||
            ghEvents.length > 0 ||
            repos.length > 0 ||
            Boolean(cfg.only_authored_by_me)));
      const isDualSource =
        (hasGhSource && hasSlackSource) ||
        (sources.length === 0 &&
          slackKinds.length > 0 &&
          (ghKinds.length > 0 || ghEvents.length > 0 || repos.length > 0));

      if (isGitHubOnly) {
        const kindLabels: string[] = [];
        if (ghKinds.includes('github_pr')) kindLabels.push('PRs');
        if (ghKinds.includes('github_issue')) kindLabels.push('Issues');
        if (ghKinds.includes('github_branch')) kindLabels.push('Branches');

        let detail = '';
        if (kindLabels.length === 1) {
          detail = kindLabels[0];
        } else if (kindLabels.length === 2) {
          detail = `${kindLabels[0]} & ${kindLabels[1]}`;
        } else if (repos.length > 0) {
          detail =
            repos.slice(0, 2).join(', ') +
            (repos.length > 2 ? ` +${repos.length - 2}` : '');
        } else if (kindLabels.length === 3) {
          detail = 'PRs, Issues & Branches';
        } else if (ghEvents.length === 1) {
          detail = GITHUB_EVENT_SHORT_LABELS[ghEvents[0]] || ghEvents[0];
        } else if (ghEvents.length > 1) {
          detail = `${ghEvents.length} eventos`;
        } else if (cfg.only_authored_by_me) {
          detail = 'Meus PRs & Branches';
        } else {
          detail = 'PRs & Branches';
        }
        return `GitHub · ${detail}`;
      }

      if (isDualSource) {
        return 'Slack & GitHub';
      }

      const channels = Array.isArray(cfg.channels)
        ? cfg.channels.map(String).filter(Boolean)
        : [];
      if (channels.length > 0) {
        return (
          channels.slice(0, 2).join(', ') +
          (channels.length > 2 ? ` +${channels.length - 2}` : '')
        );
      }
      const mention = cfg.require_mention ? ' · @menção' : '';
      if (kinds.length === 1 && kinds[0] === 'dm') return `DMs${mention}`;
      return `Canais seguidos${mention}`;
    }
    case 'context': {
      const files = Array.isArray(cfg.files) ? cfg.files : [];
      return `${files.length} ${files.length === 1 ? 'documento' : 'documentos'}`;
    }
    case 'classifier': {
      const qs = readQuestionsList(cfg);
      const prov = cfg.provider === 'agent_fallback' ? 'Agente' : 'Jev';
      return `${prov} · ${qs.length} ${qs.length === 1 ? 'sinal' : 'sinais'}`;
    }
    case 'gate': {
      const all = readGateConditions(cfg.all);
      const any = readGateConditions(cfg.any);
      const legacy = readGateConditions(cfg.rules);
      const list = [...all, ...any, ...legacy];
      if (list.length === 0) return 'Sem condições';
      const first = list[0];
      return `${first.signal} ${first.op} ${String(first.value)}${
        list.length > 1 ? ` +${list.length - 1}` : ''
      }`;
    }
    case 'agent': {
      return typeof cfg.agent_id === 'string' ? cfg.agent_id : 'planner';
    }
    case 'litchi_workspace': {
      const slug = typeof cfg.project_slug === 'string' ? cfg.project_slug : 'auto';
      const cli = typeof cfg.cli_adapter === 'string' ? cfg.cli_adapter : 'claude';
      return `${slug} · ${cli}`;
    }
    case 'outbox': {
      const pol = typeof cfg.default_policy === 'string' ? cfg.default_policy : 'oversee';
      return pol === 'auto' ? 'Automático' : pol === 'by_confidence' ? 'Por confiança' : 'Oversee';
    }
  }
}

function formatEdgePillFromTrace(
  srcNode: NodeSpec,
  dstNode: NodeSpec,
  srcTrace: NodeTrace | undefined,
  runSignals: Record<string, unknown>,
): string {
  if (!srcTrace || srcTrace.status !== 'activated') return '';
  if (dstNode.type === 'gate') {
    const conds = [
      ...readGateConditions(dstNode.config.all),
      ...readGateConditions(dstNode.config.any),
      ...readGateConditions(dstNode.config.rules),
    ];
    if (conds.length > 0) {
      const c = conds[0];
      const actual = runSignals[c.signal] ?? srcTrace.signals?.[c.signal];
      if (typeof actual === 'number') {
        return `${c.signal}: ${actual.toFixed(2)}`;
      }
      if (typeof actual === 'string') {
        return `${c.signal}: ${actual}`;
      }
    }
    return '';
  }
  if (srcNode.type === 'classifier') {
    const rel = runSignals.is_relevant ?? srcTrace.signals?.is_relevant;
    if (typeof rel === 'number') return `rel ${rel.toFixed(2)}`;
  }
  return '';
}

interface NodeAnimVisual {
  status: 'activated' | 'inhibited' | 'error';
  badge: string;
}

interface EdgeAnimVisual {
  status: 'activated' | 'inhibited';
  pill: string;
}

type TestSourceMode = 'message' | 'slack';
type CanvasViewMode = 'editor' | 'executions';
type InspectorDataTab = 'visual' | 'json';

function isFallbackAgentTrace(tr: NodeTrace | undefined): boolean {
  if (!tr || tr.status !== 'activated') return false;
  if (tr.node_type === 'classifier') {
    return tr.output?.fallback_only === true;
  }
  if (tr.node_type !== 'agent' && tr.node_type !== 'litchi_workspace') return false;
  const prov = tr.output?.provider;
  return (
    tr.output?.fallback_only === true ||
    prov === 'heuristic_fallback' ||
    prov === 'heuristic_planner' ||
    prov === 'fallback_after_error'
  );
}

function formatActivatedTraceBadge(tr: NodeTrace | undefined): string {
  const ms = tr?.duration_ms ?? 0;
  return isFallbackAgentTrace(tr) ? `Fallback · ${ms}ms` : `${ms}ms`;
}

function computeRunVisuals(
  flow: FlowSpec,
  run: FlowRun,
): {
  nodes: Record<string, NodeAnimVisual>;
  edges: Record<string, EdgeAnimVisual>;
} {
  const traceById = new Map<string, NodeTrace>();
  for (const tr of run.node_traces || []) {
    traceById.set(tr.node_id, tr);
  }
  const nodeById = new Map<string, NodeSpec>();
  for (const n of flow.nodes) {
    nodeById.set(n.id, n);
  }
  const runSignals = run.signals || {};
  const nodes: Record<string, NodeAnimVisual> = {};
  for (const n of flow.nodes) {
    const tr = traceById.get(n.id);
    const isFired = tr?.status === 'activated';
    const isErr = tr?.status === 'error';
    nodes[n.id] = {
      status: isErr ? 'error' : isFired ? 'activated' : 'inhibited',
      badge: isErr ? 'Erro' : isFired ? formatActivatedTraceBadge(tr) : 'Inibido',
    };
  }

  const edges: Record<string, EdgeAnimVisual> = {};
  for (const edge of flow.edges) {
    const srcNode = nodeById.get(edge.from);
    const dstNode = nodeById.get(edge.to);
    if (!srcNode || !dstNode) continue;
    const srcTrace = traceById.get(edge.from);
    const dstTrace = traceById.get(edge.to);
    const edgeFired =
      srcTrace?.status === 'activated' && dstTrace?.status === 'activated';
    edges[edge.id] = {
      status: edgeFired ? 'activated' : 'inhibited',
      pill: formatEdgePillFromTrace(srcNode, dstNode, srcTrace, runSignals),
    };
  }

  return { nodes, edges };
}

function formatRunTimestamp(iso: string): string {
  if (!iso) return '';
  const dt = new Date(iso);
  if (Number.isNaN(dt.getTime())) return '';
  const now = new Date();
  const sameDay =
    dt.getFullYear() === now.getFullYear() &&
    dt.getMonth() === now.getMonth() &&
    dt.getDate() === now.getDate();
  const hh = String(dt.getHours()).padStart(2, '0');
  const mm = String(dt.getMinutes()).padStart(2, '0');
  const ss = String(dt.getSeconds()).padStart(2, '0');
  if (sameDay) {
    return `${hh}:${mm}:${ss}`;
  }
  const dd = String(dt.getDate()).padStart(2, '0');
  const mo = String(dt.getMonth() + 1).padStart(2, '0');
  return `${dd}/${mo} ${hh}:${mm}`;
}

function asThreadChannelKind(raw: unknown): ThreadChannelKind {
  if (
    raw === 'public_channel' ||
    raw === 'private_channel' ||
    raw === 'dm' ||
    raw === 'mpim' ||
    raw === 'github_pr' ||
    raw === 'github_issue' ||
    raw === 'github_branch'
  ) {
    return raw;
  }
  return 'public_channel';
}

function summarizeRunLine(run: FlowRun): string {
  const traces = run.node_traces || [];
  const total = traces.length;
  const fired = traces.filter((t) => t.status === 'activated').length;
  const trig = traces.find((t) => t.node_type === 'trigger');
  const rawChan =
    (typeof trig?.input?.channel === 'string' && trig.input.channel) ||
    (typeof trig?.output?.channel === 'string' && trig.output.channel) ||
    '';
  const rawKind =
    trig?.input?.channel_kind ?? trig?.output?.channel_kind ?? 'public_channel';
  let prefix = '';
  if (rawChan) {
    prefix = formatChannelTitle(rawChan, asThreadChannelKind(rawKind));
  } else if (run.trigger_source === 'calibration_replay') {
    prefix = 'Calibração';
  } else if (run.trigger_source === 'github' || run.trigger_source === 'github_poll') {
    prefix = 'GitHub';
  } else if (run.trigger_source === 'ws') {
    prefix = 'Slack';
  } else if (run.trigger_source === 'manual') {
    prefix = 'Manual';
  }
  const nodesPart = total > 0 ? `${fired}/${total} nós` : run.status;
  return prefix ? `${prefix} · ${nodesPart}` : nodesPart;
}

function evaluateSingleConditionClient(
  actual: unknown,
  op: string,
  expected: unknown,
): boolean {
  if (actual === undefined || actual === null) return false;
  if (typeof actual === 'number' || typeof expected === 'number') {
    const a = typeof actual === 'number' ? actual : Number(actual);
    const b = typeof expected === 'number' ? expected : Number(expected);
    if (Number.isNaN(a) || Number.isNaN(b)) return false;
    switch (op) {
      case '>=':
        return a >= b;
      case '>':
        return a > b;
      case '<=':
        return a <= b;
      case '<':
        return a < b;
      case '!=':
        return Math.abs(a - b) > 1e-9;
      case '==':
      default:
        return Math.abs(a - b) <= 1e-9;
    }
  }
  const aStr = String(actual).trim();
  const bStr = String(expected).trim();
  if (op === '!=') return aStr !== bStr;
  return aStr === bStr;
}

export interface BrainCircuitsViewProps {
  liveEnabled: boolean;
  togglingLive: boolean;
  wsConnected: boolean;
  brainDir: string;
  selectedFlowId: string | null;
  simulateThreadId: string | null;
  simulateCaseId: string | null;
  threads: IncomingThread[];
  projects: BrainProjectOption[];
  harnesses?: HarnessStatus[];
  onRefreshBrainConfig?: () => void | Promise<void>;
  subscribeChatEvents?: (cb: (ev: BrainChatStreamEvent) => void) => () => void;
  onToggleLive: (next: boolean) => void;
  onSelectFlowId: (flowId: string | null) => void;
}

interface AiNodeDiffState {
  addedNodeIds: Set<string>;
  updatedNodeIds: Set<string>;
  addedEdgeIds: Set<string>;
  summary: string;
}

function cloneFlowSnapshot(flow: FlowSpec): FlowSpec {
  return {
    ...flow,
    nodes: flow.nodes.map((n) => ({
      ...n,
      position: { ...n.position },
      config: JSON.parse(JSON.stringify(n.config || {})) as Record<string, unknown>,
    })),
    edges: flow.edges.map((e) => ({ ...e })),
  };
}

function buildAiCanvasDiff(
  prev: FlowSpec,
  next: FlowSpec,
  incoming?: BrainDraftDiff,
): AiNodeDiffState {
  const prevById = new Map(prev.nodes.map((n) => [n.id, n]));
  const nextById = new Map(next.nodes.map((n) => [n.id, n]));
  const prevEdgeIds = new Set(prev.edges.map((e) => e.id));

  const addedNodeIds = new Set<string>(incoming?.added_node_ids ?? []);
  const updatedNodeIds = new Set<string>(incoming?.updated_node_ids ?? []);
  const addedEdgeIds = new Set<string>(incoming?.added_edge_ids ?? []);
  let removedCount = incoming?.removed_node_ids?.length ?? 0;

  if (
    !incoming ||
    (addedNodeIds.size === 0 &&
      updatedNodeIds.size === 0 &&
      removedCount === 0 &&
      addedEdgeIds.size === 0)
  ) {
    removedCount = 0;
    for (const n of next.nodes) {
      const old = prevById.get(n.id);
      if (!old) {
        addedNodeIds.add(n.id);
      } else if (
        old.label !== n.label ||
        old.type !== n.type ||
        JSON.stringify(old.config) !== JSON.stringify(n.config)
      ) {
        updatedNodeIds.add(n.id);
      }
    }
    for (const old of prev.nodes) {
      if (!nextById.has(old.id)) {
        removedCount += 1;
      }
    }
    for (const e of next.edges) {
      if (!prevEdgeIds.has(e.id)) {
        addedEdgeIds.add(e.id);
      }
    }
  }

  let summary = incoming?.summary?.trim() || '';
  if (!summary) {
    const parts: string[] = [];
    if (addedNodeIds.size > 0) {
      parts.push(`+${addedNodeIds.size} ${addedNodeIds.size === 1 ? 'nó' : 'nós'}`);
    }
    if (updatedNodeIds.size > 0) {
      parts.push(
        `~${updatedNodeIds.size} ${updatedNodeIds.size === 1 ? 'editado' : 'editados'}`,
      );
    }
    if (removedCount > 0) {
      parts.push(
        `-${removedCount} ${removedCount === 1 ? 'removido' : 'removidos'}`,
      );
    }
    summary = parts.length > 0 ? parts.join(', ') : 'Fluxo atualizado';
  }

  return {
    addedNodeIds,
    updatedNodeIds,
    addedEdgeIds,
    summary,
  };
}

export function BrainCircuitsView({
  liveEnabled,
  togglingLive,
  wsConnected,
  selectedFlowId,
  simulateThreadId,
  simulateCaseId,
  threads,
  projects,
  harnesses = [],
  onRefreshBrainConfig,
  subscribeChatEvents,
  onToggleLive,
  onSelectFlowId,
}: BrainCircuitsViewProps) {
  const [flows, setFlows] = useState<FlowSpec[]>([]);
  const [contextDocs, setContextDocs] = useState<ContextDoc[]>([]);
  const [agents, setAgents] = useState<AgentSpec[]>([]);
  const [calibrationCases, setCalibrationCases] = useState<CalibrationCase[]>([]);
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [dirty, setDirty] = useState(false);

  // Two-level navigation: null = Workflows List, string = Full-Screen Canvas
  const [openFlowId, setOpenFlowId] = useState<string | null>(selectedFlowId);

  // Canvas & modal overlays
  const [selectedNodeId, setSelectedNodeId] = useState<string | null>(null);
  const [editingNodeId, setEditingNodeId] = useState<string | null>(null);
  const [selectedEdgeId, setSelectedEdgeId] = useState<string | null>(null);
  const [hoveredEdgeId, setHoveredEdgeId] = useState<string | null>(null);
  const [addMenuOpen, setAddMenuOpen] = useState(false);
  const [yamlModalOpen, setYamlModalOpen] = useState(false);
  const [yamlDraft, setYamlDraft] = useState('');

  // Pan & Zoom state
  const [pan, setPan] = useState({ x: 40, y: 56 });
  const [zoom, setZoom] = useState(0.85);
  const [isPanning, setIsPanning] = useState(false);
  const [tempWire, setTempWire] = useState<{
    fromId: string;
    x1: number;
    y1: number;
    x2: number;
    y2: number;
  } | null>(null);

  // Test Runner state (Custom Message vs Real Slack Thread / Case)
  const [testPopoverOpen, setTestPopoverOpen] = useState(false);
  const [testMode, setTestMode] = useState<TestSourceMode>(() =>
    simulateThreadId || simulateCaseId ? 'slack' : 'message',
  );
  const [customChannelKind, setCustomChannelKind] =
    useState<NonNullable<SimulateTestInput['channel_kind']>>('public_channel');
  const [customChannelName, setCustomChannelName] = useState('#incidents');
  const [customMentionsSelf, setCustomMentionsSelf] = useState(false);
  const [customMessageText, setCustomMessageText] = useState(DEFAULT_SAMPLE_MESSAGE);
  const [selectedSlackTarget, setSelectedSlackTarget] = useState<string>('');
  const [runSavedAgents, setRunSavedAgents] = useState(false);

  const [simulating, setSimulating] = useState(false);
  const [lastSimRun, setLastSimRun] = useState<FlowRun | null>(null);
  const [lastProposedActions, setLastProposedActions] = useState<ActionItem[]>([]);
  const [showResultCard, setShowResultCard] = useState(false);
  const [nodeVisuals, setNodeVisuals] = useState<Record<string, NodeAnimVisual>>({});
  const [edgeVisuals, setEdgeVisuals] = useState<Record<string, EdgeAnimVisual>>({});

  // n8n Editor | Execuções switcher & historical runs state
  const [canvasViewMode, setCanvasViewMode] = useState<CanvasViewMode>('editor');
  const [flowRuns, setFlowRuns] = useState<FlowRun[]>([]);
  const [loadingRuns, setLoadingRuns] = useState(false);
  const [loadingRunDetailId, setLoadingRunDetailId] = useState<string | null>(null);
  const [inputPaneTab, setInputPaneTab] = useState<InspectorDataTab>('visual');
  const [outputPaneTab, setOutputPaneTab] = useState<InspectorDataTab>('visual');

  // Workflow Copilot Drawer, Draft Revision, AI Visual Diff & Undo Stack
  const [copilotOpen, setCopilotOpen] = useState(false);
  const [copilotRunning, setCopilotRunning] = useState(false);
  const [copilotFocusNonce, setCopilotFocusNonce] = useState(0);
  const [copilotFreshNonce, setCopilotFreshNonce] = useState(0);
  const [pinnedRun, setPinnedRun] = useState<FlowRun | null>(null);
  const [draftRev, setDraftRev] = useState(0);
  const [aiUndoStack, setAiUndoStack] = useState<FlowSpec[]>([]);
  const [aiNodeDiff, setAiNodeDiff] = useState<AiNodeDiffState | null>(null);
  const [pendingDraftConflict, setPendingDraftConflict] =
    useState<PendingCanvasDraftBanner | null>(null);

  const dirtyRef = useRef(dirty);
  dirtyRef.current = dirty;
  const manualEditRevRef = useRef(0);
  const sentBaseManualRevRef = useRef(0);
  const sentBaseFlowRef = useRef<FlowSpec | null>(null);

  const [toast, setToast] = useState<{
    message: string;
    tone: 'info' | 'success' | 'danger';
  } | null>(null);

  const viewportRef = useRef<HTMLDivElement | null>(null);
  const panRef = useRef(pan);
  panRef.current = pan;
  const zoomRef = useRef(zoom);
  zoomRef.current = zoom;
  const animTimersRef = useRef<number[]>([]);
  const hoverLeaveTimerRef = useRef<number | null>(null);
  const autoSimHandledRef = useRef<string>('');

  const dragStateRef = useRef<
    | { mode: 'pan'; startClientX: number; startClientY: number; origX: number; origY: number }
    | {
        mode: 'node';
        nodeId: string;
        startClientX: number;
        startClientY: number;
        offsetX: number;
        offsetY: number;
        moved: boolean;
      }
    | { mode: 'wire'; fromId: string; x1: number; y1: number }
    | null
  >(null);

  const showNotice = useCallback(
    (message: string, tone: 'info' | 'success' | 'danger' = 'info') => {
      setToast({ message, tone });
    },
    [],
  );

  useEffect(() => {
    if (!toast) return;
    const t = window.setTimeout(() => setToast(null), 3400);
    return () => window.clearTimeout(t);
  }, [toast]);

  const clearReplayAnimations = useCallback(() => {
    for (const timer of animTimersRef.current) {
      window.clearTimeout(timer);
    }
    animTimersRef.current = [];
  }, []);

  useEffect(() => {
    return () => {
      clearReplayAnimations();
      if (hoverLeaveTimerRef.current !== null) {
        window.clearTimeout(hoverLeaveTimerRef.current);
      }
    };
  }, [clearReplayAnimations]);

  const clearReplayHighlights = useCallback(() => {
    clearReplayAnimations();
    setNodeVisuals({});
    setEdgeVisuals({});
    setShowResultCard(false);
  }, [clearReplayAnimations]);

  const clearActiveRun = useCallback(() => {
    clearReplayHighlights();
    setLastSimRun(null);
    setPinnedRun(null);
    setLastProposedActions([]);
  }, [clearReplayHighlights]);

  const enterEdgeHover = useCallback((edgeId: string) => {
    if (hoverLeaveTimerRef.current !== null) {
      window.clearTimeout(hoverLeaveTimerRef.current);
      hoverLeaveTimerRef.current = null;
    }
    setHoveredEdgeId(edgeId);
  }, []);

  const leaveEdgeHover = useCallback((edgeId: string) => {
    if (hoverLeaveTimerRef.current !== null) {
      window.clearTimeout(hoverLeaveTimerRef.current);
    }
    hoverLeaveTimerRef.current = window.setTimeout(() => {
      setHoveredEdgeId((prev) => (prev === edgeId ? null : prev));
      hoverLeaveTimerRef.current = null;
    }, 110);
  }, []);

  const openFlow = useMemo(
    () => (openFlowId ? flows.find((f) => f.id === openFlowId) ?? null : null),
    [flows, openFlowId],
  );
  const openFlowRef = useRef<FlowSpec | null>(openFlow);
  openFlowRef.current = openFlow;

  const fitCanvasToFlow = useCallback((flow: FlowSpec | null) => {
    const vp = viewportRef.current;
    if (!vp || !flow || flow.nodes.length === 0) return;
    const rect = vp.getBoundingClientRect();
    if (rect.width < 100 || rect.height < 100) return;

    let minX = Infinity;
    let minY = Infinity;
    let maxX = -Infinity;
    let maxY = -Infinity;
    for (const n of flow.nodes) {
      if (n.position.x < minX) minX = n.position.x;
      if (n.position.y < minY) minY = n.position.y;
      if (n.position.x + NODE_WIDTH > maxX) maxX = n.position.x + NODE_WIDTH;
      if (n.position.y + 112 > maxY) maxY = n.position.y + 112;
    }

    const graphW = Math.max(320, maxX - minX);
    const graphH = Math.max(220, maxY - minY);
    const padX = 64;
    const padY = 74;
    const scaleX = (rect.width - padX * 2) / graphW;
    const scaleY = (rect.height - padY * 2) / graphH;
    const nextZoom = Math.max(0.45, Math.min(0.95, Math.min(scaleX, scaleY)));

    setZoom(nextZoom);
    setPan({
      x: Math.round((rect.width - graphW * nextZoom) / 2 - minX * nextZoom),
      y: Math.round((rect.height - graphH * nextZoom) / 2 - minY * nextZoom),
    });
  }, []);

  const scheduleFit = useCallback(
    (flow: FlowSpec | null) => {
      if (!flow) return;
      requestAnimationFrame(() => {
        requestAnimationFrame(() => fitCanvasToFlow(flow));
      });
    },
    [fitCanvasToFlow],
  );

  // Initial load
  useEffect(() => {
    let cancelled = false;
    const loadAll = async () => {
      setLoading(true);
      try {
        const [fl, docs, ags, cases] = await Promise.all([
          brainApi.listFlows(),
          brainApi.listContextDocs().catch(() => [] as ContextDoc[]),
          brainApi.listAgents().catch(() => [] as AgentSpec[]),
          brainApi.listCalibrationCases().catch(() => [] as CalibrationCase[]),
        ]);
        if (cancelled) return;
        setFlows(fl);
        setContextDocs(docs);
        setAgents(ags);
        setCalibrationCases(cases);

        if (selectedFlowId && fl.some((f) => f.id === selectedFlowId)) {
          const target = fl.find((f) => f.id === selectedFlowId)!;
          sentBaseFlowRef.current = cloneFlowSnapshot(target);
          manualEditRevRef.current = 0;
          sentBaseManualRevRef.current = 0;
          setOpenFlowId(target.id);
          scheduleFit(target);
        } else if (simulateThreadId || simulateCaseId) {
          const target = fl.find((f) => f.enabled) ?? fl[0] ?? null;
          if (target) {
            sentBaseFlowRef.current = cloneFlowSnapshot(target);
            manualEditRevRef.current = 0;
            sentBaseManualRevRef.current = 0;
            setOpenFlowId(target.id);
            scheduleFit(target);
          }
        } else {
          setOpenFlowId(null);
        }
      } catch (err) {
        if (!cancelled) {
          showNotice(
            err instanceof Error ? err.message : 'Falha ao carregar fluxos.',
            'danger',
          );
        }
      } finally {
        if (!cancelled) setLoading(false);
      }
    };
    void loadAll();
    return () => {
      cancelled = true;
    };
  }, []); // eslint-disable-line react-hooks/exhaustive-deps

  // Sync URL route prop changes (e.g. browser back/forward or rail click)
  useEffect(() => {
    if (loading) return;
    if (!selectedFlowId) {
      if (!simulateThreadId && !simulateCaseId) {
        setOpenFlowId(null);
        setEditingNodeId(null);
        setYamlModalOpen(false);
        setAddMenuOpen(false);
        setTestPopoverOpen(false);
      }
      return;
    }
    if (selectedFlowId !== openFlowId && flows.some((f) => f.id === selectedFlowId)) {
      const target = flows.find((f) => f.id === selectedFlowId)!;
      setOpenFlowId(target.id);
      dirtyRef.current = false;
      setDirty(false);
      setDraftRev(0);
      manualEditRevRef.current = 0;
      sentBaseManualRevRef.current = 0;
      sentBaseFlowRef.current = cloneFlowSnapshot(target);
      setPendingDraftConflict(null);
      setAiUndoStack([]);
      setAiNodeDiff(null);
      setEditingNodeId(null);
      setSelectedEdgeId(null);
      setHoveredEdgeId(null);
      setCanvasViewMode('editor');
      setFlowRuns([]);
      clearActiveRun();
      scheduleFit(target);
    }
  }, [
    selectedFlowId,
    simulateThreadId,
    simulateCaseId,
    loading,
    flows,
    openFlowId,
    clearActiveRun,
    scheduleFit,
  ]);

  // Keep Slack target initialized when threads/cases exist
  useEffect(() => {
    if (simulateCaseId) {
      setSelectedSlackTarget(`case:${simulateCaseId}`);
      setTestMode('slack');
      return;
    }
    if (simulateThreadId) {
      setSelectedSlackTarget(`thread:${simulateThreadId}`);
      setTestMode('slack');
      return;
    }
    if (!selectedSlackTarget) {
      if (threads.length > 0) {
        setSelectedSlackTarget(`thread:${threads[0].id}`);
      } else if (calibrationCases.length > 0) {
        setSelectedSlackTarget(`case:${calibrationCases[0].id}`);
      }
    }
  }, [simulateThreadId, simulateCaseId, threads, calibrationCases, selectedSlackTarget]);

  const updateOpenFlowDraft = useCallback(
    (updater: (prev: FlowSpec) => FlowSpec, markDirty = true) => {
      if (!openFlowRef.current) return;
      const currentId = openFlowRef.current.id;
      setFlows((prev) =>
        prev.map((f) => {
          if (f.id !== currentId) return f;
          const updated = updater(f);
          openFlowRef.current = updated;
          return updated;
        }),
      );
      if (markDirty) {
        manualEditRevRef.current += 1;
        dirtyRef.current = true;
        setDirty(true);
        setDraftRev((r) => r + 1);
      }
    },
    [],
  );

  const clientToWorld = useCallback((clientX: number, clientY: number) => {
    const vp = viewportRef.current;
    if (!vp) return { x: 0, y: 0 };
    const rect = vp.getBoundingClientRect();
    return {
      x: (clientX - rect.left - panRef.current.x) / zoomRef.current,
      y: (clientY - rect.top - panRef.current.y) / zoomRef.current,
    };
  }, []);

  // Global pointermove / pointerup for pan, drag-vs-click node, and synapse wiring
  useEffect(() => {
    const onPointerMove = (ev: PointerEvent) => {
      const ds = dragStateRef.current;
      if (!ds) return;
      if (ds.mode === 'pan') {
        setPan({
          x: ds.origX + (ev.clientX - ds.startClientX),
          y: ds.origY + (ev.clientY - ds.startClientY),
        });
      } else if (ds.mode === 'node') {
        if (!ds.moved) {
          if (Math.hypot(ev.clientX - ds.startClientX, ev.clientY - ds.startClientY) < 5) {
            return;
          }
          ds.moved = true;
        }
        const wp = clientToWorld(ev.clientX, ev.clientY);
        const nx = Math.round(wp.x - ds.offsetX);
        const ny = Math.round(wp.y - ds.offsetY);
        updateOpenFlowDraft((prev) => ({
          ...prev,
          nodes: prev.nodes.map((n) =>
            n.id === ds.nodeId ? { ...n, position: { x: nx, y: ny } } : n,
          ),
        }));
      } else if (ds.mode === 'wire') {
        const wp = clientToWorld(ev.clientX, ev.clientY);
        setTempWire({
          fromId: ds.fromId,
          x1: ds.x1,
          y1: ds.y1,
          x2: wp.x,
          y2: wp.y,
        });
      }
    };

    const onPointerUp = (ev: PointerEvent) => {
      const ds = dragStateRef.current;
      if (!ds) return;
      if (ds.mode === 'pan') {
        setIsPanning(false);
      } else if (ds.mode === 'node') {
        if (!ds.moved) {
          setAddMenuOpen(false);
          setTestPopoverOpen(false);
          setEditingNodeId(ds.nodeId);
        }
      } else if (ds.mode === 'wire') {
        const hit = document.elementFromPoint(ev.clientX, ev.clientY);
        const portInEl = hit?.closest('[data-port-in]');
        const nodeEl = hit?.closest('[data-node-id]');
        const toId =
          portInEl?.getAttribute('data-port-in') ||
          nodeEl?.getAttribute('data-node-id') ||
          null;
        const flow = openFlowRef.current;

        if (toId && flow) {
          const targetNode = flow.nodes.find((n) => n.id === toId);
          if (toId === ds.fromId) {
            showNotice('Um nó não pode conectar a si mesmo.', 'danger');
          } else if (targetNode?.type === 'trigger') {
            showNotice('O bloco Trigger é entrada inicial e não recebe conexões.', 'danger');
          } else if (flow.edges.some((e) => e.from === ds.fromId && e.to === toId)) {
            showNotice('Essa conexão já existe.', 'info');
          } else if (canReachInFlow(flow, toId, ds.fromId)) {
            showNotice('Conexão bloqueada: criaria um ciclo no fluxo.', 'danger');
          } else {
            updateOpenFlowDraft((prev) => ({
              ...prev,
              edges: [...prev.edges, { id: `e_${Date.now()}`, from: ds.fromId, to: toId }],
            }));
          }
        }
        setTempWire(null);
      }
      dragStateRef.current = null;
    };

    window.addEventListener('pointermove', onPointerMove);
    window.addEventListener('pointerup', onPointerUp);
    return () => {
      window.removeEventListener('pointermove', onPointerMove);
      window.removeEventListener('pointerup', onPointerUp);
    };
  }, [clientToWorld, showNotice, updateOpenFlowDraft]);

  const handleDeleteEdge = useCallback(
    (edgeId: string) => {
      updateOpenFlowDraft((prev) => ({
        ...prev,
        edges: prev.edges.filter((e) => e.id !== edgeId),
      }));
      setSelectedEdgeId((prev) => (prev === edgeId ? null : prev));
      setHoveredEdgeId((prev) => (prev === edgeId ? null : prev));
    },
    [updateOpenFlowDraft],
  );

  // Cmd+J / Ctrl+J Copilot toggle, Escape & Delete/Backspace keyboard shortcuts
  useEffect(() => {
    const onKeyDown = (ev: KeyboardEvent) => {
      if (openFlowRef.current && (ev.metaKey || ev.ctrlKey) && ev.key.toLowerCase() === 'j') {
        ev.preventDefault();
        setCopilotOpen((prev) => {
          const next = !prev;
          if (next) {
            setCopilotFocusNonce((n) => n + 1);
          }
          return next;
        });
        return;
      }

      if (ev.key === 'Escape') {
        if (editingNodeId) {
          ev.preventDefault();
          setEditingNodeId(null);
          return;
        }
        if (yamlModalOpen) {
          ev.preventDefault();
          setYamlModalOpen(false);
          return;
        }
        if (addMenuOpen) {
          ev.preventDefault();
          setAddMenuOpen(false);
          return;
        }
        if (testPopoverOpen) {
          ev.preventDefault();
          setTestPopoverOpen(false);
          return;
        }
      }

      if (selectedEdgeId && (ev.key === 'Backspace' || ev.key === 'Delete')) {
        const target = ev.target as HTMLElement | null;
        if (
          target &&
          (target.tagName === 'INPUT' ||
            target.tagName === 'TEXTAREA' ||
            target.tagName === 'SELECT' ||
            target.isContentEditable)
        ) {
          return;
        }
        ev.preventDefault();
        handleDeleteEdge(selectedEdgeId);
      }
    };
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [editingNodeId, yamlModalOpen, addMenuOpen, testPopoverOpen, selectedEdgeId, handleDeleteEdge]);

  const handleWheel = (ev: ReactWheelEvent<HTMLDivElement>) => {
    const targetEl = ev.target as HTMLElement | null;
    if (targetEl?.closest('[data-no-wheel]')) {
      return;
    }
    ev.preventDefault();
    const vp = viewportRef.current;
    if (!vp) return;
    const rect = vp.getBoundingClientRect();
    const mouseX = ev.clientX - rect.left;
    const mouseY = ev.clientY - rect.top;
    const worldBeforeX = (mouseX - pan.x) / zoom;
    const worldBeforeY = (mouseY - pan.y) / zoom;

    const factor = ev.deltaY < 0 ? 1.09 : 0.91;
    const nextZoom = Math.max(0.42, Math.min(1.65, zoom * factor));
    setZoom(nextZoom);
    setPan({
      x: mouseX - worldBeforeX * nextZoom,
      y: mouseY - worldBeforeY * nextZoom,
    });
  };

  const handleViewportPointerDown = (ev: ReactPointerEvent<HTMLDivElement>) => {
    if (ev.button !== 0) return;
    const target = ev.target as HTMLElement;
    if (
      target.closest('[data-no-drag]') ||
      target.closest('[data-port-out]') ||
      target.closest('[data-node-id]') ||
      target.closest('[data-edge-hit]')
    ) {
      return;
    }
    setSelectedEdgeId(null);
    setSelectedNodeId(null);
    setAddMenuOpen(false);
    setTestPopoverOpen(false);
    setIsPanning(true);
    dragStateRef.current = {
      mode: 'pan',
      startClientX: ev.clientX,
      startClientY: ev.clientY,
      origX: pan.x,
      origY: pan.y,
    };
  };

  const handleOpenFlow = (
    flow: FlowSpec,
    opts?: { openCopilot?: boolean; startFreshChat?: boolean },
  ) => {
    setOpenFlowId(flow.id);
    onSelectFlowId(flow.id);
    setSelectedNodeId(null);
    setEditingNodeId(null);
    setSelectedEdgeId(null);
    setHoveredEdgeId(null);
    setAddMenuOpen(false);
    setTestPopoverOpen(false);
    setCanvasViewMode('editor');
    setFlowRuns([]);
    dirtyRef.current = false;
    setDirty(false);
    setDraftRev(0);
    manualEditRevRef.current = 0;
    sentBaseManualRevRef.current = 0;
    sentBaseFlowRef.current = cloneFlowSnapshot(flow);
    setPendingDraftConflict(null);
    setAiUndoStack([]);
    setAiNodeDiff(null);
    clearActiveRun();
    if (opts?.startFreshChat) {
      setCopilotFreshNonce((n) => n + 1);
    }
    if (opts?.openCopilot) {
      setCopilotOpen(true);
      setCopilotFocusNonce((n) => n + 1);
    }
    scheduleFit(flow);
  };

  const handleBackToList = () => {
    setOpenFlowId(null);
    setEditingNodeId(null);
    setYamlModalOpen(false);
    setAddMenuOpen(false);
    setTestPopoverOpen(false);
    setCanvasViewMode('editor');
    setFlowRuns([]);
    dirtyRef.current = false;
    setDirty(false);
    setDraftRev(0);
    manualEditRevRef.current = 0;
    sentBaseManualRevRef.current = 0;
    sentBaseFlowRef.current = null;
    setPendingDraftConflict(null);
    setAiUndoStack([]);
    setAiNodeDiff(null);
    setCopilotOpen(false);
    clearActiveRun();
    onSelectFlowId(null);
  };

  const loadRunsForFlow = useCallback(
    async (flowId: string) => {
      if (!flowId) return;
      setLoadingRuns(true);
      try {
        const list = await brainApi.listRuns({ flow_id: flowId, limit: 30 });
        setFlowRuns(list);
      } catch (err) {
        showNotice(
          err instanceof Error ? err.message : 'Falha ao carregar execuções.',
          'danger',
        );
      } finally {
        setLoadingRuns(false);
      }
    },
    [showNotice],
  );

  useEffect(() => {
    if (canvasViewMode === 'executions' && openFlow?.id) {
      void loadRunsForFlow(openFlow.id);
    }
  }, [canvasViewMode, openFlow?.id, loadRunsForFlow]);

  const handleSelectHistoricalRun = useCallback(
    async (run: FlowRun) => {
      clearReplayAnimations();
      setLastSimRun(run);
      setPinnedRun(run);
      const activeFlow = openFlowRef.current;
      if (activeFlow) {
        const vis = computeRunVisuals(activeFlow, run);
        setNodeVisuals(vis.nodes);
        setEdgeVisuals(vis.edges);
      }
      setShowResultCard(true);

      if (!run.id) return;
      setLoadingRunDetailId(run.id);
      try {
        const detail = await brainApi.getRun(run.id);
        setLastSimRun(detail.run);
        setPinnedRun(detail.run);
        setLastProposedActions(detail.actions);
        const currFlow = openFlowRef.current;
        if (currFlow) {
          const vis = computeRunVisuals(currFlow, detail.run);
          setNodeVisuals(vis.nodes);
          setEdgeVisuals(vis.edges);
        }
      } catch {
        // Keep optimistic run trace painted if detail fetch fails
      } finally {
        setLoadingRunDetailId((curr) => (curr === run.id ? null : curr));
      }
    },
    [clearReplayAnimations],
  );

  const handleInspectRunWithCopilot = useCallback((run: FlowRun) => {
    setPinnedRun(run);
    setCopilotOpen(true);
    setCopilotFocusNonce((n) => n + 1);
  }, []);

  const refreshWorkspaceAssets = useCallback((kind?: 'agent' | 'context') => {
    if (!kind || kind === 'agent') {
      void brainApi
        .listAgents()
        .then((ags) => setAgents(ags))
        .catch(() => {});
    }
    if (!kind || kind === 'context') {
      void brainApi
        .listContextDocs()
        .then((docs) => setContextDocs(docs))
        .catch(() => {});
    }
  }, []);

  const applyFlowReplacementToCanvas = useCallback(
    (
      current: FlowSpec,
      targetFlow: FlowSpec,
      incomingDiff?: BrainDraftDiff,
      serverDraftRev?: number,
    ) => {
      const snapshot = cloneFlowSnapshot(current);
      setAiUndoStack((prev) => [...prev, snapshot]);
      const diffInfo = buildAiCanvasDiff(snapshot, targetFlow, incomingDiff);

      openFlowRef.current = targetFlow;
      setFlows((prev) => prev.map((f) => (f.id === current.id ? targetFlow : f)));
      dirtyRef.current = true;
      setDirty(true);
      setDraftRev((r) => Math.max(r + 1, serverDraftRev ?? 0));
      setAiNodeDiff(diffInfo);
      clearReplayHighlights();

      if (diffInfo.addedNodeIds.size > 0) {
        const vp = viewportRef.current;
        if (vp) {
          const rect = vp.getBoundingClientRect();
          const hasOutOfViewNode = targetFlow.nodes.some((n) => {
            if (!diffInfo.addedNodeIds.has(n.id)) return false;
            const sx = panRef.current.x + n.position.x * zoomRef.current;
            const sy = panRef.current.y + n.position.y * zoomRef.current;
            return sx < 12 || sy < 12 || sx > rect.width - 110 || sy > rect.height - 80;
          });
          if (hasOutOfViewNode) {
            scheduleFit(targetFlow);
          }
        }
      }
    },
    [clearReplayHighlights, scheduleFit],
  );

  const handleCopilotTurnDispatched = useCallback((sentDraftFlow: FlowSpec) => {
    sentBaseFlowRef.current = cloneFlowSnapshot(sentDraftFlow);
    sentBaseManualRevRef.current = manualEditRevRef.current;
    setPendingDraftConflict(null);
  }, []);

  const handleAiDraftUpdated = useCallback(
    (
      incomingDraft: FlowSpec,
      incomingDiff?: BrainDraftDiff,
      meta?: DraftUpdateMeta,
    ) => {
      const current = openFlowRef.current;
      if (!current) return;

      const normalized = normalizeFlowSpec({
        ...(incomingDraft as unknown as Record<string, unknown>),
        id: current.id,
      });
      const nextFlow: FlowSpec = {
        ...normalized,
        id: current.id,
        raw_yaml: undefined,
        updated_at: current.updated_at,
      };

      if (meta?.mode === 'session_load') {
        if (!flowsMeaningfullyDiffer(current, nextFlow)) {
          if (typeof meta.serverDraftRev === 'number') {
            setDraftRev((r) => Math.max(r, meta.serverDraftRev!));
          }
          sentBaseFlowRef.current = cloneFlowSnapshot(current);
          sentBaseManualRevRef.current = manualEditRevRef.current;
          setPendingDraftConflict(null);
          return;
        }

        const diskTs = current.updated_at ? Date.parse(current.updated_at) : NaN;
        const sessTs = meta.sessionUpdatedAt ? Date.parse(meta.sessionUpdatedAt) : NaN;
        const isDiskNewerThanSession =
          !Number.isNaN(diskTs) && !Number.isNaN(sessTs) && diskTs > sessTs + 1000;

        if (!dirtyRef.current && !isDiskNewerThanSession) {
          applyFlowReplacementToCanvas(
            current,
            nextFlow,
            incomingDiff,
            meta.serverDraftRev,
          );
          sentBaseFlowRef.current = cloneFlowSnapshot(nextFlow);
          sentBaseManualRevRef.current = manualEditRevRef.current;
          setPendingDraftConflict(null);
          showNotice('Rascunho salvo da conversa restaurado no canvas.', 'info');
          return;
        }

        setPendingDraftConflict({
          kind: 'session_restore',
          incomingFlow: nextFlow,
          incomingDiff,
          sessionTitle: meta.sessionTitle,
        });
        return;
      }

      const hasUnpushedManualEdits =
        manualEditRevRef.current > sentBaseManualRevRef.current;
      const baseFlow = sentBaseFlowRef.current ?? current;

      if (
        !hasUnpushedManualEdits ||
        !flowsDifferIncludingPositions(baseFlow, current)
      ) {
        applyFlowReplacementToCanvas(
          current,
          nextFlow,
          incomingDiff,
          meta?.serverDraftRev,
        );
        sentBaseFlowRef.current = cloneFlowSnapshot(nextFlow);
        sentBaseManualRevRef.current = manualEditRevRef.current;
        setPendingDraftConflict(null);
        return;
      }

      const mergeResult = threeWayMergeFlows(baseFlow, current, nextFlow);
      if (mergeResult.status === 'clean') {
        applyFlowReplacementToCanvas(
          current,
          mergeResult.merged,
          incomingDiff,
          meta?.serverDraftRev,
        );
        // Rebase sentBaseFlowRef onto the server's latest AI draft while keeping
        // manualEditRevRef > sentBaseManualRevRef so later AI updates in the same turn
        // still preserve the user's unpushed manual edits!
        sentBaseFlowRef.current = cloneFlowSnapshot(nextFlow);
        setPendingDraftConflict(null);
        showNotice('Atualização da IA mesclada com suas edições no canvas.', 'info');
        return;
      }

      setPendingDraftConflict({
        kind: 'merge_conflict',
        incomingFlow: nextFlow,
        incomingDiff,
        conflicts: mergeResult.conflicts,
      });
      showNotice(
        'Conflito detectado entre suas edições no canvas e a atualização da IA.',
        'info',
      );
    },
    [applyFlowReplacementToCanvas, showNotice],
  );

  const handleAcceptDraftConflict = useCallback(() => {
    const conflict = pendingDraftConflict;
    const current = openFlowRef.current;
    if (!conflict || !current) {
      setPendingDraftConflict(null);
      return;
    }
    applyFlowReplacementToCanvas(current, conflict.incomingFlow, conflict.incomingDiff);
    sentBaseFlowRef.current = cloneFlowSnapshot(conflict.incomingFlow);
    sentBaseManualRevRef.current = manualEditRevRef.current;
    setPendingDraftConflict(null);
    showNotice(
      conflict.kind === 'merge_conflict'
        ? 'Versão da IA aplicada ao canvas.'
        : 'Rascunho salvo restaurado no canvas.',
      'info',
    );
  }, [applyFlowReplacementToCanvas, pendingDraftConflict, showNotice]);

  const handleDismissDraftConflict = useCallback(() => {
    setPendingDraftConflict(null);
  }, []);

  useEffect(() => {
    if (aiUndoStack.length === 0) {
      setAiNodeDiff(null);
    }
  }, [aiUndoStack.length]);

  const handleUndoAiDraft = useCallback(() => {
    setAiUndoStack((prevStack) => {
      if (prevStack.length === 0) return prevStack;
      const restored = prevStack[prevStack.length - 1];
      openFlowRef.current = restored;
      setFlows((list) => list.map((f) => (f.id === restored.id ? restored : f)));
      manualEditRevRef.current += 1;
      dirtyRef.current = true;
      setDirty(true);
      setDraftRev((r) => r + 1);
      return prevStack.slice(0, -1);
    });
    setAiNodeDiff(null);
    setPendingDraftConflict(null);
    clearReplayHighlights();
    showNotice('Alteração da IA desfeita no canvas.', 'info');
  }, [clearReplayHighlights, showNotice]);

  const handleAiSimulationCompleted = useCallback(
    (rawRun: FlowRun, rawActions: ActionItem[]) => {
      const run = normalizeFlowRun(rawRun);
      const actions = (rawActions || []).map(normalizeActionItem);
      clearReplayAnimations();
      setLastSimRun(run);
      setPinnedRun(run);
      setLastProposedActions(actions);
      setFlowRuns((prev) => [run, ...prev.filter((r) => r.id !== run.id)].slice(0, 30));
      const currFlow = openFlowRef.current;
      if (currFlow) {
        const vis = computeRunVisuals(currFlow, run);
        setNodeVisuals(vis.nodes);
        setEdgeVisuals(vis.edges);
      }
      setShowResultCard(true);
    },
    [clearReplayAnimations],
  );

  const handleAiWorkspaceMutated = useCallback(
    (mut: BrainWorkspaceMutation) => {
      refreshWorkspaceAssets(mut.kind);
    },
    [refreshWorkspaceAssets],
  );

  const handleSaveOpenFlow = async (rawYamlOverride?: string) => {
    if (!openFlow) return;
    setSaving(true);
    try {
      const payload =
        rawYamlOverride !== undefined
          ? { raw_yaml: rawYamlOverride }
          : { flow: { ...openFlow, raw_yaml: undefined } };
      const saved = await brainApi.updateFlow(openFlow.id, payload);
      openFlowRef.current = saved;
      setFlows((prev) =>
        prev
          .map((f) => (f.id === openFlow.id || f.id === saved.id ? saved : f))
          .sort((a, b) => a.priority - b.priority || a.id.localeCompare(b.id)),
      );
      setOpenFlowId(saved.id);
      dirtyRef.current = false;
      setDirty(false);
      sentBaseFlowRef.current = cloneFlowSnapshot(saved);
      sentBaseManualRevRef.current = manualEditRevRef.current;
      setPendingDraftConflict(null);
      setAiNodeDiff(null);
      setAiUndoStack([]);
      if (rawYamlOverride !== undefined) {
        setYamlModalOpen(false);
      }
      showNotice(`Fluxo "${saved.name}" salvo.`, 'success');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao salvar fluxo.',
        'danger',
      );
    } finally {
      setSaving(false);
    }
  };

  const handleApplyYamlModal = () => {
    if (!openFlow) return;
    try {
      const parsedRaw = parseFlowYamlPreview(yamlDraft, openFlow);
      const parsed: FlowSpec =
        parsedRaw.id === openFlow.id
          ? parsedRaw
          : { ...parsedRaw, id: openFlow.id, raw_yaml: undefined };
      openFlowRef.current = parsed;
      setFlows((prev) => prev.map((f) => (f.id === openFlow.id ? parsed : f)));
      manualEditRevRef.current += 1;
      dirtyRef.current = true;
      setDirty(true);
      setDraftRev((r) => r + 1);
      setYamlModalOpen(false);
      clearReplayHighlights();
      showNotice('YAML aplicado ao canvas.', 'info');
    } catch (err) {
      showNotice(err instanceof Error ? err.message : 'YAML inválido.', 'danger');
    }
  };

  const handleCreateNewFlow = async (opts?: { openCopilot?: boolean }) => {
    const nextPrio =
      flows.length > 0 ? Math.min(95, Math.max(...flows.map((f) => f.priority)) + 10) : 50;
    const slug = `${nextPrio}-fluxo-${Math.floor(100 + Math.random() * 899)}`;
    const starter: FlowSpec = {
      id: slug,
      name: `Novo fluxo ${flows.length + 1}`,
      enabled: true,
      priority: nextPrio,
      nodes: [
        {
          id: 'n_trigger',
          type: 'trigger',
          label: 'Entrada Slack',
          position: { x: 80, y: 180 },
          config: {
            workspaces: ['*'],
            channel_kinds: ['dm', 'public_channel', 'private_channel'],
            channels: [],
            require_mention: false,
            ignore_self_last_message: false,
          },
        },
        {
          id: 'n_ctx',
          type: 'context',
          label: 'Contexto',
          position: { x: 350, y: 180 },
          config: {
            files: ['identity.md', 'okrs.md', 'calibration_rules.md', 'learned_memory.md'],
            include_open_actions: true,
            include_litchi_projects: true,
            max_messages: 25,
          },
        },
        {
          id: 'n_jev',
          type: 'classifier',
          label: 'Triagem Jev',
          position: { x: 620, y: 180 },
          config: {
            provider: 'jev',
            model: 'jev-latest',
            fallback_agent_id: agents[0]?.id || 'planner',
            questions: {
              is_relevant: {
                type: 'noul',
                instructions: 'Relevante aos OKRs ou escopo técnico do operador?',
              },
              needs_engage: {
                type: 'noul',
                instructions: 'Deveria reagir ou responder nesta thread?',
              },
            },
          },
        },
        {
          id: 'n_gate',
          type: 'gate',
          label: 'Relevante?',
          position: { x: 890, y: 180 },
          config: {
            all: [{ signal: 'is_relevant', op: '>=', value: 0.5 }],
          },
        },
        {
          id: 'n_outbox',
          type: 'outbox',
          label: 'Oversee',
          position: { x: 1160, y: 180 },
          config: {
            default_policy: 'oversee',
            min_confidence: 0.9,
            max_blast_radius: 1.0,
            auto_rule: { min_confidence: 0.9, max_blast_radius: 1.0 },
          },
        },
      ],
      edges: [
        { id: 'e1', from: 'n_trigger', to: 'n_ctx' },
        { id: 'e2', from: 'n_ctx', to: 'n_jev' },
        { id: 'e3', from: 'n_jev', to: 'n_gate' },
        { id: 'e4', from: 'n_gate', to: 'n_outbox' },
      ],
    };

    try {
      const created = await brainApi.createFlow({ flow: starter });
      setFlows((prev) =>
        [...prev, created].sort((a, b) => a.priority - b.priority || a.id.localeCompare(b.id)),
      );
      handleOpenFlow(created, {
        openCopilot: Boolean(opts?.openCopilot),
        startFreshChat: Boolean(opts?.openCopilot),
      });
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao criar fluxo.',
        'danger',
      );
    }
  };

  const handleToggleFlowEnabled = async (flow: FlowSpec, nextEnabled: boolean) => {
    const updated = { ...flow, enabled: nextEnabled, raw_yaml: undefined };
    setFlows((prev) => prev.map((f) => (f.id === flow.id ? { ...f, enabled: nextEnabled } : f)));
    try {
      const saved = await brainApi.updateFlow(flow.id, { flow: updated });
      setFlows((prev) => prev.map((f) => (f.id === saved.id ? saved : f)));
      if (openFlowRef.current?.id === saved.id) {
        openFlowRef.current = saved;
      }
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao atualizar status.',
        'danger',
      );
    }
  };

  const handleMoveFlowPriority = async (flowId: string, dir: -1 | 1) => {
    const idx = flows.findIndex((f) => f.id === flowId);
    const swapIdx = idx + dir;
    if (idx < 0 || swapIdx < 0 || swapIdx >= flows.length) return;
    const fA = flows[idx];
    const fB = flows[swapIdx];
    const pA = fB.priority === fA.priority ? Math.max(1, fB.priority + dir * 5) : fB.priority;
    const pB = fA.priority;

    const nextA = { ...fA, priority: pA, raw_yaml: undefined };
    const nextB = { ...fB, priority: pB, raw_yaml: undefined };

    setFlows((prev) =>
      prev
        .map((f) => (f.id === fA.id ? nextA : f.id === fB.id ? nextB : f))
        .sort((a, b) => a.priority - b.priority || a.id.localeCompare(b.id)),
    );

    try {
      const [savedA, savedB] = await Promise.all([
        brainApi.updateFlow(nextA.id, { flow: nextA }),
        brainApi.updateFlow(nextB.id, { flow: nextB }),
      ]);
      setFlows((prev) =>
        prev
          .map((f) => (f.id === savedA.id ? savedA : f.id === savedB.id ? savedB : f))
          .sort((a, b) => a.priority - b.priority || a.id.localeCompare(b.id)),
      );
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao reordenar prioridade.',
        'danger',
      );
    }
  };

  const handleDeleteFlow = async (flow: FlowSpec) => {
    if (flows.length <= 1) return;
    try {
      await brainApi.deleteFlow(flow.id);
      const remaining = flows.filter((f) => f.id !== flow.id);
      setFlows(remaining);
      if (openFlowId === flow.id) {
        handleBackToList();
      }
      showNotice(`Fluxo "${flow.name}" excluído.`, 'info');
    } catch (err) {
      showNotice(
        err instanceof Error ? err.message : 'Falha ao remover fluxo.',
        'danger',
      );
    }
  };

  const handleSpawnBlock = (type: BrainNodeType) => {
    if (!openFlow) return;
    const meta = BLOCK_META[type];
    const id = `n_${type.slice(0, 4)}_${Math.floor(100 + Math.random() * 899)}`;
    const vp = viewportRef.current;
    const rect = vp ? vp.getBoundingClientRect() : { width: 900, height: 560 };
    const worldX = Math.round(
      (rect.width / 2 - pan.x) / zoom - NODE_WIDTH / 2 + (Math.random() * 36 - 18),
    );
    const worldY = Math.round(
      (rect.height / 2 - pan.y) / zoom - 48 + (Math.random() * 36 - 18),
    );

    const defaults: Record<BrainNodeType, Record<string, unknown>> = {
      trigger: {
        workspaces: ['*'],
        channel_kinds: ['dm', 'public_channel', 'private_channel'],
        channels: [],
        require_mention: false,
        ignore_self_last_message: false,
      },
      context: {
        files: ['identity.md', 'okrs.md', 'calibration_rules.md', 'learned_memory.md'],
        include_open_actions: true,
        include_litchi_projects: true,
        max_messages: 25,
      },
      classifier: {
        provider: 'jev',
        model: 'jev-latest',
        fallback_agent_id: agents[0]?.id || 'planner',
        questions: {
          is_relevant: {
            type: 'noul',
            instructions: 'Esta thread exige atenção ou impacta os OKRs ativos?',
          },
        },
      },
      gate: {
        all: [{ signal: 'is_relevant', op: '>=', value: 0.5 }],
      },
      agent: {
        agent_id: agents[0]?.id || 'slack-twin',
        extra_context_files: ['voice.md'],
        output_mode: 'structured_actions',
      },
      litchi_workspace: {
        agent_id: 'planner',
        project_slug: 'auto',
        run_mode: 'agent_run',
        cli_adapter: 'claude',
        reuse_thread_workspace: true,
        execution_policy: 'oversee',
      },
      outbox: {
        default_policy: 'oversee',
        min_confidence: 0.9,
        max_blast_radius: 1.0,
        auto_rule: { min_confidence: 0.9, max_blast_radius: 1.0 },
      },
    };

    const newNode: NodeSpec = {
      id,
      type,
      label: meta.label,
      position: { x: worldX, y: worldY },
      config: defaults[type],
    };

    updateOpenFlowDraft((prev) => ({
      ...prev,
      nodes: [...prev.nodes, newNode],
    }));
    setAddMenuOpen(false);
    setSelectedNodeId(id);
  };

  const handleDeleteNode = (nodeId: string) => {
    updateOpenFlowDraft((prev) => ({
      ...prev,
      nodes: prev.nodes.filter((n) => n.id !== nodeId),
      edges: prev.edges.filter((e) => e.from !== nodeId && e.to !== nodeId),
    }));
    if (selectedNodeId === nodeId) setSelectedNodeId(null);
    if (editingNodeId === nodeId) setEditingNodeId(null);
  };

  const runDryRunSimulation = useCallback(
    async (opts?: {
      flowOverride?: FlowSpec;
      modeOverride?: TestSourceMode;
      slackTargetOverride?: string;
      runAgentsOverride?: boolean;
    }) => {
      const flow = opts?.flowOverride ?? openFlowRef.current;
      if (!flow) return;

      const effectiveMode = opts?.modeOverride ?? testMode;
      const effectiveSlackTarget = opts?.slackTargetOverride ?? selectedSlackTarget;
      const effectiveRunAgents = opts?.runAgentsOverride ?? runSavedAgents;

      let threadId: string | undefined;
      let calibrationCaseId: string | undefined;
      let testInput: SimulateTestInput | undefined;

      if (effectiveMode === 'slack' && effectiveSlackTarget) {
        if (effectiveSlackTarget.startsWith('thread:')) {
          threadId = effectiveSlackTarget.slice(7);
        } else if (effectiveSlackTarget.startsWith('case:')) {
          calibrationCaseId = effectiveSlackTarget.slice(5);
        }
      } else {
        const cleanText = customMessageText.trim() || DEFAULT_SAMPLE_MESSAGE;
        const isGhKind = customChannelKind.startsWith('github_');
        testInput = {
          source: isGhKind ? 'github' : 'slack',
          channel_name:
            customChannelName.trim() ||
            (isGhKind ? 'owner/repo#42' : '#incidents'),
          channel_kind: customChannelKind,
          text: cleanText,
          mentions_self: customMentionsSelf,
        };
      }

      setTestPopoverOpen(false);
      setAddMenuOpen(false);
      setSimulating(true);
      clearReplayHighlights();

      try {
        const res = await brainApi.simulateFlow({
          flow_id: flow.id,
          flow: { ...flow, raw_yaml: undefined },
          thread_id: threadId,
          calibration_case_id: calibrationCaseId,
          test_input: testInput,
          run_agents: effectiveRunAgents,
        });

        setLastSimRun(res.run);
        setPinnedRun(res.run);
        setLastProposedActions(res.proposed_actions);
        setFlowRuns((prev) =>
          [res.run, ...prev.filter((r) => r.id !== res.run.id)].slice(0, 30),
        );

        const traceById = new Map<string, NodeTrace>();
        for (const tr of res.run.node_traces || []) {
          traceById.set(tr.node_id, tr);
        }
        const nodeById = new Map<string, NodeSpec>();
        for (const n of flow.nodes) {
          nodeById.set(n.id, n);
        }
        const runSignals = res.run.signals || {};
        const layers = computeTopologicalLayers(flow);

        layers.forEach((layerIds, layerIdx) => {
          const timer = window.setTimeout(() => {
            setNodeVisuals((prev) => {
              const next = { ...prev };
              for (const nid of layerIds) {
                const tr = traceById.get(nid);
                const isFired = tr?.status === 'activated';
                const isErr = tr?.status === 'error';
                next[nid] = {
                  status: isErr ? 'error' : isFired ? 'activated' : 'inhibited',
                  badge: isErr
                    ? 'Erro'
                    : isFired
                      ? formatActivatedTraceBadge(tr)
                      : 'Inibido',
                };
              }
              return next;
            });

            setEdgeVisuals((prev) => {
              const next = { ...prev };
              for (const nid of layerIds) {
                const dstNode = nodeById.get(nid);
                const dstTrace = traceById.get(nid);
                if (!dstNode) continue;
                for (const edge of flow.edges) {
                  if (edge.to !== nid) continue;
                  const srcNode = nodeById.get(edge.from);
                  const srcTrace = traceById.get(edge.from);
                  if (!srcNode) continue;
                  const edgeFired =
                    srcTrace?.status === 'activated' && dstTrace?.status === 'activated';
                  next[edge.id] = {
                    status: edgeFired ? 'activated' : 'inhibited',
                    pill: formatEdgePillFromTrace(
                      srcNode,
                      dstNode,
                      srcTrace,
                      runSignals,
                    ),
                  };
                }
              }
              return next;
            });

            if (layerIdx === layers.length - 1) {
              setSimulating(false);
              setShowResultCard(true);
            }
          }, layerIdx * 200 + 40);
          animTimersRef.current.push(timer);
        });

        if (layers.length === 0) {
          setSimulating(false);
          setShowResultCard(true);
        }
      } catch (err) {
        setSimulating(false);
        showNotice(
          err instanceof Error ? err.message : 'Falha ao testar fluxo.',
          'danger',
        );
      }
    },
    [
      testMode,
      selectedSlackTarget,
      runSavedAgents,
      customMessageText,
      customChannelName,
      customChannelKind,
      customMentionsSelf,
      clearReplayHighlights,
      showNotice,
    ],
  );

  // Auto-trigger test when arriving via "Simular no Canvas" or "Re-testar no Canvas"
  useEffect(() => {
    const incomingKey = `${selectedFlowId || ''}|${simulateThreadId || ''}|${simulateCaseId || ''}`;
    if (
      !loading &&
      openFlow &&
      (simulateThreadId || simulateCaseId) &&
      autoSimHandledRef.current !== incomingKey
    ) {
      autoSimHandledRef.current = incomingKey;
      const targetStr = simulateCaseId
        ? `case:${simulateCaseId}`
        : `thread:${simulateThreadId!}`;
      setSelectedSlackTarget(targetStr);
      setTestMode('slack');
      void runDryRunSimulation({
        flowOverride: openFlow,
        modeOverride: 'slack',
        slackTargetOverride: targetStr,
      });
    }
  }, [loading, openFlow, selectedFlowId, simulateThreadId, simulateCaseId, runDryRunSimulation]);

  const editingNode = useMemo(
    () => (editingNodeId ? openFlow?.nodes.find((n) => n.id === editingNodeId) ?? null : null),
    [openFlow, editingNodeId],
  );

  const updateNodeById = (nodeId: string, updater: (node: NodeSpec) => NodeSpec) => {
    updateOpenFlowDraft((prev) => ({
      ...prev,
      nodes: prev.nodes.map((n) => (n.id === nodeId ? updater(n) : n)),
    }));
  };

  const availableSignals = useMemo(() => {
    const set = new Set<string>(DEFAULT_SIGNALS);
    for (const n of openFlow?.nodes ?? []) {
      if (n.type === 'classifier') {
        for (const q of readQuestionsList(n.config)) {
          if (q.key.trim()) set.add(q.key.trim());
        }
      }
    }
    return Array.from(set);
  }, [openFlow]);

  const availableDocFiles = useMemo(() => {
    const set = new Set<string>(DEFAULT_CONTEXT_FILES);
    for (const d of contextDocs) {
      if (d.filename) set.add(d.filename);
    }
    return Array.from(set);
  }, [contextDocs]);

  const availableProjects = useMemo(() => {
    const set = new Set<string>(['auto']);
    for (const p of projects) {
      set.add(p.slug || p.name);
    }
    if (editingNode?.type === 'litchi_workspace') {
      const cur = editingNode.config.project_slug;
      if (typeof cur === 'string' && cur) set.add(cur);
    }
    return Array.from(set);
  }, [projects, editingNode]);

  const nodeMap = useMemo(() => {
    const m = new Map<string, NodeSpec>();
    for (const n of openFlow?.nodes ?? []) m.set(n.id, n);
    return m;
  }, [openFlow]);

  const currentTestSourceSummary = useMemo(() => {
    if (testMode === 'slack' && selectedSlackTarget) {
      if (selectedSlackTarget.startsWith('thread:')) {
        const tid = selectedSlackTarget.slice(7);
        const th = threads.find((t) => t.id === tid);
        if (th) return formatChannelTitle(th.channel_name, th.channel_kind);
      } else if (selectedSlackTarget.startsWith('case:')) {
        return 'Calibração';
      }
    }
    if (customChannelKind.startsWith('github_')) {
      return customChannelName.trim() || 'owner/repo#42';
    }
    if (customChannelKind === 'dm') {
      return customChannelName.trim().replace(/^#/, '@') || 'DM';
    }
    const ch = customChannelName.trim() || '#incidents';
    return ch.startsWith('#') ? ch : `#${ch}`;
  }, [testMode, selectedSlackTarget, threads, customChannelKind, customChannelName]);

  const gridStep = Math.max(12, Math.round(20 * zoom));

  if (loading) {
    return (
      <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
        <BrainTopBar
          title="Circuits"
          liveEnabled={liveEnabled}
          togglingLive={togglingLive}
          wsConnected={wsConnected}
          onToggleLive={onToggleLive}
        />
        <div className="flex flex-1 items-center justify-center gap-2 text-[13px] text-ink-muted">
          <Loader2 className="h-4 w-4 animate-spin" />
          Carregando…
        </div>
      </div>
    );
  }

  /* ==========================================================================
     LEVEL 1: Clean n8n / Linear Workflows List (when no flow is open)
     ========================================================================== */
  if (!openFlow) {
    return (
      <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
        <BrainTopBar
          title="Circuits"
          liveEnabled={liveEnabled}
          togglingLive={togglingLive}
          wsConnected={wsConnected}
          rightSlot={
            <div className="flex items-center gap-2">
              <Button
                variant="secondary"
                size="xs"
                icon={<Sparkles className="h-3.5 w-3.5 text-accent" />}
                onClick={() => void handleCreateNewFlow({ openCopilot: true })}
              >
                Criar com IA
              </Button>
              <Button
                variant="primary"
                size="xs"
                icon={<Plus className="h-3.5 w-3.5" />}
                onClick={() => void handleCreateNewFlow()}
              >
                Novo fluxo
              </Button>
            </div>
          }
          onToggleLive={onToggleLive}
        />

        <div className="flex-1 overflow-y-auto">
          <div className="mx-auto w-full max-w-3xl px-6 py-8">
            {flows.length === 0 ? (
              <div className="rounded-xl border border-line-subtle bg-surface p-6">
                <EmptyState
                  compact
                  title="Nenhum fluxo configurado"
                  description="Crie um fluxo para definir como o Brain classifica e responde conversas."
                  action={
                    <div className="flex items-center gap-2">
                      <Button
                        variant="secondary"
                        size="sm"
                        icon={<Sparkles className="h-3.5 w-3.5 text-accent" />}
                        onClick={() => void handleCreateNewFlow({ openCopilot: true })}
                      >
                        Criar com IA
                      </Button>
                      <Button
                        variant="primary"
                        size="sm"
                        icon={<Plus className="h-3.5 w-3.5" />}
                        onClick={() => void handleCreateNewFlow()}
                      >
                        Novo fluxo
                      </Button>
                    </div>
                  }
                />
              </div>
            ) : (
              <div className="divide-y divide-line-subtle overflow-hidden rounded-xl border border-line-subtle bg-surface">
                {flows.map((fl, idx) => (
                  <div
                    key={fl.id}
                    onClick={() => handleOpenFlow(fl)}
                    className="group flex items-center justify-between gap-4 px-4 py-3.5 transition-colors hover:bg-elevated/45 cursor-pointer"
                  >
                    <div className="flex min-w-0 items-center gap-3">
                      <span className="shrink-0 rounded-md border border-line bg-canvas px-1.5 py-0.5 font-mono text-[11px] font-semibold text-ink-secondary tabular-nums">
                        #{fl.priority}
                      </span>
                      <span className="truncate text-[13.5px] font-medium text-ink">
                        {fl.name}
                      </span>
                      <span className="shrink-0 text-[11.5px] text-ink-muted tabular-nums">
                        {fl.nodes.length} {fl.nodes.length === 1 ? 'nó' : 'nós'}
                      </span>
                    </div>

                    <div
                      onClick={(e) => e.stopPropagation()}
                      className="flex shrink-0 items-center gap-2"
                    >
                      <div className="flex items-center gap-0.5 opacity-0 transition-opacity group-hover:opacity-100">
                        <button
                          type="button"
                          disabled={idx === 0}
                          title="Subir prioridade"
                          onClick={() => void handleMoveFlowPriority(fl.id, -1)}
                          className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink disabled:opacity-30 cursor-pointer"
                        >
                          <ArrowUp className="h-3.5 w-3.5" />
                        </button>
                        <button
                          type="button"
                          disabled={idx === flows.length - 1}
                          title="Descer prioridade"
                          onClick={() => void handleMoveFlowPriority(fl.id, 1)}
                          className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink disabled:opacity-30 cursor-pointer"
                        >
                          <ArrowDown className="h-3.5 w-3.5" />
                        </button>
                      </div>

                      <button
                        type="button"
                        role="switch"
                        aria-checked={fl.enabled}
                        title={fl.enabled ? 'Ativo' : 'Desativado'}
                        onClick={() => void handleToggleFlowEnabled(fl, !fl.enabled)}
                        className={`relative h-5 w-8 shrink-0 rounded-full border transition-colors cursor-pointer ${
                          fl.enabled
                            ? 'border-status-success bg-status-success'
                            : 'border-line-strong bg-elevated'
                        }`}
                      >
                        <span
                          className={`absolute top-[2px] left-[2px] h-3.5 w-3.5 rounded-full transition-transform ${
                            fl.enabled
                              ? 'translate-x-3 bg-white'
                              : 'translate-x-0 bg-ink-secondary'
                          }`}
                        />
                      </button>

                      {flows.length > 1 && (
                        <button
                          type="button"
                          title="Excluir fluxo"
                          onClick={() => void handleDeleteFlow(fl)}
                          className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-muted opacity-0 transition-all group-hover:opacity-100 hover:bg-status-danger-soft hover:text-status-danger cursor-pointer"
                        >
                          <Trash2 className="h-3.5 w-3.5" />
                        </button>
                      )}
                    </div>
                  </div>
                ))}
              </div>
            )}
          </div>
        </div>

        {toast && (
          <div className="fixed right-4 bottom-4 z-50 max-w-sm rounded-lg border border-line-strong bg-surface px-3.5 py-2.5 text-[12.2px] text-ink shadow-elevated">
            <div className="flex items-center gap-2">
              <span
                className={`h-2 w-2 shrink-0 rounded-full ${
                  toast.tone === 'success'
                    ? 'bg-status-success'
                    : toast.tone === 'danger'
                      ? 'bg-status-danger'
                      : 'bg-status-info'
                }`}
              />
              <span>{toast.message}</span>
            </div>
          </div>
        )}
      </div>
    );
  }

  /* ==========================================================================
     LEVEL 2: Full-Bleed n8n Canvas
     ========================================================================== */
  const simTraces = lastSimRun?.node_traces || [];
  const totalSimNodes = simTraces.length || openFlow.nodes.length;
  const firedSimCount = simTraces.filter((t) => t.status === 'activated').length;
  const hasFallbackInRun = simTraces.some((t) => isFallbackAgentTrace(t));
  const editingNodeTrace = editingNode
    ? simTraces.find((t) => t.node_id === editingNode.id)
    : undefined;
  const showSaidaFallbackBadge = Boolean(
    editingNode &&
      (isFallbackAgentTrace(editingNodeTrace) ||
        editingNodeTrace?.output?.fallback_only === true ||
        (editingNode.type === 'outbox' && hasFallbackInRun)),
  );
  const selectedNode = selectedNodeId
    ? openFlow.nodes.find((n) => n.id === selectedNodeId) ?? null
    : null;

  return (
    <div className="flex h-full flex-1 flex-col overflow-hidden bg-canvas text-ink">
      <BrainTopBar
        title={openFlow.name}
        titleNode={
          <div className="flex min-w-0 items-center gap-2">
            <button
              type="button"
              onClick={handleBackToList}
              title="Voltar aos fluxos"
              className="inline-flex h-7 w-7 shrink-0 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
            >
              <ArrowLeft className="h-3.5 w-3.5" />
            </button>

            <input
              type="text"
              value={openFlow.name}
              aria-label="Nome do fluxo"
              onChange={(e) =>
                updateOpenFlowDraft((prev) => ({ ...prev, name: e.target.value }))
              }
              size={Math.max(10, Math.min(34, (openFlow.name || '').length + 1))}
              className="h-7 min-w-[110px] max-w-[260px] rounded-md border border-transparent bg-transparent px-1.5 text-[13.5px] font-semibold tracking-tight text-ink outline-none transition-colors hover:bg-elevated/60 focus:border-line focus:bg-surface"
            />

            <label
              title="Prioridade de avaliação"
              className="inline-flex h-6 items-center rounded-md border border-line-subtle bg-surface px-1.5 font-mono text-[11px] text-ink-secondary"
            >
              <span className="text-ink-muted">#</span>
              <input
                type="number"
                min={1}
                max={999}
                value={openFlow.priority}
                onChange={(e) =>
                  updateOpenFlowDraft((prev) => ({
                    ...prev,
                    priority: parseInt(e.target.value, 10) || 10,
                  }))
                }
                className="w-8 bg-transparent text-center font-semibold text-ink outline-none tabular-nums [appearance:textfield] [&::-webkit-inner-spin-button]:appearance-none [&::-webkit-outer-spin-button]:appearance-none"
              />
            </label>

            <button
              type="button"
              onClick={() => void handleToggleFlowEnabled(openFlow, !openFlow.enabled)}
              title={openFlow.enabled ? 'Fluxo ativo' : 'Fluxo desativado'}
              className={`hidden h-6 items-center gap-1.5 rounded-full border px-2 text-[11px] font-medium transition-colors sm:inline-flex cursor-pointer ${
                openFlow.enabled
                  ? 'border-status-success/30 bg-status-success-soft text-status-success'
                  : 'border-line bg-surface text-ink-muted hover:text-ink'
              }`}
            >
              <span
                className={`h-1.5 w-1.5 rounded-full ${
                  openFlow.enabled ? 'bg-status-success' : 'bg-ink-muted'
                }`}
              />
              <span>{openFlow.enabled ? 'Ativo' : 'Pausado'}</span>
            </button>
          </div>
        }
        liveEnabled={liveEnabled}
        togglingLive={togglingLive}
        wsConnected={wsConnected}
        rightSlot={
          <div className="flex items-center gap-1.5">
            {/* n8n-style Editor | Execuções Switcher */}
            <div className="inline-flex h-7 items-center rounded-lg border border-line bg-surface p-0.5">
              <button
                type="button"
                onClick={() => setCanvasViewMode('editor')}
                className={`h-6 rounded-md px-2.5 text-[11.5px] font-medium transition-colors cursor-pointer ${
                  canvasViewMode === 'editor'
                    ? 'bg-elevated text-ink'
                    : 'text-ink-secondary hover:text-ink'
                }`}
              >
                Editor
              </button>
              <button
                type="button"
                onClick={() => {
                  setAddMenuOpen(false);
                  setTestPopoverOpen(false);
                  setCanvasViewMode('executions');
                }}
                className={`inline-flex h-6 items-center gap-1 rounded-md px-2.5 text-[11.5px] font-medium transition-colors cursor-pointer ${
                  canvasViewMode === 'executions'
                    ? 'bg-elevated text-ink'
                    : 'text-ink-secondary hover:text-ink'
                }`}
              >
                <span>Execuções</span>
                {flowRuns.length > 0 && (
                  <span className="font-mono text-[10px] text-ink-muted tabular-nums">
                    {flowRuns.length}
                  </span>
                )}
              </button>
            </div>

            {canvasViewMode === 'editor' && lastSimRun && (
              <Button
                variant="ghost"
                size="xs"
                onClick={clearActiveRun}
                title="Limpar trace de execução do canvas"
              >
                Limpar trace
              </Button>
            )}

            {!copilotOpen && pendingDraftConflict && (
              <button
                type="button"
                onClick={() => {
                  setCopilotOpen(true);
                  setCopilotFocusNonce((n) => n + 1);
                }}
                title="Revisar rascunho ou conflito pendente da IA"
                className="inline-flex h-7 items-center gap-1 rounded-md border border-status-attention/45 bg-status-attention-soft px-2 text-[11.5px] font-medium text-status-attention transition-colors hover:bg-status-attention-soft/80 cursor-pointer"
              >
                <AlertCircle className="h-3.5 w-3.5 shrink-0" />
                <span>
                  {pendingDraftConflict.kind === 'merge_conflict'
                    ? 'Conflito IA'
                    : 'Rascunho IA'}
                </span>
              </button>
            )}

            {!copilotOpen && aiUndoStack.length > 0 && (
              <Button
                variant="ghost"
                size="xs"
                icon={<RotateCcw className="h-3 w-3" />}
                onClick={handleUndoAiDraft}
                title="Desfazer última alteração da IA no canvas"
              >
                Desfazer IA
              </Button>
            )}

            <button
              type="button"
              title="Chat IA (⌘J / Ctrl+J)"
              aria-pressed={copilotOpen}
              onClick={() =>
                setCopilotOpen((prev) => {
                  const next = !prev;
                  if (next) {
                    setCopilotFocusNonce((n) => n + 1);
                  }
                  return next;
                })
              }
              className={`inline-flex h-7 items-center gap-1.5 rounded-md border px-2 text-[11.5px] font-medium transition-colors cursor-pointer ${
                copilotOpen
                  ? 'border-accent/45 bg-accent-soft text-accent'
                  : 'border-line bg-surface text-ink hover:border-line-strong hover:bg-elevated'
              }`}
            >
              {copilotRunning ? (
                <Loader2 className="h-3.5 w-3.5 shrink-0 animate-spin text-accent" />
              ) : (
                <Sparkles className="h-3.5 w-3.5 shrink-0 text-accent" />
              )}
              <span>Chat IA</span>
            </button>

            <Button
              variant="ghost"
              size="xs"
              iconOnly
              title="YAML"
              aria-label="YAML"
              icon={<Code2 className="h-3.5 w-3.5" />}
              onClick={() => {
                setYamlDraft(
                  !dirty && openFlow.raw_yaml
                    ? openFlow.raw_yaml
                    : serializeFlowToYaml(openFlow),
                );
                setYamlModalOpen(true);
              }}
            />

            <Button
              variant={dirty ? 'primary' : 'secondary'}
              size="xs"
              loading={saving}
              icon={<Save className="h-3.5 w-3.5" />}
              onClick={() => void handleSaveOpenFlow()}
            >
              Salvar
            </Button>
          </div>
        }
        onToggleLive={onToggleLive}
      />

      {/* Side-by-Side Workspace: Left = Full-Bleed Canvas Stage + Floating Overlays, Right = Docked Copilot Drawer */}
      <div className="flex min-h-0 flex-1 overflow-hidden">
        <div className="relative min-w-0 flex-1 overflow-hidden bg-canvas">
        {/* Interactive Pan/Zoom World ONLY */}
        <div
          ref={viewportRef}
          onWheel={handleWheel}
          onPointerDown={handleViewportPointerDown}
          style={{
            backgroundImage:
              'radial-gradient(rgba(148, 163, 184, 0.20) 1.15px, transparent 1.15px)',
            backgroundSize: `${gridStep}px ${gridStep}px`,
            backgroundPosition: `${Math.round(pan.x)}px ${Math.round(pan.y)}px`,
          }}
          className={`absolute inset-0 overflow-hidden bg-canvas select-none ${
            isPanning ? 'cursor-grabbing' : 'cursor-grab'
          }`}
        >
        <div
          style={{
            transform: `translate(${pan.x}px, ${pan.y}px) scale(${zoom})`,
            transformOrigin: '0 0',
          }}
          className="absolute top-0 left-0 h-px w-px"
        >
          {/* SVG Bezier Edges Layer */}
          <svg className="pointer-events-none absolute top-0 left-0 h-[3000px] w-[4000px] overflow-visible">
            {openFlow.edges.map((edge) => {
              const src = nodeMap.get(edge.from);
              const dst = nodeMap.get(edge.to);
              if (!src || !dst) return null;
              const x1 = src.position.x + NODE_WIDTH;
              const y1 = src.position.y + PORT_Y_OFFSET;
              const x2 = dst.position.x;
              const y2 = dst.position.y + PORT_Y_OFFSET;
              const d = makeBezierPath(x1, y1, x2, y2);
              const isSel = selectedEdgeId === edge.id;
              const isHov = !tempWire && hoveredEdgeId === edge.id;
              const vis = edgeVisuals[edge.id];
              const isAiNewEdge = Boolean(aiNodeDiff?.addedEdgeIds.has(edge.id));

              let stroke = isAiNewEdge ? 'rgba(62, 207, 142, 0.58)' : 'rgba(156, 163, 178, 0.36)';
              let strokeWidth = isAiNewEdge ? 2.3 : 2;
              let dashArray: string | undefined;
              let extraCls = '';

              if (isSel) {
                stroke = 'var(--accent)';
                strokeWidth = 2.8;
              } else if (isHov) {
                stroke = 'var(--accent)';
                strokeWidth = 2.5;
              } else if (vis?.status === 'activated') {
                stroke = 'var(--status-success)';
                strokeWidth = 2.8;
                dashArray = '8 6';
                extraCls = 'animate-synapse-dash';
              } else if (vis?.status === 'inhibited') {
                stroke = 'var(--text-muted)';
                strokeWidth = 1.6;
                dashArray = '4 5';
                extraCls = 'opacity-35';
              }

              return (
                <g key={edge.id}>
                  <path
                    d={d}
                    fill="none"
                    stroke="rgba(0,0,0,0.001)"
                    strokeWidth={18}
                    style={{ pointerEvents: 'stroke' }}
                    data-edge-hit={edge.id}
                    onPointerEnter={() => enterEdgeHover(edge.id)}
                    onPointerLeave={() => leaveEdgeHover(edge.id)}
                    onPointerDown={(e) => {
                      e.stopPropagation();
                    }}
                    onClick={(e) => {
                      e.stopPropagation();
                      setSelectedEdgeId(edge.id);
                    }}
                    className="cursor-pointer"
                  />
                  <path
                    d={d}
                    fill="none"
                    stroke={stroke}
                    strokeWidth={strokeWidth}
                    strokeDasharray={dashArray}
                    className={`transition-colors ${extraCls}`}
                  />
                </g>
              );
            })}

            {tempWire && (
              <path
                d={makeBezierPath(
                  tempWire.x1,
                  tempWire.y1,
                  tempWire.x2,
                  tempWire.y2,
                )}
                fill="none"
                stroke="var(--accent)"
                strokeWidth={2.4}
                strokeDasharray="6 4"
              />
            )}
          </svg>

          {/* Circuit Nodes Layer */}
          <div className="absolute top-0 left-0 z-10">
            {openFlow.nodes.map((node) => {
              const meta = BLOCK_META[node.type] ?? BLOCK_META.gate;
              const isSel = selectedNodeId === node.id || editingNodeId === node.id;
              const vis = nodeVisuals[node.id];
              const isAiAdded = Boolean(aiNodeDiff?.addedNodeIds.has(node.id));
              const isAiUpdated = !isAiAdded && Boolean(aiNodeDiff?.updatedNodeIds.has(node.id));
              const hasInPort = node.type !== 'trigger';
              const hasOutPort = node.type !== 'outbox';

              let cardBorderCls = 'border-line hover:border-line-strong';
              let cardAnimCls = '';
              if (vis?.status === 'activated') {
                cardBorderCls =
                  'border-status-success shadow-[0_0_0_3px_var(--status-success-soft),0_0_20px_rgba(62,207,142,0.18)]';
                cardAnimCls = 'animate-node-fire';
              } else if (vis?.status === 'error') {
                cardBorderCls =
                  'border-status-danger shadow-[0_0_0_3px_var(--status-danger-soft)]';
              } else if (vis?.status === 'inhibited') {
                cardBorderCls = 'border-dashed border-line opacity-50';
              } else if (isSel) {
                cardBorderCls = 'border-accent shadow-[0_0_0_3px_var(--accent-soft)]';
              } else if (isAiAdded) {
                cardBorderCls =
                  'border-status-success/75 ring-2 ring-status-success/25 hover:border-status-success';
              } else if (isAiUpdated) {
                cardBorderCls =
                  'border-status-attention/75 ring-2 ring-status-attention/25 hover:border-status-attention';
              }

              return (
                <div
                  key={node.id}
                  data-node-id={node.id}
                  style={{
                    left: `${node.position.x}px`,
                    top: `${node.position.y}px`,
                    width: `${NODE_WIDTH}px`,
                  }}
                  onPointerDown={(ev) => {
                    if (ev.button !== 0) return;
                    const tgt = ev.target as HTMLElement;
                    if (tgt.closest('[data-port-out]') || tgt.closest('[data-no-drag]')) {
                      return;
                    }
                    ev.stopPropagation();
                    setSelectedNodeId(node.id);
                    setSelectedEdgeId(null);
                    const wp = clientToWorld(ev.clientX, ev.clientY);
                    dragStateRef.current = {
                      mode: 'node',
                      nodeId: node.id,
                      startClientX: ev.clientX,
                      startClientY: ev.clientY,
                      offsetX: wp.x - node.position.x,
                      offsetY: wp.y - node.position.y,
                      moved: false,
                    };
                  }}
                  className={`group/node absolute rounded-xl border-[1.5px] bg-surface shadow-md transition-all cursor-pointer active:cursor-grabbing ${cardBorderCls} ${cardAnimCls}`}
                >
                  {(isAiAdded || isAiUpdated) && (
                    <span
                      className={`pointer-events-none absolute -top-2.5 right-2.5 z-20 inline-flex items-center rounded-full border bg-surface px-1.5 py-0.2 font-mono text-[9.5px] font-semibold shadow-xs ${
                        isAiAdded
                          ? 'border-status-success/45 text-status-success'
                          : 'border-status-attention/45 text-status-attention'
                      }`}
                    >
                      {isAiAdded ? '+ Novo' : '~ Editado'}
                    </span>
                  )}
                  {hasInPort && (
                    <div
                      data-port-in={node.id}
                      className="absolute top-[37px] -left-[7px] z-10 h-3.5 w-3.5 rounded-full border-2 border-ink-secondary bg-elevated transition-transform hover:scale-125 hover:border-accent hover:bg-accent cursor-crosshair"
                    />
                  )}
                  {hasOutPort && (
                    <div
                      data-port-out={node.id}
                      onPointerDown={(ev) => {
                        if (ev.button !== 0) return;
                        ev.stopPropagation();
                        const x1 = node.position.x + NODE_WIDTH;
                        const y1 = node.position.y + PORT_Y_OFFSET;
                        const wp = clientToWorld(ev.clientX, ev.clientY);
                        dragStateRef.current = {
                          mode: 'wire',
                          fromId: node.id,
                          x1,
                          y1,
                        };
                        setTempWire({
                          fromId: node.id,
                          x1,
                          y1,
                          x2: wp.x,
                          y2: wp.y,
                        });
                      }}
                      className="absolute top-[37px] -right-[7px] z-10 h-3.5 w-3.5 rounded-full border-2 border-ink-secondary bg-elevated transition-transform hover:scale-125 hover:border-accent hover:bg-accent cursor-crosshair"
                    />
                  )}

                  {/* Node Header */}
                  <div className="flex items-center gap-2.5 border-b border-line-subtle px-3 py-2">
                    <span
                      className="flex h-6 w-6 shrink-0 items-center justify-center rounded-md"
                      style={{ backgroundColor: meta.bg, color: meta.color }}
                    >
                      {meta.icon}
                    </span>
                    <div className="min-w-0 flex-1">
                      <div className="font-mono text-[9.5px] uppercase tracking-wider text-ink-muted">
                        {meta.label}
                      </div>
                      <div
                        title={node.label}
                        className="truncate text-[12.5px] font-semibold text-ink"
                      >
                        {node.label}
                      </div>
                    </div>
                  </div>

                  {/* Node Summary + Concise Replay Status */}
                  <div className="flex items-center justify-between gap-2 px-3 py-2">
                    <div
                      title={summarizeNodeSubtitle(node)}
                      className="min-w-0 flex-1 truncate font-mono text-[10.5px] text-ink-secondary"
                    >
                      {summarizeNodeSubtitle(node)}
                    </div>

                    {vis && (
                      <span
                        className={`shrink-0 rounded px-1.5 py-0.5 font-mono text-[9.8px] font-semibold tabular-nums ${
                          vis.status === 'activated'
                            ? 'bg-status-success-soft text-status-success'
                            : vis.status === 'error'
                              ? 'bg-status-danger-soft text-status-danger'
                              : 'bg-elevated text-ink-muted'
                        }`}
                      >
                        {vis.badge}
                      </span>
                    )}
                  </div>
                </div>
              );
            })}
          </div>

          {/* Edge Hover Delete Button (z-30 above nodes) & Simulation Signal Pills */}
          <div className="pointer-events-none absolute top-0 left-0 z-30">
            {openFlow.edges.map((edge) => {
              const src = nodeMap.get(edge.from);
              const dst = nodeMap.get(edge.to);
              if (!src || !dst) return null;
              const isHov = !tempWire && hoveredEdgeId === edge.id;
              const vis = edgeVisuals[edge.id];

              const midX = Math.round((src.position.x + NODE_WIDTH + dst.position.x) / 2);
              const midY = Math.round(
                (src.position.y + PORT_Y_OFFSET + dst.position.y + PORT_Y_OFFSET) / 2,
              );

              if (isHov) {
                return (
                  <button
                    key={`del-${edge.id}`}
                    type="button"
                    data-no-drag="1"
                    title="Desconectar"
                    aria-label="Desconectar"
                    style={{ left: `${midX}px`, top: `${midY}px` }}
                    onPointerEnter={() => enterEdgeHover(edge.id)}
                    onPointerLeave={() => leaveEdgeHover(edge.id)}
                    onPointerDown={(e) => e.stopPropagation()}
                    onClick={(e) => {
                      e.stopPropagation();
                      handleDeleteEdge(edge.id);
                    }}
                    className="pointer-events-auto absolute z-30 inline-flex h-[22px] w-[22px] -translate-x-1/2 -translate-y-1/2 items-center justify-center rounded-full border border-line-strong bg-surface text-ink-secondary shadow-popover transition-all hover:scale-110 hover:border-status-danger hover:bg-status-danger hover:text-white cursor-pointer"
                  >
                    <X className="h-3 w-3" />
                  </button>
                );
              }

              const staticPill = vis?.pill || edge.label;
              if (!staticPill) return null;

              return (
                <div
                  key={`pill-${edge.id}`}
                  data-no-drag="1"
                  style={{ left: `${midX}px`, top: `${midY}px` }}
                  onPointerEnter={() => enterEdgeHover(edge.id)}
                  onPointerLeave={() => leaveEdgeHover(edge.id)}
                  onPointerDown={(e) => e.stopPropagation()}
                  onClick={(e) => {
                    e.stopPropagation();
                    setSelectedEdgeId(edge.id);
                  }}
                  className={`pointer-events-auto absolute z-20 inline-flex -translate-x-1/2 -translate-y-1/2 items-center rounded-full border bg-surface px-2 py-0.5 font-mono text-[10px] font-semibold whitespace-nowrap shadow-popover transition-colors cursor-pointer ${
                    vis?.status === 'activated'
                      ? 'border-status-success/40 text-status-success'
                      : vis?.status === 'inhibited'
                        ? 'border-line text-ink-muted opacity-85'
                        : 'border-line text-ink-secondary'
                  }`}
                >
                  <span>{staticPill}</span>
                </div>
              );
            })}
          </div>
        </div>
        </div>

        {/* Floating Left `Execuções` History Drawer (Sibling outside viewportRef) */}
        {canvasViewMode === 'executions' && (
          <div
            data-no-drag="1"
            data-no-wheel="1"
            onPointerDown={(e) => e.stopPropagation()}
            onWheel={(e) => e.stopPropagation()}
            className="absolute top-3.5 bottom-16 left-3.5 z-20 flex w-[276px] flex-col overflow-hidden rounded-xl border border-line bg-surface shadow-elevated"
          >
            <div className="flex items-center justify-between gap-2 border-b border-line-subtle px-3 py-2.5">
              <div className="flex items-center gap-1.5">
                <span className="text-[12.5px] font-semibold text-ink">Execuções</span>
                {flowRuns.length > 0 && (
                  <span className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[10px] text-ink-secondary tabular-nums">
                    {flowRuns.length}
                  </span>
                )}
              </div>

              <div className="flex items-center gap-1">
                {lastSimRun && (
                  <button
                    type="button"
                    onClick={clearActiveRun}
                    className="rounded px-1.5 py-0.5 text-[11px] text-ink-secondary hover:bg-elevated hover:text-ink cursor-pointer"
                  >
                    Limpar
                  </button>
                )}
                <button
                  type="button"
                  title="Atualizar execuções"
                  aria-label="Atualizar execuções"
                  onClick={() => void loadRunsForFlow(openFlow.id)}
                  className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                >
                  <RefreshCw className={`h-3.5 w-3.5 ${loadingRuns ? 'animate-spin' : ''}`} />
                </button>
                <button
                  type="button"
                  title="Fechar execuções"
                  aria-label="Fechar execuções"
                  onClick={() => setCanvasViewMode('editor')}
                  className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
              </div>
            </div>

            <div className="min-h-0 flex-1 divide-y divide-line-subtle overflow-y-auto overscroll-contain">
              {loadingRuns && flowRuns.length === 0 ? (
                <div className="flex items-center justify-center gap-2 py-8 text-[12px] text-ink-muted">
                  <Loader2 className="h-3.5 w-3.5 animate-spin" />
                  <span>Carregando…</span>
                </div>
              ) : flowRuns.length === 0 ? (
                <div className="flex flex-col items-center justify-center gap-2.5 px-4 py-8 text-center">
                  <span className="text-[12px] text-ink-muted">
                    Nenhuma execução registrada para este fluxo ainda.
                  </span>
                  <Button
                    variant="secondary"
                    size="xs"
                    loading={simulating}
                    icon={<Play className="h-3 w-3 fill-current" />}
                    onClick={() => void runDryRunSimulation()}
                  >
                    Testar fluxo
                  </Button>
                </div>
              ) : (
                flowRuns.map((run) => {
                  const active = lastSimRun?.id === run.id;
                  const dotCls =
                    run.status === 'failed'
                      ? 'bg-status-danger'
                      : run.status === 'inhibited'
                        ? 'bg-ink-muted'
                        : 'bg-status-success';
                  const isLive = run.mode === 'live';
                  const isFetchingDetail = loadingRunDetailId === run.id;

                  return (
                    <button
                      key={run.id || `${run.created_at}-${run.duration_ms}`}
                      type="button"
                      onClick={() => void handleSelectHistoricalRun(run)}
                      className={`flex w-full flex-col gap-1 px-3 py-2.5 text-left transition-colors cursor-pointer ${
                        active
                          ? 'border-l-2 border-l-accent bg-elevated/85'
                          : 'hover:bg-elevated/45'
                      }`}
                    >
                      <div className="flex items-center justify-between gap-2">
                        <div className="flex min-w-0 items-center gap-1.5">
                          <span className={`h-2 w-2 shrink-0 rounded-full ${dotCls}`} />
                          <span
                            className={`rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold ${
                              isLive
                                ? 'bg-status-success-soft text-status-success'
                                : 'bg-elevated text-ink-secondary'
                            }`}
                          >
                            {isLive ? 'Live' : 'Teste'}
                          </span>
                          <span className="font-mono text-[11px] text-ink tabular-nums">
                            {run.duration_ms}ms
                          </span>
                          {isFetchingDetail && (
                            <Loader2 className="h-3 w-3 animate-spin text-ink-muted" />
                          )}
                        </div>
                        <span className="shrink-0 font-mono text-[10.5px] text-ink-muted tabular-nums">
                          {formatRunTimestamp(run.created_at)}
                        </span>
                      </div>

                      <div className="truncate text-[11.5px] text-ink-secondary">
                        {summarizeRunLine(run)}
                      </div>
                    </button>
                  );
                })
              )}
            </div>

            <div className="border-t border-line-subtle bg-rail/50 px-3 py-2 text-[11px] text-ink-muted">
              Clique em uma execução e depois em qualquer nó para inspecionar Entrada e Saída.
            </div>
          </div>
        )}

        {/* Subtle Active Run Inspection Hint Pill */}
        {lastSimRun && (
          <div
            data-no-drag="1"
            data-no-wheel="1"
            onPointerDown={(e) => e.stopPropagation()}
            onWheel={(e) => e.stopPropagation()}
            className="absolute top-3.5 left-1/2 z-20 inline-flex max-w-[calc(100%-6rem)] -translate-x-1/2 items-center gap-2 rounded-full border border-line bg-surface/95 px-3 py-1 text-[11.5px] whitespace-nowrap shadow-popover backdrop-blur-sm"
          >
            <span
              className={`h-2 w-2 shrink-0 rounded-full ${
                lastSimRun.status === 'failed'
                  ? 'bg-status-danger'
                  : lastSimRun.status === 'inhibited'
                    ? 'bg-ink-muted'
                    : 'bg-status-success'
              }`}
            />
            <span className="shrink-0 font-mono text-[11px] font-semibold whitespace-nowrap text-ink tabular-nums">
              {lastSimRun.mode === 'live' ? 'Live' : 'Teste'} · {lastSimRun.duration_ms}ms
            </span>
            <span className="hidden truncate text-ink-secondary lg:inline">
              · Clique em um nó para ver Entrada e Saída
            </span>
            {!(copilotOpen && pinnedRun?.id === lastSimRun.id) && (
              <button
                type="button"
                onClick={() => handleInspectRunWithCopilot(lastSimRun)}
                className="inline-flex h-5 shrink-0 items-center gap-1 rounded-full border border-accent/35 bg-accent-soft px-2 text-[10.8px] font-semibold whitespace-nowrap text-accent transition-colors hover:border-accent hover:bg-accent hover:text-accent-fg cursor-pointer"
              >
                <Sparkles className="h-2.5 w-2.5" />
                <span>Conversar com IA</span>
              </button>
            )}
            <button
              type="button"
              title="Limpar trace"
              aria-label="Limpar trace"
              onClick={clearActiveRun}
              className="inline-flex h-4 w-4 shrink-0 items-center justify-center rounded-full text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
            >
              <X className="h-3 w-3" />
            </button>
          </div>
        )}

        {/* Floating Top-Right `+` Add Node Button & Popover (n8n style) */}
        <div
          data-no-drag="1"
          data-no-wheel="1"
          onPointerDown={(e) => e.stopPropagation()}
          onWheel={(e) => e.stopPropagation()}
          className="absolute top-3.5 right-3.5 z-20 flex flex-col items-end"
        >
          <button
            type="button"
            title="Adicionar nó"
            aria-label="Adicionar nó"
            onClick={() => {
              setTestPopoverOpen(false);
              setAddMenuOpen((v) => !v);
            }}
            className={`inline-flex h-9 w-9 items-center justify-center rounded-lg border bg-surface text-ink shadow-popover transition-colors cursor-pointer ${
              addMenuOpen
                ? 'border-accent text-accent'
                : 'border-line hover:border-line-strong hover:bg-elevated'
            }`}
          >
            <Plus className={`h-4 w-4 transition-transform ${addMenuOpen ? 'rotate-45' : ''}`} />
          </button>

          {addMenuOpen && (
            <div className="mt-1.5 w-48 rounded-xl border border-line bg-surface p-1.5 shadow-elevated">
              {PALETTE_ORDER.map((typeKey) => {
                const meta = BLOCK_META[typeKey];
                return (
                  <button
                    key={typeKey}
                    type="button"
                    onClick={() => handleSpawnBlock(typeKey)}
                    className="flex w-full items-center gap-2.5 rounded-lg px-2.5 py-2 text-left text-[12.5px] font-medium text-ink transition-colors hover:bg-elevated cursor-pointer"
                  >
                    <span
                      className="flex h-6 w-6 shrink-0 items-center justify-center rounded-md"
                      style={{ backgroundColor: meta.bg, color: meta.color }}
                    >
                      {meta.icon}
                    </span>
                    <span>{meta.label}</span>
                  </button>
                );
              })}
            </div>
          )}
        </div>

        {/* Floating Bottom-Left Icon-Only Zoom Controls */}
        <div
          data-no-drag="1"
          data-no-wheel="1"
          onPointerDown={(e) => e.stopPropagation()}
          onWheel={(e) => e.stopPropagation()}
          className="absolute bottom-3.5 left-3.5 z-20 inline-flex items-center rounded-lg border border-line bg-surface p-0.5 shadow-popover"
        >
          <button
            type="button"
            title="Diminuir zoom"
            aria-label="Diminuir zoom"
            onClick={() => setZoom((z) => Math.max(0.42, z - 0.12))}
            className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
          >
            <Minus className="h-3.5 w-3.5" />
          </button>
          <button
            type="button"
            title="Aumentar zoom"
            aria-label="Aumentar zoom"
            onClick={() => setZoom((z) => Math.min(1.65, z + 0.12))}
            className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
          >
            <Plus className="h-3.5 w-3.5" />
          </button>
          <button
            type="button"
            title="Centralizar"
            aria-label="Centralizar"
            onClick={() => fitCanvasToFlow(openFlow)}
            className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-secondary transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
          >
            <Maximize2 className="h-3.5 w-3.5" />
          </button>
        </div>

        {/* Floating Bottom-Center n8n "Testar fluxo" Split Pill + Editable Test Input Popover */}
        <div
          data-no-drag="1"
          data-no-wheel="1"
          onPointerDown={(e) => e.stopPropagation()}
          onWheel={(e) => e.stopPropagation()}
          className="absolute bottom-4 left-1/2 z-20 -translate-x-1/2"
        >
          {testPopoverOpen && (
            <div className="absolute bottom-12 left-1/2 z-30 mb-1 w-[380px] max-w-[calc(100vw-2rem)] -translate-x-1/2 rounded-xl border border-line bg-surface p-3.5 shadow-elevated">
              <div className="mb-3 flex items-center justify-between gap-2">
                <div className="inline-flex rounded-lg border border-line bg-canvas p-0.5">
                  <button
                    type="button"
                    onClick={() => setTestMode('message')}
                    className={`h-6 rounded-md px-2.5 text-[11.5px] font-medium transition-colors cursor-pointer ${
                      testMode === 'message'
                        ? 'bg-elevated text-ink'
                        : 'text-ink-secondary hover:text-ink'
                    }`}
                  >
                    Mensagem
                  </button>
                  <button
                    type="button"
                    onClick={() => setTestMode('slack')}
                    className={`h-6 rounded-md px-2.5 text-[11.5px] font-medium transition-colors cursor-pointer ${
                      testMode === 'slack'
                        ? 'bg-elevated text-ink'
                        : 'text-ink-secondary hover:text-ink'
                    }`}
                  >
                    Slack{threads.length > 0 ? ` (${threads.length})` : ''}
                  </button>
                </div>

                <button
                  type="button"
                  onClick={() => setTestPopoverOpen(false)}
                  className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-muted hover:bg-elevated hover:text-ink cursor-pointer"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
              </div>

              {testMode === 'message' ? (
                <div className="flex flex-col gap-2.5">
                  <div className="flex items-center gap-2">
                    <select
                      value={customChannelKind}
                      onChange={(e) => {
                        const kind = e.target
                          .value as NonNullable<SimulateTestInput['channel_kind']>;
                        setCustomChannelKind(kind);
                        if (kind.startsWith('github_')) {
                          if (
                            customChannelName.startsWith('#') ||
                            customChannelName.startsWith('@')
                          ) {
                            setCustomChannelName(
                              kind === 'github_branch'
                                ? 'owner/repo · feat/branch'
                                : 'owner/repo#42',
                            );
                          }
                        } else if (kind === 'dm') {
                          if (!customChannelName.startsWith('@')) {
                            setCustomChannelName('@colega');
                          }
                        } else if (
                          customChannelName.startsWith('@') ||
                          customChannelName.includes('/')
                        ) {
                          setCustomChannelName('#incidents');
                        }
                      }}
                      className="h-7 rounded-md border border-line bg-canvas px-2 text-[11.5px] text-ink outline-none focus:border-accent"
                    >
                      <option value="public_channel">Canal</option>
                      <option value="private_channel">Privado</option>
                      <option value="dm">DM</option>
                      <option value="github_pr">GitHub PR</option>
                      <option value="github_issue">GitHub Issue</option>
                      <option value="github_branch">GitHub Branch</option>
                    </select>

                    <input
                      type="text"
                      value={customChannelName}
                      onChange={(e) => setCustomChannelName(e.target.value)}
                      placeholder={
                        customChannelKind.startsWith('github_')
                          ? 'owner/repo#42'
                          : customChannelKind === 'dm'
                            ? '@colega'
                            : '#incidents'
                      }
                      className="h-7 min-w-0 flex-1 rounded-md border border-line bg-canvas px-2 font-mono text-[11.5px] text-ink outline-none focus:border-accent"
                    />

                    <label className="inline-flex shrink-0 items-center gap-1.5 text-[11.5px] text-ink-secondary cursor-pointer select-none">
                      <input
                        type="checkbox"
                        checked={customMentionsSelf}
                        onChange={(e) => setCustomMentionsSelf(e.target.checked)}
                        className="h-3.5 w-3.5 accent-accent cursor-pointer"
                      />
                      <span>@menção</span>
                    </label>
                  </div>

                  <textarea
                    rows={3}
                    value={customMessageText}
                    onChange={(e) => setCustomMessageText(e.target.value)}
                    placeholder="Escreva uma mensagem para testar o fluxo..."
                    className="w-full resize-none overscroll-contain rounded-lg border border-line bg-canvas p-2.5 text-[12.5px] leading-relaxed text-ink outline-none focus:border-accent"
                  />

                  <div className="flex items-center justify-between gap-2 pt-0.5">
                    <button
                      type="button"
                      role="switch"
                      aria-checked={runSavedAgents}
                      onClick={() => setRunSavedAgents((v) => !v)}
                      className="inline-flex items-center gap-2 text-[11.5px] text-ink-secondary transition-colors hover:text-ink cursor-pointer select-none"
                    >
                      <span
                        className={`relative h-4 w-7 shrink-0 rounded-full border transition-colors ${
                          runSavedAgents
                            ? 'border-accent bg-accent'
                            : 'border-line-strong bg-elevated'
                        }`}
                      >
                        <span
                          className={`absolute top-[2px] left-[2px] h-2.5 w-2.5 rounded-full transition-transform ${
                            runSavedAgents
                              ? 'translate-x-3 bg-white'
                              : 'translate-x-0 bg-ink-secondary'
                          }`}
                        />
                      </span>
                      <span>Executar agentes salvos</span>
                    </button>

                    <Button
                      variant="primary"
                      size="xs"
                      loading={simulating}
                      icon={<Play className="h-3 w-3 fill-current" />}
                      onClick={() => void runDryRunSimulation({ modeOverride: 'message' })}
                    >
                      Testar agora
                    </Button>
                  </div>
                </div>
              ) : (
                <div className="flex flex-col gap-2.5">
                  {threads.length === 0 && calibrationCases.length === 0 ? (
                    <div className="py-4 text-center text-[12px] text-ink-muted">
                      Nenhuma thread sincronizada do Slack ainda.
                    </div>
                  ) : (
                    <>
                      <div className="max-h-52 divide-y divide-line-subtle overflow-y-auto overscroll-contain rounded-lg border border-line-subtle bg-canvas">
                        {threads.map((th) => {
                          const key = `thread:${th.id}`;
                          const active = selectedSlackTarget === key;
                          return (
                            <button
                              key={key}
                              type="button"
                              onClick={() => setSelectedSlackTarget(key)}
                              className={`flex w-full items-center justify-between gap-2 px-2.5 py-2 text-left transition-colors cursor-pointer ${
                                active ? 'bg-elevated' : 'hover:bg-elevated/45'
                              }`}
                            >
                              <div className="min-w-0 flex-1">
                                <div className="truncate text-[12px] font-medium text-ink">
                                  {formatChannelTitle(th.channel_name, th.channel_kind)}
                                  {th.last_author_name ? (
                                    <span className="font-normal text-ink-muted">
                                      {' '}
                                      · {th.last_author_name}
                                    </span>
                                  ) : null}
                                </div>
                                <div className="truncate text-[11px] text-ink-secondary">
                                  {th.preview_text || '(sem texto)'}
                                </div>
                              </div>
                              {active && (
                                <Check className="h-3.5 w-3.5 shrink-0 text-accent" />
                              )}
                            </button>
                          );
                        })}

                        {calibrationCases.map((cc) => {
                          const key = `case:${cc.id}`;
                          const active = selectedSlackTarget === key;
                          return (
                            <button
                              key={key}
                              type="button"
                              onClick={() => setSelectedSlackTarget(key)}
                              className={`flex w-full items-center justify-between gap-2 px-2.5 py-2 text-left transition-colors cursor-pointer ${
                                active ? 'bg-elevated' : 'hover:bg-elevated/45'
                              }`}
                            >
                              <div className="min-w-0 flex-1">
                                <div className="truncate text-[12px] font-medium text-ink">
                                  Calibração · {cc.verdict}
                                </div>
                                <div className="truncate text-[11px] text-ink-secondary">
                                  {cc.expected_behavior}
                                </div>
                              </div>
                              {active && (
                                <Check className="h-3.5 w-3.5 shrink-0 text-accent" />
                              )}
                            </button>
                          );
                        })}
                      </div>

                      <div className="flex items-center justify-between gap-2 pt-0.5">
                        <button
                          type="button"
                          role="switch"
                          aria-checked={runSavedAgents}
                          onClick={() => setRunSavedAgents((v) => !v)}
                          className="inline-flex items-center gap-2 text-[11.5px] text-ink-secondary transition-colors hover:text-ink cursor-pointer select-none"
                        >
                          <span
                            className={`relative h-4 w-7 shrink-0 rounded-full border transition-colors ${
                              runSavedAgents
                                ? 'border-accent bg-accent'
                                : 'border-line-strong bg-elevated'
                            }`}
                          >
                            <span
                              className={`absolute top-[2px] left-[2px] h-2.5 w-2.5 rounded-full transition-transform ${
                                runSavedAgents
                                  ? 'translate-x-3 bg-white'
                                  : 'translate-x-0 bg-ink-secondary'
                              }`}
                            />
                          </span>
                          <span>Executar agentes salvos</span>
                        </button>

                        <Button
                          variant="primary"
                          size="xs"
                          loading={simulating}
                          disabled={!selectedSlackTarget}
                          icon={<Play className="h-3 w-3 fill-current" />}
                          onClick={() => void runDryRunSimulation({ modeOverride: 'slack' })}
                        >
                          Testar agora
                        </Button>
                      </div>
                    </>
                  )}
                </div>
              )}
            </div>
          )}

          {/* Split Floating Action Pill */}
          <div className="flex items-center gap-1 rounded-full border border-line bg-surface p-1 shadow-elevated">
            <button
              type="button"
              disabled={simulating}
              onClick={() => void runDryRunSimulation()}
              className="inline-flex h-8 items-center gap-1.5 rounded-full bg-accent px-4 text-[12.5px] font-semibold text-accent-fg transition-colors hover:bg-accent-hover disabled:opacity-55 cursor-pointer"
            >
              {simulating ? (
                <Loader2 className="h-3.5 w-3.5 animate-spin" />
              ) : (
                <Play className="h-3 w-3 fill-current" />
              )}
              <span>Testar fluxo</span>
            </button>

            <button
              type="button"
              title="Configurar mensagem de teste"
              onClick={() => {
                setAddMenuOpen(false);
                setTestPopoverOpen((v) => !v);
              }}
              className={`inline-flex h-8 items-center gap-1.5 rounded-full px-2.5 text-[11.5px] transition-colors cursor-pointer ${
                testPopoverOpen
                  ? 'bg-elevated text-ink'
                  : 'text-ink-secondary hover:bg-elevated hover:text-ink'
              }`}
            >
              <MessageSquare className="h-3.5 w-3.5" />
              <span className="max-w-[110px] truncate font-mono text-[11px]">
                {currentTestSourceSummary}
              </span>
              <ChevronUp
                className={`h-3 w-3 transition-transform ${
                  testPopoverOpen ? 'rotate-180' : ''
                }`}
              />
            </button>
          </div>
        </div>

        {/* Dismissible Floating Test Result Card */}
        {showResultCard && lastSimRun && (
          <div
            data-no-drag="1"
            data-no-wheel="1"
            onPointerDown={(e) => e.stopPropagation()}
            onWheel={(e) => e.stopPropagation()}
            className="absolute right-4 bottom-4 z-20 flex max-h-[52vh] w-[320px] flex-col gap-2.5 overflow-y-auto overscroll-contain rounded-xl border border-line bg-surface p-3 shadow-elevated"
          >
            <div className="flex items-center justify-between gap-2">
              <div className="flex min-w-0 flex-wrap items-center gap-1.5">
                <span className="h-2 w-2 shrink-0 rounded-full bg-status-success" />
                <span className="text-[12.5px] font-semibold text-ink">Resultado</span>
                <span className="font-mono text-[11px] text-ink-muted tabular-nums">
                  {lastSimRun.duration_ms}ms · {firedSimCount}/{totalSimNodes}
                </span>
                {hasFallbackInRun && (
                  <span
                    title="Rascunhos gerados pelo fallback heurístico rápido (sem invocar agentes salvos)"
                    className="rounded bg-status-attention-soft px-1.5 py-0.5 font-mono text-[10px] font-semibold text-status-attention"
                  >
                    Fallback
                  </span>
                )}
              </div>
              <div className="flex shrink-0 items-center gap-1">
                <button
                  type="button"
                  onClick={() => handleInspectRunWithCopilot(lastSimRun)}
                  title="Analisar execução com o Copilot IA"
                  className="inline-flex h-6 items-center gap-1 rounded-md border border-accent/35 bg-accent-soft px-2 text-[11px] font-semibold text-accent transition-colors hover:border-accent hover:bg-accent hover:text-accent-fg cursor-pointer"
                >
                  <Sparkles className="h-3 w-3" />
                  <span>Conversar com IA</span>
                </button>
                {hasFallbackInRun && lastSimRun.mode !== 'live' && (
                  <button
                    type="button"
                    disabled={simulating}
                    onClick={() => {
                      setRunSavedAgents(true);
                      void runDryRunSimulation({ runAgentsOverride: true });
                    }}
                    className="rounded-md border border-line bg-canvas px-2 py-0.5 text-[11px] font-medium text-ink-secondary transition-colors hover:border-line-strong hover:bg-elevated hover:text-ink disabled:opacity-50 cursor-pointer"
                  >
                    Rodar agentes
                  </button>
                )}
                <button
                  type="button"
                  aria-label="Fechar resultado"
                  onClick={() => setShowResultCard(false)}
                  className="inline-flex h-6 w-6 items-center justify-center rounded-md text-ink-muted hover:bg-elevated hover:text-ink cursor-pointer"
                >
                  <X className="h-3.5 w-3.5" />
                </button>
              </div>
            </div>

            {lastSimRun.error && (
              <div className="rounded-lg border border-status-danger/35 bg-status-danger-soft px-2.5 py-1.5 font-mono text-[11px] text-status-danger">
                {lastSimRun.error}
              </div>
            )}

            <JevSignalGrid compact signals={lastSimRun.signals ?? {}} />

            <div className="border-t border-line-subtle pt-2">
              <div className="mb-1.5 text-[11px] font-semibold text-ink-secondary">
                Ações propostas ({lastProposedActions.length})
              </div>
              {lastProposedActions.length === 0 ? (
                <div className="text-[11.5px] text-ink-muted">Nenhuma ação gerada.</div>
              ) : (
                <div className="flex flex-col gap-1.5">
                  {lastProposedActions.map((act, idx) => (
                    <div
                      key={act.id || idx}
                      className="rounded-lg border border-line-subtle bg-canvas px-2.5 py-1.5 text-[11.5px]"
                    >
                      <div className="flex items-center justify-between gap-1.5">
                        <span className="font-mono text-[10.5px] font-semibold text-status-success">
                          {act.kind}
                        </span>
                        <span className="font-mono text-[10px] text-ink-muted">
                          {act.policy}
                        </span>
                      </div>
                      <div className="mt-0.5 truncate text-ink">{act.title || act.kind}</div>
                    </div>
                  ))}
                </div>
              )}
            </div>
          </div>
        )}
        </div>

        {/* Right-Side Docked Workflow Copilot Drawer */}
        <WorkflowCopilotDrawer
          open={copilotOpen}
          wsConnected={wsConnected}
          openFlow={openFlow}
          draftRev={draftRev}
          selectedNode={selectedNode}
          pinnedRun={pinnedRun}
          harnesses={harnesses}
          focusNonce={copilotFocusNonce}
          startFreshNonce={copilotFreshNonce}
          canUndoDraft={aiUndoStack.length > 0}
          pendingDraftConflict={pendingDraftConflict}
          onUndoDraft={handleUndoAiDraft}
          onAcceptDraftConflict={handleAcceptDraftConflict}
          onDismissDraftConflict={handleDismissDraftConflict}
          onTurnDispatched={handleCopilotTurnDispatched}
          onRestorePinnedRun={setPinnedRun}
          onClose={() => setCopilotOpen(false)}
          onClearPinnedRun={() => setPinnedRun(null)}
          onClearSelectedNode={() => setSelectedNodeId(null)}
          onRefreshBrainConfig={onRefreshBrainConfig}
          subscribeChatEvents={subscribeChatEvents}
          onDraftUpdated={handleAiDraftUpdated}
          onSimulationCompleted={handleAiSimulationCompleted}
          onWorkspaceMutated={handleAiWorkspaceMutated}
          onWorkspaceReverted={(kind) => refreshWorkspaceAssets(kind)}
          onRunningChange={setCopilotRunning}
          onNotice={showNotice}
        />
      </div>

      {/* Node Configuration / n8n 3-Column Inspector Modal (Opens on Click, Never on Drag) */}
      {editingNode && (
        <div
          data-no-wheel="1"
          onWheel={(e) => e.stopPropagation()}
          onClick={() => setEditingNodeId(null)}
          className="fixed inset-0 z-50 flex items-center justify-center bg-backdrop p-4"
        >
          {lastSimRun ? (
            /* 3-Column n8n Run Inspector Modal (`ENTRADA` | `PARÂMETROS` | `SAÍDA`) */
            <div
              onClick={(e) => e.stopPropagation()}
              className="flex h-[82vh] w-[94vw] max-w-[1160px] flex-col overflow-hidden rounded-2xl border border-line bg-surface shadow-elevated"
            >
              {/* Modal Top Header */}
              <div className="flex shrink-0 items-center justify-between gap-3 border-b border-line-subtle px-4 py-3">
                <div className="flex min-w-0 flex-1 items-center gap-2.5">
                  <span
                    className="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg"
                    style={{
                      backgroundColor: BLOCK_META[editingNode.type].bg,
                      color: BLOCK_META[editingNode.type].color,
                    }}
                  >
                    {BLOCK_META[editingNode.type].icon}
                  </span>
                  <input
                    type="text"
                    value={editingNode.label}
                    aria-label="Nome do nó"
                    onChange={(e) =>
                      updateNodeById(editingNode.id, (n) => ({ ...n, label: e.target.value }))
                    }
                    className="h-7 min-w-[120px] max-w-[320px] rounded-md border border-transparent bg-transparent px-1.5 text-[14px] font-semibold text-ink outline-none transition-colors hover:bg-elevated/60 focus:border-line focus:bg-canvas"
                  />

                  <span
                    className={`inline-flex shrink-0 items-center gap-1.5 rounded-full px-2.5 py-0.5 font-mono text-[11px] font-semibold tabular-nums ${
                      editingNodeTrace?.status === 'activated'
                        ? 'bg-status-success-soft text-status-success'
                        : editingNodeTrace?.status === 'error'
                          ? 'bg-status-danger-soft text-status-danger'
                          : 'bg-elevated text-ink-muted'
                    }`}
                  >
                    <span
                      className={`h-1.5 w-1.5 rounded-full ${
                        editingNodeTrace?.status === 'activated'
                          ? 'bg-status-success'
                          : editingNodeTrace?.status === 'error'
                            ? 'bg-status-danger'
                            : 'bg-ink-muted'
                      }`}
                    />
                    {editingNodeTrace?.status === 'activated'
                      ? `Ativado · ${editingNodeTrace.duration_ms}ms`
                      : editingNodeTrace?.status === 'error'
                        ? 'Erro'
                        : 'Inibido'}
                  </span>

                  <span className="hidden rounded border border-line-subtle bg-canvas px-1.5 py-0.5 font-mono text-[10.5px] text-ink-muted sm:inline-block">
                    {lastSimRun.mode === 'live' ? 'Run Live' : 'Teste'}
                  </span>
                </div>

                <div className="flex shrink-0 items-center gap-1.5">
                  <button
                    type="button"
                    onClick={() => {
                      setSelectedNodeId(editingNode.id);
                      setEditingNodeId(null);
                      handleInspectRunWithCopilot(lastSimRun);
                    }}
                    className="inline-flex h-7 items-center gap-1 rounded-md border border-accent/35 bg-accent-soft px-2.5 text-[11.5px] font-semibold text-accent transition-colors hover:border-accent hover:bg-accent hover:text-accent-fg cursor-pointer"
                  >
                    <Sparkles className="h-3 w-3" />
                    <span>Conversar com IA</span>
                  </button>
                  <button
                    type="button"
                    title="Excluir nó"
                    aria-label="Excluir nó"
                    onClick={() => handleDeleteNode(editingNode.id)}
                    className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-status-danger-soft hover:text-status-danger cursor-pointer"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                  <button
                    type="button"
                    title="Fechar"
                    aria-label="Fechar"
                    onClick={() => setEditingNodeId(null)}
                    className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                  >
                    <X className="h-4 w-4" />
                  </button>
                </div>
              </div>

              {/* 3 Independent Scrollable Columns */}
              <div className="grid min-h-0 flex-1 grid-cols-1 divide-y divide-line-subtle lg:grid-cols-[1fr_1.15fr_1fr] lg:divide-x lg:divide-y-0">
                {/* Column 1: ENTRADA */}
                <div className="flex min-h-0 flex-col bg-canvas/40">
                  <div className="flex h-10 shrink-0 items-center justify-between border-b border-line-subtle bg-rail/45 px-4">
                    <span className="font-mono text-[11px] font-semibold tracking-wider text-ink-secondary uppercase">
                      Entrada
                    </span>
                    <div className="inline-flex rounded-md border border-line bg-surface p-0.5">
                      <button
                        type="button"
                        onClick={() => setInputPaneTab('visual')}
                        className={`h-5 rounded px-2 text-[10.5px] font-medium transition-colors cursor-pointer ${
                          inputPaneTab === 'visual'
                            ? 'bg-elevated text-ink'
                            : 'text-ink-muted hover:text-ink'
                        }`}
                      >
                        Visual
                      </button>
                      <button
                        type="button"
                        onClick={() => setInputPaneTab('json')}
                        className={`h-5 rounded px-2 font-mono text-[10.5px] font-medium transition-colors cursor-pointer ${
                          inputPaneTab === 'json'
                            ? 'bg-elevated text-ink'
                            : 'text-ink-muted hover:text-ink'
                        }`}
                      >
                        JSON
                      </button>
                    </div>
                  </div>

                  <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-4">
                    <NodeInputInspectorColumn
                      mode={inputPaneTab}
                      node={editingNode}
                      trace={editingNodeTrace}
                      run={lastSimRun}
                      flow={openFlow}
                      nodeMap={nodeMap}
                      proposedActions={lastProposedActions}
                    />
                  </div>
                </div>

                {/* Column 2: PARÂMETROS */}
                <div className="flex min-h-0 flex-col bg-surface">
                  <div className="flex h-10 shrink-0 items-center justify-between border-b border-line-subtle bg-rail/45 px-4">
                    <span className="font-mono text-[11px] font-semibold tracking-wider text-ink-secondary uppercase">
                      Parâmetros
                    </span>
                    <span className="font-mono text-[10.5px] text-ink-muted">
                      {BLOCK_META[editingNode.type].label}
                    </span>
                  </div>

                  <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-4">
                    <NodeModalForm
                      node={editingNode}
                      agents={agents}
                      availableSignals={availableSignals}
                      availableDocFiles={availableDocFiles}
                      availableProjects={availableProjects}
                      onPatchConfig={(patch) =>
                        updateNodeById(editingNode.id, (n) => ({
                          ...n,
                          config: { ...n.config, ...patch },
                        }))
                      }
                    />
                  </div>

                  <div className="flex shrink-0 items-center justify-between border-t border-line-subtle bg-rail/60 px-4 py-2.5">
                    <Button
                      variant="secondary"
                      size="xs"
                      loading={simulating}
                      icon={<Play className="h-3 w-3 fill-current" />}
                      onClick={() => void runDryRunSimulation()}
                    >
                      Testar fluxo
                    </Button>
                    <Button variant="primary" size="xs" onClick={() => setEditingNodeId(null)}>
                      Concluído
                    </Button>
                  </div>
                </div>

                {/* Column 3: SAÍDA */}
                <div className="flex min-h-0 flex-col bg-canvas/40">
                  <div className="flex h-10 shrink-0 items-center justify-between border-b border-line-subtle bg-rail/45 px-4">
                    <div className="flex items-center gap-2">
                      <span className="font-mono text-[11px] font-semibold tracking-wider text-ink-secondary uppercase">
                        Saída
                      </span>
                      {showSaidaFallbackBadge && (
                        <span
                          title="Gerado pelo fallback heurístico rápido (sem invocar agente salvo)"
                          className="rounded bg-status-attention-soft px-1.5 py-0.5 font-mono text-[10px] font-semibold text-status-attention"
                        >
                          Fallback
                        </span>
                      )}
                    </div>
                    <div className="inline-flex rounded-md border border-line bg-surface p-0.5">
                      <button
                        type="button"
                        onClick={() => setOutputPaneTab('visual')}
                        className={`h-5 rounded px-2 text-[10.5px] font-medium transition-colors cursor-pointer ${
                          outputPaneTab === 'visual'
                            ? 'bg-elevated text-ink'
                            : 'text-ink-muted hover:text-ink'
                        }`}
                      >
                        Visual
                      </button>
                      <button
                        type="button"
                        onClick={() => setOutputPaneTab('json')}
                        className={`h-5 rounded px-2 font-mono text-[10.5px] font-medium transition-colors cursor-pointer ${
                          outputPaneTab === 'json'
                            ? 'bg-elevated text-ink'
                            : 'text-ink-muted hover:text-ink'
                        }`}
                      >
                        JSON
                      </button>
                    </div>
                  </div>

                  <div className="min-h-0 flex-1 overflow-y-auto overscroll-contain p-4">
                    <NodeOutputInspectorColumn
                      mode={outputPaneTab}
                      node={editingNode}
                      trace={editingNodeTrace}
                      run={lastSimRun}
                      flow={openFlow}
                      nodeMap={nodeMap}
                      proposedActions={lastProposedActions}
                    />
                  </div>
                </div>
              </div>
            </div>
          ) : (
            /* Compact Single-Column Configuration Modal (when no run is active) */
            <div
              onClick={(e) => e.stopPropagation()}
              className="flex max-h-[84vh] w-full max-w-[540px] flex-col overflow-hidden rounded-2xl border border-line bg-surface shadow-elevated"
            >
              {/* Modal Header */}
              <div className="flex items-center justify-between gap-2.5 border-b border-line-subtle px-4 py-3">
                <div className="flex min-w-0 flex-1 items-center gap-2.5">
                  <span
                    className="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg"
                    style={{
                      backgroundColor: BLOCK_META[editingNode.type].bg,
                      color: BLOCK_META[editingNode.type].color,
                    }}
                  >
                    {BLOCK_META[editingNode.type].icon}
                  </span>
                  <input
                    type="text"
                    value={editingNode.label}
                    aria-label="Nome do nó"
                    onChange={(e) =>
                      updateNodeById(editingNode.id, (n) => ({ ...n, label: e.target.value }))
                    }
                    className="h-7 min-w-0 flex-1 rounded-md border border-transparent bg-transparent px-1.5 text-[14px] font-semibold text-ink outline-none transition-colors hover:bg-elevated/60 focus:border-line focus:bg-canvas"
                  />
                </div>

                <div className="flex shrink-0 items-center gap-1">
                  <button
                    type="button"
                    title="Editar este nó com IA"
                    onClick={() => {
                      setSelectedNodeId(editingNode.id);
                      setEditingNodeId(null);
                      setCopilotOpen(true);
                      setCopilotFocusNonce((n) => n + 1);
                    }}
                    className="inline-flex h-7 items-center gap-1 rounded-md border border-line bg-canvas px-2 text-[11.5px] font-medium text-ink-secondary transition-colors hover:border-accent/40 hover:text-ink cursor-pointer"
                  >
                    <Sparkles className="h-3 w-3 text-accent" />
                    <span>Chat IA</span>
                  </button>
                  <button
                    type="button"
                    title="Excluir nó"
                    aria-label="Excluir nó"
                    onClick={() => handleDeleteNode(editingNode.id)}
                    className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-status-danger-soft hover:text-status-danger cursor-pointer"
                  >
                    <Trash2 className="h-3.5 w-3.5" />
                  </button>
                  <button
                    type="button"
                    title="Fechar"
                    aria-label="Fechar"
                    onClick={() => setEditingNodeId(null)}
                    className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-muted transition-colors hover:bg-elevated hover:text-ink cursor-pointer"
                  >
                    <X className="h-4 w-4" />
                  </button>
                </div>
              </div>

              {/* Modal Scrollable Body */}
              <div className="flex-1 overflow-y-auto overscroll-contain p-4">
                <NodeModalForm
                  node={editingNode}
                  agents={agents}
                  availableSignals={availableSignals}
                  availableDocFiles={availableDocFiles}
                  availableProjects={availableProjects}
                  onPatchConfig={(patch) =>
                    updateNodeById(editingNode.id, (n) => ({
                      ...n,
                      config: { ...n.config, ...patch },
                    }))
                  }
                />
              </div>

              {/* Modal Footer */}
              <div className="flex items-center justify-between border-t border-line-subtle bg-rail/60 px-4 py-2.5">
                <Button
                  variant="ghost"
                  size="xs"
                  loading={simulating}
                  icon={<Play className="h-3 w-3 fill-current" />}
                  onClick={() => void runDryRunSimulation()}
                >
                  Testar fluxo
                </Button>
                <Button variant="primary" size="xs" onClick={() => setEditingNodeId(null)}>
                  Concluído
                </Button>
              </div>
            </div>
          )}
        </div>
      )}

      {/* YAML Modal */}
      {yamlModalOpen && (
        <div
          data-no-wheel="1"
          onWheel={(e) => e.stopPropagation()}
          onClick={() => setYamlModalOpen(false)}
          className="fixed inset-0 z-50 flex items-center justify-center bg-backdrop p-4"
        >
          <div
            onClick={(e) => e.stopPropagation()}
            className="flex h-[78vh] w-full max-w-[680px] flex-col overflow-hidden rounded-2xl border border-line bg-surface shadow-elevated"
          >
            <div className="flex items-center justify-between border-b border-line-subtle px-4 py-3">
              <div className="flex items-center gap-2 text-[13.5px] font-semibold text-ink">
                <Code2 className="h-4 w-4 text-ink-secondary" />
                <span>YAML</span>
              </div>
              <button
                type="button"
                aria-label="Fechar YAML"
                onClick={() => setYamlModalOpen(false)}
                className="inline-flex h-7 w-7 items-center justify-center rounded-md text-ink-muted hover:bg-elevated hover:text-ink cursor-pointer"
              >
                <X className="h-4 w-4" />
              </button>
            </div>

            <textarea
              value={yamlDraft}
              onChange={(e) => setYamlDraft(e.target.value)}
              spellCheck={false}
              className="w-full flex-1 resize-none overscroll-contain border-0 bg-canvas p-4 font-mono text-[12.2px] leading-[1.58] text-ink outline-none"
            />

            <div className="flex items-center justify-end gap-2 border-t border-line-subtle bg-rail/60 px-4 py-2.5">
              <Button variant="ghost" size="xs" onClick={() => setYamlModalOpen(false)}>
                Cancelar
              </Button>
              <Button variant="secondary" size="xs" onClick={handleApplyYamlModal}>
                Aplicar
              </Button>
              <Button
                variant="primary"
                size="xs"
                loading={saving}
                onClick={() => void handleSaveOpenFlow(yamlDraft)}
              >
                Salvar
              </Button>
            </div>
          </div>
        </div>
      )}

      {toast && (
        <div className="fixed right-4 bottom-4 z-50 max-w-sm rounded-lg border border-line-strong bg-surface px-3.5 py-2.5 text-[12.2px] text-ink shadow-elevated">
          <div className="flex items-center gap-2">
            <span
              className={`h-2 w-2 shrink-0 rounded-full ${
                toast.tone === 'success'
                  ? 'bg-status-success'
                  : toast.tone === 'danger'
                    ? 'bg-status-danger'
                    : 'bg-status-info'
              }`}
            />
            <span>{toast.message}</span>
          </div>
        </div>
      )}
    </div>
  );
}

/* ============================================================================
   Clean Node Configuration Form (Inside Node Modal)
   ============================================================================ */

interface NodeModalFormProps {
  node: NodeSpec;
  agents: AgentSpec[];
  availableSignals: string[];
  availableDocFiles: string[];
  availableProjects: string[];
  lastTrace?: NodeTrace;
  onPatchConfig: (patch: Record<string, unknown>) => void;
}

const SLACK_CHANNEL_KINDS = [
  'dm',
  'mpim',
  'public_channel',
  'private_channel',
] as const;

const CHANNEL_KIND_LABELS: Record<string, string> = {
  dm: 'DMs diretas',
  mpim: 'DMs em grupo',
  public_channel: 'Canais públicos',
  private_channel: 'Canais privados',
};

const GITHUB_CHANNEL_KINDS = [
  { id: 'github_pr', label: 'Pull Requests' },
  { id: 'github_issue', label: 'Issues' },
  { id: 'github_branch', label: 'Branches ativas' },
] as const;

const GITHUB_TRIGGER_EVENTS = [
  { id: 'ci_failure', label: 'CI falhou' },
  { id: 'changes_requested', label: 'Changes requested' },
  { id: 'review_comment', label: 'Comentário inline de código' },
  { id: 'pr_comment', label: 'Comentário em PR/Issue' },
  { id: 'review_requested', label: 'Review solicitado' },
  { id: 'branch_push', label: 'Push em branch' },
] as const;

type TriggerSourceSegment = 'any' | 'slack' | 'github';

function resolveTriggerSourceSegment(cfg: Record<string, unknown>): TriggerSourceSegment {
  const rawSources = Array.isArray(cfg.sources)
    ? cfg.sources
        .map((s) => String(s).trim().toLowerCase())
        .filter((s) => Boolean(s) && s !== '*')
    : typeof cfg.source === 'string' && cfg.source.trim() && cfg.source.trim() !== '*'
      ? [cfg.source.trim().toLowerCase()]
      : [];
  const hasSlack = rawSources.includes('slack');
  const hasGitHub = rawSources.includes('github');
  if (hasGitHub && !hasSlack) return 'github';
  if (hasSlack && !hasGitHub) return 'slack';
  return 'any';
}

function TriggerModalSection({
  cfg,
  onPatchConfig,
  toggleArrayValue,
}: {
  cfg: Record<string, unknown>;
  onPatchConfig: (patch: Record<string, unknown>) => void;
  toggleArrayValue: (key: string, val: string, currentList: string[]) => void;
}) {
  const sourceSegment = resolveTriggerSourceSegment(cfg);
  const showSlack = sourceSegment === 'any' || sourceSegment === 'slack';
  const showGitHub = sourceSegment === 'any' || sourceSegment === 'github';

  const currentKinds = Array.isArray(cfg.channel_kinds)
    ? cfg.channel_kinds.map(String)
    : [];
  const currentGhEvents = Array.isArray(cfg.github_events)
    ? cfg.github_events.map(String)
    : [];

  const externalReposJoined = Array.isArray(cfg.repos)
    ? cfg.repos.map(String).join(', ')
    : typeof cfg.repo === 'string'
      ? cfg.repo
      : '';
  const [reposInput, setReposInput] = useState(externalReposJoined);

  useEffect(() => {
    const parsedLocal = reposInput
      .split(',')
      .map((s) => s.trim())
      .filter(Boolean)
      .join(', ');
    if (parsedLocal !== externalReposJoined) {
      setReposInput(externalReposJoined);
    }
  }, [externalReposJoined]); // eslint-disable-line react-hooks/exhaustive-deps

  const handleSelectSourceSegment = (next: TriggerSourceSegment) => {
    if (next === sourceSegment) return;
    if (next === 'any') {
      onPatchConfig({ sources: [] });
      return;
    }
    if (next === 'slack') {
      const existingSlack = currentKinds.filter((k) => !k.startsWith('github_'));
      onPatchConfig({
        sources: ['slack'],
        channel_kinds:
          existingSlack.length > 0
            ? existingSlack
            : ['dm', 'public_channel', 'private_channel'],
        repos: [],
        github_events: [],
        only_authored_by_me: false,
      });
      return;
    }
    const existingGh = currentKinds.filter((k) => k.startsWith('github_'));
    onPatchConfig({
      sources: ['github'],
      channels: [],
      channel_kinds:
        existingGh.length > 0
          ? existingGh
          : ['github_pr', 'github_issue', 'github_branch'],
    });
  };

  return (
    <>
      {/* Segmented Source Selector */}
      <div>
        <label className="mb-1.5 block text-[11.5px] font-medium text-ink-secondary">
          Fonte
        </label>
        <div className="grid grid-cols-3 gap-1 rounded-lg border border-line bg-canvas p-1">
          {(
            [
              { id: 'any', label: 'Qualquer' },
              { id: 'slack', label: 'Slack' },
              { id: 'github', label: 'GitHub' },
            ] as const
          ).map((opt) => {
            const active = sourceSegment === opt.id;
            return (
              <button
                key={opt.id}
                type="button"
                onClick={() => handleSelectSourceSegment(opt.id)}
                className={`h-7 rounded-md text-[12px] font-medium transition-colors cursor-pointer ${
                  active
                    ? 'bg-elevated font-semibold text-ink shadow-xs'
                    : 'text-ink-secondary hover:text-ink'
                }`}
              >
                {opt.label}
              </button>
            );
          })}
        </div>
      </div>

      {/* Slack Controls (when Slack or Qualquer is active) */}
      {showSlack ? (
        <>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Workspaces
              </label>
              <input
                type="text"
                value={
                  Array.isArray(cfg.workspaces)
                    ? cfg.workspaces.join(', ')
                    : typeof cfg.workspace === 'string'
                      ? cfg.workspace
                      : '*'
                }
                onChange={(e) => {
                  const list = e.target.value
                    .split(',')
                    .map((s) => s.trim())
                    .filter(Boolean);
                  onPatchConfig({ workspaces: list.length > 0 ? list : ['*'] });
                }}
                placeholder="*"
                className="h-8 w-full rounded-md border border-line bg-canvas px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
              />
            </div>

            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Canais específicos
              </label>
              <input
                type="text"
                value={
                  Array.isArray(cfg.channels)
                    ? cfg.channels.join(', ')
                    : typeof cfg.channel_pattern === 'string'
                      ? cfg.channel_pattern
                      : ''
                }
                onChange={(e) => {
                  const list = e.target.value
                    .split(',')
                    .map((s) => s.trim())
                    .filter(Boolean);
                  onPatchConfig({ channels: list });
                }}
                placeholder="#incidents, #alerts"
                className="h-8 w-full rounded-md border border-line bg-canvas px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
              />
            </div>
          </div>

          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-secondary">
              Tipos de conversa (Slack)
            </label>
            <div className="grid grid-cols-2 gap-2 rounded-lg border border-line-subtle bg-canvas p-2.5">
              {SLACK_CHANNEL_KINDS.map((kind) => (
                <label
                  key={kind}
                  className="inline-flex items-center gap-2 text-[12px] text-ink cursor-pointer select-none"
                >
                  <input
                    type="checkbox"
                    checked={currentKinds.includes(kind)}
                    onChange={() => toggleArrayValue('channel_kinds', kind, currentKinds)}
                    className="h-3.5 w-3.5 accent-accent cursor-pointer"
                  />
                  <span>{CHANNEL_KIND_LABELS[kind]}</span>
                </label>
              ))}
            </div>
          </div>
        </>
      ) : (
        <div>
          <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
            Perfis / Workspaces
          </label>
          <input
            type="text"
            value={
              Array.isArray(cfg.workspaces)
                ? cfg.workspaces.join(', ')
                : typeof cfg.workspace === 'string'
                  ? cfg.workspace
                  : '*'
            }
            onChange={(e) => {
              const list = e.target.value
                .split(',')
                .map((s) => s.trim())
                .filter(Boolean);
              onPatchConfig({ workspaces: list.length > 0 ? list : ['*'] });
            }}
            placeholder="*"
            className="h-8 w-full rounded-md border border-line bg-canvas px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
          />
        </div>
      )}

      {/* GitHub Trigger Controls (when GitHub or Qualquer is active) */}
      {showGitHub && (
        <>
          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-secondary">
              Tipos no GitHub
            </label>
            <div className="grid grid-cols-1 gap-2 rounded-lg border border-line-subtle bg-canvas p-2.5 sm:grid-cols-3">
              {GITHUB_CHANNEL_KINDS.map((item) => (
                <label
                  key={item.id}
                  className="inline-flex items-center gap-2 text-[12px] text-ink cursor-pointer select-none"
                >
                  <input
                    type="checkbox"
                    checked={currentKinds.includes(item.id)}
                    onChange={() =>
                      toggleArrayValue('channel_kinds', item.id, currentKinds)
                    }
                    className="h-3.5 w-3.5 accent-accent cursor-pointer"
                  />
                  <span>{item.label}</span>
                </label>
              ))}
            </div>
          </div>

          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-secondary">
              Eventos GitHub{' '}
              <span className="font-normal text-ink-muted">(vazio = qualquer evento)</span>
            </label>
            <div className="grid grid-cols-1 gap-2 rounded-lg border border-line-subtle bg-canvas p-2.5 sm:grid-cols-2">
              {GITHUB_TRIGGER_EVENTS.map((ev) => (
                <label
                  key={ev.id}
                  className="inline-flex items-center gap-2 text-[12px] text-ink cursor-pointer select-none"
                >
                  <input
                    type="checkbox"
                    checked={currentGhEvents.includes(ev.id)}
                    onChange={() =>
                      toggleArrayValue('github_events', ev.id, currentGhEvents)
                    }
                    className="h-3.5 w-3.5 accent-accent cursor-pointer"
                  />
                  <span>{ev.label}</span>
                </label>
              ))}
            </div>
          </div>

          <div>
            <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
              Repositórios (ex: owner/repo) — vazio = todos
            </label>
            <input
              type="text"
              value={reposInput}
              onChange={(e) => {
                const raw = e.target.value;
                setReposInput(raw);
                const list = raw
                  .split(',')
                  .map((s) => s.trim())
                  .filter(Boolean);
                onPatchConfig({ repos: list });
              }}
              placeholder="owner/repo-a, owner/repo-b"
              className="h-8 w-full rounded-md border border-line bg-canvas px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
            />
          </div>

          <label className="inline-flex items-center gap-2 text-[12px] text-ink-secondary cursor-pointer select-none">
            <input
              type="checkbox"
              checked={Boolean(cfg.only_authored_by_me)}
              onChange={(e) =>
                onPatchConfig({ only_authored_by_me: e.target.checked })
              }
              className="h-3.5 w-3.5 accent-accent cursor-pointer"
            />
            <span>Apenas meus PRs e branches</span>
          </label>
        </>
      )}

      <div className="flex flex-wrap gap-4">
        <label className="inline-flex items-center gap-2 text-[12px] text-ink-secondary cursor-pointer select-none">
          <input
            type="checkbox"
            checked={Boolean(cfg.require_mention)}
            onChange={(e) => onPatchConfig({ require_mention: e.target.checked })}
            className="h-3.5 w-3.5 accent-accent cursor-pointer"
          />
          <span>Exigir @menção</span>
        </label>

        <label className="inline-flex items-center gap-2 text-[12px] text-ink-secondary cursor-pointer select-none">
          <input
            type="checkbox"
            checked={Boolean(cfg.ignore_self_last_message)}
            onChange={(e) =>
              onPatchConfig({ ignore_self_last_message: e.target.checked })
            }
            className="h-3.5 w-3.5 accent-accent cursor-pointer"
          />
          <span>Ignorar própria mensagem</span>
        </label>
      </div>
    </>
  );
}

function NodeModalForm({
  node,
  agents,
  availableSignals,
  availableDocFiles,
  availableProjects,
  lastTrace,
  onPatchConfig,
}: NodeModalFormProps) {
  const cfg = node.config || {};

  const toggleArrayValue = (key: string, val: string, currentList: string[]) => {
    const next = currentList.includes(val)
      ? currentList.filter((item) => item !== val)
      : [...currentList, val];
    onPatchConfig({ [key]: next });
  };

  return (
    <div className="flex flex-col gap-4">
      {/* 1. TRIGGER */}
      {node.type === 'trigger' && (
        <TriggerModalSection
          cfg={cfg}
          onPatchConfig={onPatchConfig}
          toggleArrayValue={toggleArrayValue}
        />
      )}

      {/* 2. CONTEXT */}
      {node.type === 'context' && (
        <>
          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-secondary">
              Documentos de contexto
            </label>
            <div className="grid grid-cols-1 gap-1.5 rounded-lg border border-line-subtle bg-canvas p-2.5 sm:grid-cols-2">
              {availableDocFiles.map((fn) => {
                const current = Array.isArray(cfg.files) ? cfg.files.map(String) : [];
                return (
                  <label
                    key={fn}
                    className="inline-flex items-center gap-2 text-[12px] text-ink cursor-pointer select-none"
                  >
                    <input
                      type="checkbox"
                      checked={current.includes(fn)}
                      onChange={() => toggleArrayValue('files', fn, current)}
                      className="h-3.5 w-3.5 accent-accent cursor-pointer"
                    />
                    <span className="truncate font-mono text-[11.5px]">{fn}</span>
                  </label>
                );
              })}
            </div>
          </div>

          <div className="grid grid-cols-1 items-center gap-3 sm:grid-cols-2">
            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Limite de mensagens
              </label>
              <input
                type="number"
                min={1}
                max={200}
                value={typeof cfg.max_messages === 'number' ? cfg.max_messages : 25}
                onChange={(e) =>
                  onPatchConfig({ max_messages: parseInt(e.target.value, 10) || 25 })
                }
                className="h-8 w-full rounded-md border border-line bg-canvas px-2.5 font-mono text-[12px] text-ink outline-none focus:border-accent"
              />
            </div>

            <div className="flex flex-col gap-1.5 pt-1 sm:pt-4">
              <label className="inline-flex items-center gap-2 text-[12px] text-ink-secondary cursor-pointer select-none">
                <input
                  type="checkbox"
                  checked={cfg.include_open_actions !== false}
                  onChange={(e) => onPatchConfig({ include_open_actions: e.target.checked })}
                  className="h-3.5 w-3.5 accent-accent cursor-pointer"
                />
                <span>Incluir pendências abertas</span>
              </label>

              <label className="inline-flex items-center gap-2 text-[12px] text-ink-secondary cursor-pointer select-none">
                <input
                  type="checkbox"
                  checked={cfg.include_litchi_projects !== false}
                  onChange={(e) =>
                    onPatchConfig({ include_litchi_projects: e.target.checked })
                  }
                  className="h-3.5 w-3.5 accent-accent cursor-pointer"
                />
                <span>Incluir projetos</span>
              </label>
            </div>
          </div>
        </>
      )}

      {/* 3. CLASSIFIER */}
      {node.type === 'classifier' && (
        <ClassifierModalSection cfg={cfg} agents={agents} onPatchConfig={onPatchConfig} />
      )}

      {/* 4. GATE */}
      {node.type === 'gate' && (
        <GateModalSection
          cfg={cfg}
          availableSignals={availableSignals}
          onPatchConfig={onPatchConfig}
        />
      )}

      {/* 5. AGENT */}
      {node.type === 'agent' && (
        <>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Agente
              </label>
              <select
                value={
                  typeof cfg.agent_id === 'string' ? cfg.agent_id : agents[0]?.id || 'planner'
                }
                onChange={(e) => onPatchConfig({ agent_id: e.target.value })}
                className="h-8 w-full rounded-md border border-line bg-canvas px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
              >
                {(agents.length > 0
                  ? agents
                  : [
                      { id: 'planner', name: 'Planner', harness: 'claude', system_prompt: '' },
                      {
                        id: 'slack-twin',
                        name: 'Slack Twin',
                        harness: 'codex',
                        system_prompt: '',
                      },
                    ]
                ).map((ag) => (
                  <option key={ag.id} value={ag.id}>
                    {ag.id} ({ag.harness})
                  </option>
                ))}
              </select>
            </div>

            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Formato de saída
              </label>
              <select
                value={
                  typeof cfg.output_mode === 'string'
                    ? cfg.output_mode
                    : 'structured_actions'
                }
                onChange={(e) => onPatchConfig({ output_mode: e.target.value })}
                className="h-8 w-full rounded-md border border-line bg-canvas px-2 text-[12px] text-ink outline-none focus:border-accent"
              >
                <option value="structured_actions">Ações estruturadas</option>
                <option value="reply_only">Apenas resposta</option>
              </select>
            </div>
          </div>

          <div>
            <label className="mb-1.5 block text-[11.5px] font-medium text-ink-secondary">
              Contexto adicional
            </label>
            <div className="grid grid-cols-1 gap-1.5 rounded-lg border border-line-subtle bg-canvas p-2.5 sm:grid-cols-2">
              {availableDocFiles.map((fn) => {
                const current = Array.isArray(cfg.extra_context_files)
                  ? cfg.extra_context_files.map(String)
                  : [];
                return (
                  <label
                    key={fn}
                    className="inline-flex items-center gap-2 text-[12px] text-ink cursor-pointer select-none"
                  >
                    <input
                      type="checkbox"
                      checked={current.includes(fn)}
                      onChange={() =>
                        toggleArrayValue('extra_context_files', fn, current)
                      }
                      className="h-3.5 w-3.5 accent-accent cursor-pointer"
                    />
                    <span className="truncate font-mono text-[11.5px]">{fn}</span>
                  </label>
                );
              })}
            </div>
          </div>
        </>
      )}

      {/* 6. WORKSPACE */}
      {node.type === 'litchi_workspace' && (
        <>
          <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Projeto
              </label>
              <select
                value={typeof cfg.project_slug === 'string' ? cfg.project_slug : 'auto'}
                onChange={(e) => onPatchConfig({ project_slug: e.target.value })}
                className="h-8 w-full rounded-md border border-line bg-canvas px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
              >
                {availableProjects.map((p) => (
                  <option key={p} value={p}>
                    {p}
                  </option>
                ))}
              </select>
            </div>

            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Agente planejador
              </label>
              <select
                value={typeof cfg.agent_id === 'string' ? cfg.agent_id : 'planner'}
                onChange={(e) => onPatchConfig({ agent_id: e.target.value })}
                className="h-8 w-full rounded-md border border-line bg-canvas px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
              >
                {(agents.length > 0
                  ? agents
                  : [{ id: 'planner', name: 'Planner', harness: 'claude', system_prompt: '' }]
                ).map((ag) => (
                  <option key={ag.id} value={ag.id}>
                    {ag.id} ({ag.harness})
                  </option>
                ))}
              </select>
            </div>
          </div>

          <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Modo
              </label>
              <select
                value={typeof cfg.run_mode === 'string' ? cfg.run_mode : 'agent_run'}
                onChange={(e) => onPatchConfig({ run_mode: e.target.value })}
                className="h-8 w-full rounded-md border border-line bg-canvas px-2 text-[12px] text-ink outline-none focus:border-accent"
              >
                <option value="agent_run">VM + Agente</option>
                <option value="environment_only">Apenas VM</option>
              </select>
            </div>

            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                CLI
              </label>
              <select
                value={typeof cfg.cli_adapter === 'string' ? cfg.cli_adapter : 'claude'}
                onChange={(e) => onPatchConfig({ cli_adapter: e.target.value })}
                className="h-8 w-full rounded-md border border-line bg-canvas px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
              >
                <option value="claude">claude</option>
                <option value="codex">codex</option>
                <option value="antigravity">antigravity</option>
              </select>
            </div>

            <div>
              <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
                Política
              </label>
              <select
                value={
                  typeof cfg.execution_policy === 'string'
                    ? cfg.execution_policy
                    : 'oversee'
                }
                onChange={(e) => onPatchConfig({ execution_policy: e.target.value })}
                className="h-8 w-full rounded-md border border-line bg-canvas px-2 text-[12px] text-ink outline-none focus:border-accent"
              >
                <option value="oversee">Oversee</option>
                <option value="auto">Automático</option>
                <option value="by_confidence">Por confiança</option>
              </select>
            </div>
          </div>

          <label className="inline-flex items-center gap-2 text-[12px] text-ink-secondary cursor-pointer select-none">
            <input
              type="checkbox"
              checked={cfg.reuse_thread_workspace !== false}
              onChange={(e) => onPatchConfig({ reuse_thread_workspace: e.target.checked })}
              className="h-3.5 w-3.5 accent-accent cursor-pointer"
            />
            <span>Reutilizar workspace existente desta thread</span>
          </label>
        </>
      )}

      {/* 7. OUTBOX */}
      {node.type === 'outbox' && (
        <OutboxModalSection cfg={cfg} onPatchConfig={onPatchConfig} />
      )}

      {/* Last Test Execution Trace for This Node */}
      {lastTrace && (
        <div className="border-t border-line-subtle pt-3">
          <div className="mb-1.5 flex items-center justify-between text-[11.5px]">
            <span className="font-medium text-ink-secondary">Último teste</span>
            <span
              className={`font-mono text-[11px] font-semibold ${
                lastTrace.status === 'activated'
                  ? 'text-status-success'
                  : lastTrace.status === 'error'
                    ? 'text-status-danger'
                    : 'text-ink-muted'
              }`}
            >
              {lastTrace.status === 'activated'
                ? `Ativado · ${lastTrace.duration_ms}ms`
                : lastTrace.status === 'error'
                  ? 'Erro'
                  : 'Inibido'}
            </span>
          </div>
          {(lastTrace.summary || lastTrace.error) && (
            <div className="rounded-lg border border-line-subtle bg-canvas px-2.5 py-2 font-mono text-[11px] text-ink-secondary">
              {lastTrace.error || lastTrace.summary}
            </div>
          )}
        </div>
      )}
    </div>
  );
}

function ClassifierModalSection({
  cfg,
  agents,
  onPatchConfig,
}: {
  cfg: Record<string, unknown>;
  agents: AgentSpec[];
  onPatchConfig: (patch: Record<string, unknown>) => void;
}) {
  const questions = readQuestionsList(cfg);

  const commitQuestions = (next: NormalizedQuestionItem[]) => {
    onPatchConfig({ questions: writeQuestionsMap(next) });
  };

  return (
    <>
      <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
        <div>
          <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
            Provedor
          </label>
          <select
            value={cfg.provider === 'agent_fallback' ? 'agent_fallback' : 'jev'}
            onChange={(e) => onPatchConfig({ provider: e.target.value })}
            className="h-8 w-full rounded-md border border-line bg-canvas px-2 text-[12px] text-ink outline-none focus:border-accent"
          >
            <option value="jev">TypeSafe Jev</option>
            <option value="agent_fallback">Agente local</option>
          </select>
        </div>

        <div>
          <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
            Modelo
          </label>
          <input
            type="text"
            value={typeof cfg.model === 'string' ? cfg.model : 'jev-latest'}
            onChange={(e) => onPatchConfig({ model: e.target.value })}
            className="h-8 w-full rounded-md border border-line bg-canvas px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
          />
        </div>

        <div>
          <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
            Fallback
          </label>
          <select
            value={
              typeof cfg.fallback_agent_id === 'string'
                ? cfg.fallback_agent_id
                : agents[0]?.id || 'planner'
            }
            onChange={(e) => onPatchConfig({ fallback_agent_id: e.target.value })}
            className="h-8 w-full rounded-md border border-line bg-canvas px-2 font-mono text-[12px] text-ink outline-none focus:border-accent"
          >
            {(agents.length > 0
              ? agents
              : [{ id: 'planner', name: 'Planner', harness: 'claude', system_prompt: '' }]
            ).map((ag) => (
              <option key={ag.id} value={ag.id}>
                {ag.id}
              </option>
            ))}
          </select>
        </div>
      </div>

      <div>
        <div className="mb-1.5 flex items-center justify-between">
          <label className="text-[11.5px] font-medium text-ink-secondary">
            Sinais ({questions.length})
          </label>
          <Button
            variant="secondary"
            size="xs"
            onClick={() =>
              commitQuestions([
                ...questions,
                {
                  key: `signal_${questions.length + 1}`,
                  type: 'noul',
                  instructions: 'Nova pergunta',
                },
              ])
            }
          >
            + Sinal
          </Button>
        </div>

        <div className="flex flex-col gap-2">
          {questions.map((q, idx) => {
            const choiceLines =
              q.type === 'choice' && q.criteria && !Array.isArray(q.criteria)
                ? Object.entries(q.criteria)
                    .map(([k, v]) => `${k}: ${v}`)
                    .join('\n')
                : 'none: Nenhuma ação\nengineering: Investigar ou codar';

            const scoreText =
              q.type === 'score' && Array.isArray(q.criteria)
                ? q.criteria.join(', ')
                : 'Zero, Rotina, Importante, Crítico';

            return (
              <div
                key={idx}
                className="flex flex-col gap-1.5 rounded-lg border border-line-subtle bg-canvas p-2.5"
              >
                <div className="flex items-center gap-1.5">
                  <input
                    type="text"
                    value={q.key}
                    onChange={(e) => {
                      const next = [...questions];
                      next[idx] = { ...q, key: e.target.value };
                      commitQuestions(next);
                    }}
                    className="h-7 min-w-0 flex-1 rounded border border-line bg-surface px-2 font-mono text-[11px] text-ink outline-none focus:border-accent"
                  />
                  <select
                    value={q.type}
                    onChange={(e) => {
                      const nextType = e.target.value as 'noul' | 'choice' | 'score';
                      const next = [...questions];
                      next[idx] = { ...q, type: nextType };
                      commitQuestions(next);
                    }}
                    className="h-7 w-[86px] rounded border border-line bg-surface px-1.5 font-mono text-[11px] text-ink outline-none focus:border-accent"
                  >
                    <option value="noul">noul</option>
                    <option value="choice">choice</option>
                    <option value="score">score</option>
                  </select>
                  <button
                    type="button"
                    title="Remover sinal"
                    onClick={() => commitQuestions(questions.filter((_, i) => i !== idx))}
                    className="inline-flex h-6 w-6 items-center justify-center rounded text-ink-muted hover:bg-status-danger-soft hover:text-status-danger cursor-pointer"
                  >
                    <X className="h-3.5 w-3.5" />
                  </button>
                </div>

                <input
                  type="text"
                  value={q.instructions}
                  placeholder="Pergunta..."
                  onChange={(e) => {
                    const next = [...questions];
                    next[idx] = { ...q, instructions: e.target.value };
                    commitQuestions(next);
                  }}
                  className="h-7 w-full rounded border border-line bg-surface px-2 text-[11.5px] text-ink outline-none focus:border-accent"
                />

                {q.type === 'choice' && (
                  <textarea
                    rows={2}
                    value={choiceLines}
                    placeholder="opção: descrição"
                    onChange={(e) => {
                      const map: Record<string, string> = {};
                      for (const line of e.target.value.split('\n')) {
                        const sep = line.indexOf(':');
                        if (sep > 0) {
                          map[line.slice(0, sep).trim()] = line.slice(sep + 1).trim();
                        } else if (line.trim()) {
                          map[line.trim()] = line.trim();
                        }
                      }
                      const next = [...questions];
                      next[idx] = { ...q, criteria: map };
                      commitQuestions(next);
                    }}
                    className="w-full rounded border border-line bg-surface px-2 py-1 font-mono text-[10.8px] text-ink-secondary outline-none focus:border-accent"
                  />
                )}

                {q.type === 'score' && (
                  <input
                    type="text"
                    value={scoreText}
                    placeholder="Baixo, Moderado, Alto, Crítico"
                    onChange={(e) => {
                      const arr = e.target.value
                        .split(',')
                        .map((s) => s.trim())
                        .filter(Boolean);
                      const next = [...questions];
                      next[idx] = { ...q, criteria: arr };
                      commitQuestions(next);
                    }}
                    className="h-7 w-full rounded border border-line bg-surface px-2 font-mono text-[10.8px] text-ink-secondary outline-none focus:border-accent"
                  />
                )}
              </div>
            );
          })}
        </div>
      </div>
    </>
  );
}

function GateModalSection({
  cfg,
  availableSignals,
  onPatchConfig,
}: {
  cfg: Record<string, unknown>;
  availableSignals: string[];
  onPatchConfig: (patch: Record<string, unknown>) => void;
}) {
  const allRules = readGateConditions(cfg.all);
  const anyRules = readGateConditions(cfg.any);

  const renderGroup = (groupKey: 'all' | 'any', title: string, rules: GateCondition[]) => {
    const commitGroup = (next: GateCondition[]) => {
      onPatchConfig({ [groupKey]: next });
    };

    return (
      <div>
        <div className="mb-1.5 flex items-center justify-between">
          <label className="text-[11.5px] font-medium text-ink-secondary">
            {title} ({rules.length})
          </label>
          <Button
            variant="secondary"
            size="xs"
            onClick={() =>
              commitGroup([...rules, { signal: 'is_relevant', op: '>=', value: 0.5 }])
            }
          >
            + Condição
          </Button>
        </div>

        {rules.length === 0 ? (
          <div className="rounded-md border border-dashed border-line-subtle px-2.5 py-1.5 text-[11.5px] text-ink-muted">
            Nenhuma condição.
          </div>
        ) : (
          <div className="flex flex-col gap-2">
            {rules.map((r, idx) => {
              const isStringRule =
                typeof r.value === 'string' ||
                r.signal === 'action_kind' ||
                r.signal === 'engage_mode';
              const maxRange =
                r.signal === 'okr_impact' ||
                r.signal === 'urgency' ||
                r.signal === 'blast_radius'
                  ? 3
                  : 1;
              const step = maxRange === 3 ? 0.1 : 0.01;
              const numVal = typeof r.value === 'number' ? r.value : 0.5;
              const signalList = availableSignals.includes(r.signal)
                ? availableSignals
                : [r.signal, ...availableSignals];

              return (
                <div
                  key={idx}
                  className="flex flex-col gap-2 rounded-lg border border-line-subtle bg-canvas p-2.5"
                >
                  <div className="flex items-center gap-1.5">
                    <select
                      value={r.signal}
                      onChange={(e) => {
                        const sig = e.target.value;
                        const next = [...rules];
                        if (sig === 'action_kind') {
                          next[idx] = { signal: sig, op: '==', value: 'engineering' };
                        } else if (sig === 'engage_mode') {
                          next[idx] = { signal: sig, op: '==', value: 'direct_reply' };
                        } else {
                          next[idx] = {
                            signal: sig,
                            op: typeof r.value === 'string' ? '>=' : r.op,
                            value: typeof r.value === 'number' ? r.value : 0.5,
                          };
                        }
                        commitGroup(next);
                      }}
                      className="h-7 min-w-0 flex-1 rounded border border-line bg-surface px-2 font-mono text-[11px] text-ink outline-none focus:border-accent"
                    >
                      {signalList.map((s) => (
                        <option key={s} value={s}>
                          {s}
                        </option>
                      ))}
                    </select>

                    <select
                      value={r.op}
                      onChange={(e) => {
                        const next = [...rules];
                        next[idx] = { ...r, op: e.target.value };
                        commitGroup(next);
                      }}
                      className="h-7 w-[64px] rounded border border-line bg-surface px-1.5 font-mono text-[11px] text-ink outline-none focus:border-accent"
                    >
                      {['>=', '>', '<=', '<', '==', '!='].map((op) => (
                        <option key={op} value={op}>
                          {op}
                        </option>
                      ))}
                    </select>

                    <button
                      type="button"
                      title="Remover condição"
                      onClick={() => commitGroup(rules.filter((_, i) => i !== idx))}
                      className="inline-flex h-6 w-6 items-center justify-center rounded text-ink-muted hover:bg-status-danger-soft hover:text-status-danger cursor-pointer"
                    >
                      <X className="h-3.5 w-3.5" />
                    </button>
                  </div>

                  {isStringRule ? (
                    <input
                      type="text"
                      value={String(r.value)}
                      placeholder="engineering"
                      onChange={(e) => {
                        const next = [...rules];
                        next[idx] = { ...r, value: e.target.value };
                        commitGroup(next);
                      }}
                      className="h-7 w-full rounded border border-line bg-surface px-2 font-mono text-[11.5px] text-ink outline-none focus:border-accent"
                    />
                  ) : (
                    <div className="flex items-center gap-2.5">
                      <input
                        type="range"
                        min={0}
                        max={maxRange}
                        step={step}
                        value={numVal}
                        onChange={(e) => {
                          const next = [...rules];
                          next[idx] = { ...r, value: parseFloat(e.target.value) };
                          commitGroup(next);
                        }}
                        className="flex-1 accent-accent cursor-pointer"
                      />
                      <Badge size="sm" tone="accent">
                        <span className="font-mono tabular-nums">
                          {maxRange === 3 ? `${numVal.toFixed(1)}/3` : numVal.toFixed(2)}
                        </span>
                      </Badge>
                    </div>
                  )}
                </div>
              );
            })}
          </div>
        )}
      </div>
    );
  };

  return (
    <>
      {renderGroup('all', 'Todas as condições', allRules)}
      {renderGroup('any', 'Qualquer condição', anyRules)}
    </>
  );
}

function OutboxModalSection({
  cfg,
  onPatchConfig,
}: {
  cfg: Record<string, unknown>;
  onPatchConfig: (patch: Record<string, unknown>) => void;
}) {
  const autoRule = isRecord(cfg.auto_rule) ? cfg.auto_rule : {};
  const minConf =
    typeof autoRule.min_confidence === 'number'
      ? autoRule.min_confidence
      : typeof cfg.min_confidence === 'number'
        ? cfg.min_confidence
        : 0.9;
  const maxBlast =
    typeof autoRule.max_blast_radius === 'number'
      ? autoRule.max_blast_radius
      : typeof cfg.max_blast_radius === 'number'
        ? cfg.max_blast_radius
        : 1.0;

  return (
    <>
      <div>
        <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
          Política de execução
        </label>
        <select
          value={typeof cfg.default_policy === 'string' ? cfg.default_policy : 'oversee'}
          onChange={(e) => onPatchConfig({ default_policy: e.target.value })}
          className="h-8 w-full rounded-md border border-line bg-canvas px-2 text-[12px] text-ink outline-none focus:border-accent"
        >
          <option value="oversee">Revisão manual (Oversee)</option>
          <option value="auto">Automático</option>
          <option value="by_confidence">Automático por confiança</option>
        </select>
      </div>

      <div>
        <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
          Confiança mínima
        </label>
        <div className="flex items-center gap-2.5">
          <input
            type="range"
            min={0}
            max={1}
            step={0.01}
            value={minConf}
            onChange={(e) => {
              const nextVal = parseFloat(e.target.value);
              onPatchConfig({
                min_confidence: nextVal,
                auto_rule: { min_confidence: nextVal, max_blast_radius: maxBlast },
              });
            }}
            className="flex-1 accent-accent cursor-pointer"
          />
          <Badge size="sm" tone="accent">
            <span className="font-mono tabular-nums">{minConf.toFixed(2)}</span>
          </Badge>
        </div>
      </div>

      <div>
        <label className="mb-1 block text-[11.5px] font-medium text-ink-secondary">
          Raio de impacto máximo
        </label>
        <div className="flex items-center gap-2.5">
          <input
            type="range"
            min={0}
            max={3}
            step={0.1}
            value={maxBlast}
            onChange={(e) => {
              const nextVal = parseFloat(e.target.value);
              onPatchConfig({
                max_blast_radius: nextVal,
                auto_rule: { min_confidence: minConf, max_blast_radius: nextVal },
              });
            }}
            className="flex-1 accent-accent cursor-pointer"
          />
          <Badge size="sm" tone="neutral">
            <span className="font-mono tabular-nums">{maxBlast.toFixed(1)}/3</span>
          </Badge>
        </div>
      </div>
    </>
  );
}

/* ============================================================================
   n8n 3-Column Run Inspector Panes (`ENTRADA` & `SAÍDA` — Visual + JSON)
   ============================================================================ */

interface InspectorColumnProps {
  mode: InspectorDataTab;
  node: NodeSpec;
  trace?: NodeTrace;
  run: FlowRun;
  flow: FlowSpec;
  nodeMap: Map<string, NodeSpec>;
  proposedActions: ActionItem[];
}

const SCORE_3_SIGNALS = new Set(['okr_impact', 'urgency', 'blast_radius']);

function SignalRowsInspector({ signals }: { signals: Record<string, unknown> }) {
  const entries = Object.entries(signals || {}).filter(
    ([, v]) => typeof v === 'number' || typeof v === 'string' || typeof v === 'boolean',
  );

  if (entries.length === 0) {
    return <div className="text-[11.5px] text-ink-muted">Nenhum sinal disponível.</div>;
  }

  entries.sort(([a], [b]) => {
    const ia = DEFAULT_SIGNALS.indexOf(a);
    const ib = DEFAULT_SIGNALS.indexOf(b);
    if (ia !== -1 && ib !== -1) return ia - ib;
    if (ia !== -1) return -1;
    if (ib !== -1) return 1;
    return a.localeCompare(b);
  });

  return (
    <div className="flex flex-col gap-1.5">
      {entries.map(([key, rawVal]) => {
        if (typeof rawVal === 'number') {
          const maxVal = SCORE_3_SIGNALS.has(key) || rawVal > 1.001 ? 3 : 1;
          const pct = Math.max(2, Math.min(100, Math.round((rawVal / maxVal) * 100)));
          const barColor =
            pct >= 72
              ? 'var(--status-success)'
              : pct >= 42
                ? 'var(--status-attention)'
                : 'var(--text-muted)';
          const formatted = maxVal === 3 ? `${rawVal.toFixed(1)}/3` : rawVal.toFixed(2);

          return (
            <div
              key={key}
              className="rounded-lg border border-line-subtle bg-surface px-2.5 py-1.5"
            >
              <div className="mb-1 flex items-center justify-between gap-2 font-mono text-[10.8px]">
                <span className="truncate text-ink-secondary">{key}</span>
                <span className="shrink-0 font-semibold text-ink tabular-nums">
                  {formatted}
                </span>
              </div>
              <div className="h-[3.5px] overflow-hidden rounded-full bg-elevated">
                <div
                  className="h-full rounded-full"
                  style={{ width: `${pct}%`, backgroundColor: barColor }}
                />
              </div>
            </div>
          );
        }

        return (
          <div
            key={key}
            className="flex items-center justify-between gap-2 rounded-lg border border-line-subtle bg-surface px-2.5 py-1.5 font-mono text-[10.8px]"
          >
            <span className="truncate text-ink-secondary">{key}</span>
            <span className="rounded bg-elevated px-1.5 py-0.5 font-semibold text-ink">
              {String(rawVal)}
            </span>
          </div>
        );
      })}
    </div>
  );
}

function formatSignalActualValue(val: unknown): string {
  if (val === undefined || val === null) return '—';
  if (typeof val === 'number') {
    return Number.isInteger(val) ? String(val) : val.toFixed(2);
  }
  return String(val);
}

interface DraftCardData {
  source_node_id?: string;
  kind?: string;
  policy?: string;
  title?: string;
  rationale?: string;
  confidence?: number;
  blast_radius?: number;
  payload?: Record<string, unknown>;
}

function ActionDraftDetailCard({
  draft,
  showPolicy = false,
  nodeMap,
}: {
  draft: DraftCardData;
  showPolicy?: boolean;
  nodeMap?: Map<string, NodeSpec>;
}) {
  const kind = draft.kind || 'action';
  const payload = isRecord(draft.payload) ? draft.payload : {};
  const srcLabel =
    draft.source_node_id && nodeMap?.get(draft.source_node_id)
      ? nodeMap.get(draft.source_node_id)!.label
      : undefined;

  const replyText =
    (typeof payload.text === 'string' && payload.text) ||
    (typeof payload.body === 'string' && payload.body) ||
    (typeof payload.comment === 'string' && payload.comment) ||
    (typeof payload.draft_text === 'string' && payload.draft_text) ||
    (typeof payload.message === 'string' && payload.message) ||
    '';
  const emoji =
    (typeof payload.emoji === 'string' && payload.emoji) ||
    (typeof payload.reaction === 'string' && payload.reaction) ||
    '';
  const factText =
    (typeof payload.fact === 'string' && payload.fact) ||
    (typeof payload.content === 'string' && payload.content) ||
    '';
  const wsPrompt =
    (typeof payload.prompt === 'string' && payload.prompt) ||
    (typeof payload.prompt_text === 'string' && payload.prompt_text) ||
    '';
  const summaryText =
    (typeof payload.summary === 'string' && payload.summary) ||
    (typeof payload.reason === 'string' && payload.reason) ||
    '';

  return (
    <div className="flex flex-col gap-2 rounded-xl border border-line-subtle bg-surface p-3">
      <div className="flex flex-wrap items-center justify-between gap-1.5">
        <div className="flex flex-wrap items-center gap-1.5">
          <span className="rounded bg-accent-soft px-1.5 py-0.5 font-mono text-[10.5px] font-semibold text-accent">
            {kind}
          </span>
          {showPolicy && draft.policy && (
            <span
              className={`rounded px-1.5 py-0.5 font-mono text-[10px] font-semibold ${
                draft.policy === 'auto'
                  ? 'bg-status-success-soft text-status-success'
                  : 'bg-status-attention-soft text-status-attention'
              }`}
            >
              {draft.policy}
            </span>
          )}
          {srcLabel && (
            <span className="font-mono text-[10px] text-ink-muted">via {srcLabel}</span>
          )}
        </div>

        <div className="flex items-center gap-1.5 font-mono text-[10px] text-ink-muted tabular-nums">
          {typeof draft.confidence === 'number' && (
            <span>conf {draft.confidence.toFixed(2)}</span>
          )}
          {typeof draft.blast_radius === 'number' && (
            <span>· imp {draft.blast_radius.toFixed(1)}/3</span>
          )}
        </div>
      </div>

      {draft.title && (
        <div className="text-[12.5px] font-semibold text-ink">{draft.title}</div>
      )}

      {draft.rationale && (
        <div className="text-[11.5px] leading-relaxed text-ink-secondary">
          {draft.rationale}
        </div>
      )}

      {/* Tailored Payload Details */}
      {kind === 'litchi_workspace' && (
        <div className="flex flex-col gap-1.5 pt-0.5">
          <div className="flex flex-wrap gap-1.5 font-mono text-[10.5px]">
            <span className="rounded border border-line-subtle bg-canvas px-1.5 py-0.5 text-ink">
              projeto: {typeof payload.project_slug === 'string' ? payload.project_slug : 'auto'}
            </span>
            <span className="rounded border border-line-subtle bg-canvas px-1.5 py-0.5 text-ink">
              cli: {typeof payload.cli_adapter === 'string' ? payload.cli_adapter : 'claude'}
            </span>
            <span className="rounded border border-line-subtle bg-canvas px-1.5 py-0.5 text-ink-secondary">
              {typeof payload.run_mode === 'string' ? payload.run_mode : 'agent_run'}
            </span>
          </div>
          {wsPrompt && (
            <div className="max-h-44 overflow-y-auto overscroll-contain rounded-lg border border-line-subtle bg-canvas p-2.5 font-mono text-[10.8px] leading-relaxed text-ink whitespace-pre-wrap">
              {wsPrompt}
            </div>
          )}
        </div>
      )}

      {(kind === 'slack_reply' ||
        kind === 'slack_outreach' ||
        kind === 'github_comment') && (
        <div className="flex flex-col gap-1.5 pt-0.5">
          <div className="flex flex-wrap items-center gap-1.5">
            {typeof payload.channel === 'string' && payload.channel && (
              <span className="rounded border border-line-subtle bg-canvas px-1.5 py-0.5 font-mono text-[10.5px] text-ink-secondary">
                {payload.channel}
              </span>
            )}
            {typeof payload.repo === 'string' && payload.repo && (
              <span className="rounded border border-line-subtle bg-canvas px-1.5 py-0.5 font-mono text-[10.5px] text-ink-secondary">
                {payload.repo}
                {typeof payload.number === 'number' ? `#${payload.number}` : ''}
              </span>
            )}
            {kind !== 'github_comment' && emoji && (
              <span className="rounded border border-line-subtle bg-canvas px-1.5 py-0.5 font-mono text-[10.5px] text-ink">
                :{emoji.replace(/^:|:$/g, '')}:
              </span>
            )}
          </div>
          {replyText && (
            <div className="rounded-lg border border-line-subtle bg-canvas p-2.5 text-[12px] leading-relaxed text-ink whitespace-pre-wrap">
              {replyText}
            </div>
          )}
        </div>
      )}

      {kind === 'slack_reaction' && emoji && (
        <div className="inline-flex w-fit items-center rounded-md border border-line-subtle bg-canvas px-2 py-1 font-mono text-[11.5px] text-ink">
          :{emoji.replace(/^:|:$/g, '')}:
        </div>
      )}

      {kind === 'memory_fact' && (factText || replyText) && (
        <div className="rounded-lg border border-line-subtle bg-canvas p-2.5 text-[11.8px] leading-relaxed text-ink whitespace-pre-wrap">
          <div className="mb-1 font-mono text-[10px] text-ink-muted">learned_memory.md</div>
          {factText || replyText}
        </div>
      )}

      {kind !== 'litchi_workspace' &&
        kind !== 'slack_reply' &&
        kind !== 'slack_outreach' &&
        kind !== 'github_comment' &&
        kind !== 'slack_reaction' &&
        kind !== 'memory_fact' &&
        (summaryText || replyText) && (
          <div className="rounded-lg border border-line-subtle bg-canvas p-2.5 text-[11.8px] text-ink-secondary whitespace-pre-wrap">
            {summaryText || replyText}
          </div>
        )}
    </div>
  );
}

function resolveEffectiveNodeInput(
  node: NodeSpec,
  trace: NodeTrace | undefined,
  run: FlowRun,
  flow: FlowSpec,
  nodeMap: Map<string, NodeSpec>,
  proposedActions: ActionItem[],
): Record<string, unknown> {
  if (trace?.input && Object.keys(trace.input).length > 0) {
    return trace.input;
  }

  // Fallback for runs persisted prior to NodeTrace.Input enrichment
  const incomingEdges = flow.edges.filter((e) => e.to === node.id);
  if (incomingEdges.length > 0) {
    const traceById = new Map<string, NodeTrace>();
    for (const tr of run.node_traces || []) traceById.set(tr.node_id, tr);
    const anyUpstreamActive = incomingEdges.some(
      (e) => traceById.get(e.from)?.status === 'activated',
    );
    if (!anyUpstreamActive) {
      return {
        blocked_by_nodes: incomingEdges.map((e) => nodeMap.get(e.from)?.label || e.from),
      };
    }
  }

  const trigTrace = (run.node_traces || []).find((t) => t.node_type === 'trigger');
  const cfg = node.config || {};

  switch (node.type) {
    case 'trigger':
      return {
        workspace: trigTrace?.output?.workspace,
        channel: trigTrace?.output?.channel,
        channel_kind: trigTrace?.output?.channel_kind,
        thread_id: run.thread_id,
      };
    case 'context':
      return {
        requested_files: cfg.files,
        max_messages: cfg.max_messages ?? 25,
        include_open_actions: cfg.include_open_actions !== false,
        include_litchi_projects: cfg.include_litchi_projects !== false,
        thread_id: run.thread_id,
      };
    case 'classifier':
      return {
        provider: cfg.provider ?? 'jev',
        model: cfg.model ?? 'jev-latest',
        questions: cfg.questions,
      };
    case 'gate':
      return {
        signals:
          trace?.signals && Object.keys(trace.signals).length > 0
            ? trace.signals
            : run.signals ?? {},
      };
    case 'agent':
      return {
        agent_id: cfg.agent_id ?? 'slack-twin',
        extra_context_files: cfg.extra_context_files,
        signals: run.signals ?? {},
      };
    case 'litchi_workspace':
      return {
        project_slug: cfg.project_slug ?? 'auto',
        run_mode: cfg.run_mode ?? 'agent_run',
        cli_adapter: cfg.cli_adapter ?? 'claude',
        reuse_thread_workspace: cfg.reuse_thread_workspace !== false,
        signals: run.signals ?? {},
      };
    case 'outbox':
      return {
        incoming_drafts: proposedActions.map((a) => ({
          source_node_id: a.source_node_id,
          kind: a.kind,
          title: a.title,
          confidence: a.confidence,
          blast_radius: a.blast_radius,
        })),
      };
  }
}

function NodeInputInspectorColumn({
  mode,
  node,
  trace,
  run,
  flow,
  nodeMap,
  proposedActions,
}: InspectorColumnProps) {
  const inp = useMemo(
    () => resolveEffectiveNodeInput(node, trace, run, flow, nodeMap, proposedActions),
    [node, trace, run, flow, nodeMap, proposedActions],
  );

  if (mode === 'json') {
    return (
      <pre className="overflow-x-auto overscroll-contain rounded-xl border border-line-subtle bg-surface p-3 font-mono text-[11px] leading-[1.55] text-ink-secondary whitespace-pre-wrap break-words">
        {JSON.stringify(inp, null, 2)}
      </pre>
    );
  }

  const blockedBy = Array.isArray(inp.blocked_by_nodes)
    ? inp.blocked_by_nodes.map(String).filter(Boolean)
    : [];

  if (blockedBy.length > 0) {
    return (
      <div className="flex flex-col gap-2.5 rounded-xl border border-dashed border-line bg-surface p-3.5">
        <div className="text-[12px] font-medium text-ink">Caminho inibido a montante</div>
        <div className="text-[11.5px] leading-relaxed text-ink-secondary">
          Nenhum dado chegou a este nó porque a conexão anterior não foi ativada:
        </div>
        <div className="flex flex-wrap gap-1.5">
          {blockedBy.map((b, i) => (
            <span
              key={i}
              className="rounded-md border border-line-subtle bg-canvas px-2 py-0.5 font-mono text-[11px] text-ink-secondary"
            >
              {b}
            </span>
          ))}
        </div>
      </div>
    );
  }

  const hasSlackMeta =
    typeof inp.channel === 'string' ||
    typeof inp.workspace === 'string' ||
    typeof inp.text === 'string' ||
    Array.isArray(inp.messages);

  const messagesList = Array.isArray(inp.messages)
    ? inp.messages.filter((m): m is Record<string, unknown> => isRecord(m))
    : [];

  const requestedFiles = Array.isArray(inp.requested_files)
    ? inp.requested_files.map(String)
    : Array.isArray(inp.extra_context_files)
      ? inp.extra_context_files.map(String)
      : [];

  const transcriptText =
    (typeof inp.transcript === 'string' && inp.transcript.trim()) ||
    (typeof inp.state_preview === 'string' && inp.state_preview.trim()) ||
    '';

  const signalsMap = isRecord(inp.signals) ? inp.signals : null;

  const incomingDrafts = Array.isArray(inp.incoming_drafts)
    ? inp.incoming_drafts.filter((d): d is Record<string, unknown> => isRecord(d))
    : null;

  return (
    <div className="flex flex-col gap-3.5">
      {/* Slack Thread / Message Metadata */}
      {hasSlackMeta && (
        <div className="flex flex-col gap-2 rounded-xl border border-line-subtle bg-surface p-3">
          <div className="flex flex-wrap items-center gap-1.5">
            {typeof inp.channel === 'string' && inp.channel && (
              <span className="rounded bg-elevated px-1.5 py-0.5 font-mono text-[11px] font-semibold text-ink">
                {formatChannelTitle(inp.channel, asThreadChannelKind(inp.channel_kind))}
              </span>
            )}
            {typeof inp.workspace === 'string' && inp.workspace && (
              <span className="rounded border border-line-subtle bg-canvas px-1.5 py-0.5 font-mono text-[10.5px] text-ink-secondary">
                {inp.workspace}
              </span>
            )}
            {Boolean(inp.mentions_self) && (
              <span className="rounded bg-accent-soft px-1.5 py-0.5 font-mono text-[10px] font-semibold text-accent">
                @menção
              </span>
            )}
            {typeof inp.author === 'string' && inp.author && (
              <span className="text-[11px] text-ink-muted">por {inp.author}</span>
            )}
          </div>

          {messagesList.length > 0 ? (
            <div className="flex max-h-56 flex-col gap-1.5 overflow-y-auto overscroll-contain pt-1">
              {messagesList.map((m, idx) => (
                <div
                  key={idx}
                  className="rounded-lg border border-line-subtle bg-canvas px-2.5 py-2 text-[11.8px]"
                >
                  <div className="mb-0.5 font-medium text-ink">
                    {typeof m.author === 'string' && m.author ? m.author : 'Autor'}
                  </div>
                  <div className="leading-relaxed text-ink-secondary whitespace-pre-wrap">
                    {typeof m.text === 'string' ? m.text : ''}
                  </div>
                </div>
              ))}
            </div>
          ) : typeof inp.text === 'string' && inp.text.trim() ? (
            <div className="rounded-lg border border-line-subtle bg-canvas px-2.5 py-2 text-[12px] leading-relaxed text-ink whitespace-pre-wrap">
              {inp.text}
            </div>
          ) : null}
        </div>
      )}

      {/* Node Execution Metadata Chips */}
      {(typeof inp.provider === 'string' ||
        typeof inp.agent_id === 'string' ||
        typeof inp.project_slug === 'string' ||
        typeof inp.max_messages === 'number') && (
        <div className="flex flex-wrap gap-1.5">
          {typeof inp.provider === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink">
              {inp.provider}
              {typeof inp.model === 'string' ? ` · ${inp.model}` : ''}
            </span>
          )}
          {typeof inp.agent_id === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink">
              agente: {inp.agent_id}
            </span>
          )}
          {typeof inp.project_slug === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink">
              projeto: {inp.project_slug}
            </span>
          )}
          {typeof inp.cli_adapter === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink-secondary">
              cli: {inp.cli_adapter}
            </span>
          )}
          {typeof inp.max_messages === 'number' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink-secondary">
              janela: {inp.max_messages} msgs
            </span>
          )}
          {inp.context_included === true && (
            <span className="rounded-md bg-status-success-soft px-2 py-0.5 font-mono text-[10.5px] text-status-success">
              contexto incluído
            </span>
          )}
        </div>
      )}

      {/* Requested Context Files */}
      {requestedFiles.length > 0 && (
        <div>
          <div className="mb-1.5 text-[11px] font-medium text-ink-secondary">
            Documentos ({requestedFiles.length})
          </div>
          <div className="flex flex-wrap gap-1.5">
            {requestedFiles.map((fn) => (
              <span
                key={fn}
                className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink"
              >
                {fn}
              </span>
            ))}
          </div>
        </div>
      )}

      {/* Upstream Signals */}
      {signalsMap && Object.keys(signalsMap).length > 0 && (
        <div>
          <div className="mb-1.5 text-[11px] font-medium text-ink-secondary">
            Sinais recebidos
          </div>
          <SignalRowsInspector signals={signalsMap} />
        </div>
      )}

      {/* Incoming Drafts (Outbox) */}
      {incomingDrafts !== null && (
        <div>
          <div className="mb-1.5 text-[11px] font-medium text-ink-secondary">
            Rascunhos recebidos ({incomingDrafts.length})
          </div>
          {incomingDrafts.length === 0 ? (
            <div className="rounded-lg border border-dashed border-line-subtle bg-surface px-3 py-2 text-[11.5px] text-ink-muted">
              Nenhum rascunho recebido dos nós anteriores.
            </div>
          ) : (
            <div className="flex flex-col gap-2">
              {incomingDrafts.map((d, idx) => (
                <ActionDraftDetailCard
                  key={idx}
                  nodeMap={nodeMap}
                  draft={{
                    source_node_id:
                      typeof d.source_node_id === 'string' ? d.source_node_id : undefined,
                    kind: typeof d.kind === 'string' ? d.kind : undefined,
                    title: typeof d.title === 'string' ? d.title : undefined,
                    confidence:
                      typeof d.confidence === 'number' ? d.confidence : undefined,
                    blast_radius:
                      typeof d.blast_radius === 'number' ? d.blast_radius : undefined,
                  }}
                />
              ))}
            </div>
          )}
        </div>
      )}

      {/* Transcript / State Preview */}
      {transcriptText && (
        <div>
          <div className="mb-1.5 text-[11px] font-medium text-ink-secondary">
            Transcrição enviada ao nó
          </div>
          <div className="max-h-60 overflow-y-auto overscroll-contain rounded-xl border border-line-subtle bg-surface p-2.5 font-mono text-[10.8px] leading-relaxed text-ink-secondary whitespace-pre-wrap">
            {transcriptText}
          </div>
        </div>
      )}

      {!hasSlackMeta &&
        requestedFiles.length === 0 &&
        (!signalsMap || Object.keys(signalsMap).length === 0) &&
        incomingDrafts === null &&
        !transcriptText && (
          <pre className="overflow-x-auto overscroll-contain rounded-xl border border-line-subtle bg-surface p-3 font-mono text-[11px] leading-[1.55] text-ink-secondary whitespace-pre-wrap break-words">
            {JSON.stringify(inp, null, 2)}
          </pre>
        )}
    </div>
  );
}

interface GateEvalRow {
  group: 'all' | 'any';
  signal: string;
  actual: unknown;
  op: string;
  expected: unknown;
  passed: boolean;
}

function NodeOutputInspectorColumn({
  mode,
  node,
  trace,
  run,
  nodeMap,
  proposedActions,
}: InspectorColumnProps) {
  const out = isRecord(trace?.output) ? trace!.output : {};

  if (mode === 'json') {
    const jsonPayload = {
      status: trace?.status ?? 'inhibited',
      duration_ms: trace?.duration_ms ?? 0,
      summary: trace?.summary,
      signals: trace?.signals,
      output: trace?.output,
      error: trace?.error,
    };
    return (
      <pre className="overflow-x-auto overscroll-contain rounded-xl border border-line-subtle bg-surface p-3 font-mono text-[11px] leading-[1.55] text-ink-secondary whitespace-pre-wrap break-words">
        {JSON.stringify(jsonPayload, null, 2)}
      </pre>
    );
  }

  if (trace?.error) {
    return (
      <div className="rounded-xl border border-status-danger/35 bg-status-danger-soft p-3.5 text-[12px] text-status-danger">
        <div className="mb-1 font-semibold">Erro na execução do nó</div>
        <div className="font-mono text-[11px] whitespace-pre-wrap">{trace.error}</div>
      </div>
    );
  }

  const upstreamBlocked =
    !trace ||
    (trace.status === 'inhibited' &&
      node.type !== 'trigger' &&
      !(
        node.type === 'gate' &&
        !(
          Array.isArray(trace.input?.blocked_by_nodes) &&
          trace.input.blocked_by_nodes.length > 0
        ) &&
        trace.summary !== 'Inhibited by upstream gate'
      ));

  if (upstreamBlocked) {
    return (
      <div className="flex flex-col gap-2 rounded-xl border border-dashed border-line bg-surface p-3.5">
        <div className="inline-flex w-fit items-center gap-1.5 rounded-full bg-elevated px-2.5 py-0.5 font-mono text-[11px] font-semibold text-ink-muted">
          Inibido
        </div>
        <div className="text-[12px] leading-relaxed text-ink-secondary">
          Este nó não executou porque um Gate anterior inibiu o caminho (0 tokens consumidos).
        </div>
      </div>
    );
  }

  /* 1. TRIGGER OUTPUT */
  if (node.type === 'trigger') {
    const matched = out.matched !== false && trace.status === 'activated';
    return (
      <div className="flex flex-col gap-3">
        <div className="flex items-center justify-between rounded-xl border border-line-subtle bg-surface p-3">
          <span className="text-[12px] font-medium text-ink">Filtro de entrada</span>
          <span
            className={`rounded-full px-2.5 py-0.5 font-mono text-[11px] font-semibold ${
              matched
                ? 'bg-status-success-soft text-status-success'
                : 'bg-elevated text-ink-muted'
            }`}
          >
            {matched ? 'Passou ✓' : 'Não bateu ✗'}
          </span>
        </div>

        <div className="flex flex-wrap gap-1.5">
          {typeof out.channel === 'string' && out.channel && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink">
              {formatChannelTitle(out.channel, asThreadChannelKind(out.channel_kind))}
            </span>
          )}
          {typeof out.workspace === 'string' && out.workspace && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink-secondary">
              {out.workspace}
            </span>
          )}
        </div>

        {(typeof out.summary === 'string' || trace.summary) && (
          <div className="rounded-xl border border-line-subtle bg-surface p-3 font-mono text-[11px] text-ink-secondary">
            {(typeof out.summary === 'string' && out.summary) || trace.summary}
          </div>
        )}
      </div>
    );
  }

  /* 2. CONTEXT OUTPUT */
  if (node.type === 'context') {
    const files = Array.isArray(out.files) ? out.files.map(String) : [];
    const docs = Array.isArray(out.docs)
      ? out.docs.filter((d): d is Record<string, unknown> => isRecord(d))
      : [];
    const contextMd =
      typeof out.context_markdown === 'string' ? out.context_markdown.trim() : '';

    return (
      <div className="flex flex-col gap-3.5">
        <div className="flex flex-wrap gap-1.5">
          <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink">
            {files.length} {files.length === 1 ? 'doc' : 'docs'}
          </span>
          {typeof out.open_actions === 'number' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink-secondary">
              {out.open_actions} pendências abertas
            </span>
          )}
          {typeof out.project_count === 'number' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[11px] text-ink-secondary">
              {out.project_count} projetos
            </span>
          )}
        </div>

        {files.length > 0 && (
          <div className="flex flex-wrap gap-1.5">
            {files.map((fn) => {
              const docMeta = docs.find((d) => d.filename === fn);
              const chars =
                typeof docMeta?.chars === 'number' ? ` (${docMeta.chars}c)` : '';
              return (
                <span
                  key={fn}
                  className="rounded-md bg-status-success-soft px-2 py-0.5 font-mono text-[10.8px] text-status-success"
                >
                  {fn}
                  {chars}
                </span>
              );
            })}
          </div>
        )}

        {contextMd ? (
          <div>
            <div className="mb-1.5 text-[11px] font-medium text-ink-secondary">
              Markdown injetado no circuito
            </div>
            <div className="max-h-72 overflow-y-auto overscroll-contain rounded-xl border border-line-subtle bg-surface p-2.5 font-mono text-[10.8px] leading-relaxed text-ink-secondary whitespace-pre-wrap">
              {contextMd}
            </div>
          </div>
        ) : trace.summary ? (
          <div className="rounded-xl border border-line-subtle bg-surface p-3 font-mono text-[11px] text-ink-secondary">
            {trace.summary}
          </div>
        ) : null}
      </div>
    );
  }

  /* 3. CLASSIFIER (JEV) OUTPUT */
  if (node.type === 'classifier') {
    const sigs = isRecord(out.signals)
      ? out.signals
      : isRecord(trace.signals)
        ? trace.signals
        : run.signals ?? {};
    const inTok = typeof out.input_tokens === 'number' ? out.input_tokens : 0;
    const outTok = typeof out.output_tokens === 'number' ? out.output_tokens : 0;

    return (
      <div className="flex flex-col gap-3.5">
        <div className="flex flex-wrap items-center gap-1.5">
          {typeof out.provider === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] font-semibold text-ink">
              {out.provider}
            </span>
          )}
          {typeof out.model === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink-secondary">
              {out.model}
            </span>
          )}
          {typeof out.confidence === 'number' && (
            <span className="rounded-md bg-status-success-soft px-2 py-0.5 font-mono text-[10.8px] font-semibold text-status-success tabular-nums">
              conf {out.confidence.toFixed(2)}
            </span>
          )}
          {(inTok > 0 || outTok > 0) && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.5px] text-ink-muted tabular-nums">
              {inTok}→{outTok} tok
            </span>
          )}
        </div>

        <div>
          <div className="mb-1.5 text-[11px] font-medium text-ink-secondary">
            Sinais classificados ({Object.keys(sigs).length})
          </div>
          <SignalRowsInspector signals={sigs} />
        </div>
      </div>
    );
  }

  /* 4. GATE OUTPUT */
  if (node.type === 'gate') {
    const passed = out.passed === true || trace.status === 'activated';
    const sigPool = isRecord(trace.input?.signals)
      ? trace.input!.signals
      : isRecord(trace.signals) && Object.keys(trace.signals).length > 0
        ? trace.signals
        : run.signals ?? {};

    let evalRows: GateEvalRow[] = [];
    if (Array.isArray(out.evaluations) && out.evaluations.length > 0) {
      evalRows = out.evaluations
        .filter((item): item is Record<string, unknown> => isRecord(item))
        .map((item) => ({
          group: item.group === 'any' ? 'any' : 'all',
          signal: typeof item.signal === 'string' ? item.signal : 'signal',
          actual: item.actual,
          op: typeof item.op === 'string' ? item.op : '>=',
          expected: item.expected,
          passed: Boolean(item.passed),
        }));
    } else {
      const allConds = [
        ...readGateConditions(node.config.all),
        ...readGateConditions(node.config.rules),
      ];
      const anyConds = readGateConditions(node.config.any);
      evalRows = [
        ...allConds.map((c) => ({
          group: 'all' as const,
          signal: c.signal,
          actual: sigPool[c.signal],
          op: c.op,
          expected: c.value,
          passed: evaluateSingleConditionClient(sigPool[c.signal], c.op, c.value),
        })),
        ...anyConds.map((c) => ({
          group: 'any' as const,
          signal: c.signal,
          actual: sigPool[c.signal],
          op: c.op,
          expected: c.value,
          passed: evaluateSingleConditionClient(sigPool[c.signal], c.op, c.value),
        })),
      ];
    }

    return (
      <div className="flex flex-col gap-3">
        <div
          className={`flex items-center justify-between rounded-xl border p-3 ${
            passed
              ? 'border-status-success/35 bg-status-success-soft/60'
              : 'border-line bg-surface'
          }`}
        >
          <span className="text-[12px] font-medium text-ink">Decisão do Gate</span>
          <span
            className={`rounded-full px-2.5 py-0.5 font-mono text-[11px] font-semibold ${
              passed
                ? 'bg-status-success-soft text-status-success'
                : 'bg-elevated text-ink-muted'
            }`}
          >
            {passed ? 'Passou ✓' : 'Inibido ✗'}
          </span>
        </div>

        {evalRows.length > 0 && (
          <div className="flex flex-col gap-1.5">
            {evalRows.map((evRow, idx) => (
              <div
                key={idx}
                className="flex items-center justify-between gap-2 rounded-lg border border-line-subtle bg-surface px-2.5 py-2 font-mono text-[11px]"
              >
                <div className="min-w-0 flex-1">
                  <div className="flex items-center gap-1.5">
                    <span className="rounded bg-elevated px-1 py-0.2 text-[9.5px] uppercase text-ink-muted">
                      {evRow.group}
                    </span>
                    <span className="truncate font-semibold text-ink">{evRow.signal}</span>
                  </div>
                  <div className="mt-0.5 text-[10.5px] text-ink-secondary tabular-nums">
                    recebido{' '}
                    <strong className="text-ink">
                      {formatSignalActualValue(evRow.actual)}
                    </strong>{' '}
                    · regra {evRow.op} {String(evRow.expected)}
                  </div>
                </div>

                <span
                  className={`inline-flex h-5 w-5 shrink-0 items-center justify-center rounded-full text-[11px] font-bold ${
                    evRow.passed
                      ? 'bg-status-success-soft text-status-success'
                      : 'bg-elevated text-ink-muted'
                  }`}
                >
                  {evRow.passed ? '✓' : '✗'}
                </span>
              </div>
            ))}
          </div>
        )}
      </div>
    );
  }

  /* 5. AGENT & 6. LITCHI WORKSPACE OUTPUT */
  if (node.type === 'agent' || node.type === 'litchi_workspace') {
    let drafts: DraftCardData[] = [];
    if (Array.isArray(out.drafts)) {
      drafts = out.drafts
        .filter((d): d is Record<string, unknown> => isRecord(d))
        .map((d) => ({
          kind: typeof d.kind === 'string' ? d.kind : undefined,
          title: typeof d.title === 'string' ? d.title : undefined,
          rationale: typeof d.rationale === 'string' ? d.rationale : undefined,
          confidence: typeof d.confidence === 'number' ? d.confidence : undefined,
          blast_radius: typeof d.blast_radius === 'number' ? d.blast_radius : undefined,
          payload: isRecord(d.payload) ? d.payload : undefined,
        }));
    } else if (isRecord(out.draft)) {
      const d = out.draft;
      drafts = [
        {
          kind: typeof d.kind === 'string' ? d.kind : 'litchi_workspace',
          title: typeof d.title === 'string' ? d.title : undefined,
          rationale: typeof d.rationale === 'string' ? d.rationale : undefined,
          confidence: typeof d.confidence === 'number' ? d.confidence : undefined,
          blast_radius: typeof d.blast_radius === 'number' ? d.blast_radius : undefined,
          payload: isRecord(d.payload) ? d.payload : undefined,
        },
      ];
    } else {
      drafts = proposedActions
        .filter(
          (a) =>
            a.source_node_id === node.id ||
            (node.type === 'litchi_workspace' && a.kind === 'litchi_workspace'),
        )
        .map((a) => ({
          kind: a.kind,
          policy: a.policy,
          title: a.title,
          rationale: a.rationale,
          confidence: a.confidence,
          blast_radius: a.blast_radius,
          payload: a.payload,
        }));
    }

    return (
      <div className="flex flex-col gap-3">
        <div className="flex flex-wrap gap-1.5">
          {typeof out.provider === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink">
              {out.provider}
            </span>
          )}
          {typeof out.agent_id === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink-secondary">
              {out.agent_id}
            </span>
          )}
        </div>

        {drafts.length === 0 ? (
          <div className="rounded-xl border border-dashed border-line-subtle bg-surface p-3 text-[11.5px] text-ink-muted">
            Nenhum rascunho sintetizado por este nó.
          </div>
        ) : (
          <div className="flex flex-col gap-2.5">
            {drafts.map((d, idx) => (
              <ActionDraftDetailCard key={idx} draft={d} nodeMap={nodeMap} />
            ))}
          </div>
        )}
      </div>
    );
  }

  /* 7. OUTBOX OUTPUT */
  if (node.type === 'outbox') {
    const dispatched: DraftCardData[] = Array.isArray(out.dispatched_actions)
      ? out.dispatched_actions
          .filter((d): d is Record<string, unknown> => isRecord(d))
          .map((d) => ({
            source_node_id:
              typeof d.source_node_id === 'string' ? d.source_node_id : undefined,
            kind: typeof d.kind === 'string' ? d.kind : undefined,
            policy: typeof d.policy === 'string' ? d.policy : undefined,
            title: typeof d.title === 'string' ? d.title : undefined,
            rationale: typeof d.rationale === 'string' ? d.rationale : undefined,
            confidence: typeof d.confidence === 'number' ? d.confidence : undefined,
            blast_radius: typeof d.blast_radius === 'number' ? d.blast_radius : undefined,
            payload: isRecord(d.payload) ? d.payload : undefined,
          }))
      : proposedActions.map((a) => ({
          source_node_id: a.source_node_id,
          kind: a.kind,
          policy: a.policy,
          title: a.title,
          rationale: a.rationale,
          confidence: a.confidence,
          blast_radius: a.blast_radius,
          payload: a.payload,
        }));

    return (
      <div className="flex flex-col gap-3">
        <div className="flex flex-wrap gap-1.5">
          {typeof out.default_policy === 'string' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink">
              política: {out.default_policy}
            </span>
          )}
          {typeof out.min_confidence === 'number' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink-secondary tabular-nums">
              conf ≥ {out.min_confidence.toFixed(2)}
            </span>
          )}
          {typeof out.max_blast_radius === 'number' && (
            <span className="rounded-md border border-line-subtle bg-surface px-2 py-0.5 font-mono text-[10.8px] text-ink-secondary tabular-nums">
              imp ≤ {out.max_blast_radius.toFixed(1)}/3
            </span>
          )}
        </div>

        <div>
          <div className="mb-1.5 text-[11px] font-medium text-ink-secondary">
            Ações roteadas ({dispatched.length})
          </div>
          {dispatched.length === 0 ? (
            <div className="rounded-xl border border-dashed border-line-subtle bg-surface p-3 text-[11.5px] text-ink-muted">
              Nenhuma ação despachada nesta execução.
            </div>
          ) : (
            <div className="flex flex-col gap-2.5">
              {dispatched.map((d, idx) => (
                <ActionDraftDetailCard
                  key={idx}
                  draft={d}
                  showPolicy
                  nodeMap={nodeMap}
                />
              ))}
            </div>
          )}
        </div>
      </div>
    );
  }

  return (
    <pre className="overflow-x-auto overscroll-contain rounded-xl border border-line-subtle bg-surface p-3 font-mono text-[11px] leading-[1.55] text-ink-secondary whitespace-pre-wrap break-words">
      {JSON.stringify(out, null, 2)}
    </pre>
  );
}
