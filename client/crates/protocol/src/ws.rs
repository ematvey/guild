//! Wire envelopes for the per-client WebSocket connection (spec §1). One
//! socket per browser tab or desktop app; machines are singletons. Every
//! message is a JSON text frame tagged by `type`.

use serde::{Deserialize, Serialize};
use uuid::Uuid;

/// Client → server. `Sync` declares the currently open chat (None = none
/// open); the server answers with the state-sync sequence. `ToolResult`
/// delivers a machine-tool outcome (the WS replacement for the HTTP
/// tool-result endpoint). `MachineResponse` answers a `MachineRequest` the
/// server sent over this socket (control-plane ops: folder browse).
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum WsClientMsg {
    /// Liveness probe: the server answers with a `pong` server frame
    /// without any per-message session revalidation. Web clients cannot
    /// observe protocol-level pings (browsers auto-pong below JS), so this
    /// app-level round trip is their only liveness signal.
    Ping {},
    Sync {
        chat_id: Option<Uuid>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        channel_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        run_id: Option<Uuid>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        activity_chat_id: Option<Uuid>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        activity_list: Option<serde_json::Value>,
    },
    /// The member socket's duplex read-mark: moves the caller's marker to
    /// the chat's newest event (the REST POST /threads/:id/read, on the wire
    /// the turn already rides).
    Read { chat_id: Uuid },
    MachineResponse {
        request_id: String,
        ok: bool,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        payload: Option<serde_json::Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        error: Option<String>,
    },
    ToolResult {
        chat_id: Uuid,
        call_id: String,
        content: String,
        is_error: bool,
        meta: Option<serde_json::Value>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        images: Vec<String>,
    },
}

/// One input waiting in a chat's queue (`ThreadState::queue`). `id` is a
/// member message's message id, or `submission:<n>` for any other input.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct QueuedInput {
    pub id: String,
    pub kind: QueuedInputKind,
    pub mode: QueuedInputMode,
    pub text: String,
    pub attachments: Vec<crate::api::MessageAttachment>,
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum QueuedInputKind {
    Message,
    Turn,
    ChildResult,
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum QueuedInputMode {
    Queue,
    StopAndSend,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(rename_all = "camelCase")]
pub struct AssistantOption {
    pub target: String,
    pub uid: Uuid,
    pub guild_provisioned: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub display_name: Option<String>,
}

/// One Channel visible to the caller, with unread count, membership count, and effective permissions.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ChannelSummary {
    pub id: Uuid,
    pub name: String,
    pub topic: String,
    pub owner_user_id: Uuid,
    pub owner_label: String,
    pub visibility: String,
    pub access_level: String,
    pub archived: bool,
    pub last_seq: i64,
    pub last_message_at: Option<String>,
    pub unread_count: i64,
    pub member_count: i64,
    pub created_at: String,
    pub updated_at: String,
}

/// One S3-backed file attachment uploaded to a Channel.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ChannelAttachment {
    pub id: Uuid,
    pub filename: String,
    pub content_type: String,
    pub size_bytes: i64,
    pub url: String,
}

/// One durable message posted in a Channel.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ChannelMessage {
    pub id: Uuid,
    pub channel_id: Uuid,
    pub seq: i64,
    pub author_user_id: Option<Uuid>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub author_profile_id: Option<Uuid>,
    pub author_label: String,
    pub author_avatar_url: Option<String>,
    pub body: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub parent_message_id: Option<Uuid>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reply_count: Option<i64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub last_reply_at: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub attachments: Option<Vec<ChannelAttachment>>,
    pub created_at: String,
}

// An absent link field and an explicit null must round-trip separately.
fn present_task_link<'de, D: serde::Deserializer<'de>>(
    d: D,
) -> Result<Option<Option<Uuid>>, D::Error> {
    Option::<Uuid>::deserialize(d).map(Some)
}

/// An unanswered public question on an active swarm assignment.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct TaskDecision {
    pub assignment_id: Uuid,
    pub comment_id: Uuid,
    pub worker_handle: String,
    pub body: String,
    pub created_at: String,
}

#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct TaskMention {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub swarm_message: Option<bool>,
    pub comment_id: Uuid,
    pub author_label: String,
    pub excerpt: String,
    pub created_at: String,
}

/// One task on a Channel's or org's shared task board.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ChannelTask {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub owner_unavailable: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reviewer_unavailable: Option<bool>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub owner_user_id: Option<Uuid>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub owner_label: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reviewer_user_id: Option<Uuid>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reviewer_label: Option<String>,
    pub id: Uuid,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub task_number: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub task_key: Option<String>,
    #[serde(
        default,
        deserialize_with = "present_task_link",
        skip_serializing_if = "Option::is_none"
    )]
    pub board_id: Option<Option<Uuid>>,
    #[serde(
        default,
        deserialize_with = "present_task_link",
        skip_serializing_if = "Option::is_none"
    )]
    pub coordinator_profile_id: Option<Option<Uuid>>,
    #[serde(
        default,
        deserialize_with = "present_task_link",
        skip_serializing_if = "Option::is_none"
    )]
    pub source_channel_id: Option<Option<Uuid>>,
    #[serde(
        default,
        deserialize_with = "present_task_link",
        skip_serializing_if = "Option::is_none"
    )]
    pub swarm_instance_id: Option<Option<Uuid>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub swarm_instance_slug: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub chat_title: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub swarm_total: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub swarm_working: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub swarm_paused: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub swarm_failed: Option<u64>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub unread_mentions: Option<Vec<TaskMention>>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub open_decisions: Option<Vec<TaskDecision>>,
    pub channel_id: Option<String>,
    pub project_id: Option<String>,
    pub title: String,
    pub description: String,
    pub status: String,
    pub assignee_type: Option<String>,
    pub assignee_id: Option<Uuid>,
    pub assignee_label: String,
    pub claimed_by_type: Option<String>,
    pub claimed_by_id: Option<Uuid>,
    pub claimed_by_label: String,
    pub claim_version: i64,
    pub parent_task_id: Option<Uuid>,
    pub blocked_by_task_id: Option<Uuid>,
    pub source_message_id: Option<Uuid>,
    pub chat_id: Option<Uuid>,
    pub position: f64,
    pub created_by_user_id: Option<Uuid>,
    pub created_by_label: String,
    pub created_at: String,
    pub updated_at: String,
}

/// One unread `@mention` notification for a member in a Channel.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
pub struct ChannelMention {
    pub id: Uuid,
    pub channel_id: Uuid,
    pub channel_name: String,
    pub message_id: Uuid,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub parent_message_id: Option<String>,
    pub author_label: String,
    pub excerpt: String,
    pub created_at: String,
}

/// Resource kind invalidated by a `workspace_sync` server frame.
#[derive(Debug, Clone, Copy, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "snake_case")]
pub enum WorkspaceSyncResource {
    Boards,
    Swarms,
    SwarmInstances,
    TeamExecutors,
    ProfileMemory,
    TaskDetail,
    BoardStatuses,
}

/// Server → client. ThreadState is the only rendered-content source: both
/// sync and live updates replace the whole view at an ordered watermark.
/// LiveFrame is a separate, non-replayable stream for command consumers.
#[derive(Debug, Clone, Serialize, Deserialize, PartialEq)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum WsServerMsg {
    Hello,
    /// This machine's singleton slot was taken by a newer connection.
    Displaced,
    AuthRequired,
    /// Execution is addressed to one connection, never replayed as display state.
    /// `workdir` is the workspace folder the executor runs the tool in (from
    /// the chat's project); None = no workspace (the executor errors the
    /// machine tools).
    ToolDispatch {
        chat_id: Uuid,
        call_id: String,
        name: String,
        arguments: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        workdir: Option<String>,
    },
    /// Stop a call owned by this executor connection. Unknown/completed IDs are ignored.
    ToolCancel {
        call_id: String,
    },
    Error {
        message: String,
    },
    /// Control-plane request to a machine connection (executor socket):
    /// read-only ops the desktop UI drives directly, answered by
    /// `MachineResponse` with the same `request_id`.
    MachineRequest {
        request_id: String,
        op: String,
        payload: serde_json::Value,
    },
    ThreadList {
        chats: Vec<serde_json::Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        has_more: Option<bool>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        project_has_more: Option<Vec<Uuid>>,
    },
    /// Owner-scoped thread-list spinner/unread frame (from the existing
    /// chat-status NOTIFY channel).
    ChatStatus {
        chat_id: Uuid,
        generating: bool,
    },
    /// Incremental durable-log fan-out: only the events appended since the
    /// client's last view. The client renders them through the same replay
    /// rules a full sync uses, so tool calls and approval cards land live
    /// from the journal instead of turn-end publishes. Tag-peeking daemons
    /// classify unknown tags as `Other` and ignore this frame.
    ThreadEvents {
        chat_id: Uuid,
        /// Newest `seq` carried by `events` (client watermark guard).
        seq: i64,
        events: Vec<serde_json::Value>,
    },
    /// Bracket for the state-sync of one chat.
    SyncBegin {
        chat_id: Uuid,
    },
    /// Atomic authoritative content, used for both initial sync and live updates.
    /// `seq` is reserved from the thread-log sequence after capture. A client
    /// replaces its view only when this watermark is newer than its last view.
    ThreadState {
        chat_id: Uuid,
        /// JSON numbers, not TS bigint — the wire is JSON and the member
        /// watermark comparison runs on `number`.
        seq: i64,
        events: Vec<serde_json::Value>,
        text: String,
        thinking: String,
        generating: bool,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        phase: Option<String>,
        /// The chat's project, for the sidebar's grouping. Defaults keep old
        /// senders deserializable.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        project_id: Option<Uuid>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        project_name: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        project_machine_label: Option<String>,
        /// True when `events` is only the NEWEST page of the durable log
        /// (the sync payload is capped for long threads): older events load
        /// on scroll-up via `GET /api/v1/threads/{id}/events?before=`.
        /// Absent/false = the payload is the whole log.
        #[serde(default)]
        has_more_events: bool,
        /// True while a compaction of the chat's context runs; absent from
        /// servers that do not report it.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        compacting: Option<bool>,
        /// True when the chat's active Session Harness advertises a recognized
        /// manual compaction command.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        compaction_available: Option<bool>,
        /// Per-thread tool-approval mode (`default` = the member's account
        /// policy applies). Absent from servers that do not report it.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        approval_mode: Option<String>,
        /// The chat's inputs waiting for the agent, in placement order. A
        /// row reaches `events` only once its input is taken. Absent from
        /// servers that do not report it.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        queue: Option<Vec<QueuedInput>>,
    },
    SyncDone {
        chat_id: Uuid,
    },
    /// Liveness probe answer to a client `ping`. Daemons tag-peek frames and
    /// ignore unknown types, so older clients are unaffected.
    Pong {},
    /// Non-replayable generation events for a command-scoped stream consumer.
    /// View clients use ThreadState exclusively, never append these deltas to it.
    LiveFrame {
        chat_id: Uuid,
        generation_id: Uuid,
        seq: i64,
        machine_id: Option<String>,
        event: crate::api::StreamEvent,
    },
    /// Org-scoped event from the events NOTIFY channel.
    OrgEvent {
        event: serde_json::Value,
    },
    /// The chat's thread subtree with each node's latest run status. Sent on
    /// the sync bracket and whenever a node is created, starts, finishes or
    /// closes. Daemons tag-peek frames and ignore unknown types.
    SubagentTree {
        chat_id: Uuid,
        nodes: Vec<serde_json::Value>,
    },
    /// One machine's socket presence flip, pushed to the owner's member
    /// sockets when its slot is claimed or released. Daemons tag-peek
    /// frames and ignore unknown types.
    MachineStatus {
        machine_id: String,
        online: bool,
    },
    /// The caller's archived chats (the sidebar's Archived section), sent
    /// with every workspace push. Daemons tag-peek and ignore it.
    ArchivedThreadList {
        chats: Vec<serde_json::Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        has_more: Option<bool>,
    },
    /// The caller's projects: active and archived rows, sent with every
    /// workspace push. Daemons tag-peek and ignore it.
    ProjectList {
        projects: Vec<serde_json::Value>,
        archived_projects: Vec<serde_json::Value>,
    },
    /// The caller's machine registry rows with their live socket flag.
    /// Sent with every workspace push. Daemons tag-peek and ignore it.
    MachineList {
        machines: Vec<serde_json::Value>,
    },
    /// The workspace's display identity: the name and logo the app shell
    /// shows in its title. Sent with every workspace push and to every
    /// member socket when an admin renames the workspace. Daemons tag-peek
    /// and ignore it.
    WorkspaceIdentity {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        assistant_options: Option<Vec<AssistantOption>>,
        name: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        logo_url: Option<String>,
        /// The admin-controlled telemetry switch (absent on old servers).
        #[serde(default)]
        telemetry: bool,
        /// Admin policy for remote images in agent content: `auto`,
        /// `click` or `never` (absent on old servers).
        #[serde(default, skip_serializing_if = "Option::is_none")]
        remote_images: Option<String>,
        /// The served web bundle's identity; absent when the server serves
        /// no bundle.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        web_bundle: Option<String>,
        /// The running server image's product/build version.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        server_version: Option<String>,
    },
    /// The member's own account. Sent with every workspace push and
    /// whenever its role, name, avatar or onboarding flag changes. Daemons
    /// tag-peek and ignore it.
    MemberProfile {
        user: crate::api::UserInfo,
    },
    /// Every agent the member may see, archived and deleting ones included.
    /// Sent on connect and whenever an agent, a grant or a team membership
    /// changes. Daemons tag-peek and ignore it.
    AgentList {
        agents: Vec<serde_json::Value>,
    },
    /// One non-internal run, created or changed, for the requesting member.
    /// A finished run carries its `call_count` and `tool_count`. Daemons
    /// tag-peek and ignore it.
    AgentRun {
        run: serde_json::Value,
    },
    /// Run and thread counts visible to the activity viewer.
    ActivityRun {
        run: serde_json::Value,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        steps: Option<Vec<serde_json::Value>>,
        counts: Option<serde_json::Value>,
    },
    /// The selected Activity Run is unavailable to the viewer.
    ActivityRunUnavailable {
        run_id: Uuid,
    },
    ActivityList {
        query: serde_json::Value,
        conversations: Vec<serde_json::Value>,
        total: u32,
    },
    /// The requested Activity list could not be read; the client offers a
    /// retry.
    ActivityListUnavailable {
        query: serde_json::Value,
    },
    /// The newest Activity Conversation page visible to the selected viewer.
    ActivityConversation {
        chat_id: Uuid,
        detail: Option<serde_json::Value>,
    },
    /// The member's open user threads with one agent, newest activity first.
    /// Daemons tag-peek and ignore it.
    AgentThreads {
        agent_id: Uuid,
        threads: Vec<serde_json::Value>,
    },
    /// One agent's routines with their newest runs. Daemons tag-peek and
    /// ignore it.
    AgentRoutines {
        agent_id: Uuid,
        routines: Vec<serde_json::Value>,
    },
    /// The caller's member-owned routines with their newest runs. Daemons
    /// tag-peek and ignore it.
    RoutineList {
        routines: Vec<serde_json::Value>,
    },
    /// The org skill catalog plus the member's own installs. Daemons
    /// tag-peek and ignore it.
    SkillCatalog {
        items: Vec<serde_json::Value>,
        installs: Vec<serde_json::Value>,
    },
    /// The Apps the member sees, newest change first. Daemons tag-peek and
    /// ignore it.
    AppList {
        apps: Vec<serde_json::Value>,
    },
    /// The Spaces visible to the member, newest change first. Daemons
    /// tag-peek and ignore it.
    SpaceList {
        spaces: Vec<serde_json::Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        deleted_spaces: Option<Vec<serde_json::Value>>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        can_create: Option<bool>,
    },
    /// An incremental Space mutation notice pushed to members who can access
    /// the affected Space. Daemons tag-peek and ignore it.
    SpaceEvent {
        space_id: String,
        kind: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        document_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        status: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        space: Option<serde_json::Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        document: Option<serde_json::Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        version: Option<serde_json::Value>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        folders: Option<Vec<serde_json::Value>>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        documents: Option<Vec<serde_json::Value>>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        markdown: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        settings: Option<serde_json::Value>,
    },
    /// The Channels visible to the member, newest activity first. Daemons
    /// tag-peek and ignore it.
    ChannelList {
        channels: Vec<ChannelSummary>,
    },
    /// Authoritative snapshot of one Channel and its newest page of durable
    /// messages. Sent inside the channel's sync bracket. Daemons tag-peek and
    /// ignore it.
    ChannelState {
        channel: ChannelSummary,
        messages: Vec<ChannelMessage>,
        has_more: bool,
    },
    /// Incremental durable messages appended to a Channel the socket is
    /// currently viewing. Daemons tag-peek and ignore it.
    ChannelMessages {
        channel_id: Uuid,
        messages: Vec<ChannelMessage>,
    },
    /// Authoritative snapshot of tasks on a Channel's shared task board, or all
    /// org-wide visible tasks when channel_id is None. Sent inside the channel's
    /// sync bracket and whenever a task changes. Daemons tag-peek and ignore it.
    ChannelTasks {
        channel_id: Option<String>,
        tasks: Vec<ChannelTask>,
    },
    /// Unread `@mentions` for the signed-in member across Channels. Sent on
    /// connect/reconnect and whenever a mention is recorded or marked read.
    /// Daemons tag-peek and ignore it.
    ChannelMentions {
        mentions: Vec<ChannelMention>,
    },
    /// Org-scoped real-time snapshot push when boards, agent swarms,
    /// team executors, or agent memory change. Daemons tag-peek and ignore it.
    WorkspaceSync {
        resource: WorkspaceSyncResource,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        entity_id: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        data: Option<serde_json::Value>,
    },
    /// The member's personal OAuth and org-managed integration connections
    /// together with the required-missing onboarding counter. Daemons tag-peek
    /// and ignore it.
    MemberConnections {
        required_missing_count: u64,
        connections: Vec<serde_json::Value>,
    },
    /// The member's connected external MCP clients with their OAuth activity.
    /// Daemons tag-peek and ignore it.
    McpServerClients {
        clients: Vec<serde_json::Value>,
    },
    /// The member's authorized execution profiles available in Work. Daemons
    /// tag-peek and ignore it.
    Profiles {
        profiles: Vec<serde_json::Value>,
    },
    /// Full organization execution profiles pushed to Control Center admins.
    /// Daemons tag-peek and ignore it.
    AdminProfiles {
        profiles: Vec<serde_json::Value>,
    },
    /// Registered Substrate Harnesses pushed to Control Center admins. Daemons
    /// tag-peek and ignore it.
    Harnesses {
        harnesses: Vec<serde_json::Value>,
    },
    /// Organization integrations and shared connections pushed to Control Center
    /// admins. Daemons tag-peek and ignore it.
    AdminIntegrations {
        integrations: Vec<serde_json::Value>,
    },
    /// Live organization personal-integration connection compliance and per-integration
    /// adoption snapshot pushed to Control Center admins. Daemons tag-peek and ignore it.
    AdminCompliance {
        compliance: serde_json::Value,
    },
    /// Sanitized Hosted LLM Gateway providers and model routes pushed to Control
    /// Center admins. Daemons tag-peek and ignore it.
    AdminLlmConfig {
        providers: Vec<serde_json::Value>,
        routes: Vec<serde_json::Value>,
    },
    /// Sanitized upstream OIDC/SAML identity providers and SCIM bearer tokens
    /// pushed to Control Center admins. Daemons tag-peek and ignore it.
    AdminIdentity {
        providers: Vec<serde_json::Value>,
        scim_tokens: Vec<serde_json::Value>,
        scim_base_url: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        directory: Option<serde_json::Value>,
    },
    /// One chat's tree facts for its header: sent inside the chat's sync
    /// bracket and whenever its title, run status, parent or flags change.
    /// Daemons tag-peek and ignore it.
    ChatTree {
        chat_id: Uuid,
        tree: serde_json::Value,
    },
    /// One row of the active chat list changed in place: the client
    /// replaces it by id. Sent only to sockets that connected with
    /// `features=chat_row`. Daemons tag-peek and ignore it.
    ChatRow {
        chat: serde_json::Value,
    },
    /// One chat was deleted: remove it from active, archived, and paginated
    /// caches. Daemons tag-peek and ignore it.
    ChatDeleted {
        chat_id: Uuid,
    },
    /// One chat's context usage: the last completed request's tokens and
    /// the model it ran on. Sent inside the chat's sync bracket and when it
    /// changes. Daemons tag-peek and ignore it.
    ContextUsage {
        chat_id: Uuid,
        tokens: Option<i64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        context_limit: Option<i64>,
        usage_model: Option<String>,
        usage_model_alias: Option<String>,
    },
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn client_msgs_round_trip() {
        let sync = WsClientMsg::Sync {
            chat_id: Some(Uuid::nil()),
            channel_id: None,
            run_id: None,
            activity_chat_id: None,
            activity_list: None,
        };
        let json = serde_json::to_string(&sync).unwrap();
        assert!(json.contains(r#""type":"sync""#));
        assert_eq!(serde_json::from_str::<WsClientMsg>(&json).unwrap(), sync);

        let tr = WsClientMsg::ToolResult {
            chat_id: Uuid::nil(),
            call_id: "c1".into(),
            images: vec!["data:image/png;base64,eA==".into()],
            content: "out".into(),
            is_error: false,
            meta: None,
        };
        assert_eq!(
            serde_json::from_str::<WsClientMsg>(&serde_json::to_string(&tr).unwrap()).unwrap(),
            tr
        );
    }

    #[test]
    fn old_tool_result_without_images_still_deserializes() {
        let message: WsClientMsg = serde_json::from_value(serde_json::json!({
            "type": "tool_result", "chat_id": Uuid::nil(), "call_id": "old",
            "content": "text", "is_error": false, "meta": null
        }))
        .unwrap();
        assert!(matches!(message, WsClientMsg::ToolResult { images, .. } if images.is_empty()));
    }

    #[test]
    fn server_msgs_round_trip_and_frame_shape() {
        let ev = crate::api::StreamEvent::Delta {
            content: "hi".into(),
        };
        let f = WsServerMsg::LiveFrame {
            chat_id: Uuid::nil(),
            generation_id: Uuid::nil(),
            seq: 1,
            machine_id: None,
            event: ev,
        };
        let json = serde_json::to_string(&f).unwrap();
        assert!(json.contains(r#""type":"live_frame""#));
        assert_eq!(serde_json::from_str::<WsServerMsg>(&json).unwrap(), f);
        let d = WsServerMsg::Displaced;
        assert!(serde_json::to_string(&d)
            .unwrap()
            .contains(r#""type":"displaced""#));
    }
}
