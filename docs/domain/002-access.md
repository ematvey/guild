# 002 Access

Access decides who may see and change what, and on whose behalf a Run acts. This document builds on [001 Domain model](001-domain.md).

The server enforces every rule here. Messages, tool results and prompts are inputs to a Turn; they cannot widen what a Member, an Agent or a Run may do.

## Identities and credentials

A Member signs in through the deployment's configured OIDC identity provider using S256 PKCE. Guild binds the verified issuer and subject to the Member. A verified email allows initial provisioning or a first binding to an existing unbound OIDC Member. Later sign-ins resolve the bound subject. Authentication, active/disabled status, Roles (`admin` or `member`), and Team memberships are owned by the OIDC identity provider and projected read-only into Guild and Guild Gateway; Guild does not edit local roles or Team memberships.

Every credential is stamped with the Member's **auth generation** when it is issued, and it is valid only while that generation is current:

| Credential | What it is | Lifetime |
| --- | --- | --- |
| Login session | The opaque bearer token of one browser or desktop client, stored hashed | 30 days, sliding |
| API key | A bearer key for the gateway and the integration tool API: the Org's (no owner) or a Member's own | Until revoked |
| Pairing token | A one-time code that enrolls a desktop, which then holds a session | 30 minutes by default, 1–1440 |
| Connect ticket | A single-use string spent on one socket connect | 30 seconds, in memory |

Revoking a Member's credentials bumps their generation and revokes every session, API key and unused pairing token at once. It happens on an admin password reset and when the OIDC provider refuses the Member's current refresh token. Only one provider refresh is in flight per Member across server processes. A recheck stores a replacement refresh token encrypted and applies its result only to the login credential it redeemed. That recheck runs in the background on activity, at most once per interval. A provider outage changes nothing. A role change preserves credentials. The member socket clears a selected Activity Run when the new role no longer permits viewing it.

## Roles

| Role | May |
| --- | --- |
| member | Use the Agents and Apps visible to them, connect their own personal accounts for Integrations available to their Teams, own their Threads, Machines, Projects, and API keys, install skills, and read their own usage and activity |
| admin | Also configure Integrations, tool curation, Team audiences and Team-required personal connections in Control Center, inspect effective Member-to-Tool access across the Org, manage workspace settings and every non-personal Agent, read the whole Org's usage and activity, and read any Member's Thread |

Role assignment (`admin` or `member`) and Team membership come from the OIDC identity provider. An admin's read of another Member's Thread is a read only. Every write to a Thread belongs to its owner.

## Agents

An Agent is visible to a Member when the Member owns it, when the Member is an admin (every Agent of the Org, personal ones included, for inspection and analytics), or when it is not personal and its Access list names the Member, names one of the Member's Teams, or shares it with everyone. Seeing an Agent gives one of two levels:

| Level | Who | Allows |
| --- | --- | --- |
| manage | The owner, an admin, and an `edit` entry | Edit the Agent and its Access list, archive, delete and restore it; create and run its Routines |
| use | Anyone else who sees it | Start Threads with it |

A personal Agent is visible to its owner and to admins, and reaches no other Member. Its Access list stays empty.

### Access lists

An Agent and an App answer "who may reach this" the same way: one list of entries, each naming a subject and a level. The subject is everyone in the Org, one Team, or one Member. The level is `read` or `edit`. The owner and an admin always manage the item; an entry never takes that away.

The org entry is always `read`: sharing with everyone never hands out management. Team and Member entries carry either level. An `edit` entry manages the item but cannot delete it — only the owner and an admin delete.

The list is the whole rule. There is no separate visibility flag: an Agent or an App is private when its list is empty, shared when the list names Teams or Members, and org-wide when the list holds the org entry. A new Agent or App starts with an empty list.

A Team entry follows the Team's membership: a Member added to the Team reaches the item at once, and one removed from it loses the item. An invisible item and a missing one answer the same 404. Changing a list needs manage, and one write replaces the whole list.
 The chat composer offers each Member only their own personal Agent and the shared Agents they can use, never another Member's personal Agent. It cannot be made non-private, archived or deleted. An invisible Agent and a missing one answer the same 404.

Status limits use. Only an `active` Agent starts Runs. Archiving cancels its in-flight Runs. A `deleting` Agent keeps its Threads readable through a grace period (30 days by default), refuses new Threads and Turns with `agent_deleting`, and is purged afterwards. Restore works from `archived` or `deleting`.

## Threads

A Thread is readable by its Member and by admins, and writable only by its Member: Turns, renames, archive, delete, project binding, approval mode, approval decisions, answers to Agent questions, stop, steer and compact. An archived or deleted Thread refuses new Turns.

Guild preserves child Threads and their tree relationships for existing conversations. Hosted delegation runs inside kagent.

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
| routine, manual | The Routine's creator |
| delegation | The Member of the parent Run |

Guild checks Agent activity and Member access at Turn admission and checks them again before projecting a native scheduled execution. A Routine's Guild delivery belongs to its creator. A Run never writes into another Member's Thread.

## Tools

The Tools a Turn may call are the intersection of three things:

1. **The Agent's reach:** its built-in allowlist (all tools, or a selected list), which also decides the Trait tools, and its Integration list, each entry with a class ceiling (`read` < `write` < `admin`). With `selected` tools the list is explicit: an Integration reaches the Agent only when someone adds it. With `all` tools the list is derived at every read and has nothing to set: every enabled Integration that everyone who can use the Agent may reach, at the lowest ceiling the audience grants any of them. A personal Agent follows its owner's reach; a shared one never gives anyone more than their own, so it never warns.
2. **The Org's curation:** every Integration tool, built in or discovered from an MCP server, is on unless an admin turned it off.
3. **`admin`-class tools are admin-only,** whatever the Agent's ceiling says.

The Agent's list supersedes the caller's own access: everyone who can use the Agent reaches what it lists. Who may use the Agent is its visibility and grants.

### Integration audiences and effective tool access

An Integration has an audience configured in Control Center and enforced by Guild Gateway: `org` (every member, up to an Org-wide ceiling), `team` (named IdP Teams, each with its ceiling), or `admins`. A new Integration starts at `admins`. Ceilings in an audience are `read` or `write`; an admin always counts as `admin`. For per-user OAuth Integrations, an admin also marks which IdP Teams are **required** to connect their own account; Guild surfaces missing or expired required connections to each affected Member in onboarding and through a live badge counter.

Identity and group membership stay in the OIDC identity provider while Integration configuration, tool curation, and Team-to-Integration policy live in Guild Gateway (edited through Control Center). Guild combines the projected IdP Teams and Roles with Guild Gateway's Integration audiences, tool curation, and personal connection status to display an explicit **effective Member-to-Tool access view** showing which Member can reach which Tool and whether a required personal connection is connected or missing.

The audience is checked when someone adds an Integration to an Agent or raises an entry's ceiling: the Member must manage the Agent and their own audience ceiling must be at least the entry's. Lowering or removing an entry needs only manage. Narrowing an audience removes no entry.

Where an Agent gives someone more of an Integration than its audience grants them, the Agent and the Integration's Access tab show a warning naming who (every member, a Team, or a Member granted the Agent by name, its owner included) and what. Nothing composes the two at call time.

A direct OIDC MCP client connecting to Guild Gateway has no Agent between it and the Integration, so the caller's own IdP Team audience ceiling and personal OAuth connections decide. An App's data function follows the same rule for whoever opens the App — sharing an App never lends its author's reach, and Apps may invoke only safe (`read`-class, non-confirmation) tools (see 004).

A per-user OAuth Integration acts strictly as the authenticated Member's own connected external account. A shared org Integration uses its configured org credential, and an Integration that impersonates (such as Google Workspace delegation when used) refuses a call without a verified human Member identity. Integration secrets, provider LLM keys, and Member OAuth tokens are encrypted at rest inside Guild Gateway with its own key, separate from Guild Server, and never appear in a snapshot, a prompt, a Thread, or a client.

## Exec policy and Approvals

The static execution policy evaluates commands sent to a paired Machine. A forbidden command is denied before dispatch. A Machine write or execution claims an approval for its exact arguments and Project binding. Guild rechecks the active Member and that binding before dispatch.

A kagent tool binding can require approval. The Task pauses for a decision. Guild evaluates its paired-machine command rules first. An allowed command resumes automatically and a forbidden command is rejected. Open decisions follow the Thread approval mode. Approve for me uses the configured model gateway to review the exact tool call, and asks the Member when the judge declines or cannot decide. A shared grant that explicitly requires a human always asks. Guild records the decision against the request and relays it to the current Task. Guild connectors check the live grant and exact receipt before dispatching gated calls.

App data functions execute only safe (`read`-class, no-confirmation) tools under the viewer's own IdP Team audience, tool curation, and personal connection status. Apps never request tool confirmations or store standing App grants.

## Hosted execution authority

Guild Gateway and Guild Server verify Substrate Actor credentials through kagent (`ResolveAgentIdentity`) and live Session ownership (`kagent_identity.session_owner`). Actors never receive user OIDC tokens, LLM provider keys, org connector secrets, or personal OAuth tokens. Guild Gateway narrows Org and Personal MCP discovery and execution to the verified Member's IdP Teams, Integration grants, tool curation, and connected personal accounts; non-human (`bot`) Actors receive only allowed org-shared read integrations and never personal OAuth integrations.

The private Hindsight bank belongs to the Org, Agent and Member bound to the active Thread. Published memory belongs to the Org and Agent and uses explicit scope. Access to an Agent does not grant access to another Member's private memory or Threads.

## Activity and usage

An admin reads the whole Org's usage and Thread history, including internal Threads. A Member reads their own non-internal Activity. Activity displays a read-only Thread transcript under the same Org and ownership rules as Thread history. Exported OTLP traces are visible according to the destination's access controls. The deployment can disable payload and member-email capture independently. An admin's personal Agent carries the same read as its `guild` tools.

## Rejected

| Rejected | Reason |
| --- | --- |
| Admins writing into a Member's Thread | Reading is oversight; writing would put words in someone else's conversation |
| Admins seeing personal Agents | A personal Agent is the Member's private assistant, so admins get a 404 |
| Linking an OIDC login to a password account by email | An email match is not proof of ownership |
| Passing credentials to a child Run | A spawned worker acts for the same Member under the parent Agent’s current allowlist. Credentials stay at the tool boundary |
| Account impersonation by a shared Agent | Shared Agents have no account binding contract; the acting-scope setting cannot enable impersonation |
| Guild-side argument filters (repo, channel or pipeline allowlists) | Per vendor, easy to get wrong, and the raw `api` tool goes around them. The vendor token is the scope |
| Blocking a request on the IdP recheck | An IdP outage would become a Guild outage |
| A static allow that skips the gate for compound commands | Shell features can hide a second command, so they fall back to `prompt` |

## Known gaps


- The `deleted` Agent status exists in the type, but a purge removes the row instead.
- Agent `resources.assistant` retains the historical inbox setting and Coordinator configuration. Coordinator outcomes are read-only. The kagent configuration owns execution settings, and Substrate applies sandbox limits.
