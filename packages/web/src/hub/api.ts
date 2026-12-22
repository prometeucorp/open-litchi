import { request, syncAuthCookie, wsOrigin } from '../shared/api/client';
import type {
  BuildSnapshotRequest,
  CreateEnvironmentRequest,
  CreateNodeEnrollmentRequest,
  CreatePreviewRequest,
  CreateProjectRequest,
  CreateSecretRequest,
  Environment,
  EnvironmentConnectionInfo,
  EnvironmentDetailResponse,
  EnvironmentEvent,
  EnvironmentPreview,
  GitIdentitySettings,
  Node,
  NodeActionResponse,
  NodeEnrollmentResponse,
  PreviewAuthUrlResponse,
  Project,
  ProvisionSSHRequest,
  ProvisionSSHStartResponse,
  SSHProvisionJob,
  SecretMeta,
  Snapshot,
  UpdateEnvironmentRequest,
  UpdateGitIdentityRequest,
  UpdateNodeBaseImageRequest,
  UpdateNodeRequest,
  UpdateProjectRequest,
} from './types';

export const hubApi = {
  // Fleet / Nodes
  listNodes: () => request<Node[]>('/api/v1/nodes'),

  createNodeEnrollment: (body: CreateNodeEnrollmentRequest) =>
    request<NodeEnrollmentResponse>('/api/v1/nodes/enrollments', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteNode: (id: string, force = false) =>
    request<{ ok: boolean }>(
      `/api/v1/nodes/${encodeURIComponent(id)}${force ? '?force=true' : ''}`,
      { method: 'DELETE' },
    ),

  updateNode: (id: string, body: UpdateNodeRequest = {}) =>
    request<NodeActionResponse>(`/api/v1/nodes/${encodeURIComponent(id)}/update`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  updateNodeBaseImage: (id: string, body: UpdateNodeBaseImageRequest = {}) =>
    request<NodeActionResponse>(`/api/v1/nodes/${encodeURIComponent(id)}/update-base-image`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  provisionSSH: (body: ProvisionSSHRequest) =>
    request<ProvisionSSHStartResponse>('/api/v1/nodes/provision-ssh', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  getSSHProvisionJob: (jobId: string) =>
    request<SSHProvisionJob>(`/api/v1/nodes/provision-ssh/${encodeURIComponent(jobId)}`),

  // Projects & Golden Snapshots
  listProjects: () => request<Project[]>('/api/v1/projects'),

  createProject: (body: CreateProjectRequest) =>
    request<Project>('/api/v1/projects', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  updateProject: (projectId: string, body: UpdateProjectRequest) =>
    request<Project>(`/api/v1/projects/${encodeURIComponent(projectId)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),

  deleteProject: (projectId: string, force = false) =>
    request<void>(
      `/api/v1/projects/${encodeURIComponent(projectId)}${force ? '?force=true' : ''}`,
      { method: 'DELETE' },
    ),

  listProjectSnapshots: (projectId: string) =>
    request<Snapshot[]>(`/api/v1/projects/${encodeURIComponent(projectId)}/snapshots`),

  buildProjectSnapshot: (projectId: string, body: BuildSnapshotRequest = {}) =>
    request<Snapshot>(`/api/v1/projects/${encodeURIComponent(projectId)}/snapshots/build`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteSnapshot: (snapshotId: string) =>
    request<void>(`/api/v1/snapshots/${encodeURIComponent(snapshotId)}`, {
      method: 'DELETE',
    }),

  // First-Class Environments (Layer 1)
  listEnvironments: (params?: {
    project_id?: string;
    node_id?: string;
    state?: string;
    include_destroyed?: boolean;
  }) => {
    const qs = new URLSearchParams();
    if (params?.project_id) qs.set('project_id', params.project_id);
    if (params?.node_id) qs.set('node_id', params.node_id);
    if (params?.state) qs.set('state', params.state);
    if (params?.include_destroyed) qs.set('include_destroyed', 'true');
    const suffix = qs.toString() ? `?${qs.toString()}` : '';
    return request<Environment[]>(`/api/v1/environments${suffix}`);
  },

  createEnvironment: (body: CreateEnvironmentRequest) =>
    request<Environment>('/api/v1/environments', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  getEnvironment: (id: string) =>
    request<EnvironmentDetailResponse>(`/api/v1/environments/${encodeURIComponent(id)}`),

  updateEnvironment: (id: string, body: UpdateEnvironmentRequest) =>
    request<Environment>(`/api/v1/environments/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(body),
    }),

  listEnvironmentEvents: (id: string, afterSeq = 0) =>
    request<EnvironmentEvent[]>(
      `/api/v1/environments/${encodeURIComponent(id)}/events?after_seq=${afterSeq}`,
    ),

  hibernateEnvironment: (id: string, force = false) =>
    request<Environment>(
      `/api/v1/environments/${encodeURIComponent(id)}/hibernate${force ? '?force=true' : ''}`,
      { method: 'POST' },
    ),

  resumeEnvironment: (id: string) =>
    request<Environment>(`/api/v1/environments/${encodeURIComponent(id)}/resume`, {
      method: 'POST',
    }),

  stopEnvironment: (id: string, force = true) =>
    request<Environment>(`/api/v1/environments/${encodeURIComponent(id)}/stop`, {
      method: 'POST',
      body: JSON.stringify({ force }),
    }),

  deleteEnvironment: (id: string, force = false) =>
    request<void>(
      `/api/v1/environments/${encodeURIComponent(id)}${force ? '?force=true' : ''}`,
      { method: 'DELETE' },
    ),

  getEnvironmentConnection: (id: string) =>
    request<EnvironmentConnectionInfo>(
      `/api/v1/environments/${encodeURIComponent(id)}/connection`,
    ),

  createEnvironmentPreview: (envId: string, body: CreatePreviewRequest) =>
    request<EnvironmentPreview>(`/api/v1/environments/${encodeURIComponent(envId)}/previews`, {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteEnvironmentPreview: (envId: string, previewId: string) =>
    request<void>(
      `/api/v1/environments/${encodeURIComponent(envId)}/previews/${encodeURIComponent(previewId)}`,
      { method: 'DELETE' },
    ),

  mintPreviewAuthUrl: (envId: string, previewId: string) =>
    request<PreviewAuthUrlResponse>(
      `/api/v1/environments/${encodeURIComponent(envId)}/previews/${encodeURIComponent(previewId)}/auth-url`,
      { method: 'POST' },
    ),

  restartEnvironmentService: (envId: string, serviceName: string) =>
    request<{ ok: boolean }>(
      `/api/v1/environments/${encodeURIComponent(envId)}/services/${encodeURIComponent(serviceName)}/restart`,
      { method: 'POST' },
    ),

  // Vault Secrets (Layer 1)
  listSecrets: () => request<SecretMeta[]>('/api/v1/secrets'),

  createSecret: (body: CreateSecretRequest) =>
    request<SecretMeta>('/api/v1/secrets', {
      method: 'POST',
      body: JSON.stringify(body),
    }),

  deleteSecret: (id: string) =>
    request<void>(`/api/v1/secrets/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    }),

  // Git Commit Identity & Verified SSH Commit Signing (Layer 1)
  getGitIdentity: () => request<GitIdentitySettings>('/api/v1/settings/git-identity'),

  /**
   * Updates Git commit author identity and optionally sets or clears a custom Vault
   * SSH signing key (`ssh_signing_key`: omit to leave unchanged, `""` to clear).
   */
  updateGitIdentity: (body: UpdateGitIdentityRequest) =>
    request<GitIdentitySettings>('/api/v1/settings/git-identity', {
      method: 'PUT',
      body: JSON.stringify(body),
    }),
};

export const getGitIdentity = hubApi.getGitIdentity;
export const updateGitIdentity = hubApi.updateGitIdentity;

export function buildEnvironmentEventsWsUrl(envId: string, afterSeq = 0): string {
  const qs = afterSeq > 0 ? `?after_seq=${afterSeq}` : '';
  return `${wsOrigin()}/ws/v1/environments/${encodeURIComponent(envId)}/events${qs}`;
}

export function buildSSHProvisionStreamUrl(jobId: string): string {
  syncAuthCookie();
  return `/api/v1/nodes/provision-ssh/${encodeURIComponent(jobId)}/stream`;
}
