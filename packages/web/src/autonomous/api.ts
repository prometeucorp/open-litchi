import { request, wsOrigin } from '../shared/api/client';
import type {
  AgentRun,
  Automation,
  CreateAutomationRequest,
  CreateNotificationRequest,
  CreatePRRequest,
  CreatePRResponse,
  CreateRunRequest,
  NotificationChannel,
  RunDetailResponse,
  RunDiffResponse,
  RunEvent,
  SendMessageRequest,
  TakeoverRequest,
  UpdateAutomationRequest,
} from './types';

export const autonomousApi = {
  // Agent Runs
  listRuns: (params?: { environment_id?: string; project_id?: string; state?: string }) => {
    const qs = new URLSearchParams();
    if (params?.environment_id) qs.set('environment_id', params.environment_id);
    if (params?.project_id) qs.set('project_id', params.project_id);
    if (params?.state) qs.set('state', params.state);
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return request<AgentRun[]>(`/api/v1/runs${suffix}`);
  },

  createRun: (body: CreateRunRequest) =>
    request<AgentRun>('/api/v1/runs', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  getRun: (id: string) => request<RunDetailResponse>(`/api/v1/runs/${encodeURIComponent(id)}`),

  listRunEvents: (id: string, afterSeq = 0) =>
    request<RunEvent[]>(`/api/v1/runs/${encodeURIComponent(id)}/events?after_seq=${afterSeq}`),

  sendMessage: (id: string, body: SendMessageRequest) =>
    request<unknown>(`/api/v1/runs/${encodeURIComponent(id)}/messages`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  setTakeover: (id: string, body: TakeoverRequest) =>
    request<AgentRun | { ok?: boolean; takeover_active?: boolean }>(
      `/api/v1/runs/${encodeURIComponent(id)}/takeover`,
      {
        method: 'POST',
        body: JSON.stringify(body),
      },
    ),

  stopRun: (id: string) =>
    request<unknown>(`/api/v1/runs/${encodeURIComponent(id)}/stop`, {
      method: 'POST',
    }),

  deleteRun: (id: string, destroyEnvironment?: boolean) => {
    const qs =
      typeof destroyEnvironment === 'boolean'
        ? `?destroy_environment=${destroyEnvironment ? 'true' : 'false'}`
        : '';
    return request<void>(`/api/v1/runs/${encodeURIComponent(id)}${qs}`, {
      method: 'DELETE',
    });
  },

  getRunDiff: (id: string, repo?: string) => {
    const qs = repo ? `?repo=${encodeURIComponent(repo)}` : '';
    return request<RunDiffResponse>(`/api/v1/runs/${encodeURIComponent(id)}/diff${qs}`);
  },

  createRunPR: (id: string, body: CreatePRRequest = {}) =>
    request<CreatePRResponse>(`/api/v1/runs/${encodeURIComponent(id)}/pr`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  // Automations
  listAutomations: () => request<Automation[]>('/api/v1/automations'),

  createAutomation: (body: CreateAutomationRequest) =>
    request<Automation>('/api/v1/automations', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  updateAutomation: (id: string, body: UpdateAutomationRequest) =>
    request<Automation>(`/api/v1/automations/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),

  deleteAutomation: (id: string) =>
    request<void>(`/api/v1/automations/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  triggerAutomation: (id: string) =>
    request<AgentRun | { run?: AgentRun; ok?: boolean }>(
      `/api/v1/automations/${encodeURIComponent(id)}/trigger`,
      { method: 'POST' },
    ),

  // Notification Channels
  listNotifications: () => request<NotificationChannel[]>('/api/v1/notifications'),

  createNotification: (body: CreateNotificationRequest) =>
    request<NotificationChannel>('/api/v1/notifications', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteNotification: (id: string) =>
    request<void>(`/api/v1/notifications/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  testNotification: (id: string) =>
    request<{ ok?: boolean; message?: string }>(
      `/api/v1/notifications/${encodeURIComponent(id)}/test`,
      { method: 'POST' },
    ),
};

export function buildRunEventsWsUrl(runId: string, afterSeq = 0): string {
  const qs = afterSeq > 0 ? `?after_seq=${afterSeq}` : '';
  return `${wsOrigin()}/ws/v1/runs/${encodeURIComponent(runId)}/events${qs}`;
}

export function buildRunVncWsUrl(runId: string): string {
  return `${wsOrigin()}/ws/v1/runs/${encodeURIComponent(runId)}/vnc`;
}
