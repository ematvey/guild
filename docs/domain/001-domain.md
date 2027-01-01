# 001 Domain model

This document names the concepts of Guild and the rules each one keeps. The code, the wire, the clients and the later documents use these terms. Following [000 Principles](000-principles.md), the model holds only the concepts the work needs.

## Flow

A Member signs in through Guild or a configured upstream Identity Provider (OIDC 1.0 or SAML 2.0) and submits a message to a Thread. The Go server (`guild-server`), backed by PostgreSQL and S3-compatible object storage, checks access, admits the Turn, and submits it to Restate. The durable worker (`guild-worker`) runs the Thread's **Profile** agent loop, routes models, embeddings (`/v1/embeddings`), and curated MCP tools through **Guild Gateway** (`guild-gateway`), and provisions or resumes an isolated **Substrate Actor** on demand over `SandboxService` gRPC for sandbox file and shell calls. Org **Spaces** ingest uploaded files and collaborative Markdown pages durably through Restate (converting rich formats via PDFium/Docling with OCR or reading native text/Markdown directly) and index parent-child chunks in PostgreSQL (`pgvector` + FTS + `pg_trgm`) for hybrid RAG search. Guild records the visible transcript, approvals, token usage aggregates, and Run status in PostgreSQL and pushes live changes to clients. A recurring Routine is owned by a Member, scheduled durably through Restate and PostgreSQL, executed via the configured Routine Profile, and delivered into its linked Guild Thread.

```mermaid
flowchart LR
  M[Member] --> T[Guild Server & Restate Worker]
  M -->|OAuth connect & direct MCP| GG[Guild Gateway]
  T -->|models & curated tools| GG
  T -->|SandboxService gRPC| S[Substrate Sandbox Actor]
  T --> PG[PostgreSQL]
  T -->|Thread events and Run| C[Clients]
```

## Concepts

Profile, Thread, Turn and Executor form the core; the rest supports them. Legacy Agent records (`agents`) remain for sharing and history; hosted work runs through Profiles.

| Concept | Definition | Rules it keeps | Why it exists |
| --- | --- | --- | --- |
| Org | The tenant that owns Guild records, workspace settings, and member access | Created automatically at startup using `GUILD_ORG_NAME`. Integration records, model aliases, and spend policies remain scoped to their Org | Tenant isolation and attribution |
| Member | One person in an Org, authenticated by Guild or through an upstream Identity Provider (OIDC 1.0 or SAML 2.0) and optionally pre-provisioned via SCIM 2.0 | Role (`admin` or `member`) is assigned by a native admin or synced read-only from the IdP's configured admin role (`guild-admin` by default). Pre-provisioned `scim` users carry profile attributes and `active` status and link seamlessly on first OIDC or SAML sign-in. Deactivating a member or revoking their credentials revokes all Guild sessions, keys, pairing tokens, and gateway access at once (see 002) | Every action and every token is attributed to someone |
| Team | A group of Members managed in Guild, synced read-only from SSO group claims (OIDC `groups` or SAML group attributes) or provisioned via SCIM 2.0 (`scim_managed`) | In external mode, membership is owned upstream. SCIM is authoritative for `scim_managed` teams (neither removed nor re-added by SSO token claims), while non-SCIM teams follow SSO claims on sign-in and token refresh. Used for Integration audiences, required personal connections, sharing grants, App access simulation, Skill ownership, and usage attribution | Sharing, tool provisioning, and usage reporting at a group level |
| Sandbox | An on-demand Substrate Actor running `guild-sandboxd` (`SandboxService`) | Isolates hosted file and shell calls on a persistent `/data` volume with deny-by-default egress | Isolated hosted tool execution |
| Profile | An org-scoped agent configuration binding a model route, prompt, tool policy, egress profile, subagent policy, and team restrictions | Control Center designates separate default Thread and Routine Profiles; Guild enforces `allowed_teams` on interactive, headless, and Routine runs | Consistent hosted execution across Threads and Routines |
| Agent | A named, shareable agent record with its own instructions, model, tools and access list | Stored in `agents` with `agent_access` grants; legacy Agent routes stay for older records and sharing, while hosted execution uses Profiles | Shared agent records and compatibility |
| Thread | One conversation for a Member | Binds to a Profile, an on-demand Substrate sandbox Actor when sandbox tools run, and optionally to a Project (bringing that Project's standing instructions and linked Spaces). The Member owns writes. Guild retains durable transcript history in PostgreSQL | Privacy, history and live display |
| Thread event | One row of a Thread's append-only log in PostgreSQL, with a sequence number | Never edited. Read state, unread state, session restoration notices, confirmed compactions, and the client's view are all derived from it | The durable record clients render and resume from |
| Input | A queued Member message for a Thread | Admitted once per message ID. Waiting inputs remain visible in FIFO order until admitted, removed, or dispatched via Stop and send | Stable reference for execution and queue control |
| Turn | One piece of Agent work on a Thread | Guild admits a durable `TurnCommand`, executes the Turn workflow on `guild-worker` through Restate, streams live updates, and settles outcome once | Work attributed to a Profile and Member |
| Subagent | A child execution spawned by a running Turn in `sync` or `async` mode | Reserved atomically under depth/concurrency/per-turn quotas as a child Thread and Turn with narrowed tool policy, its own on-demand sandbox Actor when needed, and durable wakeup delivery | Delegated parallel or specialized work |
| Run | Guild representation of a Turn, Headless Run, Subagent, or Routine execution | Records the trigger, Member, Profile, Actor, status, token usage, and terminal summary in PostgreSQL. Guild projects a terminal outcome once | Activity and history |
| Tool call | An invocation and its result | Executes through Guild Gateway (curated org or per-user OAuth MCP), Guild Actor tools, Substrate sandbox, or paired Machine. Paired-Machine write, edit, and shell tools apply static policy and exact-call approval where required | Work outside the model |
| Executor | Where the action runs | Hosted execution runs in `guild-worker` with on-demand Substrate sandbox Actors and configured MCP servers through Guild Gateway. A paired Machine is scoped to its owning Member and approved local folders (`machine_roots`) across any chat | Execution placement |
| Approval | A decision required before a pending tool call can proceed | Interactive Threads suspend the active Turn on a durable promise, record the Member’s authoritative decision, and resume execution. Exact-call receipts authorize one gated dispatch. Unattended runs evaluate policy/judge and auto-deny human-required calls | Human control of tool actions |
| Machine | One paired desktop host with approved local root folders (`machine_roots`) | Belongs to one Member and is identified by a hardware fingerprint. It is online only while it holds its live socket slot. Any Turn owned by that Member discovers online Machines and approved folders dynamically (`machine_list`, `machine_read`, `machine_write`, `machine_edit`, `machine_exec`); a tool call on an offline Machine fails explicitly. Its owner may link an approved folder to a Project (`project_machine_roots`) | The Member's own files and environment |
| Project | A workstream grouping Threads, linked standalone Spaces, per-Member local folder links, optional standing instructions, and optional Access list sharing | Owned by one Member and private by default; shareable with `org` (`read`), Teams, or Members (`read` or `edit`) through the shared Access list (`project_access`). Links 0..N standalone Spaces via `project_spaces` while keeping strict Space ACLs (linking never widens a Space's sharing; owners and Org admins can additively share a linked Space with Project members). Members link their own approved local folders (`machine_roots`) via `project_machine_roots`; only the folder owner sees the path and Machine and only that owner's Turns act inside it. Every Member's Threads stay strictly private to their author. Optionally carries standing `description` and `instructions` (injected into every Turn in the Project) | Groups a workstream's Threads, linked Spaces, local folders, and standing instructions |
| Routine | A Member-owned recurring prompt on a cron schedule and timezone | Guild stores schedules and claims due occurrences durably in PostgreSQL, authorizes and dispatches via the Routine Profile, delivers output to a linked Guild Thread, and auto-pauses after three consecutive failed scheduled runs | Recurring autonomous work with durable delivery |
| Occurrence | Guild record of one Routine execution | Links the Routine to its projected Run, scheduled time, and delivery outcome | Delivery and execution history |
| Notice | One item in a Member's inbox: a routine failure, routine pause, or agent notice | Per Member, with a read marker | Tells a person what happened without them asking |
| Attachment | A file carried by a message or staged by an Agent | Guild stores the object in S3-compatible storage and checks Thread access when serving it | File sharing through conversations |
| App | A published HTML view with named safe (`read`-class) data functions | Owned by the Member the publishing Thread acts for. Data functions execute only safe read-only tools through Guild Gateway under the viewer's reach with no confirmations | Live interactive views that outlast a Thread |
| Space | An Org document workspace with folders, versioned files, collaborative Markdown pages, inline assets, wiki-links, durable ingestion, and hybrid RAG search | Appears in Spaces (`/spaces`), follows Org `space_creation_policy` (`admins` default, configurable to `members`), is governed by an Access list (`org` read, `team`/`user` read or edit; owner and admins manage, move to Trash, and restore from Trash; only Org admins permanently delete), is searchable by Agents whenever the active Member has read access, and defaults to `agent_writable = false`. Projects link standalone Spaces via `project_spaces` so Project-bound Turns highlight linked Spaces in context while preserving each Space's Access list. Deleting a Space moves it to Trash (hiding it from default views, RAG search, and agents) until restored or permanently deleted by an Org admin. Documents ingest durably through Restate and index into PostgreSQL (`pgvector` + FTS + `pg_trgm`) via Gateway `/v1/embeddings` | Shared Org knowledge and collaborative documents powering RAG search and Projects |
| Space document | One versioned file or collaborative Markdown page stored inside a Space | Immutable originals and published versions live in S3-compatible storage; per-author unpublished drafts autosave in PostgreSQL until published, and authors may seal named checkpoints; supports `guild-asset://` inline images and regular `/spaces/<space_id>/doc/<document_id>` wiki-links with automatic backlinks; deleting a document moves it to Trash (hidden from default views, RAG search, backlinks, and agents) where editors can restore it and only Org admins can permanently delete it; ingestion converts rich formats via PDFium/Docling with OCR or parses native text/Markdown directly, then stores parent-child contextual chunks and embeddings in PostgreSQL | Auditable, versioned source material and collaborative notes for hybrid RAG search |
| Skill | A versioned English instruction bundle (`SKILL.md` and supporting files) | Published content-addressed by sha256 in the Org registry, discovered per Turn, tracked in PostgreSQL, and synced to paired Machines | Reusable procedures with provenance |

## Configuration ownership

| Part | Owner |
| --- | --- |
| Identity, active status, admin roles (`guild-admin`), and group membership (SSO group claims and SCIM 2.0 `scim_managed` groups → Teams) | Guild in native mode or an upstream Identity Provider via OIDC 1.0, SAML 2.0, and optional SCIM 2.0 directory provisioning (projected read-only into Guild and Guild Gateway) |
| Upstream Identity Provider definitions (`auth_providers`, with encrypted secrets at rest) and org-scoped SCIM 2.0 bearer tokens (`scim_tokens`) | Control Center (per-org in PostgreSQL), alongside deployment-configured `GUILD_OIDC_*` env fallback and application origin |
| Threads, Turn queue, Profiles, Actor bindings, Subagents, Routines, Projects, Machines, Apps, Spaces (and durable document ingestion), Skills, Work & Control Center UIs, and live client state | Guild Server (`guild-server` + PostgreSQL + S3 object storage) and Restate worker (`guild-worker`) |
| Hosted LLM & embedding routing (`/v1/embeddings`, chat/responses/messages), provider API keys, spend limits, usage accounting, Integration instances, OAuth 2.1 credential vault, tool curation, Team Integration audiences/requirements, Direct OIDC & signed worker `/v1/*` and `/mcp` dispatch | Guild Gateway (`guild-gateway`, separate Go process and pod set) |
| Isolated sandbox Actors (`guild-sandboxd`), `atenet-router` gRPC transport, and `atenet-egress` network enforcement | Substrate |

## Glossary

The later documents explain the terms not introduced above. The **In code** column names the table or type where the code's word differs from the domain's.

| Term | Meaning | In code |
| --- | --- | --- |
| Org | The tenant that owns Guild records and workspace settings | `orgs` |
| Identity provider | An upstream OIDC 1.0 or SAML 2.0 SSO provider configured per Org (or via `GUILD_OIDC_*` fallback) | `auth_providers` |
| Member | A person in an Org, authenticated by Guild or via OIDC 1.0 or SAML 2.0 and optionally pre-provisioned via SCIM 2.0 | `users` |
| Admin | A Member granted the `admin` role by Guild or the upstream Identity Provider | `role = 'admin'` |
| Team | A group of Members managed in Guild, synced from SSO group claims or provisioned via SCIM 2.0 (`scim_managed`) | `teams` + `team_members` |
| SCIM token | An org-scoped bearer token authorizing RFC 7643/7644 directory provisioning under `/scim/v2/*` | `scim_tokens` |
| Sandbox | An isolated Substrate Actor serving `SandboxService` (`guild-sandboxd`) | `GUILD_SANDBOX_IMAGE` + `actor_bindings` |
| Profile | An org-scoped agent execution configuration | `profiles` |
| Generated UI | Interactive components an Agent writes into a reply as an `openui` block | `server/pkg/apps/openui.go` |
| Thread | A conversation of a Member | `chats` |
| Thread event | One row of a Thread's append-only log | `thread_events` |
| Input | Queued Member message for a Thread | `turn_commands` |
| Turn | One piece of Agent work on a Thread | `turn_commands` + `TurnWorkflow` |
| Subagent | A child execution spawned by a running Turn | `subagent_runs` |
| Run | Guild representation of a Turn, Headless Run, Subagent, or Routine execution | `agent_runs` (`org_id`, `chat_id`, `profile_id`, `actor_uid`) |
| Turn command | A queued Turn admission, removal, or stop-and-send intent | `turn_commands` |
| Tool call | One tool invocation and its result | `tool_call` / `tool_result` events |
| Tool artifact | Bytes a Tool result does not carry inline (an image, a staged file) | `tool_artifacts` |
| Executor | Where a tool action runs (Substrate Actor, MCP server, or paired Machine) | `server` / `machine` |
| Actor | Substrate execution sandbox bound to a Thread, Routine, or Subagent | Substrate Actor + `actor_bindings` |
| Approval | A Member decision authorizing a gated tool call | exact-call receipt |
| Exec policy | Static rules for paired-Machine shell commands | `server/assets/exec_policy_base.rules` |
| Machine | A paired desktop host | `machines` + `machine_roots` |
| Machine link | A Machine's live socket to the server | machine socket |
| Project | A workstream linking standalone Spaces (`project_spaces`) and Member-owned local folders (`project_machine_roots`), optional standing instructions, and an optional Access list (`project_access`) | `projects` + `project_access` + `project_spaces` + `project_machine_roots` |
| Routine | A Member-owned recurring cron prompt | `agent_routines` |
| Occurrence | One scheduled or manual Routine execution | `routine_occurrences` |
| Delivery thread | The linked Guild Thread where a Routine posts output and failure notices | `delivery_chat_id` |
| Notice | An item in a Member's inbox | `agent_notices` |
| Attachment | A file uploaded by a Member or staged by an Agent on a Thread | `attachments` |
| Child result | A child Thread's Turn end, delivered to its parent | `child_result` event |
| Model route | Org model alias configured in Guild Gateway and selected by a Profile | `model_routes` |
| Personal MCP connection | A Member-configured remote MCP server exposed via the member-filtered Gateway route | `user_mcp_servers` |
| App | A published HTML view with named data functions | `apps` |
| Space | An Org document workspace with folders, Access lists, and hybrid RAG search | `spaces` + `space_folders` |
| Space document | A versioned file or collaborative Markdown page in a Space stored in S3 (with per-author drafts in PostgreSQL) and indexed into PostgreSQL (`pgvector` + FTS + `pg_trgm`) | `space_documents` + `space_document_versions` + `space_document_drafts` + `space_chunks` |
| Skill | A published instruction bundle in the Org registry | registry item of kind `skill` |
| Member socket | A client's one WebSocket to the server | `/api/v1/ws` |
| Frame | One tagged message on a socket | `ServerFrame` / `WsServerMsg` |

| Group | Values |
| --- | --- |
| Role | admin · member |
| Auth protocol | oidc · saml |
| Identity type | oidc · saml · scim · managed |
| Access subject | org · team · user |
| Access level | read · edit |
| Space kind | standalone · project |
| Agent status | active · archived · deleting |
| Thread type | user · subagent · routine |
| Send mode | queue · stop_and_send |
| Run trigger | message · routine · manual · delegation |
| Run status | queued · running · succeeded · failed · silent · skipped · cancelled |
| Executor | server · machine |
| Approval mode | ask · approve_for_me · full_access · default |
| Exec policy decision | allow · prompt · forbidden |
| Tool class | read · write · admin |
| Routine kind | cron |
| Routine delivery | thread · new_chat |
| Occurrence status | pending · claimed · running · succeeded · failed · skipped |
