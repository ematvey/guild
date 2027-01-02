// The member and machine socket frames, hand-written from
// protocol/socket.schema.json. The schema is the contract. Presence follows
// it exactly: an optional field is `field?: T`; an always-serialized nullable
// field is `field: T | null`; an always-serialized plain field is `field: T`.
//
// `Json`, `Chat`, `EventRow`, `MachineInfo`, `Project`, `SubagentNode`,
// `ThreadEventRow`, `ToolCall` and `ToolKind` live in ./rest.ts with the other
// REST types. They are re-exported here because the socket frames use them.

import type {
  Agent,
  App,
  SpaceDocument,
  SpaceDocumentVersion,
  SpaceFolder,
  SpaceSummary,
  ChannelAttachment,
  ChannelSummary,
  ChannelMessage,
  ChannelTask,
  ChannelTaskStatus,
  AgentRoutine,
  AgentRun,
  ConversationSnapshot,
  ActivityListQuery,
  ActivityConversationRow,
  AgentRunStep,
  AgentThread,
  Chat,
  ChatTree,
  EventRow,
  Json,
  MachineInfo,
  MemberConnection,
  MessageAttachment,
  Project,
  SkillCatalogItem,
  SkillInstall,
  SubagentNode,
  ThreadEventRow,
  ToolCall,
  ToolKind,
  UserInfo,
  WorkProfile,
  AdminProfileRow,
  AdminIntegrationRow,
  AdminLLMProviderRow,
  AdminLLMModelRouteRow,
  AdminAuthProviderRow,
  AdminSCIMTokenRow,
  HarnessRow,
} from "./rest.js";

export type {
  ChannelAttachment,
  ChannelMessage,
  ChannelSummary,
  ChannelTask,
  ChannelTaskStatus,
  Chat,
  EventRow,
  Json,
  MachineInfo,
  Project,
  SubagentNode,
  ThreadEventRow,
  ToolCall,
  ToolKind,
};

/** A JSON UUID string. */
export type Uuid = string;

/** How clients treat a remote image in agent content. */
export type RemoteImagesPolicy = "auto" | "click" | "never";

/** Runtime execution phase of an active Turn. */
export type TurnPhase = "starting" | "recalling_memory" | "working" | "compacting";

/** Per-thread tool-approval mode (`default` = the member's account policy applies). */
export type ThreadApprovalMode = "default" | "ask" | "approve_for_me" | "full_access";

/** One unread `@mention` notification for a member in a Channel. */
export interface ChannelMention {
  id: Uuid;
  channel_id: Uuid;
  channel_name: string;
  message_id: Uuid;
  parent_message_id?: string | null;
  author_label: string;
  excerpt: string;
  created_at: string;
}

/** Resource kind invalidated by a `workspace_sync` server frame. */
export type WorkspaceSyncResource =
  | "boards"
  | "swarms"
  | "swarm_instances"
  | "team_executors"
  | "profile_memory"
  | "task_detail"
  | "board_statuses";

/** The 12 stream event variants. `live_frame.event` carries one. */
export type StreamEvent =
  | { type: "delta"; content: string }
  | { type: "thinking_delta"; content: string }
  | { type: "phase"; phase: TurnPhase }
  | { type: "idle" }
  | {
      type: "done";
      message_id: Uuid;
      cost_usd: number;
      tokens_in: number;
      tokens_out: number;
    }
  | { type: "error"; code: string; message: string }
  | {
      type: "tool_call_delta";
      index: number;
      id?: string;
      name?: string;
      arguments_delta: string;
    }
  | { type: "tool_call_done"; call: ToolCall }
  | {
      type: "tool_started";
      call_id: string;
      name: string;
      arguments: string;
      executor: "client" | "server";
      kind?: ToolKind;
    }
  | {
      type: "tool_completed";
      call_id: string;
      name: string;
      content: string;
      is_error: boolean;
    }
  | {
      type: "approval_requested";
      call_id: string;
      name: string;
      arguments: string;
      summary?: string;
    }
  | {
      type: "approval_resolved";
      call_id: string;
      approved: boolean;
      reason?: string;
    };

/** One input waiting in a chat's queue (ThreadState `queue`). `id` is a
 *  member message's message id, or `submission:<n>` for any other input. */
export interface QueuedInput {
  id: string;
  kind: "message" | "turn" | "child_result";
  mode: "queue" | "stop_and_send";
  text: string;
  attachments: MessageAttachment[];
}

/** Server → client. */
export type ServerFrame =
  | { type: "hello" }
  | { type: "displaced" }
  | { type: "auth_required" }
  | {
      type: "tool_dispatch";
      chat_id: Uuid;
      call_id: string;
      name: string;
      arguments: string;
      workdir?: string;
    }
  | { type: "tool_cancel"; call_id: string }
  | { type: "error"; message: string }
  | {
      type: "machine_request";
      request_id: string;
      op: string;
      payload: Json;
    }
  | { type: "thread_list"; chats: Chat[]; has_more?: boolean; project_has_more?: Uuid[] }
  | { type: "chat_status"; chat_id: Uuid; generating: boolean }
  | {
      type: "thread_events";
      chat_id: Uuid;
      seq: number;
      events: ThreadEventRow[];
    }
  | { type: "sync_begin"; chat_id: Uuid }
  | {
      type: "thread_state";
      chat_id: Uuid;
      seq: number;
      events: ThreadEventRow[];
      text: string;
      thinking: string;
      generating: boolean;
      phase?: TurnPhase;
      project_id?: Uuid;
      project_name?: string;
      project_machine_label?: string;
      has_more_events: boolean;
      /** True while a compaction of the chat's context runs. Absent from
       *  servers that do not report it. */
      compacting?: boolean;
      /** True when the chat's active Session Harness advertises a recognized
       *  manual compaction command. */
      compaction_available?: boolean;
      /** Per-thread tool-approval mode (`default` = the member's account
       *  policy applies). Absent from servers that do not report it. */
      approval_mode?: ThreadApprovalMode;
      /** The chat's inputs waiting for the agent, in placement order. A
       *  row reaches `events` only once its input is taken. Absent from
       *  servers that do not report it. */
      queue?: QueuedInput[];
    }
  | { type: "sync_done"; chat_id: Uuid }
  | { type: "pong" }
  | {
      type: "live_frame";
      chat_id: Uuid;
      generation_id: Uuid;
      seq: number;
      machine_id: string | null;
      event: StreamEvent;
    }
  | { type: "org_event"; event: EventRow }
  | { type: "subagent_tree"; chat_id: Uuid; nodes: SubagentNode[] }
  | { type: "machine_status"; machine_id: string; online: boolean }
  | { type: "archived_thread_list"; chats: Chat[]; has_more?: boolean }
  | {
      type: "project_list";
      projects: Project[];
      archived_projects: Project[];
    }
  | { type: "machine_list"; machines: MachineInfo[] }
  | {
      type: "workspace_identity";
      assistant_options?: { target: string; uid: string; guildProvisioned: boolean; displayName?: string }[];
      name: string;
      logo_url?: string;
      telemetry: boolean;
      /** Admin policy for remote images in agent content; absent from
       *  older servers, read as `auto`. */
      remote_images?: RemoteImagesPolicy;
      /** The served web bundle's identity; absent when none is served. */
      web_bundle?: string;
      /** The running server image's product/build version. */
      server_version?: string;
    }
  /** The member's own account; sent on connect and whenever its role,
   *  name, avatar or onboarding flag changes. */
  | { type: "member_profile"; user: UserInfo }
  | { type: "agent_list"; agents: Agent[] }
  | { type: "agent_run"; run: AgentRun }
  | {
      type: "activity_run";
      run: AgentRun;
      /** Durable steps appear only on the socket watching this Run. */
      steps?: AgentRunStep[];
      counts: { runs: number; open_runs: number; failed_runs: number } | null;
    }
  | { type: "activity_run_unavailable"; run_id: Uuid }
  | { type: "activity_list"; query: ActivityListQuery; conversations: ActivityConversationRow[]; total: number }
  /** The requested Activity list could not be read; the client offers a retry. */
  | { type: "activity_list_unavailable"; query: ActivityListQuery }
  | { type: "activity_conversation"; chat_id: Uuid; detail: ConversationSnapshot | null }
  | { type: "agent_threads"; agent_id: Uuid; threads: AgentThread[] }
  | { type: "agent_routines"; agent_id: Uuid; routines: AgentRoutine[] }
  | { type: "routine_list"; routines: AgentRoutine[] }
  | { type: "skill_catalog"; items: SkillCatalogItem[]; installs: SkillInstall[] }
  /** The Apps the member sees: their own and those shared with the org. */
  | { type: "app_list"; apps: App[] }
  /** The Spaces visible to the member, newest change first. */
  | { type: "space_list"; spaces: SpaceSummary[]; deleted_spaces?: SpaceSummary[]; can_create?: boolean }
  /** An incremental Space mutation notice. */
  | {
      type: "space_event";
      space_id: string;
      kind:
        | "document_updated"
        | "document_deleted"
        | "folder_updated"
        | "settings_updated"
        | "space_deleted"
        | "space_updated";
      document_id?: string;
      status?: string;
      space?: SpaceSummary;
      document?: SpaceDocument;
      version?: SpaceDocumentVersion;
      folders?: SpaceFolder[];
      documents?: SpaceDocument[];
      markdown?: string;
      settings?: Json;
    }
  /** The Channels visible to the member, newest activity first. */
  | { type: "channel_list"; channels: ChannelSummary[] }
  /** Authoritative snapshot of one Channel and its newest page of durable messages. */
  | { type: "channel_state"; channel: ChannelSummary; messages: ChannelMessage[]; has_more: boolean }
  /** Incremental durable messages appended to a Channel the socket is currently viewing. */
  | { type: "channel_messages"; channel_id: Uuid; messages: ChannelMessage[] }
  /** Authoritative snapshot of tasks on a Channel's shared task board, or all org-wide visible tasks when channel_id is null. */
  | { type: "channel_tasks"; channel_id: string | null; tasks: ChannelTask[] }
  /** Unread `@mentions` for the signed-in member across Channels. */
  | { type: "channel_mentions"; mentions: ChannelMention[] }
  /** Org-scoped real-time invalidation notice when boards, agent swarms, team executors, or agent memory change. */
  | { type: "workspace_sync"; resource: WorkspaceSyncResource; entity_id?: string; data?: unknown }
  /** The member's personal OAuth and org-managed integration connections. */
  | {
      type: "member_connections";
      required_missing_count: number;
      connections: MemberConnection[];
    }
  /** The member's connected external MCP clients with their OAuth activity. */
  | {
      type: "mcp_server_clients";
      clients: {
        id: string;
        client_name: string;
        created_at: string;
        last_used_at: string;
      }[];
    }
  /** The member's authorized Execution Profiles available in Work. */
  | { type: "profiles"; profiles: WorkProfile[] }
  /** Full organization Execution Profiles pushed to Control Center admins. */
  | { type: "admin_profiles"; profiles: AdminProfileRow[] }
  /** Registered Substrate Harnesses pushed to Control Center admins. */
  | { type: "harnesses"; harnesses: HarnessRow[] }
  /** Organization integrations and shared connections pushed to Control Center admins. */
  | { type: "admin_integrations"; integrations: AdminIntegrationRow[] }
  /** Live organization personal-integration compliance and adoption snapshot pushed to Control Center admins. */
  | { type: "admin_compliance"; compliance: Record<string, unknown> }
  /** Sanitized Hosted LLM Gateway providers and model routes pushed to Control Center admins. */
  | { type: "admin_llm_config"; providers: AdminLLMProviderRow[]; routes: AdminLLMModelRouteRow[] }
  /** Sanitized identity providers and SCIM bearer tokens pushed to Control Center admins. */
  | {
      type: "admin_identity";
      providers: AdminAuthProviderRow[];
      scim_tokens: AdminSCIMTokenRow[];
      scim_base_url: string;
      directory?: NativeDirectory;
    }
  | { type: "chat_tree"; chat_id: Uuid; tree: ChatTree }
  /** One active-list row changed in place: replace it by id. Sent only to
   *  sockets that connected with `features=chat_row`. */
  | { type: "chat_row"; chat: Chat }
  /** One chat was deleted: remove it from active, archived, and paginated caches. */
  | { type: "chat_deleted"; chat_id: Uuid }
  /** One chat's context usage: its last completed request's tokens and the
   *  model it ran on. */
  | {
      type: "context_usage";
      chat_id: Uuid;
      tokens: number | null;
      context_limit?: number | null;
      usage_model: string | null;
      usage_model_alias: string | null;
    };

/** Client → server. */
export type ClientFrame =
  | { type: "ping" }
  | {
      type: "sync";
      chat_id?: string | null;
      channel_id?: string | null;
      run_id?: Uuid;
      activity_chat_id?: Uuid;
      activity_list?: ActivityListQuery;
    }
  | { type: "read"; chat_id: Uuid }
  | {
      type: "machine_response";
      request_id: string;
      ok: boolean;
      payload?: Json;
      error?: string;
    }
  | {
      type: "tool_result";
      chat_id: Uuid;
      call_id: string;
      content: string;
      is_error: boolean;
      meta?: Json | null;
      images?: string[];
    };

export interface NativeDirectory {
  users: {
    id: string;
    email: string;
    role: string;
    identity_type: string;
    active: boolean;
    display_name?: string | null;
    avatar_url?: string | null;
    teams: string[];
    scim_managed?: boolean;
  }[];
  teams: { id: string; name: string; member_count: number; scim_managed?: boolean }[];
}
