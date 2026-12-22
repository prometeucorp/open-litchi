export type SlackWSState =
  | 'disabled'
  | 'connecting'
  | 'connected'
  | 'reconnecting'
  | 'auth_expired'
  | 'error';

export type SlackChannelKind =
  | 'public_channel'
  | 'private_channel'
  | 'dm'
  | 'mpim';

export type ThreadChannelKind =
  | SlackChannelKind
  | 'github_pr'
  | 'github_issue'
  | 'github_branch';

export type TriageFilter = 'all' | 'unread' | 'active' | 'oversee';

export type FeedKindFilter =
  | 'all'
  | 'oversee'
  | 'unread'
  | 'mentions'
  | 'channels'
  | 'dms'
  | 'github'
  | 'prs'
  | 'issues'
  | 'branches'
  | 'ci';

export type BrainThreadStatus =
  | ''
  | 'pending_oversee'
  | 'failed'
  | 'active_workspace'
  | 'watching'
  | 'resolved'
  | 'ignored'
  | string;

export interface SlackCLIInfo {
  installed: boolean;
  binary_path?: string;
  version?: string;
}

export interface SlackLoginJobStatus {
  running: boolean;
  workspace_url?: string;
  started_at?: string;
  finished_at?: string;
  error?: string;
}

export interface WorkspaceRuntimeStatus {
  state: SlackWSState;
  endpoint_source?: string;
  self_user_id?: string;
  events_received: number;
  last_event_at?: string;
  last_error?: string;
  pending_hydrations: number;
}

export interface WorkspaceStatusItem {
  profile: string;
  workspace_id: string;
  workspace_name: string;
  workspace_url?: string;
  user_id?: string;
  auth_type: string;
  secret_backend?: string;
  is_default_in_cli: boolean;
  stored_in_cli: boolean;
  ws_capable: boolean;
  enabled: boolean;
  realtime_enabled: boolean;
  capture_all_dms: boolean;
  capture_mentions: boolean;
  ignore_bot_dms: boolean;
  debounce_ms: number;
  max_wait_ms: number;
  followed_channels_count: number;
  catalog_channels_count: number;
  runtime: WorkspaceRuntimeStatus;
}

export type BrainSlackStatus = SlackStatusResponse;

export interface SlackStatusResponse {
  cli: SlackCLIInfo;
  default_profile?: string;
  login_job: SlackLoginJobStatus;
  workspaces: WorkspaceStatusItem[];
  unread_total: number;
}

export interface WhoAmIResult {
  status: string;
  profile: string;
  workspace_id: string;
  workspace_name: string;
  auth_type?: string;
  user?: string;
  user_id?: string;
  error?: string;
}

export interface UpdateWorkspacePatch {
  workspace_id?: string;
  workspace_name?: string;
  workspace_url?: string;
  enabled?: boolean;
  realtime_enabled?: boolean;
  capture_all_dms?: boolean;
  capture_mentions?: boolean;
  ignore_bot_dms?: boolean;
  debounce_ms?: number;
  max_wait_ms?: number;
}

export interface SlackChannel {
  profile: string;
  channel_id: string;
  workspace_id: string;
  name: string;
  display_name: string;
  kind: SlackChannelKind;
  is_private: boolean;
  is_member: boolean;
  is_bot: boolean;
  is_muted: boolean;
  num_members: number;
  topic: string;
  purpose: string;
  user_id?: string;
  followed: boolean | null;
  last_activity_at: number;
  synced_at: string;
}

export interface ChannelsCatalogResponse {
  profile: string;
  channels: SlackChannel[];
  counts: {
    total: number;
    followed: number;
    channels: number;
    dms: number;
  };
}

export interface SlackFileMeta {
  id: string;
  name: string;
  title?: string;
  mimetype?: string;
  filetype?: string;
  size?: number;
  permalink?: string;
  preview?: string;
}

export interface SlackAttachmentMeta {
  author_name?: string;
  title?: string;
  text?: string;
  from_url?: string;
  channel_name?: string;
  is_shared_message?: boolean;
}

export interface SlackReaction {
  name: string;
  count: number;
}

export type GitHubAccountState =
  | 'disabled'
  | 'polling'
  | 'connected'
  | 'auth_missing'
  | 'error';

export interface GitHubCLIInfo {
  installed: boolean;
  binary_path?: string;
  version?: string;
  logged_in: boolean;
}

export interface GitHubUserInfo {
  id?: number;
  login: string;
  name?: string;
  html_url?: string;
}

export interface GitHubAccountRuntimeStatus {
  state: GitHubAccountState;
  resolved_auth?: string;
  login?: string;
  polls_completed: number;
  threads_synced: number;
  active_prs_tracked: number;
  last_poll_at?: string;
  last_error?: string;
}

export interface GitHubAccountStatusItem {
  profile: string;
  login: string;
  name?: string;
  api_base: string;
  auth_source: 'auto' | 'gh_cli' | 'vault' | string;
  enabled: boolean;
  poll_interval_sec: number;
  capture_notifications: boolean;
  capture_authored_prs: boolean;
  capture_review_requests: boolean;
  capture_ci_events: boolean;
  capture_branches: boolean;
  watched_repos: string[];
  ignored_repos: string[];
  mark_read_on_github: boolean;
  runtime: GitHubAccountRuntimeStatus;
}

export type BrainGitHubStatus = GitHubStatusResponse;

export interface GitHubStatusResponse {
  cli: GitHubCLIInfo;
  vault_configured: boolean;
  detected_user?: GitHubUserInfo;
  detected_auth?: string;
  accounts: GitHubAccountStatusItem[];
  unread_total: number;
}

export interface UpdateGitHubAccountPatch {
  login?: string;
  name?: string;
  api_base?: string;
  auth_source?: 'auto' | 'gh_cli' | 'vault' | string;
  enabled?: boolean;
  poll_interval_sec?: number;
  capture_notifications?: boolean;
  capture_authored_prs?: boolean;
  capture_review_requests?: boolean;
  capture_ci_events?: boolean;
  capture_branches?: boolean;
  watched_repos?: string[];
  ignored_repos?: string[];
  mark_read_on_github?: boolean;
}

export interface GitHubCICheck {
  name: string;
  status?: 'completed' | 'in_progress' | 'queued' | string;
  conclusion?:
    | 'success'
    | 'failure'
    | 'pending'
    | 'skipped'
    | 'neutral'
    | 'cancelled'
    | 'timed_out'
    | 'action_required'
    | 'error'
    | string;
  details_url?: string;
  title?: string;
  started_at?: string;
  completed_at?: string;
  duration_sec?: number;
}

export interface GitHubThreadMeta {
  repo_full_name?: string;
  subject_type?: 'PullRequest' | 'Issue' | 'Branch' | string;
  number?: number;
  title?: string;
  state?: 'open' | 'closed' | 'merged' | 'active' | string;
  draft?: boolean;
  author_login?: string;
  is_authored_by_me?: boolean;
  head_branch?: string;
  base_branch?: string;
  head_sha?: string;
  ci_status?: 'success' | 'failure' | 'pending' | '' | string;
  review_decision?:
    | 'APPROVED'
    | 'CHANGES_REQUESTED'
    | 'COMMENTED'
    | 'REVIEW_REQUIRED'
    | ''
    | string;
  reason?: string;
  notification_id?: string;
  updated_at?: string;
  html_url?: string;
  merged_at?: string;
  ci_total_count?: number;
  ci_passed_count?: number;
  ci_failed_count?: number;
  ci_pending_count?: number;
  ci_checks?: GitHubCICheck[];
}

export type BrainWorkspacePhase =
  | 'provisioning'
  | 'running'
  | 'needs_human'
  | 'ready_for_review'
  | 'completed'
  | 'failed'
  | 'environment_ready'
  | 'hibernated'
  | 'inactive';

export interface BrainWorkspaceLiveStatus {
  thread_id: string;
  project_id?: string;
  project_slug: string;
  environment_id: string;
  environment_name?: string;
  environment_state?: string;
  branch?: string;
  run_id?: string;
  run_title?: string;
  run_state?: string;
  cli_adapter?: string;
  takeover_active?: boolean;
  pending_human_question?: string;
  pr_url?: string;
  phase: BrainWorkspacePhase;
  is_active: boolean;
  is_working: boolean;
  activity_summary?: string;
  started_at?: string;
  updated_at?: string;
  finished_at?: string;
}

export interface IncomingThread {
  id: string;
  source?: 'slack' | 'github';
  profile: string;
  workspace_id: string;
  workspace_name: string;
  channel_id: string;
  channel_name: string;
  channel_kind: ThreadChannelKind;
  thread_ts: string;
  is_actual_thread: boolean;
  capture_reason: string;
  mentions_self: boolean;
  participant_names: string[];
  last_author_id: string;
  last_author_name: string;
  first_message_ts: string;
  last_message_ts: string;
  preview_text: string;
  message_count: number;
  unread_count: number;
  permalink: string;
  first_seen_at: string;
  last_event_at: string;
  cursor?: string;
  hydrated_at?: string;
  pending_oversee_count?: number;
  failed_action_count?: number;
  brain_status?: BrainThreadStatus;
  linked_environment_id?: string;
  linked_project_slug?: string;
  linked_run_id?: string;
  workspace_status?: BrainWorkspaceLiveStatus | null;
  github?: GitHubThreadMeta;
}

export interface ThreadMessage {
  id: number;
  thread_id: string;
  profile: string;
  channel_id: string;
  message_ts: string;
  thread_ts: string;
  author_id: string;
  author_name: string;
  is_self: boolean;
  is_bot: boolean;
  raw_text: string;
  rendered_text: string;
  files: SlackFileMeta[];
  attachments: SlackAttachmentMeta[];
  reactions: SlackReaction[];
  source: string;
  message_time: string;
  created_at: string;
}

export interface HarnessStatus {
  id: string;
  label?: string;
  protocol?: string;
  installed: boolean;
  binary_path?: string;
  auth_source?: string;
  ready: boolean;
  models?: string[];
}

export interface BrainConfig {
  live_enabled: boolean;
  brain_dir: string;
  jev_base_url: string;
  typesafe_key_configured: boolean;
  pending_oversee_total: number;
  harnesses: HarnessStatus[];
}

export interface UpdateBrainConfigPatch {
  live_enabled?: boolean;
  jev_base_url?: string;
}

export interface ContextDoc {
  filename: string;
  title: string;
  content: string;
  updated_at: string;
}

export interface AgentSpec {
  id: string;
  name: string;
  harness: string;
  model?: string;
  workdir?: string;
  max_turns?: number;
  timeout_sec?: number;
  context_files?: string[];
  system_prompt: string;
  raw_yaml?: string;
}

export type BrainNodeType =
  | 'trigger'
  | 'context'
  | 'classifier'
  | 'gate'
  | 'agent'
  | 'litchi_workspace'
  | 'outbox';

export interface NodePosition {
  x: number;
  y: number;
}

export interface QuestionSpec {
  type: 'noul' | 'choice' | 'score' | string;
  instructions: string;
  criteria?: Record<string, string> | string[];
}

export interface GateCondition {
  signal: string;
  op: '>=' | '>' | '<=' | '<' | '==' | '!=' | string;
  value: number | string | boolean;
}

export interface NodeSpec {
  id: string;
  type: BrainNodeType;
  label: string;
  position: NodePosition;
  config: Record<string, unknown>;
}

export interface EdgeSpec {
  id: string;
  from: string;
  to: string;
  label?: string;
}

export interface FlowSpec {
  id: string;
  name: string;
  description?: string;
  enabled: boolean;
  priority: number;
  nodes: NodeSpec[];
  edges: EdgeSpec[];
  raw_yaml?: string;
  updated_at?: string;
}

export interface NodeTrace {
  node_id: string;
  node_type: string;
  label: string;
  status: 'activated' | 'inhibited' | 'skipped' | 'error' | string;
  duration_ms: number;
  summary?: string;
  input?: Record<string, unknown>;
  signals?: Record<string, unknown>;
  output?: Record<string, unknown>;
  error?: string;
}

export interface FlowRun {
  id: string;
  thread_id: string;
  message_ts?: string;
  flow_id: string;
  flow_name: string;
  mode: 'live' | 'dry_run' | string;
  trigger_source?: string;
  status: string;
  signals?: Record<string, unknown>;
  node_traces: NodeTrace[];
  duration_ms: number;
  error?: string;
  created_at: string;
}

export type ActionItemKind =
  | 'slack_reply'
  | 'slack_reaction'
  | 'slack_outreach'
  | 'github_comment'
  | 'memory_fact'
  | 'litchi_workspace'
  | 'organize'
  | 'followup_watch'
  | 'resolve_items'
  | string;

export type ActionItemStatus =
  | 'pending_oversee'
  | 'approved'
  | 'executing'
  | 'executed'
  | 'rejected'
  | 'superseded'
  | 'resolved'
  | 'failed'
  | string;

export interface ActionItem {
  id: string;
  thread_id: string;
  flow_run_id?: string;
  source_node_id?: string;
  kind: ActionItemKind;
  policy: 'oversee' | 'auto' | string;
  status: ActionItemStatus;
  title: string;
  rationale?: string;
  confidence?: number;
  blast_radius?: number;
  payload: Record<string, unknown>;
  final_payload?: Record<string, unknown>;
  result?: Record<string, unknown>;
  due_at?: string | null;
  created_at: string;
  updated_at: string;
}

export interface ThreadWorkspace {
  thread_id: string;
  project_id?: string;
  project_slug: string;
  environment_id: string;
  last_run_id?: string;
  created_at?: string;
  updated_at?: string;
}

export interface CalibrationCase {
  id: string;
  thread_id: string;
  message_ts?: string;
  flow_id: string;
  action_item_id?: string;
  verdict: 'edited' | 'rejected' | 'manual_note' | string;
  expected_behavior: string;
  rule_added?: string;
  messages_snapshot: ThreadMessage[];
  created_at: string;
}

export interface ThreadDetailResponse {
  thread: IncomingThread;
  messages: ThreadMessage[];
  removed_thread_ids?: string[];
  latest_run?: FlowRun | null;
  actions?: ActionItem[];
  workspace?: ThreadWorkspace | null;
  workspace_status?: BrainWorkspaceLiveStatus | null;
}

export interface ThreadListResponse {
  threads: IncomingThread[];
  has_more: boolean;
  next_cursor?: string;
  unread_total: number;
  pending_oversee_total?: number;
  active_workspaces_total?: number;
}

export interface DeleteThreadResponse {
  ok: boolean;
  deleted_id: string;
  unread_total: number;
  pending_oversee_total: number;
  active_workspaces_total?: number;
}

export interface SimulateTestInput {
  source?: 'slack' | 'github';
  channel_name?: string;
  channel_kind?: ThreadChannelKind;
  author_name?: string;
  text: string;
  mentions_self?: boolean;
}

export interface SimulateFlowRequest {
  flow_id?: string;
  flow?: FlowSpec;
  raw_yaml?: string;
  thread_id?: string;
  calibration_case_id?: string;
  test_input?: SimulateTestInput;
  run_agents?: boolean;
}

export interface SimulateFlowResponse {
  run: FlowRun;
  proposed_actions: ActionItem[];
}

export interface GetRunResponse {
  run: FlowRun;
  actions: ActionItem[];
}

export interface ProcessThreadResponse {
  run: FlowRun;
  actions: ActionItem[];
  workspace?: ThreadWorkspace | null;
  workspace_status?: BrainWorkspaceLiveStatus | null;
  active_workspaces_total?: number;
}

export interface ListActionsResponse {
  actions: ActionItem[];
  pending_oversee_total: number;
}

export interface ApproveActionRequest {
  payload?: Record<string, unknown>;
  calibration_note?: string;
  append_rule?: boolean;
}

export interface ApproveActionResponse {
  action: ActionItem;
  workspace?: ThreadWorkspace | null;
  workspace_status?: BrainWorkspaceLiveStatus | null;
  calibration_case?: CalibrationCase | null;
  pending_oversee_total?: number;
  active_workspaces_total?: number;
}

export interface SendWorkspaceFollowupRequest {
  message?: string;
  prompt?: string;
  cli_adapter?: string;
  project_id?: string;
}

export interface SendWorkspaceFollowupResponse {
  ok: boolean;
  mode: string;
  environment_id: string;
  run_id?: string;
  workspace?: ThreadWorkspace | null;
  workspace_status?: BrainWorkspaceLiveStatus;
  active_workspaces_total?: number;
}

export interface DeleteThreadWorkspaceResponse {
  ok: boolean;
  deleted_environment_id?: string;
  active_workspaces_total?: number;
}

export interface PostGitHubCommentRequest {
  body: string;
  in_reply_to_comment_id?: number;
}

export interface RejectActionRequest {
  reason?: string;
  expected_behavior?: string;
  append_rule?: boolean;
  dismiss_only?: boolean;
}

export interface RejectActionResponse {
  action: ActionItem;
  calibration_case?: CalibrationCase | null;
  pending_oversee_total?: number;
}

export interface BrainProjectOption {
  id: string;
  slug?: string;
  name: string;
  repo_url?: string;
  repos?: Array<{ url?: string }>;
}

export interface BrainDraftDiff {
  added_node_ids?: string[];
  updated_node_ids?: string[];
  removed_node_ids?: string[];
  added_edge_ids?: string[];
  removed_edge_ids?: string[];
  summary?: string;
}

export interface BrainWorkspaceMutation {
  kind: 'agent' | 'context';
  target_id: string;
  action?: 'created' | 'updated' | 'deleted' | 'reverted' | string;
  summary?: string;
  previous_content?: string;
  result_content?: string;
  reverted?: boolean;
  agent?: AgentSpec;
  context_doc?: ContextDoc;
}

export interface BrainChatToolCall {
  id?: string;
  call_id?: string;
  name?: string;
  tool_name?: string;
  status?: 'running' | 'completed' | 'error' | string;
  input?: unknown;
  output?: unknown;
  content?: unknown;
  is_error?: boolean;
  error?: string;
}

export type BrainChatSessionStatus = 'idle' | 'running' | 'stopped' | 'error' | string;

export interface BrainChatSession {
  id: string;
  flow_id?: string;
  flow_run_id?: string;
  title: string;
  harness: string;
  model?: string;
  status: BrainChatSessionStatus;
  external_session_id?: string;
  draft_flow?: FlowSpec;
  draft_rev?: number;
  last_error?: string;
  created_at: string;
  updated_at: string;
}

export type BrainChatRole = 'user' | 'assistant' | 'system' | string;

export interface BrainChatMessage {
  id: string;
  session_id: string;
  role: BrainChatRole;
  content: string;
  thought?: string;
  tool_calls?: BrainChatToolCall[];
  draft_diff?: BrainDraftDiff;
  workspace_mutations?: BrainWorkspaceMutation[];
  status?: string;
  error?: string;
  created_at: string;
}

export type BrainChatStreamEventType =
  | 'turn_started'
  | 'assistant_delta'
  | 'thought_delta'
  | 'tool_call'
  | 'tool_result'
  | 'draft_updated'
  | 'workspace_mutated'
  | 'simulation_completed'
  | 'session_deleted'
  | 'turn_complete'
  | 'error';

export interface BrainChatStreamEvent {
  session_id: string;
  flow_id?: string;
  message_id?: string;
  type: BrainChatStreamEventType;
  delta?: string;
  tool_call?: BrainChatToolCall;
  draft_flow?: FlowSpec;
  draft_diff?: BrainDraftDiff;
  workspace_mutation?: BrainWorkspaceMutation;
  simulation?: {
    run: FlowRun;
    proposed_actions: ActionItem[];
  };
  message?: BrainChatMessage;
  session?: BrainChatSession;
  error?: string;
}

export interface BrainStreamEnvelope {
  kind:
    | 'subscribed'
    | 'slack_status'
    | 'github_status'
    | 'thread_upsert'
    | 'thread_updated'
    | 'thread_deleted'
    | 'threads_read'
    | 'threads_cleared'
    | 'flow_run'
    | 'action_item_upsert'
    | 'workspace_updated'
    | 'brain_config'
    | 'chat_event';
  profile?: string;
  status?: SlackStatusResponse;
  github_status?: GitHubStatusResponse;
  thread_id?: string;
  thread?: IncomingThread;
  workspace?: ThreadWorkspace | null;
  messages?: ThreadMessage[];
  removed_thread_ids?: string[];
  stage?: 'ws' | 'hydrated' | 'sync';
  unread_total?: number;
  pending_oversee_total?: number;
  active_workspaces_total?: number;
  workspace_status?: BrainWorkspaceLiveStatus | null;
  flow_run?: FlowRun;
  action_item?: ActionItem;
  brain_config?: BrainConfig;
  chat_event?: BrainChatStreamEvent;
}
