import { request, wsOrigin } from '../shared/api/client';
import type {
  ChannelsCatalogResponse,
  IncomingThread,
  SlackChannel,
  SlackStatusResponse,
  ThreadDetailResponse,
  ThreadListResponse,
  UpdateWorkspacePatch,
  WhoAmIResult,
} from './types';

export const brainApi = {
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

  getThread: (id: string) =>
    request<ThreadDetailResponse>(`/api/v1/brain/threads/${encodeURIComponent(id)}`),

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
    return request<{ ok: boolean; profile?: string; unread_total: number }>(
      `/api/v1/brain/threads${suffix}`,
      {
        method: 'DELETE',
      },
    );
  },
};

export function buildBrainEventsWsUrl(): string {
  return `${wsOrigin()}/ws/v1/brain/events`;
}
