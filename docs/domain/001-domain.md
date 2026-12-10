# 001 Domain model

This document names the concepts of Guild and the rules each one keeps. The code, the wire, the clients and the later documents use these terms. Following [000 Principles](000-principles.md), the model holds only the concepts the work needs.

## Flow

A Member signs in through Keycloak OIDC and submits a message to a Thread. The Go server (`guild-server`), backed by PostgreSQL and S3-compatible object storage, checks access, admits the Turn, and observes its kagent Task. kagent executes the Turn and maintains its Session through Agent Gateway and Substrate. Guild records the visible transcript, approvals, token usage aggregates, and Run status in PostgreSQL and pushes live changes to clients. A recurring Routine is owned by a Member, scheduled durably by Guild in PostgreSQL, executed by the configured kagent Routine Agent, and delivered into its linked Guild Thread.

```mermaid
flowchart LR
  M[Member] --> T[Guild Thread]
  M -->|OAuth connect & direct MCP| GG[Guild Gateway]
  T -->|admission| AG[Agent Gateway]
  AG --> K[kagent Task and Session]
  K --> S[Substrate Actor]
  S -->|models & curated tools| GG
  S -->|memory| H[Hindsight memory]
  K -->|updates| T
  T --> PG[PostgreSQL]
  T -->|Thread events and Run| C[Clients]
```

## Concepts

Agent, Thread, Turn and Executor form the core; the rest supports them.

| Concept | Definition | Rules it keeps | Why it exists |
| --- | --- | --- | --- |
| Org | The tenant that owns Guild records, workspace settings, and member access | Created automatically on first SSO sign-in using `GUILD_ORG_NAME`. Integration records, model aliases, and spend policies remain scoped to their Org | Tenant isolation and attribution |
| Member | One person in an Org, authenticated through Keycloak OIDC | Role (`admin` or `member`) is synced read-only from Keycloak's configured admin role (`guild-admin` by default). Revoking a member's credentials revokes all Guild sessions and keys at once (see 002) | Every action and every token is attributed to someone |
| Team | A group of Members synced read-only from Keycloak OIDC `groups` claims | Membership follows Keycloak on sign-in and token refresh and is not edited locally in Guild. Used for Integration audiences, required personal connections, sharing grants, App access simulation, Skill ownership, and usage attribution | Sharing, tool provisioning, and usage reporting at a group level |
| Agent | A kagent Agent registered in the cluster (Guild-managed or external) and its Guild metadata record | Control Center configures the default kagent Agent for new Threads and the separate kagent Agent for Routines. Guild edits only Guild-provisioned Agents and AgentTemplates | Consistent hosted execution across Threads and Routines |
| Memory bank | A Hindsight collection used for durable remembered context | Private banks are scoped to the Org, Agent, and Member. Explicitly published banks are scoped to the Org and Agent | Context that outlives one Thread |
| Thread | One conversation for a Member | Binds to a kagent Agent and Session, and optionally to a paired-Machine Project. The Member owns writes. Guild projects events from its kagent Session and retains durable transcript history in PostgreSQL | Privacy, history and live display |
| Thread event | One row of a Thread's append-only log in PostgreSQL, with a sequence number | Never edited. Read state, unread state, session restoration notices, confirmed compactions, and the client's view are all derived from it | The durable record clients render and resume from |
| Input | A queued Member message for a Thread | Admitted once per message ID. Waiting inputs remain visible in FIFO order until admitted, removed, or dispatched via Stop and send | Stable reference for execution and queue control |
| Turn | One piece of Agent work on a Thread | Guild links a hosted Turn to a kagent Task, assembles per-Turn system instructions, and observes it through completion or interruption | Work attributed to an Agent and Member |
| Task | kagent execution for a hosted Turn | Owns model and tool progress, approvals, context occupancy reporting, and terminal output | Execution and durability |
| Run | Guild representation of a Turn or Routine execution | Records the trigger, Member, status, token usage, and terminal summary in PostgreSQL. Guild projects a terminal outcome once | Activity and history |
| Tool call | An invocation and its result | Executes through Guild Gateway (curated org or per-user OAuth MCP), Guild Actor tools, or paired Machine. Paired-Machine write, edit, and shell tools apply static policy and exact-call approval where required | Work outside the model |
| Executor | Where the action runs | Hosted execution uses the kagent Actor or a configured MCP server through Guild Gateway. A paired Machine is scoped to its Member and Project | Execution placement |
| Approval | A decision required before a pending tool call can proceed | Interactive Threads record the Member’s decision and forward it to the active Task. Exact-call receipts authorize one gated dispatch. Unattended Routine runs auto-deny | Human control of tool actions |
| Machine | One paired desktop host that can run tools | Belongs to one Member and is identified by a hardware fingerprint. It is online only while it holds its live socket slot. A tool call on an offline Machine fails explicitly | The Member's own files and environment |
| Project | A named folder on one Machine | Belongs to one Member. One live Project per (Machine, folder). Archiving frees the folder. A Machine with bound Projects cannot be removed | Gives a Thread its working directory and `AGENTS.md` instructions |
| Routine | A Member-owned recurring prompt on a cron schedule and timezone | Guild stores schedules and claims due occurrences durably in PostgreSQL, dispatches to the configured Routine kagent Agent, delivers output to a linked Guild Thread, and auto-pauses after three consecutive failed scheduled runs | Recurring autonomous work with durable delivery |
| Occurrence | Guild record of one Routine execution | Links the Routine to its projected Run, scheduled time, and delivery outcome | Delivery and execution history |
| Notice | One item in a Member's inbox: a routine failure, routine pause, or agent notice | Per Member, with a read marker | Tells a person what happened without them asking |
| Attachment | A file carried by a message or staged by an Agent | Guild stores the object in S3-compatible storage and checks Thread access when serving it | File sharing through conversations |
| App | A published HTML view with named safe (`read`-class) data functions | Owned by the Member the publishing Thread acts for. Data functions execute only safe read-only tools through Guild Gateway under the viewer's reach with no confirmations | Live interactive views that outlast a Thread |
| Skill | A versioned English instruction bundle (`SKILL.md` and supporting files) | Published content-addressed by sha256 in the Org registry, discovered per Turn, tracked in PostgreSQL, and synced to paired Machines | Reusable procedures with provenance |

## Configuration ownership

| Part | Owner |
| --- | --- |
| Identity, active status, admin roles (`guild-admin`), and group membership (`groups` → Teams) | Keycloak OIDC (projected read-only into Guild and Guild Gateway) |
| OIDC issuer, client credentials, claim mapping, and application origin | Deployment configuration |
| Threads, Turn queue, Routines and durable schedules, Projects, Machines, Apps, Skills, Work & Control Center UIs, and live client state | Guild Server (`guild-server` + PostgreSQL + S3 object storage) |
| Hosted LLM routing, provider API keys, spend limits, usage accounting, Integration instances, OAuth 2.1 credential vault, tool curation, Team Integration audiences/requirements, Direct OIDC & Substrate Actor MCP dispatch | Guild Gateway (`guild-gateway`, separate Go process and pod set) |
| kagent A2A/gRPC admission and Hindsight MCP lifecycle gate | Agent Gateway |
| Agent instructions, ModelConfig, Harnesses, execution Sessions and Tasks | kagent and Substrate |
| Private and published memory | Hindsight, with scope chosen by admission and actor identity |

## Glossary

The later documents explain the terms not introduced above. The **In code** column names the table or type where the code's word differs from the domain's.

| Term | Meaning | In code |
| --- | --- | --- |
| Org | The tenant that owns Guild records and workspace settings | `orgs` |
| Member | A person in an Org, authenticated via Keycloak OIDC | `users` |
| Admin | A Member granted the `admin` role by Keycloak | `role = 'admin'` |
| Team | A group of Members synced from Keycloak `groups` | `teams` + `team_members` |
| Agent | A registered kagent Agent (Guild-managed or external) | kagent `Agent` CRD |
| Generated UI | Interactive components an Agent writes into a reply as an `openui` block | `openui` blocks |
| Memory bank | A scoped store for remembered context | Hindsight bank |
| Thread | A conversation of a Member | `chats` |
| Thread event | One row of a Thread's append-only log | `thread_events` |
| Input | Queued Member message for a Thread | `turn_commands` |
| Turn | One piece of Agent work on a Thread | `turn_commands` + kagent Task |
| Task | kagent execution for a hosted Turn | kagent Task |
| Run | Guild representation of a Turn or Routine execution | `agent_runs` (`org_id`, `chat_id`, `kagent_agent`) |
| Turn command | A queued Turn admission, removal, or stop-and-send intent | `turn_commands` |
| Tool call | One tool invocation and its result | `tool_call` / `tool_result` events |
| Tool artifact | Bytes a Tool result does not carry inline (an image, a staged file) | `tool_artifacts` |
| Executor | Where a tool action runs (kagent Actor, MCP server, or paired Machine) | `server` / `machine` |
| Actor | Substrate execution environment for a hosted kagent Agent | Substrate Actor |
| Approval | A Member decision authorizing a gated tool call | exact-call receipt |
| Exec policy | Static rules for paired-Machine shell commands | `server/assets/exec_policy_base.rules` |
| Machine | A paired desktop host | `machines` |
| Machine link | A Machine's live socket to the server | machine socket |
| Project | A folder on a paired Machine | `projects` |
| Routine | A Member-owned recurring cron prompt | `agent_routines` |
| Occurrence | One scheduled or manual Routine execution | `routine_occurrences` |
| Delivery thread | The linked Guild Thread where a Routine posts output and failure notices | `delivery_chat_id` |
| Notice | An item in a Member's inbox | `agent_notices` |
| Attachment | A file uploaded by a Member or staged by an Agent on a Thread | `attachments` |
| Child result | A child Thread's Turn end, delivered to its parent | `child_result` event |
| ModelConfig | kagent resource selecting a model and its Agent Gateway route | kagent `ModelConfig` |
| Personal MCP connection | A Member-configured remote MCP server exposed via the member-filtered Gateway route | `user_mcp_servers` |
| App | A published HTML view with named data functions | `apps` |
| Skill | A published instruction bundle in the Org registry | registry item of kind `skill` |
| Member socket | A client's one WebSocket to the server | `/api/v1/ws` |
| Frame | One tagged message on a socket | `ServerFrame` / `WsServerMsg` |

| Group | Values |
| --- | --- |
| Role | admin · member |
| Access subject | org · team · user |
| Access level | read · edit |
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
