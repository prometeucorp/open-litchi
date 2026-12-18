import { request, wsOrigin } from '../shared/api/client';
import type {
  ActionItem,
  AgentSpec,
  ApproveActionRequest,
  ApproveActionResponse,
  BrainConfig,
  BrainNodeType,
  CalibrationCase,
  ChannelsCatalogResponse,
  ContextDoc,
  FlowRun,
  FlowSpec,
  GetRunResponse,
  IncomingThread,
  ListActionsResponse,
  NodeSpec,
  ProcessThreadResponse,
  RejectActionRequest,
  RejectActionResponse,
  SimulateFlowRequest,
  SimulateFlowResponse,
  SlackChannel,
  SlackStatusResponse,
  ThreadDetailResponse,
  ThreadListResponse,
  UpdateBrainConfigPatch,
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

function normalizeFlowRun(raw: unknown): FlowRun {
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

function unwrapArray<T>(res: unknown, keys: string[]): T[] {
  if (Array.isArray(res)) return res as T[];
  if (isRecord(res)) {
    for (const k of keys) {
      if (Array.isArray(res[k])) return res[k] as T[];
    }
  }
  return [];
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
      calibration_case: isRecord(obj.calibration_case)
        ? (obj.calibration_case as unknown as CalibrationCase)
        : null,
      pending_oversee_total:
        typeof obj.pending_oversee_total === 'number' ? obj.pending_oversee_total : undefined,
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

  listThreads: (params?: {
    profile?: string;
    kind?: string;
    unread_only?: boolean;
    q?: string;
    cursor?: string;
    limit?: number;
  }) => {
    const qs = new URLSearchParams();
    if (params?.profile && params.profile !== 'all') qs.set('profile', params.profile);
    if (params?.kind && params.kind !== 'all') qs.set('kind', params.kind);
    if (params?.unread_only) qs.set('unread_only', 'true');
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
    return {
      ...res,
      latest_run: res.latest_run ? normalizeFlowRun(res.latest_run) : null,
      actions: Array.isArray(res.actions) ? res.actions.map(normalizeActionItem) : undefined,
      workspace: res.workspace ?? null,
    };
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
    };
  },

  hydrateThread: (id: string) =>
    request<ThreadDetailResponse>(`/api/v1/brain/threads/${encodeURIComponent(id)}/hydrate`, {
      method: 'POST',
    }),

  markThreadRead: (id: string) =>
    request<{ thread: IncomingThread; unread_total: number }>(
      `/api/v1/brain/threads/${encodeURIComponent(id)}/read`,
      { method: 'POST' },
    ),

  markAllThreadsRead: (profile?: string) =>
    request<{ ok: boolean; profile?: string; unread_total: number }>(
      '/api/v1/brain/threads/read-all',
      {
        method: 'POST',
        body: JSON.stringify({ profile: profile || '' }),
      },
    ),

  clearThreads: (profile?: string) => {
    const suffix =
      profile && profile !== 'all' ? `?profile=${encodeURIComponent(profile)}` : '';
    return request<{
      ok: boolean;
      profile?: string;
      unread_total: number;
      pending_oversee_total?: number;
    }>(`/api/v1/brain/threads${suffix}`, {
      method: 'DELETE',
    });
  },
};

export function buildBrainEventsWsUrl(): string {
  return `${wsOrigin()}/ws/v1/brain/events`;
}
