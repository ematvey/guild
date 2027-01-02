// The REST data-transfer types, hand-written from protocol/rest.schema.json.
// The schema is the contract. Presence follows it exactly: an optional field
// is `field?: T`; an always-serialized nullable field is `field: T | null`;
// an always-serialized plain field is `field: T`.
//
// `Json` is any JSON value. It is `unknown` on purpose: the value is opaque,
// and the reader narrows it.

/** Any JSON value. serde_json::Value in Rust. */
export type Json = unknown;

/** Coarse tool category the UI renders natively. */
export type ToolKind = "web_search" | "web_browse" | "generic";

/** One tool invocation requested by the model. */
export interface ToolCall {
  id: string;
  name: string;
  /** A JSON value, not a string. The raw string lives on `Block`. */
  arguments: Json;
}

/** A question in an Agent's request for Member input. */
export interface ThreadQuestion {
  question: string;
  choices: string[];
  multiple: boolean;
}

/** One durable thread event. */
export type ThreadEvent =
  | {
      type: "user_message";
      content: string;
      attachments: MessageAttachment[];
      queued?: boolean;
      mode?: string;
    }
  | { type: "system_message"; content: string }
  | { type: "context_message"; source: string; digest: string; content: string }
  | {
      type: "assistant_message";
      turn: number;
      step: number;
      blocks: Block[];
      usage: UsagePayload;
      model: string;
      /** Files this turn attached to the message (send_file). Omitted when
       *  empty. */
      attachments?: MessageAttachment[];
      interrupted?: boolean;
      error?: string;
      /** The message was posted into the thread outside a run (a Routine's
       *  `send_message`): a message of its own, not a step of a turn. */
      posted?: boolean;
    }
  | {
      type: "tool_result";
      turn: number;
      step: number;
      call_id: string;
      name: string;
      content: string;
      is_error: boolean;
      meta?: Json | null;
      images?: string[];
      kind?: ToolKind;
      /** The spilled artifact for an oversized result. */
      artifact_id?: string;
    }
  | {
      type: "compaction";
      summary: string;
      tokens_before?: number;
      keep_last?: number;
      model?: string;
      reason?: string;
      usage?: UsagePayload;
    }
  | {
      type: "session_restored";
      summary: string;
    }
  | {
      type: "approval_request";
      call_id: string;
      name: string;
      arguments: string;
      summary?: string;
      subagent_run_id?: string;
      child_chat_id?: string;
      judge?: JudgeVerdict;
      asked_by?: string;
    }
  | {
      type: "approval_decision";
      call_id: string;
      approved: boolean;
      reason?: string;
      expired?: boolean;
    }
  | { type: "question_request"; request_id: string; questions: ThreadQuestion[]; asked_by?: string }
  | { type: "question_answer"; request_id: string; answers: string[][] }
  | { type: "turn_error"; message: string }
  | {
      type: "child_spawned";
      thread_id: string;
      run_id: string;
      chat_id: string;
      agent_name: string;
      title: string;
      status: string;
      task: string;
    }
  | {
      type: "child_result";
      thread_id: string;
      run_id: string;
      chat_id: string;
      agent_name: string;
      title: string;
      status: string;
      started_at?: string;
      reason?: string;
      final_text: string;
      attachments: MessageAttachment[];
    }
  | { type: "child_closed"; thread_id: string };

/** One persisted thread event as the store returns it: the durable log row
 *  that the member socket and the thread reads carry. */
export interface ThreadEventRow {
  id: string;
  chat_id: string;
  /** Monotonic per chat. The client's watermark. */
  seq: number;
  event: ThreadEvent;
  created_at: string;
}

/** One node of a chat's thread subtree, with its latest run status. */
export interface SubagentNode {
  thread_id: string;
  chat_id: string;
  /** Always serialized. null for a top-level thread. */
  parent_thread_id: string | null;
  agent_name: string;
  title: string;
  depth: number;
  /** Always serialized. null before the thread's first run. */
  status: string | null;
  run_id?: string;
  role?: string;
  mode?: string;
  run_status?: string;
  child_chat_id?: string;
  prompt?: string;
  result_summary?: string;
  error_message?: string;
  started_at?: string;
  finished_at?: string;
  created_at?: string;
  total_children?: number;
  hidden_completed_count?: number;
}

/** One org-scoped event row, as the `org_event` frame carries it. */
export interface EventRow {
  id: string;
  org_id: string;
  /** Selects the payload shape. */
  kind: string;
  /** Opaque here: the shape depends on `kind`. */
  payload: Json;
  created_at: string;
}

// ---------------------------------------------------------------------------
// Agents, the thread tree and the skill catalog: the rows the agent, run,
// routine, chat-tree and skill-catalog socket frames carry.
// ---------------------------------------------------------------------------

// `team` is retired: the server never writes it, and a client that still
// knows it renders it. It leaves the enum when no shipped client predates
// 0.6.86.
// coherence:seam owner=@maintainer until=2027-06-01 reason="shipped clients carry the team visibility"
export type AgentVisibility = "private" | "team" | "org";
export type AgentStatus = "active" | "archived" | "deleting" | "deleted";
export type AgentRunStatus = "queued" | "running" | "succeeded" | "failed" | "silent" | "skipped" | "cancelled";
export type AgentTrigger = "message" | "routine" | "manual" | "delegation";

/** One persistent agent as its viewers see it. */
export interface Agent {
  id: string;
  org_id: string;
  owner_user_id: string;
  /** The owner's display name or email. */
  owner_label: string | null;
  owner_email: string | null;
  owner_avatar_url: string | null;
  name: string;
  /** What the agent is for; at most 500 characters. */
  description: string;
  model: string;
  /** The org's display name for the model; null falls back to the id. */
  model_alias: string | null;
  tools: string[];
  tools_mode: "selected" | "all";
  /** Replies may carry Generated UI (`openui` blocks) the client renders
   *  as components. */
  generative_ui: boolean;
  visibility: AgentVisibility;
  /** The agent's sandbox budget. */
  resources: Json;
  status: AgentStatus;
  /** The user's personal agent: always private, never deleted. */
  is_personal: boolean;
  /** The viewer manages this agent: the owner, an admin, or an `edit` entry.
   *  False on rows built for the whole org. */
  can_manage: boolean;
  /** Teams granted this agent, at any level. */
  team_ids: string[];
  deleted_at: string | null;
  purge_after: string | null;
  created_at: string;
  updated_at: string;
}

/** A tool's risk class: read < write < admin. */
export type ToolClass = "read" | "write" | "admin";

/** One durable transcript step in a Run detail. */
export interface AgentRunStep {
  kind: string;
  name?: string | null;
  status?: string | null;
  detail?: string | null;
  at?: string | null;
  call_id?: string | null;
  is_error?: boolean | null;
}

/** Number of messages in the newest Activity Conversation page. */
export const ACTIVITY_CONVERSATION_PAGE = 200;

export interface ConversationOwner {
  id: string;
  email: string;
  display_name: string | null;
  avatar_url?: string | null;
}

export interface ConversationAgent {
  id: string;
  name: string;
}

export interface ConversationThread {
  id: string;
  /** The chat journal that holds the thread's transcript. */
  chat_id: string;
  type: string;
  parent_thread_id: string | null;
  parent_chat_id: string | null;
  parent_title: string | null;
}

export interface ConversationRow {
  internal?: boolean;
  id: string;
  title: string | null;
  owner: ConversationOwner;
  agent: ConversationAgent | null;
  thread: ConversationThread | null;
  created_at: string;
  last_activity_at: string;
  messages: number;
  runs: number;
  open_runs: number;
  failed_runs: number;
  archived: boolean;
  deleted: boolean;
}

export type ActivityPeriod = "24h" | "7d" | "30d";
export const ACTIVITY_LIST_PAGE = 50;
export const ACTIVITY_LIST_MAX = 5000;

export interface ActivityListQuery {
  period: ActivityPeriod;
  query: string;
  background: boolean;
  agent_id?: string;
  limit: number;
}

export interface ActivityConversationRow {
  internal?: boolean;
  id: string;
  title: string | null;
  owner: ConversationOwner;
  agent: ConversationAgent | null;
  thread: ConversationThread | null;
  created_at: string;
  last_activity_at: string;
  messages: number;
  runs: number;
  open_runs: number;
  failed_runs: number;
  archived: boolean;
  deleted: boolean;
  tokens_in: number;
  tokens_out: number;
  cost_usd: number;
  errors: number;
  calls: number;
  tool_calls: number;
}

export interface ConversationRunRow {
  id: string;
  agent_id: string | null;
  agent_name: string;
  trigger: string;
  status: string;
  summary: string;
  error_message: string;
  tokens: number;
  started_at: string;
  finished_at: string | null;
}

export interface ConversationMessageItem {
  kind: "message";
  seq: number;
  role: "user" | "assistant" | "system" | "error" | "compaction";
  text: string;
  ts: string;
}

export interface ConversationRunItem {
  kind: "run";
  ts: string;
  run: ConversationRunRow;
  /** The user message that started the run, when the page holds it. */
  trigger: string | null;
  steps: number;
  call_count: number;
  tool_count: number;
  /** True when an assistant message inside the run window follows the row. */
  reply: boolean;
}

export type ConversationMessageRow = Omit<ConversationMessageItem, "kind">;

export type ConversationItem = ConversationMessageItem | ConversationRunItem;

export interface ConversationSnapshot {
  related_threads?: { id: string; title: string | null; internal: boolean }[];
  conversation: ConversationRow;
  /** Messages for the Control Center bundle and the desktop client. */
  items: (ConversationMessageItem | ConversationRunItem)[];
  events: ThreadEventRow[];
  /** True when an older page of messages exists. */
  has_more: boolean;
}

/** One agent run. `agent_name` and `routine_name` are joined display names. */
export interface AgentRun {
  /** The Run belongs to a background Thread visible in admin Activity. */
  internal?: boolean;
  id: string;
  agent_id: string | null;
  chat_id?: string | null;
  kagent_agent?: string | null;
  user_id: string | null;
  thread_id: string | null;
  routine_id: string | null;
  parent_run_id: string | null;
  delegate_agent_id: string | null;
  depth: number;
  trigger: AgentTrigger;
  status: AgentRunStatus;
  summary: string | null;
  error_code: string | null;
  error_message: string | null;
  error_step: string | null;
  tokens: number;
  started_at: string | null;
  finished_at: string | null;
  created_at: string;
  agent_name: string | null;
  routine_name: string | null;
  /** Model calls the run made; present on a finished run's `agent_run` frame. */
  call_count?: number;
  /** Tool calls the run made; present on a finished run's `agent_run` frame. */
  tool_count?: number;
}

/** One of the caller's threads with an agent, with its chat's flags. */
export interface AgentThread {
  id: string;
  agent_id: string;
  user_id: string;
  /** The chat journal that holds the thread's transcript. */
  chat_id: string;
  title: string;
  title_locked: boolean;
  type: ThreadType;
  /** False for every thread. The wire keeps the field for clients built
   *  before a thread stopped being its agent's default. */
  is_default: boolean;
  parent_thread_id: string | null;
  /** The run thread this one was opened from, when an agent delivered it. */
  origin_thread_id: string | null;
  depth: number;
  closed_at: string | null;
  created_at: string;
  last_activity_at: string;
  archived: boolean;
  deleted: boolean;
}

/** One routine of an agent with its newest run. */
export interface AgentRoutine {
  id: string;
  agent_id: string;
  owner_user_id?: string | null;
  delivery_chat_id?: string | null;
  profile_id?: string | null;
  created_by_user_id: string | null;
  name: string;
  kind: "cron" | "once";
  /** The cron expression; null for a one-shot routine. */
  schedule: string | null;
  timezone: string;
  run_at: string | null;
  prompt: string;
  context: "isolated";
  /** Where a run's send_message lands: `thread` appends to the routine's one
   *  conversation per user; `new_chat` opens a conversation per message. */
  delivery: "thread" | "new_chat";
  schedule_managed_by?: "kagent";
  enabled: boolean;
  consecutive_failures?: number;
  last_failure_at?: string | null;
  auto_paused_at?: string | null;
  next_run_at: string | null;
  created_at: string;
  updated_at: string;
  /** The routine's newest run; null before the first. */
  last_run: AgentRun | null;
}

/** A chat the tree header links to: the parent or the origin thread. */
export interface ChatTreeLink {
  chat_id: string;
  title: string;
}

/** One chat's place in the thread tree. A chat with no thread row is a
 *  plain user chat. */
export interface ChatTree {
  chat_id: string;
  type: ThreadType;
  title: string;
  agent_id: string | null;
  agent_name: string | null;
  /** The thread's latest run status; null before its first run. */
  status: string | null;
  depth: number;
  parent: ChatTreeLink | null;
  origin: ChatTreeLink | null;
  archived: boolean;
  deleted: boolean;
  /** The receiving user owns the chat and may write to it; false for a
   *  chat an admin reads. */
  own: boolean;
}

/** The owner a skill is listed under: a user or a team. */
export interface SkillOwner {
  kind: "user" | "team";
  id: string;
  /** A user's display name or email; a team's name. */
  label: string;
  /** The owner user's avatar; null for teams and unset avatars. */
  avatar_url: string | null;
}

/** One entry of the org skill catalog. */
/** One parameter a page may pass to an App's data function. */
export interface AppParam {
  type: "string" | "number" | "integer" | "boolean";
  description?: string;
  enum?: (string | number)[];
  default?: string | number | boolean;
  required?: boolean;
  max_length?: number;
  minimum?: number;
  maximum?: number;
}

/** One named data function of an App: one Integration tool with fixed
 *  arguments and `{"$param": name}` holes. */
export interface AppFunction {
  name: string;
  description: string;
  integration: string;
  tool: string;
  args: { [key: string]: Json };
  params: { [name: string]: AppParam };
  /// What this call can do, when the tool's class cannot say it: a raw
  /// `<slug>_api` tool is class write because the whole API is, and one fixed
  /// request inside it may only read. Absent means the tool's class.
  class?: "read" | "write" | "admin";
}

/** Who one entry of an item's access list names, and at which level. */
export type AccessSubjectKind = "org" | "team" | "user";
export type AccessLevel = "read" | "edit";

/** One entry of an Agent's or an App's access list. `subject_id` is null for
 *  the org entry. */
export interface AccessEntry {
  subject_kind: AccessSubjectKind;
  subject_id: string | null;
  subject_label: string;
  subject_email?: string | null;
  subject_avatar_url?: string | null;
  level: AccessLevel;
}

/** An item's access list as the viewer may read it. */
export interface AccessList {
  entries: AccessEntry[];
  can_edit: boolean;
}

/** One member an access picker offers. */
export interface AccessPerson {
  id: string;
  label: string;
  email?: string;
  avatar_url: string | null;
}

/** One team an access picker offers. */
export interface AccessTeam {
  id: string;
  label: string;
}

/** One App as lists carry it: everything but the page. */
export interface App {
  id: string;
  org_id: string;
  owner_user_id: string;
  owner_label: string;
  /** The owner user's avatar; null when unset. */
  owner_avatar_url: string | null;
  agent_id: string | null;
  agent_name: string | null;
  chat_id: string | null;
  name: string;
  description: string;
  visibility: "private" | "org";
  /** The viewer manages this app: its owner, an admin, or an `edit` entry. */
  can_edit: boolean;
  version: number;
  functions: AppFunction[];
  created_at: string;
  updated_at: string;
  /** Viewer's computed ability to run this App's safe data functions. */
  access_status?: "ready" | "needs_connection" | "unavailable";
  /** Per-user OAuth integration slugs the viewer must connect to run this App. */
  missing_connections?: string[];
  /** Integration/tool pairs unavailable to the viewer. */
  missing_tools?: string[];
}

/** One personal or org-managed Integration connection status for the signed-in Member. */
export interface MemberConnection {
  integration: string;
  kind: string;
  label: string;
  mode: "per_user_oauth" | "shared";
  auth_method?: "oauth_dcr" | "oauth_static" | "personal_token" | "shared";
  icon_url?: string;
  description?: string;
  required: boolean;
  required_teams?: string[];
  status: "connected" | "not_connected" | "expired" | "error" | "org_managed";
  account_label?: string;
  last_error?: string;
  connected_at?: string | null;
  ceiling: string;
  tool_count: number;
  connection_name?: string;
  connection_label?: string;
  connection_source?: string;
  allow_member_auth?: boolean;
  static_oauth_required?: boolean;
  oauth_configured: boolean;
}

/** One tool reachable by the signed-in Member on a connection. */
export interface MemberConnectionTool {
  name: string;
  description?: string;
  class: string;
  always_ask?: boolean;
}

/** Detailed Member-facing connection view including its resolved tools. */
export interface MemberConnectionDetail extends MemberConnection {
  tools: MemberConnectionTool[];
}

/** Redacted member-facing Execution Profile available in Work pickers. */
export interface WorkProfile {
  sponsor_id?: string;
  sponsor_name?: string;
  id: string;
  org_id: string;
  slug: string;
  label: string;
  description: string;
  harness_id: string;
  model_route: string;
  default_space_ids?: string[];
  runtime_kind?: string;
  session_mode?: string;
  singleton_chat_id?: string;
  can_invoke?: string[];
  external_harness?: string;
  machine_pool?: string;
  dream_enabled?: boolean;
  dream_interval_hours?: number;
  last_dream_at?: string;
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  revision: number;
  created_at: string;
  updated_at: string;
}

/** Full organization Execution Profile registry entry pushed to Control Center admins. */
export interface AdminProfileRow {
  sponsor_id?: string;
  sponsor_name?: string;
  id: string;
  org_id: string;
  slug: string;
  label: string;
  description: string;
  harness_id: string;
  model_route: string;
  default_space_ids?: string[];
  runtime_kind?: string;
  session_mode?: string;
  singleton_chat_id?: string;
  can_invoke?: string[];
  external_harness?: string;
  machine_pool?: string;
  dream_enabled?: boolean;
  dream_interval_hours?: number;
  last_dream_at?: string;
  curator_space_id?: string;
  dream_min_events?: number;
  last_dream_cursor?: string;
  system_prompt: string;
  mcp_policy: Record<string, unknown>;
  egress_profile: Record<string, unknown>;
  hooks_config?: Record<string, unknown> | Record<string, unknown>[] | null;
  subagent_policy: Record<string, unknown>;
  allowed_teams: string[];
  available_in_work: boolean;
  is_default_thread: boolean;
  is_default_routine: boolean;
  revision: number;
  created_at: string;
  updated_at: string;
}

/** Organization integration instance pushed to Control Center admins. */
export interface AdminIntegrationRow {
  org_id: string;
  name: string;
  kind: string;
  label: string;
  mode: string;
  url: string;
  enabled: boolean;
  config: Record<string, unknown>;
  oauth_config?: Record<string, unknown>;
  tool_curation: Record<string, unknown>;
  discovered_tools: Record<string, unknown>[];
  secret_keys?: string[];
  shared_connections: Record<string, unknown>[];
  member_auth: Record<string, unknown>;
  allow_member_auth?: boolean;
  supported_member_auth_modes?: string[];
  auth_summary?: string;
  last_probe_status: string;
  last_probe_error?: string;
  last_probed_at?: string | null;
  updated_at: string;
}

/** Sanitized Hosted LLM Gateway upstream provider pushed to Control Center admins. */
export interface AdminLLMProviderRow {
  id: string;
  org_id: string;
  provider: string;
  protocol: string;
  base_url: string;
  has_key: boolean;
  created_at: string;
  updated_at: string;
}

/** Hosted LLM Gateway model route pushed to Control Center admins. */
export interface AdminLLMModelRouteRow {
  org_id: string;
  model: string;
  original_model?: string;
  alias: string;
  upstream_model: string;
  provider: string;
  enabled: boolean;
  context_window: number;
  price_per_mtok_in_usd: number;
  price_per_mtok_out_usd: number;
  monthly_spend_limit_usd?: number | null;
  reasoning: boolean;
  modalities: string[];
  max_output_tokens?: number | null;
  temperature?: number | null;
}

/** Sanitized upstream OIDC/SAML identity provider pushed to Control Center admins. */
export interface AdminAuthProviderRow {
  id: string;
  org_id: string;
  slug: string;
  name: string;
  protocol: string;
  enabled: boolean;
  is_default: boolean;
  source: string;
  config: Record<string, unknown>;
  has_secret: boolean;
  created_at: string;
  updated_at: string;
}

/** Sanitized SCIM 2.0 bearer token metadata pushed to Control Center admins. */
export interface AdminSCIMTokenRow {
  id: string;
  org_id: string;
  name: string;
  token_prefix: string;
  created_by?: string | null;
  last_used_at?: string | null;
  expires_at?: string | null;
  revoked_at?: string | null;
  created_at: string;
}

/** Discovered runtime capabilities cached for a Substrate Harness. */
export interface HarnessCapabilities {
  harness_id?: string;
  harness_version?: string;
  supports_thinking: boolean;
  supports_compaction: boolean;
  compaction_command?: string;
  supports_steering: boolean;
  supports_approvals: boolean;
  supports_ask_user: boolean;
  supports_subagents: boolean;
  context_window_tokens?: number;
  supported_protocols?: string[];
}

/** Containerized Substrate Harness registry entry pushed to Control Center admins. */
export interface HarnessRow {
  id: string;
  org_id?: string | null;
  slug: string;
  label: string;
  description: string;
  image_ref: string;
  capabilities: HarnessCapabilities;
  default_cpu_millicores: number;
  default_memory_bytes: number;
  snapshot_fidelity: string;
  wakeup_probe_port: number;
  wakeup_probe_path: string;
  worker_pool: string;
  idle_timeout_seconds: number;
  default_env: Record<string, string>;
  builtin: boolean;
  enabled: boolean;
  created_at: string;
  updated_at: string;
}

/** One blocking tool in an App owner's Team access simulation. */
export interface ToolCheckFailure {
  integration: string;
  tool: string;
  reason: string;
}

/** One Keycloak Team's simulated ability to run an App's safe data functions. */
export interface TeamAppSimulation {
  team_id: string;
  team_name: string;
  member_count: number;
  status: "ready" | "requires_user_connection" | "blocked";
  required_connections: string[];
  blocking_tools: ToolCheckFailure[];
}

export interface SkillCatalogItem {
  slug: string;
  description: string;
  latest_version: string | null;
  owner: SkillOwner | null;
  maintainer_gated: boolean;
  installs: number;
  /** Installs that follow or pin the latest version. */
  installs_latest: number;
  tombstoned: boolean;
}

/** The caller's install record for one skill. */
export interface SkillInstall {
  slug: string;
  /** The pinned version; null follows the latest. */
  pinned_version: string | null;
  installed_at: string;
}

/** One typed block inside an assistant thread event, in stream order. */
export type Block =
  | { type: "text"; text: string }
  | { type: "reasoning"; text: string }
  | {
      type: "tool_call";
      id: string;
      name: string;
      /** The RAW JSON string exactly as the model produced it. */
      arguments: string;
    };

/** The approval judge's verdict on one gated tool call. */
export interface JudgeVerdict {
  approve: boolean;
  reason?: string;
  /** Judge round-trip time in milliseconds. */
  ms?: number;
}

/** A file attached to a user turn. */
export interface MessageAttachment {
  id: string;
  filename: string;
  content_type: string;
  size_bytes: number;
  /** `image`, `audio`, `video` or `document`. */
  modality: string;
}

/** Token accounting on an assistant thread event. */
export interface UsagePayload {
  tokens_in?: number;
  tokens_out?: number;
  cost_usd?: number;
}

/** A declared callable tool, with JSON Schema parameters. */
export interface ToolSpec {
  name: string;
  description: string;
  parameters: Json;
  kind: ToolKind;
}

/** One model-facing message on the request and reply path. */
export interface Message {
  role: string;
  content: string;
  images?: string[];
  audio?: MessageAudio[];
  tool_calls?: ToolCall[];
  tool_call_id?: string;
  reasoning?: string;
}

/** One audio part on a user turn (OpenAI `input_audio` contract). */
export interface MessageAudio {
  /** Raw base64, no `data:` prefix. */
  data: string;
  /** `wav` or `mp3`. */
  format: string;
}

/** One project: a workstream grouping private Threads, linked Spaces, per-Member local folders, and standing instructions. */
export interface Project {
  pinned_at?: string;
  pin_rank?: number;
  id: string;
  name: string;
  /** Legacy field, always empty: Projects do not bind a Machine folder. */
  folder: string;
  /** Legacy field, always empty: Projects do not bind a Machine. */
  machine_id: string;
  /** Legacy field, always null. */
  machine_label: string | null;
  /** Legacy field, omitted. */
  space_id?: string | null;
  /** Short project summary. Omitted when empty. */
  description?: string;
  /** Standing instructions injected into every Turn in this Project. Omitted when empty. */
  instructions?: string;
  visibility?: "private" | "org";
  access_level?: "owner" | "edit" | "read";
  can_manage?: boolean;
  shared?: boolean;
  share_summary?: string;
  member_count?: number;
  doc_count?: number;
  linked_space_count?: number;
  linked_spaces?: LinkedProjectSpace[];
  local_folder_count?: number;
  local_folders?: LocalProjectFolder[];
  chat_count?: number;
  /** RFC 3339 timestamp. */
  created_at: string;
}

/** One standalone Space linked to a Project, visible to the caller under strict Space ACLs. */
export interface LinkedProjectSpace {
  space_id: string;
  name: string;
  description?: string;
  visibility: string;
  document_count: number;
  can_edit: boolean;
  agent_writable: boolean;
  missing_members_count?: number;
  missing_org_wide?: boolean;
  can_share_space?: boolean;
  /** RFC 3339 timestamp. */
  created_at: string;
}

/** One approved local folder on a Member-owned Machine linked to a Project.
 *  Only the owner receives the path and Machine; other Project members see a stub. */
export interface LocalProjectFolder {
  root_id: string;
  owner_user_id: string;
  owner_label: string;
  label: string;
  mine: boolean;
  /** Owner only: the approved folder path. */
  folder?: string;
  /** Owner only: the paired Machine id. */
  machine_id?: string;
  /** Owner only: the paired Machine display name. */
  machine_name?: string;
  /** RFC 3339 timestamp. */
  created_at: string;
}

/** Creates a project. */
export interface CreateProjectRequest {
  /** Omitted or null when unset. */
  name?: string | null;
  description?: string | null;
  instructions?: string | null;
  /** Legacy field; translated to an approved local folder link. */
  folder?: string;
  /** Legacy field; translated to an approved local folder link. */
  machine_id?: string;
  /** Standalone Space IDs to link to the new project at creation time. */
  space_ids?: string[];
  /** Caller-owned approved machine root IDs to link to the new project at creation time. */
  local_folder_root_ids?: string[];
}

/** A registry bundle manifest, shared by the hub and the machines. */
export interface BundleManifest {
  /** `skill`, `mcp` or `integration`. */
  kind: string;
  slug: string;
  version: string;
  description: string;
  dependencies: string[];
  mcp: McpManifest | null;
  auth: AuthManifest | null;
  settings: SettingsManifest | null;
  tools: ToolsManifest | null;
  triggers: TriggerSpec[];
  skills: string[];
}

/** A Streamable-HTTP MCP endpoint. */
export interface McpManifest {
  url: string;
}

/** One admin-facing configuration field. */
export interface FieldSpec {
  name: string;
  /** `string`, `text`, `number`, `boolean` or `secret`. */
  kind: string;
  label: string | null;
  required: boolean;
  default: Json | null;
  help: string | null;
  placeholder: string | null;
  /** Markdown: where an admin gets this value. Omitted when unset. */
  obtain?: string;
}

/** The typed settings schema of an integration. */
export interface SettingsManifest {
  fields: FieldSpec[];
}

/** The auth shape of an integration. */
export interface AuthManifest {
  /** `org_secret`, `org_secret_impersonated` or `per_user_token`. */
  kind: string;
  secret_names: string[];
  identity_key: string;
}

/** Per-tool class declarations from the connector. */
/** One declared tool of a code plugin, as its landing page lists it. */
export interface DeclaredTool {
  name: string;
  /** `read`, `write` or `admin`. */
  class: string;
  description: string;
}

export interface ToolsManifest {
  classes: Record<string, string>;
  /** The declared tools with their descriptions. Omitted when empty. */
  declared?: DeclaredTool[];
}

/** A v1-compatible trigger descriptor. */
export interface TriggerSpec {
  /** `webhook` or `interval`. */
  kind: string;
  name: string | null;
  trigger_config: Json;
  prompt: string;
  model: string;
  allowed_tools: string[] | null;
}

// ---------------------------------------------------------------------------
// HTTP data-transfer types (protocol/rest.schema.json, from api.rs)
// ---------------------------------------------------------------------------

/** One chat row in the sidebar list. */
/** The three kinds of thread. Archiving and deletion are flags, not types. */
export type ThreadType = "user" | "subagent" | "routine";

export interface Chat {
  pinned_at?: string;
  pin_rank?: number;
  /** Persistent Assistant inbox; pinned separately from ordinary Threads. */
  assistant_inbox?: boolean;
  shared_agent_inbox?: boolean;
  id: string;
  org_id: string;
  user_id: string;
  /** Omitted when unset. */
  title?: string;
  created_at: string;
  /** Bound executor machine. Omitted when unset. */
  machine_id?: string;
  machine_label?: string;
  /** A generation is in flight. */
  generating: boolean;
  /** An unseen assistant turn exists. */
  unread: boolean;
  /** This chat or a descendant thread has a queued or running run. */
  working: boolean;
  /** The chat is waiting for an approval or an answer. */
  blocked: boolean;
  /** The latest thread event, falling back to created_at. */
  last_activity_at: string;
  /** Short plain-text excerpt of the latest user or assistant message. */
  last_message_preview?: string;
  /** Author role of `last_message_preview`. */
  last_message_role?: "user" | "assistant";
  /** Omitted when the chat is folderless. */
  project_id?: string;
  project_name?: string;
  project_machine_label?: string;
  /** The bound machine's socket is live now. */
  machine_online: boolean;
  /** What the chat's thread is. A chat with no thread row is a user chat. */
  type: ThreadType;
  /** Internal system/task/swarm/agent-brain thread; never shown in personal sidebar. */
  internal?: boolean;
  /** The user hid the chat from the sidebar; it still resolves. */
  archived: boolean;
  /** The user removed the chat; it drops out of every list. */
  deleted: boolean;
  /** The routine whose output this chat is (the sidebar's routine mark).
   *  Omitted for any other chat, and once the routine is deleted. */
  routine?: ChatRoutine;
}

/** The routine a chat collects output from. */
export interface ChatRoutine {
  id: string;
  name: string;
}

/** The signed-in account. */
export interface UserInfo {
  id: string;
  email: string;
  org_id: string;
  role: string;
  /** Always present. null when unset. */
  display_name: string | null;
  /** Always present. null when unset. */
  avatar_url: string | null;
  /** The first-run guide was dismissed. */
  onboarded: boolean;
}

/** Desktop pairing: the one-time code redeemed for a session. */
export interface PairRequest {
  code: string;
}

/** Desktop pairing answer. */
export interface PairResponse {
  token: string;
  user: UserInfo;
}

/** Mint a pairing code. */
export interface CreatePairingTokenRequest {
  /** Omitted when unset. Default 30, capped server-side. */
  ttl_minutes?: number;
}

/** A freshly minted pairing code. The secret is returned once. */
export interface PairingTokenResponse {
  id: string;
  secret: string;
  expires_at: string;
}

/** A live pairing code, without its secret. */
export interface PairingTokenInfo {
  id: string;
  created_at: string;
  expires_at: string;
}

/** `POST /api/v1/threads` body. */
export interface CreateChatRequest {
  title?: string;
  project_id?: string;
}

/** `PATCH /api/v1/threads/{id}` body. Only present fields change. */
export interface UpdateChatRequest {
  pinned?: boolean;
  title?: string;
  archived?: boolean;
}

/** `PATCH /api/v1/projects/{id}` body. Only present fields change. */
export interface UpdateProjectRequest {
  pinned?: boolean;
  name?: string;
  description?: string;
  instructions?: string;
  /** Legacy field; translated to an approved local folder link. */
  folder?: string;
  /** Legacy field; translated to an approved local folder link. */
  machine_id?: string;
  /** `false` unarchives. */
  archived?: boolean;
}

/** One approved local root folder exposed by a Member-owned paired Machine. */
export interface MachineRoot {
  id: string;
  label: string;
  folder: string;
  created_at: string;
}

/** Discovered external CLI/ACP harness health and available models on a Machine. */
export interface HarnessHealth {
  harness: string;
  display_name?: string;
  installed: boolean;
  binary_path?: string;
  status: string;
  signed_in: boolean;
  models?: string[];
  remaining_pct?: number;
  reset_at?: string;
  account_label?: string;
  error?: string;
}

/** One machine-registry row joined with the hub's live socket state. */
export interface MachineInfo {
  machine_id: string;
  /** Display label; falls back to the device name, then machine_id. */
  name: string;
  /** Hostname reported at connect. */
  device_name?: string;
  os?: string;
  os_version?: string;
  app_version?: string;
  /** Peer address of the last connect. */
  last_ip?: string;
  first_connected_at: string;
  last_connected_at: string;
  last_seen_at: string;
  /** The machine's singleton socket is live now. */
  connected: boolean;
  /** Member-approved local folders accessible on this Machine. */
  roots?: MachineRoot[];
  /** External CLI/ACP harnesses discovered on this Machine. */
  harnesses?: HarnessHealth[];
  /** Timestamp of the most recent harness/hardware telemetry report. */
  telemetry_updated_at?: string;
}

/** `POST /api/v1/threads/{id}/turns` body: the in-app turn submission. */
export interface ChatCompletionRequest {
  kagent_agent_uid?: string;
  /** Stable identity for the committed user-message echo. */
  user_message_id?: string;
  chat_id: string;
  model: string;
  messages: Message[];
  /** Declared tools for this turn. */
  tools?: ToolSpec[];
  system?: string;
  /** The caller can execute machine tools. */
  client_tools: boolean;
  project_id?: string;
  /** Context attachments uploaded beforehand. Omitted when empty. */
  attachment_ids?: string[];
  /** Org workspace directory name for server-side execution. */
  server_workspace?: string;
  /** Client-discovered local-skills index. */
  skills_index?: string;
  /** Client-discovered AGENTS.md chain. */
  agents_md?: string;
  /** `queue` (default) or `stop_and_send`. */
  send_mode?: string;
  /** Spaces or documents referenced in this turn via @mention. Omitted when empty. */
  space_refs?: SpaceRef[];
}

/** One Space visible to the caller, with document counts, indexing state, and effective permissions. */
export interface SpaceSummary {
  id: string;
  org_id: string;
  owner_user_id: string;
  owner_label: string;
  name: string;
  description: string;
  kind?: "standalone" | "project";
  visibility: "private" | "org";
  access_level: "owner" | "admin" | "edit" | "read";
  can_edit: boolean;
  can_delete: boolean;
  can_manage?: boolean;
  can_permanently_delete?: boolean;
  auto_search?: boolean;
  agent_writable?: boolean;
  access_summary?: string;
  document_count: number;
  deleted_document_count?: number;
  indexing_count: number;
  failed_count: number;
  total_size_bytes: number;
  deleted_at?: string | null;
  deleted_by?: string | null;
  deleted_by_name?: string;
  created_at: string;
  updated_at: string;
}

/** One Channel visible to the caller, with unread count, membership count, and effective permissions. */
export interface ChannelSummary {
  id: string;
  name: string;
  topic: string;
  owner_user_id: string;
  owner_label: string;
  visibility: "private" | "shared" | "org";
  access_level: "owner" | "edit" | "read";
  archived: boolean;
  last_seq: number;
  last_message_at: string | null;
  unread_count: number;
  member_count: number;
  created_at: string;
  updated_at: string;
}

/** One S3-backed file attachment uploaded to a Channel. */
export interface ChannelAttachment {
  id: string;
  filename: string;
  content_type: string;
  size_bytes: number;
  url: string;
}

/** One durable message posted in a Channel. */
export interface ChannelMessage {
  id: string;
  channel_id: string;
  seq: number;
  author_user_id: string | null;
  author_profile_id?: string | null;
  author_label: string;
  author_avatar_url: string | null;
  body: string;
  parent_message_id?: string | null;
  reply_count?: number;
  last_reply_at?: string | null;
  attachments?: ChannelAttachment[];
  created_at: string;
}

/** Workflow status slug of one task on a Channel's or Project's shared task board. */
export type ChannelTaskStatus = string;

/** One task on a Channel's or org's shared task board. */
export interface ChannelTask {
  owner_unavailable?: boolean;
  reviewer_unavailable?: boolean;
  owner_user_id?: string;
  owner_label?: string;
  reviewer_user_id?: string;
  reviewer_label?: string;
  id: string;
  task_number?: number;
  task_key?: string;
  board_id?: string | null;
  channel_id: string | null;
  project_id: string | null;
  coordinator_profile_id?: string | null;
  source_channel_id?: string | null;
  title: string;
  description: string;
  status: ChannelTaskStatus;
  assignee_type: "member" | "profile" | "swarm" | null;
  assignee_id: string | null;
  assignee_label: string;
  swarm_instance_id?: string | null;
  swarm_instance_slug?: string;
  claimed_by_type: "member" | "profile" | null;
  claimed_by_id: string | null;
  claimed_by_label: string;
  claim_version: number;
  parent_task_id: string | null;
  blocked_by_task_id: string | null;
  source_message_id: string | null;
  chat_id: string | null;
  chat_title?: string;
  swarm_total?: number;
  swarm_working?: number;
  swarm_paused?: number;
  swarm_failed?: number;
  unread_mentions?: Array<{
    swarm_message?: boolean;
    comment_id: string;
    author_label: string;
    excerpt: string;
    created_at: string;
  }>;
  open_decisions?: Array<{
    assignment_id: string;
    comment_id: string;
    worker_handle: string;
    body: string;
    created_at: string;
  }>;
  position: number;
  created_by_user_id: string | null;
  created_by_label: string;
  created_at: string;
  updated_at: string;
}

/** One hierarchical folder inside a Space. */
export interface SpaceFolder {
  id: string;
  org_id: string;
  space_id: string;
  parent_id: string | null;
  name: string;
  sort_order: number;
  created_by: string;
  created_at: string;
  updated_at: string;
}

/** One versioned document inside a Space. */
export interface SpaceDocument {
  id: string;
  org_id: string;
  space_id: string;
  folder_id: string | null;
  title: string;
  filename: string;
  content_type: string;
  file_ext: string;
  is_markdown: boolean;
  current_version_id: string | null;
  current_version_num: number;
  size_bytes: number;
  sha256: string;
  status: "pending" | "converting" | "embedding" | "ready" | "failed";
  status_message: string;
  chunk_count: number;
  page_count: number;
  embedding_model: string;
  embedding_dims: number;
  sort_order: number;
  created_by: string;
  created_by_name?: string;
  updated_by: string;
  updated_by_name?: string;
  deleted_at?: string | null;
  deleted_by?: string | null;
  deleted_by_name?: string;
  created_at: string;
  updated_at: string;
}

/** One immutable version of a SpaceDocument. */
export interface SpaceDocumentVersion {
  id: string;
  org_id: string;
  space_id: string;
  document_id: string;
  version_num: number;
  filename: string;
  content_type: string;
  size_bytes: number;
  sha256: string;
  original_s3_key: string;
  markdown_s3_key: string;
  note: string;
  created_by: string;
  created_by_name?: string;
  created_at: string;
}

/** One Space or SpaceDocument pinned to a Turn via @mention. */
export interface SpaceRef {
  kind: "space" | "document";
  id: string;
  label?: string;
}

/** One full-text or title hit returned by `GET /api/v1/threads/search`. */
export interface ThreadSearchHit {
  chat_id: string;
  chat_title: string | null;
  seq: number;
  type: "user_message" | "assistant_message" | "title";
  ts: string;
  snippet: string;
  archived: boolean;
  project_id: string | null;
}

/** `GET /api/v1/threads/search` response. */
export interface ThreadSearchResponse {
  hits: ThreadSearchHit[];
  truncated: boolean;
}

/** One domain kind returned by federated `GET /api/v1/search`. */
export type GlobalSearchKind = "chat" | "project" | "space" | "space_doc" | "app" | "routine" | "skill" | "connection";

/** One normalized hit returned by `GET /api/v1/search`. */
export interface GlobalSearchHit {
  kind: GlobalSearchKind;
  id: string;
  title: string;
  snippet?: string;
  preview?: string;
  subtitle?: string;
  ts?: string;
  score: number;
  meta?: Record<string, unknown>;
}

/** `GET /api/v1/search` response. */
export interface GlobalSearchResponse {
  query: string;
  hits: GlobalSearchHit[];
  counts: Partial<Record<GlobalSearchKind, number>>;
  truncated: boolean;
}

/** One live participant inside a SwarmInstance. */
export interface SwarmPeer {
  id: string;
  instance_id?: string;
  handle: string;
  profile_id?: string;
  profile_slug?: string;
  profile_label?: string;
  role_summary?: string;
  system_prompt?: string;
  machine_pool?: string;
  harness_id?: string;
  mcp_policy?: Record<string, unknown>;
  working: boolean;
  status: "idle" | "working" | "paused" | "done" | "failed";
  chat_id?: string | null;
  brief?: string;
  model_override?: string;
  model_route?: string;
  runtime_kind?: string;
  harness?: string;
  machine_id?: string;
  turn_count?: number;
  turn_started_at?: string | null;
  last_activity_at?: string | null;
  status_reason?: string;
  current_focus?: string;
  dormant?: boolean;
  created_at?: string;
  updated_at?: string;
}

/** One message in a SwarmInstance conversation or private peer DM. */
export interface SwarmPost {
  id: number;
  author: string;
  author_user_id?: string | null;
  author_profile_id?: string | null;
  sender_handle?: string;
  recipient_handle?: string;
  addressed_handles?: string[];
  human_reply?: boolean;
  body: string;
  created_at: string;
}

/** A live or historical direct, personal, or task-assigned Swarm instance. */
export interface SwarmInstance {
  id: string;
  org_id?: string;
  swarm_id?: string;
  team_id?: string;
  owner_user_id?: string;
  personal?: boolean;
  slug: string;
  label?: string;
  instructions?: string;
  machine_pool?: string;
  task_id?: string;
  assigned?: boolean;
  paused?: boolean;
  total_turns?: number;
  total_peers?: number;
  dormant_count?: number;
  dm_count?: number;
  workspace?: Json;
  peers: SwarmPeer[];
  posts: SwarmPost[];
  created_at?: string;
  ended_at?: string | null;
}
