import type {
  Environment,
  EnvironmentPreview,
  RuntimeType,
} from '../hub/types';

export type AgentRunState =
  | 'queued'
  | 'provisioning'
  | 'running'
  | 'needs_human'
  | 'verifying'
  | 'ready_for_review'
  | 'completed'
  | 'failed'
  | 'cancelled';

export type CLIAdapter = 'claude-code' | 'codex' | 'opencode' | 'antigravity';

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

export interface AgentRun {
  id: string;
  environment_id: string;
  project_id?: string;
  automation_id?: string;
  trigger_type?: string;
  trigger_ref?: string;
  title: string;
  prompt: string;
  cli_adapter: string;
  state: AgentRunState;
  takeover_active: boolean;
  pending_human_request_id?: string;
  pr_url?: string;
  budget_usd?: number;
  spent_usd?: number;
  owns_environment?: boolean;
  // Optional convenience fields mirrored from bound environment if server includes them
  branch_name?: string;
  repo_url?: string;
  started_at?: string | null;
  finished_at?: string | null;
  created_at: string;
}

export interface RunEvent {
  id: number;
  run_id: string;
  seq: number;
  type: EventType;
  payload: unknown;
  created_at: string;
}

export interface Artifact {
  id: string;
  run_id: string;
  environment_id?: string;
  name: string;
  kind: string;
  mime_type: string;
  url: string;
  size_bytes: number;
  created_at: string;
}

export interface RunDetailResponse {
  run: AgentRun;
  environment?: Environment;
  artifacts: Artifact[];
  previews: EnvironmentPreview[];
}

export interface RepoDiffEntry {
  name: string;
  branch: string;
  diff: string;
  changed_files: string[];
}

export interface RunDiffResponse {
  diff: string;
  changed_files: string[];
  branch: string;
  repos?: RepoDiffEntry[];
}

export interface CreateRunRequest {
  // Mode A: Attach to existing Hub environment
  environment_id?: string;
  force_acquire_lease?: boolean;

  // Mode B: Provision ephemeral/new environment inline
  project_id?: string;
  node_id?: string;
  repo_url?: string;
  default_branch?: string;
  runtime_type?: RuntimeType;
  vcpu?: number;
  memory_mb?: number;
  disk_gb?: number;
  blueprint_yaml?: string;
  persistent?: boolean;

  // Layer 2 Autonomous Run fields
  title?: string;
  prompt: string;
  cli_adapter: string;
  budget_usd?: number;
}

export interface SendMessageRequest {
  message: string;
  request_id?: string;
}

export interface TakeoverRequest {
  active: boolean;
}

export interface CreatePRRequest {
  repo?: string;
  title?: string;
  body?: string;
}

export interface CreatePRResponse {
  pr_url: string;
  branch: string;
  commit_sha: string;
}

export type AutomationKind = 'cron' | 'github_issue' | 'github_pr_comment' | 'webhook';

export interface Automation {
  id: string;
  project_id?: string;
  environment_id?: string;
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

export interface CreateNotificationRequest {
  name: string;
  kind: NotificationKind;
  config: Record<string, unknown>;
  events: string[];
  enabled?: boolean;
}

export type RunWSEnvelope =
  | { kind: 'event'; event: RunEvent }
  | { kind: 'run'; run: AgentRun }
  | { kind: 'environment'; environment: Environment }
  | { kind: 'artifact'; artifact: Artifact }
  | { kind: 'preview'; preview: EnvironmentPreview };
