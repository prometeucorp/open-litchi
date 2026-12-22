export type RuntimeType = 'vm' | 'container' | 'microvm';

export type EnvironmentState =
  | 'creating'
  | 'running'
  | 'hibernating'
  | 'hibernated'
  | 'resuming'
  | 'error'
  | 'destroying'
  | 'destroyed';

export type LeaseMode = 'none' | 'shared' | 'exclusive';
export type LeaseOwnerType = '' | 'ssh' | 'client' | 'autonomous' | 'automation';

export interface EnvironmentLease {
  mode: LeaseMode;
  owner_type: LeaseOwnerType;
  owner_id: string;
  active_ssh_connections: number;
  acquired_at?: string;
  expires_at?: string;
}

export interface NodeCapabilities {
  driver: string;
  provider?: string;
  provider_kind?: 'self_hosted' | 'cloud' | string;
  elastic_capacity?: boolean;
  supports_snapshots?: boolean;
  supports_hibernate?: boolean;
  supports_regions?: boolean;
  regions?: string[];
  autonomous_supported?: boolean;
  os?: string;
  arch?: string;
  version?: string;
  base_image_ready?: boolean;
  base_image_name?: string;
  base_image_version?: string;
  base_image_updating?: boolean;
  base_image_phase?: string;
  base_image_progress_pct?: number;
  base_image_downloaded_bytes?: number;
  base_image_total_bytes?: number;
  base_image_error?: string;
  cpu_cores: number;
  memory_total_mb: number;
  memory_free_mb: number;
  disk_free_gb: number;
  supported_types?: RuntimeType[];
  active_environments?: number;
  active_sessions?: number;
  managed_instances?: string[];
}

export interface Node {
  id: string;
  name: string;
  tags: string[];
  status: 'online' | 'offline' | string;
  provider?: string;
  provider_kind?: 'self_hosted' | 'cloud' | string;
  connection_mode?: 'tunnel' | 'direct' | string;
  region?: string;
  capabilities: NodeCapabilities;
  last_heartbeat_at?: string | null;
  created_at?: string;
}

export interface ProjectRepo {
  name: string;
  url: string;
  default_branch: string;
  ref?: string;
  path?: string;
  primary?: boolean;
  protect_branches?: string[];
}

export interface Project {
  id: string;
  slug?: string;
  name: string;
  repo_url?: string;
  default_branch?: string;
  repos?: ProjectRepo[];
  blueprint_yaml: string;
  blueprint_hash?: string;
  default_idle_timeout_sec?: number;
  active_environment_count?: number;
  latest_snapshot_status?: 'ready' | 'building' | 'stale' | 'failed' | 'none' | string;
  created_at: string;
  updated_at?: string;
}

export interface Snapshot {
  id: string;
  project_id: string;
  node_id: string;
  driver?: string;
  driver_snapshot_ref?: string;
  incus_snapshot_name?: string;
  base_commit_sha?: string;
  repo_commits?: Record<string, string>;
  blueprint_hash?: string;
  stale?: boolean;
  status: 'building' | 'ready' | 'failed' | string;
  size_bytes: number;
  error_message?: string;
  built_at?: string | null;
  created_at: string;
}

export interface EnvironmentRepo {
  name: string;
  url: string;
  branch: string;
  path: string;
  ref?: string;
  commit_sha?: string;
  dirty?: boolean;
  primary?: boolean;
}

export interface EnvironmentService {
  name: string;
  port: number;
  workdir?: string;
  status: 'starting' | 'healthy' | 'unhealthy' | 'stopped' | string;
  preview: boolean;
  ready_url?: string;
  preserve_host?: boolean;
  preview_url?: string;
  fallback_preview_url?: string;
}

export interface EnvironmentPreview {
  id: string;
  environment_id: string;
  name: string;
  vm_port: number;
  protocol?: string;
  ready_url?: string;
  url?: string;
  fallback_url?: string;
  path?: string;
  healthy?: boolean;
  active: boolean;
  created_at?: string;
}

export interface Environment {
  id: string;
  project_id?: string;
  node_id?: string;
  snapshot_id?: string;
  external_id?: string;
  name: string;
  slug: string;
  provider?: string;
  runtime_type: RuntimeType | string;
  vcpu: number;
  memory_mb: number;
  disk_gb: number;
  vm_instance_name: string;
  repos?: EnvironmentRepo[];
  blueprint_yaml?: string;
  state: EnvironmentState;
  error_message?: string;
  persistent: boolean;
  public_previews?: boolean;
  idle_timeout_sec?: number;
  ssh_enabled?: boolean;
  ssh_user?: string;
  ssh_port?: number;
  ssh_host_public_key?: string;
  lease?: EnvironmentLease;
  services?: EnvironmentService[];
  previews?: EnvironmentPreview[];
  last_activity_at?: string | null;
  started_at?: string | null;
  hibernated_at?: string | null;
  destroyed_at?: string | null;
  created_at: string;
  updated_at?: string;
}

export interface EnvironmentDetailResponse {
  environment: Environment;
  services: EnvironmentService[];
  previews: EnvironmentPreview[];
}

export interface EnvironmentEvent {
  id: number;
  environment_id: string;
  seq: number;
  type: 'state_change' | 'log' | 'service' | 'preview' | 'lease' | 'error' | string;
  payload: unknown;
  created_at: string;
}

export interface EnvironmentConnectionInfo {
  environment_id: string;
  ssh_available: boolean;
  ssh_host: string;
  ssh_port: number;
  ssh_user: string;
  ssh_host_alias: string;
  ssh_host_public_key?: string;
  ssh_proxy_command: string;
  ssh_command: string;
  openssh_command: string;
  ssh_config_block: string;
  workspace_root: string;
  project_root?: string;
  workspace_entry?: 'primary' | 'workspace';
  repos?: EnvironmentRepo[];
  cli_create_command?: string;
  vscode_uri?: string;
  cursor_uri?: string;
  previews: EnvironmentPreview[];
}

export interface PreviewAuthUrlResponse {
  url: string;
  expires_at?: string;
}

export type HubWSEnvelope =
  | { kind: 'environment'; environment: Environment }
  | { kind: 'service'; service: EnvironmentService }
  | { kind: 'preview'; preview: EnvironmentPreview }
  | { kind: 'log'; event?: EnvironmentEvent; log?: { seq?: number; source?: string; line?: string; created_at?: string } }
  | { kind: 'event'; event: EnvironmentEvent };

export type SecretScope = 'global' | 'project';

export interface SecretMeta {
  id: string;
  scope: SecretScope;
  project_id?: string;
  key: string;
  updated_at: string;
}

export type GitIdentitySource = 'vault' | 'local_git' | 'github' | 'default';
export type GitSigningSource = 'vault' | 'local_git' | 'none';

export interface GitIdentitySettings {
  configured_name: string;
  configured_email: string;
  effective_name: string;
  effective_email: string;
  source: GitIdentitySource;
  signing_enabled?: boolean;
  signing_source?: GitSigningSource;
  signing_format?: string;
  signing_key_fingerprint?: string;
  signing_public_key?: string;
}

export interface UpdateGitIdentityRequest {
  name: string;
  email: string;
  ssh_signing_key?: string;
}

/* Request DTOs */

export interface CreateProjectRequest {
  name: string;
  slug?: string;
  repo_url?: string;
  default_branch?: string;
  repos?: ProjectRepo[];
  blueprint_yaml?: string;
  default_idle_timeout_sec?: number;
}

export interface UpdateProjectRequest {
  name?: string;
  slug?: string;
  repo_url?: string;
  default_branch?: string;
  repos?: ProjectRepo[];
  blueprint_yaml?: string;
  default_idle_timeout_sec?: number;
}

export interface BuildSnapshotRequest {
  node_id?: string;
  runtime_type?: RuntimeType;
  vcpu?: number;
  memory_mb?: number;
  disk_gb?: number;
}

export interface CreateEnvironmentRequest {
  name?: string;
  slug?: string;
  project_id?: string;
  project_slug?: string;
  node_id?: string;
  provider?: string;
  region?: string;
  external_id?: string;
  repos?: Array<{ name: string; url: string; branch?: string; path?: string }>;
  branch_overrides?: Record<string, string>;
  runtime_type?: RuntimeType;
  vcpu?: number;
  memory_mb?: number;
  disk_gb?: number;
  blueprint_yaml?: string;
  persistent?: boolean;
  public_previews?: boolean;
  idle_timeout_sec?: number;
}

export interface UpdateEnvironmentRequest {
  name?: string;
  persistent?: boolean;
  public_previews?: boolean;
  idle_timeout_sec?: number;
}

export interface CreatePreviewRequest {
  name?: string;
  vm_port: number;
  ready_url?: string;
}

export interface CreateSecretRequest {
  scope: SecretScope;
  project_id?: string;
  key: string;
  value: string;
}

export interface CreateNodeEnrollmentRequest {
  node_name?: string;
  tags?: string[];
  server_http_url: string;
  pool_size_gb?: number;
  skip_base_image?: boolean;
}

export interface NodeEnrollmentResponse {
  id: string;
  token: string;
  node_name: string;
  tags: string[];
  server_http_url: string;
  server_ws_url: string;
  expires_at: string;
  install_command: string;
}

export interface NodeActionResponse {
  ok: boolean;
  message: string;
  daemon_restarting?: boolean;
  base_image_queued?: boolean;
  base_image_started?: boolean;
}

export interface UpdateNodeRequest {
  version?: string;
  include_base_image?: boolean;
  rebuild_locally?: boolean;
}

export interface UpdateNodeBaseImageRequest {
  rebuild_locally?: boolean;
  version?: string;
}

export interface ProvisionSSHRequest {
  host: string;
  user?: string;
  port?: number;
  identity_file?: string;
  sudo_password?: string;
  node_name?: string;
  tags?: string[];
  server_http_url: string;
  pool_size_gb?: number;
  skip_base_image?: boolean;
}

export interface ProvisionSSHStartResponse {
  job_id: string;
  enrollment_id: string;
  status: string;
  step: string;
}

export type SSHProvisionStatus = 'running' | 'succeeded' | 'failed';

export interface SSHProvisionJob {
  job_id: string;
  status: SSHProvisionStatus;
  step: string;
  node_id?: string;
  error?: string;
  logs: string[];
}
