# 001 Domain model

This document names the concepts of Guild and the rules each one keeps. The code, the wire, the clients and the later documents use these terms. Following [000 Principles](000-principles.md), the model holds only the concepts the work needs.

## Flow

A Member submits a message to a Thread. Guild checks access, admits the Turn and observes its kagent Task. kagent executes the Turn and maintains its Session. Guild records the visible transcript, approvals and Run status and pushes live changes to clients. A recurring Routine originates in kagent and Guild projects its completed Run into history and the configured destination.

```mermaid
flowchart LR
  M[Member] --> T[Guild Thread]
  T -->|admission| K[kagent Task and Session]
  K --> G[agentgateway]
  K --> S[Substrate Actor]
  K -->|updates| T
  T --> H[Hindsight memory]
  T -->|Thread events and Run| C[Clients]
```

## Concepts

Agent, Thread, Turn and Executor form the core; the rest supports them.

| Concept | Definition | Rules it keeps | Why it exists |
| --- | --- | --- | --- |
| Org | The tenant that owns Guild records and member access | Provider routing and credentials belong to deployment configuration. Integration records remain scoped to their Org | Tenant isolation and attribution |
| Member | One person in an Org, with a role (`admin` or `member`) and an identity (`managed` password or `oidc`) | An Org always keeps at least one admin. Revoking a member's credentials revokes all of them at once (see 002) | Every action and every token is attributed to someone |
| Team | A group of Members | Used for agent grants and usage attribution. It holds no data of its own | Sharing and cost reporting at a group level |
| Agent | A named worker with an owner, visibility and Integration grants | Each Member has one private personal Agent. A shared Agent can be private, team-visible or org-visible. Only active Agents start Runs. The deployment maps the Agent to a kagent definition | A worker consistent across its Threads |
| Memory bank | A Hindsight collection used for durable remembered context | Private banks are scoped to the Org, Agent and Member. Explicitly published banks are scoped to the Org and Agent | Context that outlives one Thread |
| Thread | One conversation for an Agent and Member | Can bind a Project. The Member owns writes. Guild projects events from its kagent Session and retains historical Threads | Privacy, history and live display |
| Thread event | One row of a Thread's append-only log, with a sequence number | Never edited. Read state, unread state and the client's view are all derived from it | The durable record clients render and resume from |
| Input | A request or message in a Thread | A Member message is admitted once per message ID | A stable reference for execution and display |
| Turn | One piece of Agent work on a Thread | Guild links a hosted Turn to a kagent Task and observes it through completion or interruption | Work attributed to an Agent and Member |
| Task | kagent execution for a hosted Turn | Owns model and tool progress, approvals and terminal output | Execution and durability |
| Run | Guild representation of a Turn or scheduled execution | Records the trigger, Member, status and terminal summary. Guild projects a terminal outcome once | Activity and history |
| Tool call | An invocation and its result | Executes through the configured tool binding. Guild Machine tools apply static policy and exact-call approval where required | Work outside the model |
| Executor | Where the action runs | Hosted execution uses the kagent Actor or a configured MCP server. A paired Machine is scoped to its Member and Project | Execution placement |
| Approval | A decision required before a pending tool call can proceed | Guild records the current Member’s decision and forwards it to the active Task. Exact-call receipts authorize one gated dispatch | Human control of tool actions |
| Machine | One paired desktop host that can run tools | Belongs to one Member and is identified by a hardware fingerprint. It is online only while it holds its live socket slot. A tool call on an offline Machine fails explicitly | The Member's own files and environment |
| Project | A named folder on one Machine | Belongs to one Member. One live Project per (Machine, folder). Archiving frees the folder. A Machine with bound Projects cannot be removed | Gives a Thread its working directory and project instructions |
| Routine | A saved prompt with a schedule or historical one-time trigger | kagent owns configured recurring schedules. Guild records terminal outcomes and delivers results to a feed or new Thread | Scheduled work and its history |
| Occurrence | Guild record of a Routine execution | Links the Routine to its projected Run and scheduled time | Delivery and execution history |
| Notice | One item in a Member's agent inbox: an agent message, a routine failure or a routine disable | Per Member, with a read marker | Tells a person what happened without them asking |
| Attachment | A file carried by a message | Guild stores the object and checks Thread access when serving it | File sharing through conversations |

## Configuration ownership

| Part | Owner |
| --- | --- |
| Members, Teams, Agent grants and Thread visibility | Guild |
| OIDC issuer, client credentials and application origin | Deployment configuration |
| Agent instructions, ModelConfig, hosted tool bindings and recurring schedules | kagent deployment resources |
| Model upstreams and MCP routes | agentgateway |
| Private and published memory | Hindsight, with scope chosen by Guild |
| Paired Machines, Projects, Integration grants and credentials, Skills and client state | Guild |

## Glossary

The later documents explain the terms not introduced above. The **In code** column names the table or type where the code's word differs from the domain's.

| Term | Meaning | In code |
| --- | --- | --- |
| Org | The tenant that owns Guild records and member access | Provider routing and credentials belong to deployment configuration. Integration records remain scoped to their Org | Tenant isolation and attribution |
| Member | A person in an Org | `users` |
| Admin | A Member with the `admin` role | `role = 'admin'` |
| Team | A group of Members | `teams` |
| Agent | A persistent worker | `agents` |
| Personal agent | The one private Agent each Member has, named Assistant by default | `agents.is_personal` |
| Generated UI | Components an Agent writes into a reply as an `openui` block | `agents.generative_ui`, `packages/genui` |
| Memory bank | A scoped store for remembered context | Hindsight bank |
| Thread | A conversation of an Agent with a Member | `chats` + `agent_threads` |
| Thread event | One row of a Thread's log | `thread_events` |
| Input | Queued instruction for a Thread | inbox item |
| Turn | One piece of Agent work on a Thread | Guild links a hosted Turn to a kagent Task and observes it through completion or interruption | Work attributed to an Agent and Member |
| Task | kagent execution for a hosted Turn | Owns model and tool progress, approvals and terminal output | Execution and durability |
| Run | Guild representation of a Turn or scheduled execution | Records the trigger, Member, status and terminal summary. Guild projects a terminal outcome once | Activity and history |
| Turn command | A queued stop, steer or withdraw for a Turn | `turn_commands` |
| Tool call | One tool invocation and its result | `tool_call` / `tool_result` events |
| Tool artifact | Bytes a Tool result does not carry inline (an image, a staged file) | `tool_artifacts` |
| Executor | Where the action runs | Hosted execution uses the kagent Actor or a configured MCP server. A paired Machine is scoped to its Member and Project | Execution placement |
| Actor | Substrate execution environment for a hosted kagent Agent | Substrate Actor |
| Approval | A decision required before a pending tool call can proceed | Guild records the current Member’s decision and forwards it to the active Task. Exact-call receipts authorize one gated dispatch | Human control of tool actions |
| Exec policy | Static rules for shell commands | `exec_policy_base.rules` |
| Machine | A paired desktop host | `machines` |
| Machine link | A Machine's live socket to the server | machine socket |
| Project | A folder on a Machine | `projects` |
| Routine | A scheduled or one-shot prompt | `agent_routines` |
| Reminder | A historical one-time Routine | `agent_routines.kind = once` |
| Occurrence | Guild record of a Routine execution | Links the Routine to its projected Run and scheduled time | Delivery and execution history |
| Feed thread | The one Thread a Routine delivers into | `agent_threads.routine_feed` |
| Notice | An item in a Member's agent inbox | `agent_notices` |
| Attachment | A file carried by a message | Guild stores the object and checks Thread access when serving it | File sharing through conversations |
| Child result | A child Thread's Turn end, delivered to its parent | `child_result` event |
| ModelConfig | kagent resource selecting a model and its gateway route | kagent ModelConfig |
| Integration | A third-party service the Org connects: one instance of a kind, with its own credentials, tools and audience | `integrations` |
| Skill | A published instruction bundle | registry item of kind `skill` |
| Member socket | A client's one WebSocket to the server | `/api/v1/ws` |
| Frame | One message on a socket | `ServerFrame` / `WsServerMsg` |

| Group | Values |
| --- | --- |
| Role | admin · member |
| Access subject | org · team · user |
| Access level | read · edit |
| Agent status | active · archived · deleting |
| Thread type | user · subagent · routine |
| Input placement | steer · followUp · write |
| Run trigger | message · routine · manual · delegation |
| Run status | queued · running · succeeded · failed · silent · skipped · cancelled |
| Executor | server · machine |
| Approval mode | ask · approve_for_me · full_access · default |
| Exec policy decision | allow · prompt · forbidden |
| Tool class | read · write · admin |
| Routine kind | cron · once |
| Routine delivery | thread · new_chat |
| Occurrence status | pending · claimed · done · failed · skipped |
