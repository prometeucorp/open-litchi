export type SessionState =
  | 'queued'
  | 'provisioning'
  | 'running'
  | 'needs_human'
  | 'verifying'
  | 'ready_for_review'
  | 'hibernated'
  | 'completed'
  | 'failed'
  | 'destroyed';

export type EventType =
  | 'state_change'
  | 'plan'
  | 'assistant_message'
  | 'user_message'
  | 'tool_call'
  | 'tool_result'
  | 'progress'
  | 'human_request'
  | 'human_reply'
  | 'takeover_change'
  | 'artifact'
  | 'preview_registered'
  | 'log'
  | 'error';

export type RuntimeType = 'vm' | 'container';
export type CLIAdapter = 'claude-code' | 'codex' | 'opencode' | 'antigravity';

export interface NodeCapabilities {
  driver: string;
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
  supported_types?: string[];
  active_sessions: number;
  managed_instances?: string[];
}

export interface Node {
  id: string;
  name: string;
  tags: string[];
  status: 'online' | 'offline' | string;
  capabilities: NodeCapabilities;
  last_heartbeat_at?: string | null;
  created_at?: string;
}

export interface Project {
  id: string;
  name: string;
  repo_url: string;
  default_branch: string;
  blueprint_yaml: string;
  created_at: string;
}

export interface Session {
  id: string;
  project_id?: string;
  node_id?: string;
  snapshot_id?: string;
  trigger_type?: string;
  trigger_ref?: string;
  title: string;
  prompt: string;
  repo_url: string;
  default_branch?: string;
  branch_name: string;
  cli_adapter: string;
  runtime_type: RuntimeType | string;
  vcpu: number;
  memory_mb: number;
  disk_gb: number;
  state: SessionState;
  vm_instance_name: string;
  takeover_active: boolean;
  pending_human_request_id?: string;
  blueprint_yaml?: string;
  persistent?: boolean;
  pr_url?: string;
  budget_usd?: number;
  spent_usd?: number;
  idle_timeout_sec?: number;
  started_at?: string | null;
  hibernated_at?: string | null;
  finished_at?: string | null;
  created_at: string;
}

export interface SessionEvent {
  id: number;
  session_id: string;
  seq: number;
  type: EventType;
  payload: unknown;
  created_at: string;
}

export interface Artifact {
  id: string;
  session_id: string;
  name: string;
  kind: string;
  mime_type: string;
  url: string;
  size_bytes: number;
  created_at: string;
}

export interface Preview {
  id: string;
  session_id: string;
  name: string;
  vm_port: number;
  path?: string;
  active: boolean;
  created_at?: string;
}

export interface Snapshot {
  id: string;
  project_id: string;
  node_id: string;
  incus_snapshot_name: string;
  base_commit_sha?: string;
  status: 'building' | 'ready' | 'failed' | string;
  size_bytes: number;
  error_message?: string;
  built_at?: string | null;
  created_at: string;
}

export type SecretScope = 'global' | 'project';

export interface SecretMeta {
  id: string;
  scope: SecretScope;
  project_id?: string;
  key: string;
  updated_at: string;
}

export type AutomationKind = 'cron' | 'github_issue' | 'github_pr_comment' | 'webhook';

export interface Automation {
  id: string;
  project_id?: string;
  name: string;
  kind: AutomationKind;
  config_json?: unknown;
  config?: Record<string, unknown>;
  prompt_template: string;
  cli_adapter?: string;
  runtime_type?: string;
  persistent: boolean;
  enabled: boolean;
  last_run_at?: string | null;
  created_at: string;
}

export type NotificationKind = 'telegram' | 'discord' | 'slack' | 'webhook';
export type NotificationEventType =
  | 'needs_human'
  | 'ready_for_review'
  | 'failed'
  | 'budget_exceeded';

export interface NotificationChannel {
  id: string;
  name: string;
  kind: NotificationKind;
  events: string[];
  enabled: boolean;
  created_at: string;
}

export interface SessionDetailResponse {
  session: Session;
  artifacts: Artifact[];
  previews: Preview[];
}

export interface SessionDiffResponse {
  diff: string;
  changed_files: string[];
  branch: string;
}

export interface CreatePRRequest {
  title?: string;
  body?: string;
}

export interface CreatePRResponse {
  pr_url: string;
  branch: string;
  commit_sha: string;
}

export interface CreateProjectRequest {
  name: string;
  repo_url: string;
  default_branch?: string;
  blueprint_yaml?: string;
}

export interface UpdateProjectRequest {
  name?: string;
  repo_url?: string;
  default_branch?: string;
  blueprint_yaml?: string;
}

export interface CreateSessionRequest {
  project_id?: string;
  node_id?: string;
  title?: string;
  prompt: string;
  repo_url?: string;
  default_branch?: string;
  cli_adapter: string;
  runtime_type: RuntimeType;
  vcpu: number;
  memory_mb: number;
  disk_gb: number;
  blueprint_yaml?: string;
  persistent?: boolean;
  budget_usd?: number;
}

export interface SendMessageRequest {
  message: string;
  request_id?: string;
}

export interface TakeoverRequest {
  active: boolean;
}

export interface BuildSnapshotRequest {
  node_id?: string;
  runtime_type?: RuntimeType;
  vcpu?: number;
  memory_mb?: number;
  disk_gb?: number;
}

export interface CreateSecretRequest {
  scope: SecretScope;
  project_id?: string;
  key: string;
  value: string;
}

export interface CreateAutomationRequest {
  project_id?: string;
  name: string;
  kind: AutomationKind;
  config?: Record<string, unknown>;
  prompt_template: string;
  cli_adapter?: string;
  runtime_type?: string;
  persistent?: boolean;
  enabled?: boolean;
}

export interface UpdateAutomationRequest {
  name?: string;
  config?: Record<string, unknown>;
  prompt_template?: string;
  cli_adapter?: string;
  runtime_type?: string;
  persistent?: boolean;
  enabled?: boolean;
}

export interface CreateNotificationRequest {
  name: string;
  kind: NotificationKind;
  config: Record<string, unknown>;
  events: string[];
  enabled?: boolean;
}

export interface RecommendedURL {
  label: string;
  http_url: string;
  ws_url: string;
}

export interface ServerInfo {
  version: string;
  commit: string;
  build_date: string;
  listen_addr: string;
  is_loopback_only: boolean;
  public_url?: string;
  tailscale_dns?: string;
  tailscale_ip?: string;
  lan_ips?: string[];
  recommended_urls: RecommendedURL[];
  github_repo: string;
  ssh_available: boolean;
  ssh_hosts?: string[];
  ssh_keys?: string[];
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
}

export interface UpdateNodeRequest {
  version?: string;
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

export type WSEventEnvelope =
  | { kind: 'event'; event: SessionEvent }
  | { kind: 'session'; session: Session }
  | { kind: 'artifact'; artifact: Artifact }
  | { kind: 'preview'; preview: Preview };
