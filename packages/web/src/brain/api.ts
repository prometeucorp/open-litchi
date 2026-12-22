import { request, wsOrigin } from '../shared/api/client';
import type {
  ActionItem,
  AgentSpec,
  ApproveActionRequest,
  ApproveActionResponse,
  BrainChatMessage,
  BrainChatSession,
  BrainChatStreamEvent,
  BrainChatStreamEventType,
  BrainChatToolCall,
  BrainConfig,
  BrainDraftDiff,
  BrainNodeType,
  BrainWorkspaceLiveStatus,
  BrainWorkspaceMutation,
  CalibrationCase,
  ChannelsCatalogResponse,
  ContextDoc,
  DeleteThreadResponse,
  DeleteThreadWorkspaceResponse,
  FlowRun,
  FlowSpec,
  GetRunResponse,
  GitHubStatusResponse,
  GitHubUserInfo,
  IncomingThread,
  ListActionsResponse,
  NodeSpec,
  PostGitHubCommentRequest,
  ProcessThreadResponse,
  RejectActionRequest,
  RejectActionResponse,
  SendWorkspaceFollowupRequest,
  SendWorkspaceFollowupResponse,
  SimulateFlowRequest,
  SimulateFlowResponse,
  SlackChannel,
  SlackStatusResponse,
  ThreadDetailResponse,
  ThreadListResponse,
  ThreadWorkspace,
  UpdateBrainConfigPatch,
  UpdateGitHubAccountPatch,
  UpdateWorkspacePatch,
  WhoAmIResult,
} from './types';

const VALID_NODE_TYPES = new Set<BrainNodeType>([
  'trigger',
  'context',
  'classifier',
  'gate',
  'agent',
  'litchi_workspace',
  'outbox',
]);

function isRecord(val: unknown): val is Record<string, unknown> {
  return typeof val === 'object' && val !== null && !Array.isArray(val);
}

function normalizeNodeType(raw: unknown): BrainNodeType {
  const s = typeof raw === 'string' ? raw.trim() : '';
  if (s === 'agent_cli') return 'agent';
  if (VALID_NODE_TYPES.has(s as BrainNodeType)) return s as BrainNodeType;
  return 'gate';
}

export function normalizeNodeSpec(raw: Partial<NodeSpec> & Record<string, unknown>, idx = 0): NodeSpec {
  const posRaw: Record<string, unknown> = isRecord(raw.position) ? raw.position : {};
  const x =
    typeof posRaw.x === 'number'
      ? posRaw.x
      : typeof raw.x === 'number'
        ? raw.x
        : 80 + idx * 240;
  const y =
    typeof posRaw.y === 'number'
      ? posRaw.y
      : typeof raw.y === 'number'
        ? raw.y
        : 140;

  return {
    id: typeof raw.id === 'string' && raw.id ? raw.id : `n_${idx + 1}`,
    type: normalizeNodeType(raw.type),
    label: typeof raw.label === 'string' && raw.label ? raw.label : 'Neuron',
    position: { x, y },
    config: isRecord(raw.config) ? { ...raw.config } : {},
  };
}

export function normalizeFlowSpec(raw: Partial<FlowSpec> & Record<string, unknown>): FlowSpec {
  const nodesRaw = Array.isArray(raw.nodes) ? raw.nodes : [];
  const edgesRaw: unknown[] = Array.isArray(raw.edges) ? raw.edges : [];
  return {
    id: typeof raw.id === 'string' ? raw.id : 'custom-flow',
    name: typeof raw.name === 'string' && raw.name ? raw.name : String(raw.id || 'Flow'),
    description: typeof raw.description === 'string' ? raw.description : undefined,
    enabled: typeof raw.enabled === 'boolean' ? raw.enabled : true,
    priority: typeof raw.priority === 'number' ? raw.priority : 50,
    nodes: nodesRaw.map((n, i) =>
      normalizeNodeSpec(isRecord(n) ? (n as Partial<NodeSpec> & Record<string, unknown>) : {}, i),
    ),
    edges: edgesRaw
      .filter((e): e is Record<string, unknown> => isRecord(e))
      .map((e, i) => ({
        id: typeof e.id === 'string' && e.id ? e.id : `e_${i + 1}`,
        from: typeof e.from === 'string' ? e.from : '',
        to: typeof e.to === 'string' ? e.to : '',
        label: typeof e.label === 'string' ? e.label : undefined,
      }))
      .filter((e) => Boolean(e.from) && Boolean(e.to)),
    raw_yaml: typeof raw.raw_yaml === 'string' ? raw.raw_yaml : undefined,
    updated_at:
      typeof raw.updated_at === 'string' && raw.updated_at ? raw.updated_at : undefined,
  };
}

function normalizeBrainConfig(raw: unknown): BrainConfig {
  const obj = isRecord(raw) && isRecord(raw.config) ? raw.config : isRecord(raw) ? raw : {};
  return {
    live_enabled: Boolean(obj.live_enabled),
    brain_dir: typeof obj.brain_dir === 'string' ? obj.brain_dir : '',
    jev_base_url:
      typeof obj.jev_base_url === 'string' && obj.jev_base_url
        ? obj.jev_base_url
        : 'https://api.typesafe.ai',
    typesafe_key_configured: Boolean(obj.typesafe_key_configured),
    pending_oversee_total:
      typeof obj.pending_oversee_total === 'number' ? obj.pending_oversee_total : 0,
    harnesses: Array.isArray(obj.harnesses) ? (obj.harnesses as BrainConfig['harnesses']) : [],
  };
}

export function normalizeFlowRun(raw: unknown): FlowRun {
  const obj = isRecord(raw) ? raw : {};
  return {
    id: typeof obj.id === 'string' ? obj.id : '',
    thread_id: typeof obj.thread_id === 'string' ? obj.thread_id : '',
    message_ts: typeof obj.message_ts === 'string' ? obj.message_ts : undefined,
    flow_id: typeof obj.flow_id === 'string' ? obj.flow_id : '',
    flow_name: typeof obj.flow_name === 'string' ? obj.flow_name : '',
    mode: typeof obj.mode === 'string' ? obj.mode : 'dry_run',
    trigger_source: typeof obj.trigger_source === 'string' ? obj.trigger_source : undefined,
    status: typeof obj.status === 'string' ? obj.status : 'completed',
    signals: isRecord(obj.signals) ? obj.signals : {},
    node_traces: Array.isArray(obj.node_traces) ? (obj.node_traces as FlowRun['node_traces']) : [],
    duration_ms: typeof obj.duration_ms === 'number' ? obj.duration_ms : 0,
    error: typeof obj.error === 'string' ? obj.error : undefined,
    created_at: typeof obj.created_at === 'string' ? obj.created_at : '',
  };
}

export function normalizeActionItem(raw: unknown): ActionItem {
  const obj = isRecord(raw) ? raw : {};
  return {
    id: typeof obj.id === 'string' ? obj.id : '',
    thread_id: typeof obj.thread_id === 'string' ? obj.thread_id : '',
    flow_run_id: typeof obj.flow_run_id === 'string' ? obj.flow_run_id : undefined,
    source_node_id: typeof obj.source_node_id === 'string' ? obj.source_node_id : undefined,
    kind: typeof obj.kind === 'string' ? obj.kind : 'organize',
    policy: typeof obj.policy === 'string' ? obj.policy : 'oversee',
    status: typeof obj.status === 'string' ? obj.status : 'pending_oversee',
    title: typeof obj.title === 'string' ? obj.title : '',
    rationale: typeof obj.rationale === 'string' ? obj.rationale : undefined,
    confidence: typeof obj.confidence === 'number' ? obj.confidence : undefined,
    blast_radius: typeof obj.blast_radius === 'number' ? obj.blast_radius : undefined,
    payload: isRecord(obj.payload) ? obj.payload : {},
    final_payload: isRecord(obj.final_payload) ? obj.final_payload : undefined,
    result: isRecord(obj.result) ? obj.result : undefined,
    due_at: typeof obj.due_at === 'string' ? obj.due_at : null,
    created_at: typeof obj.created_at === 'string' ? obj.created_at : '',
    updated_at: typeof obj.updated_at === 'string' ? obj.updated_at : '',
  };
}

function parseMaybeJson(val: unknown): unknown {
  if (typeof val === 'string' && val.trim()) {
    const s = val.trim();
    if ((s.startsWith('{') && s.endsWith('}')) || (s.startsWith('[') && s.endsWith(']'))) {
      try {
        return JSON.parse(s);
      } catch {
        return val;
      }
    }
  }
  return val;
}

export function normalizeDraftDiff(raw: unknown): BrainDraftDiff | undefined {
  const parsed = parseMaybeJson(raw);
  if (!isRecord(parsed)) return undefined;
  return {
    added_node_ids: Array.isArray(parsed.added_node_ids) ? parsed.added_node_ids.map(String) : [],
    updated_node_ids: Array.isArray(parsed.updated_node_ids)
      ? parsed.updated_node_ids.map(String)
      : [],
    removed_node_ids: Array.isArray(parsed.removed_node_ids)
      ? parsed.removed_node_ids.map(String)
      : [],
    added_edge_ids: Array.isArray(parsed.added_edge_ids) ? parsed.added_edge_ids.map(String) : [],
    removed_edge_ids: Array.isArray(parsed.removed_edge_ids)
      ? parsed.removed_edge_ids.map(String)
      : [],
    summary: typeof parsed.summary === 'string' ? parsed.summary : undefined,
  };
}

export function normalizeWorkspaceMutation(raw: unknown): BrainWorkspaceMutation | undefined {
  const parsed = parseMaybeJson(raw);
  if (!isRecord(parsed)) return undefined;
  const kind: 'agent' | 'context' = parsed.kind === 'context' ? 'context' : 'agent';
  const targetId =
    typeof parsed.target_id === 'string' && parsed.target_id
      ? parsed.target_id
      : isRecord(parsed.agent) && typeof parsed.agent.id === 'string'
        ? parsed.agent.id
        : isRecord(parsed.context_doc) && typeof parsed.context_doc.filename === 'string'
          ? parsed.context_doc.filename
          : '';
  return {
    kind,
    target_id: targetId,
    action: typeof parsed.action === 'string' ? parsed.action : undefined,
    summary: typeof parsed.summary === 'string' ? parsed.summary : undefined,
    previous_content:
      typeof parsed.previous_content === 'string' ? parsed.previous_content : undefined,
    result_content:
      typeof parsed.result_content === 'string' ? parsed.result_content : undefined,
    reverted: typeof parsed.reverted === 'boolean' ? parsed.reverted : undefined,
    agent: isRecord(parsed.agent) ? (parsed.agent as unknown as AgentSpec) : undefined,
    context_doc: isRecord(parsed.context_doc)
      ? (parsed.context_doc as unknown as ContextDoc)
      : undefined,
  };
}

export function normalizeChatToolCall(raw: unknown, idx = 0): BrainChatToolCall {
  const obj = isRecord(raw) ? raw : {};
  const id =
    typeof obj.id === 'string' && obj.id
      ? obj.id
      : typeof obj.call_id === 'string' && obj.call_id
        ? obj.call_id
        : `call_${idx + 1}`;
  const name =
    typeof obj.name === 'string' && obj.name
      ? obj.name
      : typeof obj.tool_name === 'string' && obj.tool_name
        ? obj.tool_name
        : 'tool';
  const input =
    obj.input !== undefined ? obj.input : obj.args !== undefined ? obj.args : obj.arguments;
  const output =
    obj.output !== undefined
      ? obj.output
      : obj.result !== undefined
        ? obj.result
        : obj.content;
  const isErr =
    Boolean(obj.is_error) || obj.status === 'error' || obj.status === 'failed';
  const status: BrainChatToolCall['status'] = isErr
    ? 'error'
    : obj.status === 'completed' || obj.status === 'done' || output !== undefined
      ? 'completed'
      : typeof obj.status === 'string' && obj.status
        ? obj.status
        : 'running';

  return {
    id,
    call_id: typeof obj.call_id === 'string' && obj.call_id ? obj.call_id : id,
    name,
    tool_name: typeof obj.tool_name === 'string' && obj.tool_name ? obj.tool_name : name,
    status,
    input,
    output,
    content: obj.content,
    is_error: isErr,
    error: typeof obj.error === 'string' ? obj.error : undefined,
  };
}

export function normalizeChatSession(raw: unknown): BrainChatSession {
  const obj = isRecord(raw) ? raw : {};
  const draftRaw = parseMaybeJson(obj.draft_flow ?? obj.draft_flow_json);
  return {
    id: typeof obj.id === 'string' ? obj.id : '',
    flow_id: typeof obj.flow_id === 'string' && obj.flow_id ? obj.flow_id : undefined,
    flow_run_id:
      typeof obj.flow_run_id === 'string' && obj.flow_run_id ? obj.flow_run_id : undefined,
    title: typeof obj.title === 'string' && obj.title ? obj.title : 'Nova conversa',
    harness: typeof obj.harness === 'string' && obj.harness ? obj.harness : 'claude',
    model: typeof obj.model === 'string' && obj.model ? obj.model : undefined,
    status: typeof obj.status === 'string' && obj.status ? obj.status : 'idle',
    external_session_id:
      typeof obj.external_session_id === 'string' && obj.external_session_id
        ? obj.external_session_id
        : undefined,
    draft_flow: isRecord(draftRaw)
      ? normalizeFlowSpec(draftRaw as Partial<FlowSpec> & Record<string, unknown>)
      : undefined,
    draft_rev: typeof obj.draft_rev === 'number' ? obj.draft_rev : undefined,
    last_error: typeof obj.last_error === 'string' ? obj.last_error : undefined,
    created_at: typeof obj.created_at === 'string' ? obj.created_at : '',
    updated_at: typeof obj.updated_at === 'string' ? obj.updated_at : '',
  };
}

export function normalizeChatMessage(raw: unknown): BrainChatMessage {
  const obj = isRecord(raw) ? raw : {};
  const tcRaw = parseMaybeJson(obj.tool_calls ?? obj.tool_calls_json);
  const diffRaw = obj.draft_diff ?? obj.draft_diff_json;
  const mutsRaw = parseMaybeJson(obj.workspace_mutations ?? obj.workspace_mutations_json);

  const toolCalls = Array.isArray(tcRaw)
    ? tcRaw.map((item, idx) => normalizeChatToolCall(item, idx))
    : undefined;
  const workspaceMutations = Array.isArray(mutsRaw)
    ? mutsRaw
        .map(normalizeWorkspaceMutation)
        .filter((m): m is BrainWorkspaceMutation => Boolean(m))
    : undefined;

  return {
    id: typeof obj.id === 'string' ? obj.id : '',
    session_id: typeof obj.session_id === 'string' ? obj.session_id : '',
    role: typeof obj.role === 'string' && obj.role ? obj.role : 'assistant',
    content: typeof obj.content === 'string' ? obj.content : '',
    thought: typeof obj.thought === 'string' && obj.thought ? obj.thought : undefined,
    tool_calls: toolCalls && toolCalls.length > 0 ? toolCalls : undefined,
    draft_diff: normalizeDraftDiff(diffRaw),
    workspace_mutations:
      workspaceMutations && workspaceMutations.length > 0 ? workspaceMutations : undefined,
    status: typeof obj.status === 'string' ? obj.status : undefined,
    error: typeof obj.error === 'string' ? obj.error : undefined,
    created_at: typeof obj.created_at === 'string' ? obj.created_at : '',
  };
}

export function normalizeChatStreamEvent(raw: unknown): BrainChatStreamEvent | null {
  if (!isRecord(raw)) return null;
  const rawType = typeof raw.type === 'string' ? raw.type : '';
  const type = (rawType === 'thought' ? 'thought_delta' : rawType) as BrainChatStreamEventType;
  if (!type) return null;
  const simRaw = isRecord(raw.simulation) ? raw.simulation : undefined;

  return {
    session_id: typeof raw.session_id === 'string' ? raw.session_id : '',
    flow_id: typeof raw.flow_id === 'string' && raw.flow_id ? raw.flow_id : undefined,
    message_id: typeof raw.message_id === 'string' && raw.message_id ? raw.message_id : undefined,
    type,
    delta:
      typeof raw.delta === 'string'
        ? raw.delta
        : typeof raw.text === 'string'
          ? raw.text
          : undefined,
    tool_call: isRecord(raw.tool_call) ? normalizeChatToolCall(raw.tool_call) : undefined,
    draft_flow: isRecord(raw.draft_flow)
      ? normalizeFlowSpec(raw.draft_flow as Partial<FlowSpec> & Record<string, unknown>)
      : undefined,
    draft_diff: normalizeDraftDiff(raw.draft_diff),
    workspace_mutation: normalizeWorkspaceMutation(raw.workspace_mutation),
    simulation: simRaw
      ? {
          run: normalizeFlowRun(simRaw.run),
          proposed_actions: unwrapArray<unknown>(simRaw, ['proposed_actions', 'actions']).map(
            normalizeActionItem,
          ),
        }
      : undefined,
    message: isRecord(raw.message) ? normalizeChatMessage(raw.message) : undefined,
    session: isRecord(raw.session) ? normalizeChatSession(raw.session) : undefined,
    error: typeof raw.error === 'string' ? raw.error : undefined,
  };
}

function unwrapArray<T>(res: unknown, keys: string[]): T[] {
  if (Array.isArray(res)) return res as T[];
  if (isRecord(res)) {
    for (const k of keys) {
      if (Array.isArray(res[k])) return res[k] as T[];
    }
  }
  return [];
}

function normalizeThreadDetailResponse(res: ThreadDetailResponse): ThreadDetailResponse {
  const resolvedWsStatus =
    res.workspace_status !== undefined
      ? res.workspace_status
      : res.thread?.workspace_status;
  return {
    ...res,
    thread:
      res.thread && resolvedWsStatus !== undefined && res.thread.workspace_status === undefined
        ? { ...res.thread, workspace_status: resolvedWsStatus }
        : res.thread,
    latest_run: res.latest_run ? normalizeFlowRun(res.latest_run) : null,
    actions: Array.isArray(res.actions) ? res.actions.map(normalizeActionItem) : undefined,
    workspace: res.workspace ?? null,
    workspace_status: resolvedWsStatus,
  };
}

export const brainApi = {
  // Runtime Config & Harnesses
  getConfig: async (): Promise<BrainConfig> => {
    const res = await request<unknown>('/api/v1/brain/config');
    return normalizeBrainConfig(res);
  },

  updateConfig: async (patch: UpdateBrainConfigPatch): Promise<BrainConfig> => {
    const res = await request<unknown>('/api/v1/brain/config', {
      method: 'PATCH',
      body: JSON.stringify(patch),
    });
    return normalizeBrainConfig(res);
  },

  // Circuit Flows & Dry-Run Simulation
  listFlows: async (): Promise<FlowSpec[]> => {
    const res = await request<unknown>('/api/v1/brain/flows');
    const items = unwrapArray<Partial<FlowSpec> & Record<string, unknown>>(res, ['flows', 'items']);
    return items.map(normalizeFlowSpec).sort((a, b) => a.priority - b.priority || a.id.localeCompare(b.id));
  },

  createFlow: async (body: { flow?: FlowSpec; raw_yaml?: string }): Promise<FlowSpec> => {
    const res = await request<unknown>('/api/v1/brain/flows', {
      method: 'POST',
      body: JSON.stringify(body),
    });
    const unwrapped = isRecord(res) && isRecord(res.flow) ? res.flow : isRecord(res) ? res : {};
    return normalizeFlowSpec(unwrapped as Partial<FlowSpec> & Record<string, unknown>);
  },

  updateFlow: async (
    id: string,
    body: { flow?: FlowSpec; raw_yaml?: string },
  ): Promise<FlowSpec> => {
    const res = await request<unknown>(`/api/v1/brain/flows/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: JSON.stringify(body),
    });
    const unwrapped = isRecord(res) && isRecord(res.flow) ? res.flow : isRecord(res) ? res : {};
    return normalizeFlowSpec(unwrapped as Partial<FlowSpec> & Record<string, unknown>);
  },

  deleteFlow: (id: string) =>
    request<{ ok?: boolean }>(`/api/v1/brain/flows/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  simulateFlow: async (body: SimulateFlowRequest): Promise<SimulateFlowResponse> => {
    const res = await request<unknown>('/api/v1/brain/flows/simulate', {
      method: 'POST',
      body: JSON.stringify(body),
    });
    const obj = isRecord(res) ? res : {};
    return {
      run: normalizeFlowRun(obj.run),
      proposed_actions: (Array.isArray(obj.proposed_actions) ? obj.proposed_actions : []).map(
        normalizeActionItem,
      ),
    };
  },

  listRuns: async (params?: {
    flow_id?: string;
    thread_id?: string;
    mode?: string;
    limit?: number;
  }): Promise<FlowRun[]> => {
    const qs = new URLSearchParams();
    if (params?.flow_id) qs.set('flow_id', params.flow_id);
    if (params?.thread_id) qs.set('thread_id', params.thread_id);
    if (params?.mode) qs.set('mode', params.mode);
    if (params?.limit) qs.set('limit', String(params.limit));
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    const res = await request<unknown>(`/api/v1/brain/runs${suffix}`);
    return unwrapArray<unknown>(res, ['runs', 'items']).map(normalizeFlowRun);
  },

  getRun: async (runId: string): Promise<GetRunResponse> => {
    const res = await request<unknown>(
      `/api/v1/brain/runs/${encodeURIComponent(runId)}`,
    );
    const obj = isRecord(res) ? res : {};
    return {
      run: normalizeFlowRun(obj.run ?? obj),
      actions: unwrapArray<unknown>(obj, ['actions', 'proposed_actions', 'items']).map(
        normalizeActionItem,
      ),
    };
  },

  // Context Docs (context/*.md)
  listContextDocs: async (): Promise<ContextDoc[]> => {
    const res = await request<unknown>('/api/v1/brain/context');
    return unwrapArray<ContextDoc>(res, ['docs', 'context', 'files', 'items']);
  },

  putContextDoc: async (
    filename: string,
    body: { content: string; title?: string },
  ): Promise<ContextDoc> => {
    const res = await request<unknown>(
      `/api/v1/brain/context/${encodeURIComponent(filename)}`,
      {
        method: 'PUT',
        body: JSON.stringify(body),
      },
    );
    const obj =
      isRecord(res) && isRecord(res.doc)
        ? res.doc
        : isRecord(res) && isRecord(res.context)
          ? res.context
          : res;
    return obj as ContextDoc;
  },

  deleteContextDoc: (filename: string) =>
    request<{ ok?: boolean }>(`/api/v1/brain/context/${encodeURIComponent(filename)}`, {
      method: 'DELETE',
    }),

  // CLI Agents (agents/*.yaml)
  listAgents: async (): Promise<AgentSpec[]> => {
    const res = await request<unknown>('/api/v1/brain/agents');
    const items = unwrapArray<AgentSpec>(res, ['agents', 'items']);
    return items.map((a) => ({
      ...a,
      context_files: Array.isArray(a.context_files) ? a.context_files : [],
    }));
  },

  putAgent: async (
    id: string,
    body: { agent?: AgentSpec; raw_yaml?: string },
  ): Promise<AgentSpec> => {
    const res = await request<unknown>(`/api/v1/brain/agents/${encodeURIComponent(id)}`, {
      method: 'PUT',
      body: JSON.stringify(body),
    });
    const obj = (
      isRecord(res) && isRecord(res.agent) ? res.agent : res
    ) as AgentSpec;
    return {
      ...obj,
      context_files: Array.isArray(obj.context_files) ? obj.context_files : [],
    };
  },

  deleteAgent: (id: string) =>
    request<{ ok?: boolean }>(`/api/v1/brain/agents/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  // Oversee Action Items & Calibration Cases
  listActions: async (params?: {
    thread_id?: string;
    status?: string;
    limit?: number;
  }): Promise<ListActionsResponse> => {
    const qs = new URLSearchParams();
    if (params?.thread_id) qs.set('thread_id', params.thread_id);
    if (params?.status) qs.set('status', params.status);
    if (params?.limit) qs.set('limit', String(params.limit));
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    const res = await request<unknown>(`/api/v1/brain/actions${suffix}`);
    const actions = unwrapArray<unknown>(res, ['actions', 'items']).map(normalizeActionItem);
    const pendingTotal =
      isRecord(res) && typeof res.pending_oversee_total === 'number'
        ? res.pending_oversee_total
        : actions.filter((a) => a.status === 'pending_oversee').length;
    return {
      actions,
      pending_oversee_total: pendingTotal,
    };
  },

  approveAction: async (
    id: string,
    body?: ApproveActionRequest,
  ): Promise<ApproveActionResponse> => {
    const res = await request<unknown>(
      `/api/v1/brain/actions/${encodeURIComponent(id)}/approve`,
      {
        method: 'POST',
        body: JSON.stringify(body ?? {}),
      },
    );
    const obj = isRecord(res) ? res : {};
    return {
      action: normalizeActionItem(obj.action ?? obj),
      workspace: isRecord(obj.workspace)
        ? (obj.workspace as unknown as ApproveActionResponse['workspace'])
        : null,
      workspace_status: isRecord(obj.workspace_status)
        ? (obj.workspace_status as unknown as BrainWorkspaceLiveStatus)
        : obj.workspace_status === null
          ? null
          : undefined,
      calibration_case: isRecord(obj.calibration_case)
        ? (obj.calibration_case as unknown as CalibrationCase)
        : null,
      pending_oversee_total:
        typeof obj.pending_oversee_total === 'number' ? obj.pending_oversee_total : undefined,
      active_workspaces_total:
        typeof obj.active_workspaces_total === 'number'
          ? obj.active_workspaces_total
          : undefined,
    };
  },

  rejectAction: async (
    id: string,
    body: RejectActionRequest,
  ): Promise<RejectActionResponse> => {
    const res = await request<unknown>(
      `/api/v1/brain/actions/${encodeURIComponent(id)}/reject`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    );
    const obj = isRecord(res) ? res : {};
    return {
      action: normalizeActionItem(obj.action ?? obj),
      calibration_case: isRecord(obj.calibration_case)
        ? (obj.calibration_case as unknown as CalibrationCase)
        : null,
      pending_oversee_total:
        typeof obj.pending_oversee_total === 'number' ? obj.pending_oversee_total : undefined,
    };
  },

  listCalibrationCases: async (): Promise<CalibrationCase[]> => {
    const res = await request<unknown>('/api/v1/brain/calibration-cases');
    const items = unwrapArray<CalibrationCase>(res, [
      'cases',
      'calibration_cases',
      'items',
    ]);
    return items.map((c) => ({
      ...c,
      messages_snapshot: Array.isArray(c.messages_snapshot) ? c.messages_snapshot : [],
    }));
  },

  deleteCalibrationCase: (id: string) =>
    request<{ ok?: boolean }>(
      `/api/v1/brain/calibration-cases/${encodeURIComponent(id)}`,
      { method: 'DELETE' },
    ),

  // Slack & Threads
  getSlackStatus: (forceRefresh = false) =>
    request<SlackStatusResponse>(
      forceRefresh ? '/api/v1/brain/slack/status?refresh=1' : '/api/v1/brain/slack/status',
    ),

  startLoginAuto: (workspaceUrl?: string) =>
    request<{ ok: boolean; login_job: SlackStatusResponse['login_job'] }>(
      '/api/v1/brain/slack/auth/login-auto',
      {
        method: 'POST',
        body: JSON.stringify({ workspace_url: workspaceUrl || '' }),
      },
    ),

  loginParseCurl: (curl: string) =>
    request<SlackStatusResponse>('/api/v1/brain/slack/auth/parse-curl', {
      method: 'POST',
      body: JSON.stringify({ curl }),
    }),

  loginBrowserTokens: (body: {
    workspace_url: string;
    workspace_name?: string;
    profile?: string;
    xoxc_token: string;
    xoxd_token: string;
  }) =>
    request<SlackStatusResponse>('/api/v1/brain/slack/auth/login-browser', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  loginAppToken: (body: { token: string; workspace_name?: string; profile?: string }) =>
    request<SlackStatusResponse>('/api/v1/brain/slack/auth/login-token', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  verifyWorkspace: (profile: string) =>
    request<{ whoami: WhoAmIResult }>(
      `/api/v1/brain/slack/workspaces/${encodeURIComponent(profile)}/verify`,
      { method: 'POST' },
    ),

  updateWorkspace: (profile: string, patch: UpdateWorkspacePatch) =>
    request<SlackStatusResponse>(
      `/api/v1/brain/slack/workspaces/${encodeURIComponent(profile)}`,
      {
        method: 'PATCH',
        body: JSON.stringify(patch),
      },
    ),

  reconnectWorkspace: (profile: string) =>
    request<SlackStatusResponse>(
      `/api/v1/brain/slack/workspaces/${encodeURIComponent(profile)}/reconnect`,
      { method: 'POST' },
    ),

  deleteWorkspace: (profile: string, removeCredentials = false) =>
    request<SlackStatusResponse>(
      `/api/v1/brain/slack/workspaces/${encodeURIComponent(profile)}${
        removeCredentials ? '?remove_credentials=true' : ''
      }`,
      { method: 'DELETE' },
    ),

  listChannels: (profile: string) =>
    request<ChannelsCatalogResponse>(
      `/api/v1/brain/slack/workspaces/${encodeURIComponent(profile)}/channels`,
    ),

  syncChannels: (profile: string) =>
    request<ChannelsCatalogResponse>(
      `/api/v1/brain/slack/workspaces/${encodeURIComponent(profile)}/channels/sync`,
      { method: 'POST' },
    ),

  setChannelFollowed: (
    profile: string,
    channelId: string,
    body: { followed: boolean | null; name?: string; display_name?: string; kind?: string },
  ) =>
    request<{ channel: SlackChannel }>(
      `/api/v1/brain/slack/workspaces/${encodeURIComponent(profile)}/channels/${encodeURIComponent(
        channelId,
      )}`,
      {
        method: 'PATCH',
        body: JSON.stringify(body),
      },
    ),

  syncRecent: (body?: { profile?: string; channel_id?: string; limit?: number }) =>
    request<{ ok: boolean; threads_synced: number }>('/api/v1/brain/slack/sync-recent', {
      method: 'POST',
      body: JSON.stringify(body ?? {}),
    }),

  openInSlack: (body: {
    workspace_id?: string;
    profile?: string;
    channel_id?: string;
    thread_ts?: string;
    message_ts?: string;
    open_native?: boolean;
  }) =>
    request<{ ok: boolean; deep_link: string; opened_native: boolean }>(
      '/api/v1/brain/slack/open',
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),

  // GitHub Integration
  getGitHubStatus: (forceRefresh = false) =>
    request<GitHubStatusResponse>(
      forceRefresh ? '/api/v1/brain/github/status?refresh=1' : '/api/v1/brain/github/status',
    ),

  updateGitHubAccount: (profile: string, patch: UpdateGitHubAccountPatch) =>
    request<GitHubStatusResponse>(
      `/api/v1/brain/github/accounts/${encodeURIComponent(profile)}`,
      {
        method: 'PATCH',
        body: JSON.stringify(patch),
      },
    ),

  verifyGitHubAccount: (profile: string) =>
    request<{ user: GitHubUserInfo; resolved_auth?: string }>(
      `/api/v1/brain/github/accounts/${encodeURIComponent(profile)}/verify`,
      { method: 'POST' },
    ),

  syncGitHubAccount: (profile: string) =>
    request<{ ok: boolean; threads_synced: number }>(
      `/api/v1/brain/github/accounts/${encodeURIComponent(profile)}/sync`,
      { method: 'POST' },
    ),

  deleteGitHubAccount: (profile: string) =>
    request<GitHubStatusResponse>(
      `/api/v1/brain/github/accounts/${encodeURIComponent(profile)}`,
      { method: 'DELETE' },
    ),

  syncGitHubRecent: (body?: { profile?: string; limit?: number }) =>
    request<{ ok: boolean; threads_synced: number }>('/api/v1/brain/github/sync-recent', {
      method: 'POST',
      body: JSON.stringify(body ?? {}),
    }),

  listThreads: (params?: {
    profile?: string;
    source?: string;
    kind?: string;
    unread_only?: boolean;
    active_only?: boolean;
    oversee_only?: boolean;
    q?: string;
    cursor?: string;
    limit?: number;
  }) => {
    const qs = new URLSearchParams();
    if (params?.profile && params.profile !== 'all') qs.set('profile', params.profile);
    if (params?.source && params.source !== 'all') qs.set('source', params.source);
    if (params?.kind && params.kind !== 'all') qs.set('kind', params.kind);
    if (params?.unread_only) qs.set('unread_only', 'true');
    if (params?.active_only) qs.set('active_only', 'true');
    if (params?.oversee_only) qs.set('oversee_only', 'true');
    if (params?.q?.trim()) qs.set('q', params.q.trim());
    if (params?.cursor?.trim()) qs.set('cursor', params.cursor.trim());
    if (params?.limit) qs.set('limit', String(params.limit));
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return request<ThreadListResponse>(`/api/v1/brain/threads${suffix}`);
  },

  getThread: async (id: string): Promise<ThreadDetailResponse> => {
    const res = await request<ThreadDetailResponse>(
      `/api/v1/brain/threads/${encodeURIComponent(id)}`,
    );
    return normalizeThreadDetailResponse(res);
  },

  processThread: async (
    id: string,
    body?: { flow_id?: string },
  ): Promise<ProcessThreadResponse> => {
    const res = await request<unknown>(
      `/api/v1/brain/threads/${encodeURIComponent(id)}/process`,
      {
        method: 'POST',
        body: JSON.stringify(body ?? {}),
      },
    );
    const obj = isRecord(res) ? res : {};
    return {
      run: normalizeFlowRun(obj.run),
      actions: (Array.isArray(obj.actions) ? obj.actions : []).map(normalizeActionItem),
      workspace: isRecord(obj.workspace)
        ? (obj.workspace as unknown as ProcessThreadResponse['workspace'])
        : null,
      workspace_status: isRecord(obj.workspace_status)
        ? (obj.workspace_status as unknown as BrainWorkspaceLiveStatus)
        : obj.workspace_status === null
          ? null
          : undefined,
      active_workspaces_total:
        typeof obj.active_workspaces_total === 'number'
          ? obj.active_workspaces_total
          : undefined,
    };
  },

  sendWorkspaceFollowup: async (
    threadId: string,
    payload: SendWorkspaceFollowupRequest,
  ): Promise<SendWorkspaceFollowupResponse> => {
    const cleanText = (payload.message ?? payload.prompt ?? '').trim();
    const wireBody: Record<string, unknown> = {
      message: cleanText,
      prompt: cleanText,
    };
    if (payload.cli_adapter) wireBody.cli_adapter = payload.cli_adapter;
    if (payload.project_id) wireBody.project_id = payload.project_id;

    const res = await request<unknown>(
      `/api/v1/brain/threads/${encodeURIComponent(threadId)}/workspace/followup`,
      {
        method: 'POST',
        body: JSON.stringify(wireBody),
      },
    );
    const obj = isRecord(res) ? res : {};
    return {
      ok: typeof obj.ok === 'boolean' ? obj.ok : true,
      mode: typeof obj.mode === 'string' ? obj.mode : 'followup',
      environment_id: typeof obj.environment_id === 'string' ? obj.environment_id : '',
      run_id: typeof obj.run_id === 'string' && obj.run_id ? obj.run_id : undefined,
      workspace: isRecord(obj.workspace)
        ? (obj.workspace as unknown as ThreadWorkspace)
        : obj.workspace === null
          ? null
          : undefined,
      workspace_status: isRecord(obj.workspace_status)
        ? (obj.workspace_status as unknown as BrainWorkspaceLiveStatus)
        : undefined,
      active_workspaces_total:
        typeof obj.active_workspaces_total === 'number'
          ? obj.active_workspaces_total
          : undefined,
    };
  },

  deleteThreadWorkspace: async (
    threadId: string,
  ): Promise<DeleteThreadWorkspaceResponse> => {
    const res = await request<unknown>(
      `/api/v1/brain/threads/${encodeURIComponent(threadId)}/workspace`,
      {
        method: 'DELETE',
      },
    );
    const obj = isRecord(res) ? res : {};
    return {
      ok: typeof obj.ok === 'boolean' ? obj.ok : true,
      deleted_environment_id:
        typeof obj.deleted_environment_id === 'string' && obj.deleted_environment_id
          ? obj.deleted_environment_id
          : undefined,
      active_workspaces_total:
        typeof obj.active_workspaces_total === 'number'
          ? obj.active_workspaces_total
          : undefined,
    };
  },

  postGitHubComment: async (
    threadId: string,
    body: PostGitHubCommentRequest,
  ): Promise<ThreadDetailResponse> => {
    const res = await request<ThreadDetailResponse>(
      `/api/v1/brain/threads/${encodeURIComponent(threadId)}/github/comment`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    );
    return normalizeThreadDetailResponse(res);
  },

  hydrateThread: async (id: string): Promise<ThreadDetailResponse> => {
    const res = await request<ThreadDetailResponse>(
      `/api/v1/brain/threads/${encodeURIComponent(id)}/hydrate`,
      {
        method: 'POST',
      },
    );
    return normalizeThreadDetailResponse(res);
  },

  markThreadRead: (id: string) =>
    request<{ thread: IncomingThread; unread_total: number }>(
      `/api/v1/brain/threads/${encodeURIComponent(id)}/read`,
      { method: 'POST' },
    ),

  markAllThreadsRead: (profile?: string) => {
    const isSource = Boolean(profile && profile.startsWith('source:'));
    const body = isSource
      ? { source: profile!.slice('source:'.length) }
      : { profile: profile || '' };
    return request<{ ok: boolean; profile?: string; unread_total: number }>(
      '/api/v1/brain/threads/read-all',
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    );
  },

  deleteThread: (threadId: string) =>
    request<DeleteThreadResponse>(
      `/api/v1/brain/threads/${encodeURIComponent(threadId)}`,
      {
        method: 'DELETE',
      },
    ),

  clearThreads: (profile?: string) => {
    let suffix = '';
    if (profile && profile !== 'all') {
      suffix = profile.startsWith('source:')
        ? `?source=${encodeURIComponent(profile.slice('source:'.length))}`
        : `?profile=${encodeURIComponent(profile)}`;
    }
    return request<{
      ok: boolean;
      profile?: string;
      unread_total: number;
      pending_oversee_total?: number;
    }>(`/api/v1/brain/threads${suffix}`, {
      method: 'DELETE',
    });
  },

  // Workflow Copilot Chat Sessions
  listChatSessions: async (params?: {
    flow_id?: string;
    limit?: number;
  }): Promise<{ sessions: BrainChatSession[] }> => {
    const qs = new URLSearchParams();
    if (params?.flow_id) qs.set('flow_id', params.flow_id);
    if (params?.limit) qs.set('limit', String(params.limit));
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    const res = await request<unknown>(`/api/v1/brain/chat/sessions${suffix}`);
    return {
      sessions: unwrapArray<unknown>(res, ['sessions', 'items']).map(normalizeChatSession),
    };
  },

  createChatSession: async (body: {
    flow_id?: string;
    flow_run_id?: string;
    title?: string;
    harness?: string;
    model?: string;
    draft_flow?: FlowSpec;
  }): Promise<{ session: BrainChatSession; messages: BrainChatMessage[] }> => {
    const res = await request<unknown>('/api/v1/brain/chat/sessions', {
      method: 'POST',
      body: JSON.stringify(body),
    });
    const obj = isRecord(res) ? res : {};
    return {
      session: normalizeChatSession(obj.session ?? obj),
      messages: unwrapArray<unknown>(obj, ['messages', 'items']).map(normalizeChatMessage),
    };
  },

  getChatSession: async (
    id: string,
  ): Promise<{ session: BrainChatSession; messages: BrainChatMessage[] }> => {
    const res = await request<unknown>(
      `/api/v1/brain/chat/sessions/${encodeURIComponent(id)}`,
    );
    const obj = isRecord(res) ? res : {};
    return {
      session: normalizeChatSession(obj.session ?? obj),
      messages: unwrapArray<unknown>(obj, ['messages', 'items']).map(normalizeChatMessage),
    };
  },

  deleteChatSession: async (id: string): Promise<{ ok: boolean }> => {
    const res = await request<unknown>(
      `/api/v1/brain/chat/sessions/${encodeURIComponent(id)}`,
      { method: 'DELETE' },
    );
    return {
      ok: isRecord(res) && typeof res.ok === 'boolean' ? res.ok : true,
    };
  },

  sendChatMessage: async (
    sessionId: string,
    body: {
      content: string;
      harness?: string;
      model?: string;
      draft_flow?: FlowSpec;
      draft_rev?: number;
      active_run_id?: string;
      selected_node_id?: string;
    },
  ): Promise<{ session: BrainChatSession; user_message: BrainChatMessage }> => {
    const res = await request<unknown>(
      `/api/v1/brain/chat/sessions/${encodeURIComponent(sessionId)}/messages`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    );
    const obj = isRecord(res) ? res : {};
    return {
      session: normalizeChatSession(obj.session ?? {}),
      user_message: normalizeChatMessage(obj.user_message ?? obj.message ?? {}),
    };
  },

  stopChatSession: async (
    sessionId: string,
  ): Promise<{ ok: boolean; session?: BrainChatSession }> => {
    const res = await request<unknown>(
      `/api/v1/brain/chat/sessions/${encodeURIComponent(sessionId)}/stop`,
      { method: 'POST' },
    );
    const obj = isRecord(res) ? res : {};
    return {
      ok: typeof obj.ok === 'boolean' ? obj.ok : true,
      session: isRecord(obj.session) ? normalizeChatSession(obj.session) : undefined,
    };
  },

  revertChatMutation: async (
    sessionId: string,
    body: { message_id: string; kind: 'agent' | 'context'; target_id: string },
  ): Promise<{ ok: boolean }> => {
    const res = await request<unknown>(
      `/api/v1/brain/chat/sessions/${encodeURIComponent(sessionId)}/revert-mutation`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    );
    return {
      ok: isRecord(res) && typeof res.ok === 'boolean' ? res.ok : true,
    };
  },
};

export function buildBrainEventsWsUrl(): string {
  return `${wsOrigin()}/ws/v1/brain/events`;
}
