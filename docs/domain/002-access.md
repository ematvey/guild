# 002 Access

Access decides who may see and change what, and on whose behalf a Run acts. This document builds on [001 Domain model](001-domain.md).

The server enforces every rule here. Messages, tool results and prompts are inputs to a Turn; they cannot widen what a Member, an Agent, an App, or a Run may do.

## Identities and credentials

Each installation selects one directory authority with `GUILD_IDENTITY_MODE` (Helm `identityMode`). The default is `external`.

In `native` mode, Guild authenticates managed Members by email and password. The server seeds an administrator from `GUILD_NATIVE_ADMIN_EMAIL` and `GUILD_NATIVE_ADMIN_PASSWORD` in the server Secret if no active native administrator with a bcrypt hash exists. Remove the bootstrap values after setup. A restart preserves existing credentials. Passwords contain at least 15 characters and at most 72 bytes. Guild stores bcrypt hashes.

A native administrator session can create accounts, change names, reset passwords, change roles, disable or reactivate Members and manage Teams and memberships. Administrators cannot disable or demote themselves. Password resets, role changes and deactivation advance the credential generation. Native sign-in excludes upstream accounts. Native mode disables upstream sign-in, refresh synchronization and SCIM provisioning. Existing accounts retain their identifiers. Operators revoke previous user sessions when switching modes.

In `external` mode, sign-in uses configured upstream Identity Providers. Guild supports both **OIDC 1.0** (binding the authorization code to the browser login with S256 PKCE, with RP-Initiated Logout via `end_session_endpoint`) and **native SAML 2.0 SP** (with XML-DSig signature verification, anti-XSW structural checks, audience/recipient/time-window validation, and assertion-ID replay protection). Providers are configurable per organization in Control Center (`auth_providers`, with client secrets encrypted at rest using AES-256-GCM) alongside the deployment-configured `GUILD_OIDC_*` environment fallback. For deployment-configured (`env`) OIDC providers, Guild verifies that the IdP returned both a refresh token and a usable signed ID token before persisting an identity link or issuing a Guild session; org-configured database OIDC providers store refresh tokens when issued and also support non-refresh OIDC flows.

On the first sign-in to a fresh installation, Guild creates the Org using `GUILD_ORG_NAME` (default `Guild`). Guild binds the verified issuer and subject (`oidc_issuer`, `oidc_subject`; SAML issuer and `NameID` for SAML 2.0) to the Member. On every sign-in and background OIDC token refresh, Guild syncs read-only from the upstream Identity Provider:

- **Org role (`admin` / `member`):** Extracts the provider's configured roles claim/attribute (`GUILD_OIDC_ROLES_CLAIM`, default `realm_access.roles`, for OIDC; configured role attribute for SAML) solely to derive Guild organization admin status. Members holding the configured admin role (`GUILD_OIDC_ADMIN_ROLE`, default `guild-admin`) receive Guild `admin`; all others receive `member`.
- **Teams (Guild Groups):** Syncs non-SCIM `teams` and `team_members` from the provider's configured groups claim/attribute (`GUILD_OIDC_GROUPS_CLAIM`, default `groups`, for OIDC; configured group attribute for SAML). Guild Teams are the single group plane for Integration connection authorization, Integration personal-connection onboarding prompts, Execution Profile restrictions (`allowed_teams`), and App/Space/Agent Access lists.

### SCIM 2.0 Directory Provisioning (`/scim/v2/*`)

Organizations may optionally enable RFC 7643/7644 SCIM 2.0 directory provisioning under `/scim/v2/*`, authenticated by org-scoped bearer tokens (`scim_tokens`, SHA-256 hashed at rest and managed by admins in Control Center). SCIM pre-provisions users (with profile attributes such as display name, given/family name, title, department, `external_id`, and `active` status, initially with `identity_type = 'scim'`) and `scim_managed` teams in advance of first login:

- **Seamless SSO linking:** First OIDC or SAML sign-in links automatically to a matching pre-provisioned `scim` user while preserving their user ID, profile attributes, and team memberships. Inactive (`active = false`) users are refused sign-in.
- **Authoritative group ownership:** SCIM is authoritative for `scim_managed` team memberships — SSO token and assertion group claims neither remove Members from nor re-add Members to `scim_managed` teams. Non-SCIM teams continue to follow SSO claims read-only.
- **Immediate offboarding:** Deactivating a user via SCIM (`active = false` via `PUT`/`PATCH`, or soft-deactivation via `DELETE /scim/v2/Users/{id}`) immediately bumps their auth generation and revokes all active login sessions, API keys, unused pairing tokens, and Guild Gateway access (`DELETE` also removes them from `scim_managed` teams while preserving foreign-key history on Threads and audit logs).

In external mode, the upstream Identity Provider (and optional SCIM 2.0 directory) owns authentication, active/disabled lifecycle, org admin role, and group membership. Guild and Guild Gateway project the org role (`admin`/`member`) and Guild Teams read-only; Guild never edits local org roles or IdP/SCIM group memberships.

Every credential is stamped with the Member's **auth generation** when it is issued, and it is valid only while that generation is current:

| Credential | What it is | Lifetime |
| --- | --- | --- |
| Login session | The opaque bearer token of one browser or desktop client, stored hashed | 30 days, sliding |
| API key | A bearer key for automation: the Org's (no owner) or a Member's own | Until revoked |
| MCP OAuth grant | An external MCP client's authorization for one Member: opaque access token (`gmo_`) and rotating refresh token (`gmr_`), both stored hashed; authorization codes (`gmc_`) are single-use and stored hashed | Access 1 hour; refresh until rotated, revoked, or expired; code 5 minutes |
| Pairing token | A one-time code that enrolls a desktop, which then holds a paired-Machine session | 30 minutes by default, 1–1440 |
| Connect ticket | An HMAC-SHA256 signed single-use token spent on one socket connect (atomically claimed from its issuing replica over Core NATS) | 30 seconds |

The Guild MCP endpoint (`/mcp`) uses OAuth 2.1 authorization-code with S256 PKCE, Dynamic Client Registration, and a consent screen served by the Guild client at `/oauth/authorize`. The signed-in Member's session authorizes the request through `GET /api/v1/oauth/authorize/context` and `POST /api/v1/oauth/authorize/decision`. Every authorization response carries the `iss` parameter. Public clients use `token_endpoint_auth_method = none`; confidential clients authenticate with `client_secret_basic` or `client_secret_post`. `client_credentials` is not supported. A grant acts only for the consenting Member. Refresh tokens rotate on every use. Revoking a token, or replaying a rotated, revoked, or expired refresh token, revokes its whole family. Access and refresh tokens stay valid only while the Member is active and their auth generation matches.

Revoking a Member's credentials bumps their auth generation and revokes every session, API key, unused pairing token, Gateway access, and MCP OAuth token at once. This happens immediately on SCIM deactivation (`active = false` or `DELETE`) or when an upstream OIDC provider refuses the Member's current refresh token (`invalid_grant`).

OIDC providers that issue refresh tokens remain subject to periodic background IdP recheck (`IDPRecheck`). Only one provider refresh is in flight per Member across server processes under a PostgreSQL lock. A recheck stores the replacement refresh token encrypted with AES-256-GCM, caches the verified ID token, re-syncs IdP roles and non-SCIM groups, and applies its result only to the credential it redeemed. That recheck runs in the background on activity at most once per `GUILD_IDP_RECHECK_SECONDS` (default 900 seconds). A provider outage changes nothing. SAML 2.0 providers and non-refresh OIDC providers rely on SCIM deactivation, session expiry, and RP-Initiated Logout. A role change preserves credentials; the member socket clears a selected Activity Run when the new role no longer permits viewing it, and closes any open Control Center socket immediately when an admin is demoted to `member`.

## Roles

| Role | May |
| --- | --- |
| member | Use the Guild app: start and own Threads, connect their own accounts for Integrations permitted for their Guild Teams or org-wide or prompted for their Guild Teams, authorize external MCP clients for their own account, own Routines, Machines, Projects, personal Swarms, personal API keys, and published Apps, create and own Spaces when permitted by the Org's `space_creation_policy`, read and edit permitted Spaces, install and publish Skills, and read their own usage and activity. Non-admin Members cannot access Organization settings |
| admin | Also access Organization settings (`/org/*`) inside the Guild app, configure upstream Identity Providers (OIDC 1.0 and SAML 2.0) and SCIM 2.0 provisioning tokens, configure multi-connection Integrations (priority-ordered Shared Connections and optional Member Auth), tool curation, Guild Team authorization and per-team onboarding prompts (backed by Guild Gateway), run the Access Tester across Users and Teams, manage workspace settings (name, logo, remote-image policy), manage Space creation policy (`space_creation_policy`), embedding, and quota settings, manage Execution Profiles (including Thread and Routine default Profiles), manage Org API keys, gate Skills and review registry items, administer native directories or view external directories, and read the whole Org's usage, activity, and any Member's Thread (read-only) |

Organization settings are strictly admin-only. Only native admins or Members holding the configured external admin role (`GUILD_OIDC_ADMIN_ROLE`, default `guild-admin`) may open Organization settings (`/org/*`) or call admin API endpoints. Non-admin API requests receive `403 Forbidden`, and the app hides Organization settings entry points from non-admins.

An admin's read of another Member's Thread is read-only. Every write to a Thread belongs to its owner.

## Access lists

An App, a Space, a Project, and a shared Agent answer "who may reach this" the same way: one list of entries, each naming a subject and a level. The subject is everyone in the Org (`org`), one IdP- or SCIM-synced Team (`team`), or one Member (`user`). The level is `read` or `edit`. The owner and an admin always manage shared items; an entry never takes that away.

The `org` entry is always `read`: sharing with everyone never hands out management. Team and Member entries carry either level. For Apps and shared Agents, an `edit` entry manages the item (publishes new versions, renames, updates the access list) but cannot delete it — only the owner and an admin delete. For Spaces, `edit` collaborators manage documents, folders, and assets inside the Space (uploading, authoring, organizing, and versioning content), while only the Space owner and Org admins manage sharing (Access lists via `/api/v1/access/space/{id}`), `agent_writable`, ownership transfer, and Space deletion. For Projects, `read` collaborators see the Project, read its standing instructions, see any linked Spaces their own Space Access lists permit, link and unlink their own approved local folders, and start their own private Threads inside the Project; `edit` collaborators additionally edit the Project's name, description, standing instructions, and linked Spaces; only the Project owner and Org admins manage Project sharing (`/api/v1/access/project/{id}`), and only the Project owner archives or deletes the Project. Unshared private Spaces and Projects stay strictly invisible to non-owners, including Org admins; Org admins manage shared and org-wide Spaces and Projects.

There is no separate personal vs organization Space or Project class or separate visibility flag: the Access list is the whole rule. An item is private when its list is empty, shared when the list names Teams or Members, and org-wide when the list holds the `org` entry. A new App, Project, or Space starts with an empty list.

Projects link to standalone Spaces through `project_spaces` under strict Space ACLs: linking a Space to a Project never widens that Space's Access list. Each Member sees only the linked Spaces they already have access to. When a Project has members who lack access to a linked Space, Guild surfaces the gap and lets the Space owner or an Org admin additively copy the Project's Access list onto that Space in one action without downgrading existing grants.

Projects also show per-Member local folder links through `project_machine_roots`. A Member with Project `read` access links and unlinks their own approved `machine_roots` from the same Organization, and Project creation accepts initial linked Spaces and local folders together. Adding a new folder from a Project approves that folder on the Member's connected Machine (`machine_roots`) and links it (`project_machine_roots`) in one action. Every Project member sees that a link exists, with its label and the owner's label. Only the folder owner sees its path and Machine, and only a Turn owned by that owner acts inside the folder. A Project owner or Org admin can also unlink another Member's folder from the Project, and revoking a Member's Project access removes their local folder links on that Project. Unlinking a folder, removing its root, or deleting the Machine removes the link without touching the root or the Project.

A Team entry follows the synced Team membership live: a Member added to the group (via SSO sync or SCIM provisioning) reaches the item on sync, and one removed loses it. An invisible item and a missing one answer the same 404. Changing a list requires manage access (owner or Org admin for Spaces and Projects; owner, admin, or `edit` for Apps and shared Agents), and one write replaces the whole list.

Routines, Subagents, and safe read-only App functions enforce the active Member's or viewer's Space `read` access on every list, search, and document read; an execution never reaches Spaces outside that Member's current Access lists (and a Project's linked Spaces are included automatically in unscoped search for Turns in that Project). Agent document writes (`space_create_document`, `space_update_document`) are double-gated: the Space must have `agent_writable` enabled (toggled only by the Space owner or an Org admin) and the active Member must hold `edit` access (or own or administer the Space). Agent Space creation (`space_create`), Space linking (`project_link_space`), and local folder linking (`project_link_local_folder`) always require explicit Member approval. Every agent edit creates a normal immutable document version. Read-only Apps never invoke Space write tools.

Space creation is governed by the Org's `space_creation_policy` (`admins` by default, configurable to `members` in Control Center). Admins always have permission to create Spaces; non-admin Members may create Spaces only when `space_creation_policy` is set to `members`.

## Threads

A Thread is readable by its Member and by admins, and writable only by its Member: Turns, stop, stop-and-send, remove queued input, manual compaction, renames, archive, delete, project binding, approval mode, approval decisions, and answers to Agent questions. An archived or deleted Thread refuses new Turns.

Guild preserves child Threads and their tree relationships:

- A child Thread belongs to the Member of its parent Run.
- The Member can read and act on their own child Thread, including cancelling or closing its subtree.
- The root of a tree cannot be closed. Archiving or deleting a Thread closes its whole subtree first.

A Thread binds to any non-archived Project its Member owns or has `read` or `edit` access to. Each Member's Threads inside a shared Project stay strictly private to their author, and sharing a Project never lends the owner's Integrations, personal credentials, Spaces, or paired Machines.

## Machines and Projects

A Machine belongs to the Member who paired it. Only that Member's client can hold its socket slot. A second instance is displaced, never merged. Its owner renames its display label without changing the device name reported at connect. Removing a Machine revokes the session it paired with and closes its socket. Connected personal Machines report discovered external CLI/ACP harnesses and models over telemetry and push updates to their owner over `machine_list`. Approved local root folders (`machine_roots`) are configured per Machine by its owner in Settings → Devices; any Turn owned by that Member can dynamically discover online Machines and approved folders without requiring a Project binding, and a local tool call on an offline Machine fails as `machine offline`. Other Members never see or access another Member's Machines, and org/team/channel headless Runs never dispatch onto a Member's personal Machine. A Project local folder link shows only the folder label and its owner's label to other Members, never the path, Machine, or live state.

Personal Swarms (`agent_swarms.owner_user_id` and `swarm_instances.owner_user_id`) belong strictly to their creating Member: they are invisible to other Members and Org admins, cannot be assigned to shared Board Tasks, and execute external-harness participants exclusively on their owner's connected personal Machines.

## Who a Run acts for

Every Run names the Member it acts for, and every check during the Run is made against that Member:

| Trigger | Acts for |
| --- | --- |
| message | The Member who sent it |
| routine, manual | The Routine's owner (the Member who created it) |
| delegation | The Member of the parent Run |

Guild checks Member access at Turn admission and before dispatching each scheduled or manual Routine occurrence. A Routine's delivery Thread belongs to its owner. A Run never writes into another Member's Thread.

## Exec policy, Approvals, and Unattended Routines

The static execution policy (`server/assets/exec_policy_base.rules`) evaluates shell commands sent to a paired Machine (`machine_exec`). Parentheses, braces, dollar signs and backticks require approval even when the first command is allowlisted. A forbidden command is denied before dispatch; an allowlisted read-only command executes directly without prompting. A paired-Machine write (`machine_write`), edit (`machine_edit`), or non-allowlisted shell execution (`machine_exec`) claims an exact-call approval receipt for its arguments and approved root (`root_id`). Guild rechecks the active Member and root ownership before dispatch.

In an interactive Thread, a tool call that requires approval pauses the active Turn on a durable promise while Guild evaluates paired-Machine static command rules first: an allowed command resumes automatically and a forbidden command is rejected. Open decisions follow the Thread approval mode (`ask`, `approve_for_me`, `full_access`). `approve_for_me` uses the Thread's configured model through Guild Gateway to review the exact tool call and asks the Member when the judge declines or cannot decide. Only a call the Member must decide appears as a pending approval: a call settled by the mode or the judge records its request and decision together in one transaction, so it never shows an approval card or blocks the Thread. Guild settles the authoritative decision in PostgreSQL, resumes the waiting Turn, and consumes each exact-call receipt once before dispatch.

**Unattended runs:** Routine runs, async subagents, and unattended headless runs evaluate `full_access` and `approve_for_me` judge policies inside `guild-worker`. Any tool call that still requires interactive human confirmation is automatically denied without pausing for a human, and the agent loop receives the denial as a tool result.

## Integration Authorization, Priority Resolution, and Hosted Execution Authority

The selected directory supplies only users (and org `admin` status), Teams, and Team memberships. All Integration access control, connection priorities, tool curation, and onboarding prompts live in Guild Control Center and are evaluated against **Guild Teams**:

- **Guild Teams → Access control:** Every Shared Connection and every Integration's Member Auth declares an `audience_mode` (`org` for everyone in the org, `teams` for specific Guild Teams listed in `allowed_teams` matched case-insensitively, or `admins` for org admins only). For Guild Web and hosted Agent Turns, Guild evaluates the Member's synced Guild Teams (`team_members`). For Direct `/mcp` clients, Guild verifies groups live from the caller's OIDC JWT (falling back to synced memberships only when the groups claim is omitted).
- **Guild Teams → Onboarding prompts:** Within Guild, admins configure per Team (`required_teams`) which Integrations members are expected/prompted to connect personally. These per-team prompts drive the Work onboarding modal and live notification badge independently of connection access lists.

One Integration (for example, `slack` or `gitlab`) is a container holding:

- **0..N named Shared Connections** (`default`, `basic`, `extended`, etc.) explicitly ordered by admin-defined **strength priority** (higher priority = stronger). Each Shared Connection carries its own encrypted credentials, an optional tool ceiling (`read`, `write`, or `admin`; unset means no ceiling), optional per-tool overrides, Guild Team authorization (`audience_mode: "org" | "teams" | "admins"` and `allowed_teams`), an explicit **"Allow autonomous agents"** toggle (**off by default**), and an optional collapsed upstream URL override.
- **Optional Member Auth ("Members can connect their own account")** on the same Integration, supporting three methods — **Automatic OAuth (DCR)** (no OAuth app registration required), **OAuth App (Static)** (Client ID/Secret + callback), or **Personal API token / header** — plus Guild Team authorization (`audience_mode: "org" | "teams" | "admins"` and `allowed_teams`) and `required_teams` onboarding prompts.

### Deterministic Priority Resolution (per tool)

When evaluating or executing a tool on an Integration for a Member, Guild Gateway resolves the executing connection deterministically per tool:

1. **Personal connection first:** If the Member has a connected, healthy, and permitted personal connection that allows the tool, it always wins.
2. **Strongest allowed Shared Connection:** Otherwise, Guild Gateway selects the highest-priority Shared Connection authorized for the Member's Guild Teams (or org-wide / admin) that permits the tool (respecting its tool ceiling and per-tool overrides). A tool ceiling is optional; when a connection sets no ceiling, the class check is skipped and the connection permits every tool class. Tool curation and per-tool overrides still apply. An org admin override qualifies an org admin for a teams-restricted connection without changing that connection's ceiling.
3. **Expired/errored personal fallback:** If the Member's personal connection is expired or errored, tools covered by an allowed Shared Connection gracefully fall back to the strongest allowed Shared Connection; personal-only tools return an explicit reconnect error.
4. **Audit attribution:** Every `integration.tool_called` audit record logs the exact executing connection (`personal` or `shared:<name>`).

### Control Center Access Tester

Identity, org admin status, and Team memberships stay in the selected directory while Integration configuration, connection priorities, tool curation, Guild Team authorization, and per-team onboarding prompts live in Guild Gateway (edited through Control Center). Control Center provides an interactive **Access Tester** per Integration (queryable by User or Team) showing synced Guild Teams, connection qualification, winning priority connection, onboarding requirement, and effective per-tool allow/block reasons.

### Hosted Execution Authority

Guild Gateway and Guild Server resolve Substrate Actor credentials by verifying Substrate ES256 Actor JWTs directly against PostgreSQL `actor_bindings` and current live `users` and `team_members` records. Actors never receive user OIDC tokens, LLM provider keys, org connector secrets, or personal credentials:

- **Guild Gateway MCP (`/mcp/*` — Actor & Direct OIDC listeners):** Enforces Guild Team authorization (synced teams for Web/Actor, live OIDC JWT groups verification for Direct `/mcp`), deterministic per-tool priority resolution, tool curation, and personal connections. Non-human (`bot`) Actors receive only Shared Connections where **"Allow autonomous agents"** is explicitly enabled (off by default) and `audience_mode` permits the workload (`org`, or `teams` matching the workload's bound groups), and never receive `admins`-only or personal Member Auth connections. Integration secrets, provider LLM keys, and Member tokens are encrypted at rest inside Guild Gateway with its own key, separate from Guild Server. `guild-gateway` serves Integration, priority-ordered Shared Connection (with decrypted secrets), and LLM provider/route config from an immutable in-RAM `atomic.Pointer` snapshot (periodic background refresh plus immediate write-through invalidation on admin mutations) so `/mcp` and `/v1/*` hot paths never query PostgreSQL for config. Revoking or disabling a connection invalidates the snapshot immediately and removes it from discovery and dispatch.
- **Guild Actor tools (`/api/v1/internal/guild-tools`):** Enforces the active Member's access for Thread history (`thread_history`, `thread_search`), Space discovery, catalog listing, retrieval, and double-gated document writes (`spaces_list`, `spaces_search`, `space_list_documents`, `space_read_document`, and — only when `agent_writable` is enabled and the active Member holds `edit` access — `space_create_document`, `space_update_document`), App authoring/sharing/execution, and Skill discovery/install/publishing. External MCP callers reach only the read-only subset through Guild Gateway: `thread_history`, `thread_search`, `recent_threads`, `spaces_list`, `spaces_search`, `space_list_documents`, `space_read_document`, `app_list`, `app_get`, `app_call_function`, `skill_search`, `skill_read`, and `list_routines`.
- **Hosted Thread files (`/api/v1/internal/hosted-files`):** Verifies the `guild-hosted-files` Actor JWT and active Thread binding before listing, streaming, or staging files.
- **Scoped memory:** Memory hooks receive only the Org, Profile, and verified Member principal of the active Thread. Access to a shared Agent or Profile never grants access to another Member's Threads or private memory.

## App Execution Authority

An App's data functions execute through Guild Gateway under the viewer's own Guild Team authorization, deterministic per-tool connection priority resolution, tool curation, and connected personal account — sharing an App never lends its author's reach:

- Every function call is validated against the App's declared parameter schema, rate-limited per Member per App, and recorded in audit events.
- Apps execute **only safe (`read`-class, non-`always_ask`) tools** (and viewer-scoped Space read queries). `write`-class, `admin`-class, and confirmation-gated tools are refused at publish and at runtime; Apps never prompt for tool confirmations or store standing App grants.
- When an Agent invokes `call_app`, the call runs the same safe read-only function under the active Member's reach.

## Activity and usage

All usage token aggregates, Activity conversation totals, and Skill read stats live in PostgreSQL. An admin reads the whole Org's usage and Thread history, including internal Threads. A Member reads their own non-internal Activity and usage. Activity displays a read-only Thread transcript under the same Org and ownership rules as Thread history. Exported OTLP traces follow the destination's access controls; deployments can disable payload and member-email capture independently.

## Rejected

| Rejected | Reason |
| --- | --- |
| Admins writing into a Member's Thread | Reading is oversight; writing would put words in someone else's conversation |
| Passing credentials to a child Run | Credentials stay at the tool and Gateway boundary; child work acts for the same Member |
| Pausing unattended Routines for human approval | No interactive viewer is present; unattended approval-required actions auto-deny explicitly |
| Sharing an App lending its author's tool reach | Every App data function runs with the viewer's own reach using safe read-only tools only |
| Blocking requests on background IdP recheck | An IdP outage must not become a Guild outage |
| A static allow that skips the gate for compound commands | Shell syntax can hide a second command, so compound commands fall back to `prompt` |

## Task responsibility

The executor is the assigned Member, Profile or Swarm. A Task may also name a
human owner and reviewer. These roles are independent of the executor. They
grant no access. Each named Member must belong to the Organization and have
write access to the Task. The creator, current owner or administrator can
change these roles with Task write access. Changes appear in Task activity.

The owner's Inbox receives open questions and blocked Tasks. All Members with
write access may answer public questions. The reviewer's Inbox receives review
requests. When a reviewer is named, only that Member can approve, request
changes, move a Task from review back to work, or mark the Task done. An agent
acting for that Member cannot sign off. Without a named role, the ordinary
Task permissions apply.

An inactive or inaccessible owner cannot receive questions. Writers then see
the questions in their Inbox. An unavailable reviewer retains the sign-off
requirement. The owner or creator sees the review request for reassignment.

## Team swarms

An administrator creates each Swarm in one Team. Administrators can manage definitions. Only current members of the owning Team can start, view, post to or end its direct conversations. A Task link neither adds conversation readers nor grants Task access. Guild checks the viewer’s Task access before including the link. An unassigned definition requires team selection before direct use.

Each Swarm template owns its participant Profiles. Copying a global agent copies its configuration, including the prompt, model and tool policy. The copy has separate memory and per-task sessions. A Profile slug is unique within its template. Repeated instances of a participant share that definition and run in separate Threads. Only the owning Swarm may use a private Profile. The global agent directory, direct assignments, Routines and board membership selectors use global Profiles.
