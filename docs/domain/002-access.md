# 002 Access

Access decides who may see and change what, and on whose behalf a Run acts. This document builds on [001 Domain model](001-domain.md).

The server enforces every rule here. Messages, tool results and prompts are inputs to a Turn; they cannot widen what a Member, an Agent, an App, or a Run may do.

## Identities and credentials

Sign-in is SSO-only through Keycloak OIDC. Guild binds the OIDC authorization code to the browser login using S256 PKCE. Before persisting an identity link or issuing a Guild session, Guild verifies that Keycloak returned both a refresh token and a usable signed ID token.

On the first sign-in to a fresh installation, Guild creates the Org using `GUILD_ORG_NAME` (default `Guild`). Guild binds the verified OIDC issuer and subject to the Member. On every sign-in and background token refresh, Guild syncs:

- **Role:** Extracts roles from `GUILD_OIDC_ROLES_CLAIM` (default `realm_access.roles`). Members holding `GUILD_OIDC_ADMIN_ROLE` (default `guild-admin`) receive `admin`; all others receive `member`.
- **Teams:** Syncs `teams` and `team_members` from `GUILD_OIDC_GROUPS_CLAIM` (default `groups`).

Keycloak owns user lifecycle, admin roles, and group membership. Guild exposes member and team directories as read-only views.

Every credential is stamped with the Member's **auth generation** when it is issued, and it is valid only while that generation is current:

| Credential | What it is | Lifetime |
| --- | --- | --- |
| Login session | The opaque bearer token of one browser or desktop client, stored hashed | 30 days, sliding |
| API key | A bearer key for automation: the Org's (no owner) or a Member's own | Until revoked |
| Pairing token | A one-time code that enrolls a desktop, which then holds a paired-Machine session | 30 minutes by default, 1–1440 |
| Connect ticket | A single-use string spent on one socket connect | 30 seconds, in memory |

Revoking a Member's credentials bumps their auth generation and revokes every session, API key, and unused pairing token at once. This happens when Keycloak refuses the Member's current refresh token (`invalid_grant`). Only one provider refresh is in flight per Member across server processes under a PostgreSQL lock. A recheck stores the replacement refresh token encrypted with AES-256-GCM, caches the verified ID token, re-syncs Keycloak roles and groups, and applies its result only to the credential it redeemed. That recheck runs in the background on activity at most once per `GUILD_IDP_RECHECK_SECONDS` (default 900 seconds). A provider outage changes nothing. A role change preserves credentials; the member socket clears a selected Activity Run when the new role no longer permits viewing it, and closes any open Control Center socket immediately when an admin is demoted to `member`.

## Roles

| Role | May |
| --- | --- |
| member | Use the Work client: start and own Threads, own Routines, Machines, Projects, personal MCP connections, personal API keys, and published Apps, install and publish Skills, and read their own usage and activity. Non-admin Members are not allowed to access Control Center |
| admin | Also access Control Center (`/control`, `/api/v1/control/*`, and Control Center WebSockets), manage workspace settings (name, logo, remote-image policy), configure Control Center Thread and Routine target kagent Agents, manage Guild-provisioned kagent AgentTemplates, manage Org API keys, gate Skills and review registry items, view read-only user and team directories, and read the whole Org's usage, activity, and any Member's Thread (read-only) |

Control Center is strictly admin-only. Only Members holding `GUILD_OIDC_ADMIN_ROLE` (default `guild-admin`) may enter `/control`, call `/api/v1/control/*` endpoints (outside OIDC sign-in, session check, logout, and health), or open a Control Center WebSocket (`surface=control` / `/api/v1/control/ws`). Non-admin requests receive `403 Forbidden`, the Control Center SPA displays an access-denied screen with a link back to Work, and the Work client hides Control Center entry points from non-admins.

An admin's read of another Member's Thread is read-only. Every write to a Thread belongs to its owner.

## Access lists

An App and a shared Agent answer "who may reach this" the same way: one list of entries, each naming a subject and a level. The subject is everyone in the Org (`org`), one Keycloak-synced Team (`team`), or one Member (`user`). The level is `read` or `edit`. The owner and an admin always manage the item; an entry never takes that away.

The `org` entry is always `read`: sharing with everyone never hands out management. Team and Member entries carry either level. An `edit` entry manages the item (publishes new versions, renames, updates the access list) but cannot delete it — only the owner and an admin delete.

The list is the whole rule. There is no separate visibility flag: an item is private when its list is empty, shared when the list names Teams or Members, and org-wide when the list holds the `org` entry. A new App starts with an empty list.

A Team entry follows the Keycloak-synced Team membership live: a Member added to the group reaches the item on sync, and one removed loses it. An invisible item and a missing one answer the same 404. Changing a list requires manage access, and one write replaces the whole list.

## Threads

A Thread is readable by its Member and by admins, and writable only by its Member: Turns, stop, stop-and-send, remove queued input, manual compaction, renames, archive, delete, project binding, approval mode, approval decisions, and answers to Agent questions. An archived or deleted Thread refuses new Turns.

Guild preserves child Threads and their tree relationships:

- A child Thread belongs to the Member of its parent Run.
- The Member can read and act on their own child Thread, including cancelling or closing its subtree.
- The root of a tree cannot be closed. Archiving or deleting a Thread closes its whole subtree first.

A Thread binds only to a Project its Member owns. The Thread's Machine follows from the Project.

## Machines and Projects

A Machine belongs to the Member who paired it. Only that Member's client can hold its socket slot. A second instance is displaced, never merged. Removing a Machine revokes the session it paired with and closes its socket. It is refused while Projects are bound to it. Binding does not require the Machine to be online: a tool call on an offline Machine fails as `machine offline`.

## Who a Run acts for

Every Run names the Member it acts for, and every check during the Run is made against that Member:

| Trigger | Acts for |
| --- | --- |
| message | The Member who sent it |
| routine, manual | The Routine's owner (the Member who created it) |
| delegation | The Member of the parent Run |

Guild checks Member access at Turn admission and before dispatching each scheduled or manual Routine occurrence. A Routine's delivery Thread belongs to its owner. A Run never writes into another Member's Thread.

## Exec policy, Approvals, and Unattended Routines

The static execution policy (`server/assets/exec_policy_base.rules`) evaluates shell commands sent to a paired Machine (`project_exec`, enabled only when `GUILD_ALLOW_SHELL_TOOLS=1`). A forbidden command is denied before dispatch. A paired-Machine write (`project_write`), edit (`project_edit`), or shell execution (`project_exec`) claims an exact-call approval receipt for its arguments and Project binding captured at Turn admission. Guild rechecks the active Member and Project binding before dispatch.

In an interactive Thread, a kagent tool binding that requires approval pauses the Task through kagent's HITL extension. Guild evaluates paired-Machine static command rules first: an allowed command resumes automatically and a forbidden command is rejected. Open decisions follow the Thread approval mode (`ask`, `approve_for_me`, `full_access`). `approve_for_me` uses the configured model gateway to review the exact tool call and asks the Member when the judge declines or cannot decide. Guild records the decision against the request and relays it to the active Task, consuming each exact-call receipt once before dispatch.

**Unattended Routine auto-deny:** Routine runs execute unattended. Any tool call that requires approval is automatically denied without pausing for a human, and Guild returns the denial to the kagent Task so the runtime can handle it explicitly.

## Personal MCP and Hosted Execution Authority

Guild resolves Actor credentials through kagent's `AgentIdentityService`, then verifies the Task's active Session and owning Member:

- **Personal MCP (`/api/v1/internal/personal-mcp`):** Resolves strictly the active Thread owner's enabled personal MCP connections stored in PostgreSQL. Credentials are encrypted at rest with AES-256-GCM, decrypted only at call time, and never leak across Members or into prompts. Revoking or disabling a connection immediately removes it from discovery and dispatch.
- **Guild Actor tools (`/api/v1/internal/guild-tools`):** Enforces the active Member's access for Thread history (`thread_history`, `thread_search`), App authoring/sharing/execution, and Skill discovery/install/publishing.
- **Hosted Thread files (`/api/v1/internal/hosted-files`):** Verifies the `guild-hosted-files` Actor JWT and active Thread binding before listing, streaming, or staging files.
- **Scoped memory:** The private Hindsight bank belongs to the Org, Agent, and Member bound to the active Thread. Published memory belongs to the Org and Agent. Access to a shared Agent never grants access to another Member's private memory or Threads.

## App viewer grants

An App's data functions execute through the supported Agent Gateway MCP tool path under the viewer's own reach — sharing an App never lends its author's reach.

- Every function call is validated against the App's declared parameter schema, rate-limited per Member per App, and recorded in audit events.
- A `write`-class, `admin`-class, or confirmation-required function requires viewer confirmation before execution. The viewer chooses **Decline**, **Allow once**, or **Always allow for this app**.
- **Remembered grants** are scoped to `(viewer, App, App version, function)`. Publishing a new App version requires fresh viewer confirmation.
- A viewer can revoke all remembered grants for an App at any time (`DELETE /api/v1/apps/:id/grants`).
- When an Agent invokes `call_app`, the call runs under the active Member's reach and Thread approval policy; the Agent never inherits a viewer's standing page grant.

## Activity and usage

All usage token aggregates, Activity conversation totals, and Skill read stats live in PostgreSQL. An admin reads the whole Org's usage and Thread history, including internal Threads. A Member reads their own non-internal Activity and usage. Activity displays a read-only Thread transcript under the same Org and ownership rules as Thread history. Exported OTLP traces follow the destination's access controls; deployments can disable payload and member-email capture independently.

## Rejected

| Rejected | Reason |
| --- | --- |
| Admins writing into a Member's Thread | Reading is oversight; writing would put words in someone else's conversation |
| Passing credentials to a child Run | Credentials stay at the tool and Gateway boundary; child work acts for the same Member |
| Pausing unattended Routines for human approval | No interactive viewer is present; unattended approval-required actions auto-deny explicitly |
| Sharing an App lending its author's tool reach | Every App data function runs with the viewer's own reach and version-scoped confirmation grants |
| Blocking requests on background IdP recheck | An IdP outage must not become a Guild outage |
| A static allow that skips the gate for compound commands | Shell syntax can hide a second command, so compound commands fall back to `prompt` |
