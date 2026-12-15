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

export type FeedKindFilter = 'all' | 'unread' | 'mentions' | 'channels' | 'dms';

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

export interface IncomingThread {
  id: string;
  profile: string;
  workspace_id: string;
  workspace_name: string;
  channel_id: string;
  channel_name: string;
  channel_kind: SlackChannelKind;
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

export interface ThreadDetailResponse {
  thread: IncomingThread;
  messages: ThreadMessage[];
  removed_thread_ids?: string[];
}

export interface ThreadListResponse {
  threads: IncomingThread[];
  has_more: boolean;
  next_cursor?: string;
  unread_total: number;
}

export interface BrainStreamEnvelope {
  kind:
    | 'subscribed'
    | 'slack_status'
    | 'thread_upsert'
    | 'threads_read'
    | 'threads_cleared';
  profile?: string;
  status?: SlackStatusResponse;
  thread?: IncomingThread;
  messages?: ThreadMessage[];
  removed_thread_ids?: string[];
  stage?: 'ws' | 'hydrated' | 'sync';
  unread_total: number;
}
