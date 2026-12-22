# Guild — Product Requirements Document (PRD)

## 1. What Guild is

Guild is a self-hosted replacement for commercial AI coding and coworking
services at the organization level. An organization runs its own Guild server
and backing infrastructure — PostgreSQL, S3-compatible object storage, an
upstream identity provider (OIDC 1.0 or SAML 2.0, with optional SCIM 2.0
provisioning), Substrate, and Guild Gateway — keeping chat history, Spaces,
skills, apps, credentials, provider keys, usage records, and cost control under
organization control instead of with a vendor.

Members chat with models through Guild Gateway. Agents run tools where the work
lives: on a member's machine through the paired desktop app, or in a Substrate
Actor sandbox on the server. Long-running work is durable: a run survives a
crash or restart and resumes from its recorded steps.

Product surfaces:

- **Desktop app** — per-machine GUI plus the machine's tool executor. One
  Rust backend process hosts execution, the file bridge, and the CLI verbs;
  the webview is a pure interface that owns context assembly.
- **Web UI** — served by the org server; a browser tab is a full chat client
  with the same work navigation as the desktop app.
- **Control Center** — admin-only web app for workspace and agent setup,
  integration configuration, usage, and administrative activity. It is built
  independently and served at `/control`. The desktop ships the Work frontend.
- **Headless CLI / engine callers** — scripts and tools that drive the local
  backend process over the engine protocol.

## 2. Actors

- **Org admin** — granted the admin role by the upstream Identity Provider
  (`guild-admin` by default); configures workspace settings, Profiles
  (including default Thread and Routine Profiles), Space creation policy
  (`space_creation_policy`) and ingestion/RAG settings, upstream identity
  providers and SCIM tokens, registry review, org API keys, read-only user/team
  directories, usage, and activity surfaces. Provider keys, model routes, spend
  limits, and integrations are managed in Guild Gateway through Control Center.
- **Org member** — chats, creates and binds chats to projects (each with its
  own Space workspace and optional paired-machine folder), creates and shares
  standalone Spaces when permitted by org policy, installs skills and registry
  items, creates routines, answers approvals.
- **Desktop user** — a member on a paired machine. The desktop app is both a
  chat GUI and the machine's executor; pairing and the machine identity are
  managed there.
- **CLI / engine caller** — a script or tool that drives the local backend
  process (login, chat, publish, install) without the GUI.
- **External callers** — scripts and external MCP or LLM clients that call Guild
  Gateway endpoints with an OIDC token or Guild API key.

## 3. Product requirements

Identifiers are stable (`PRD-n`) for citation. Each requirement is one
sentence followed by acceptance criteria.

### 3.1 Chat

**PRD-1 — Guild Gateway chat.**
Members chat with models only through Guild Gateway, and provider credentials
never leave the server.

- A chat streams token-by-token in every client.
- Model availability follows the org's model routing configuration.
- Every model request records usage (org, user, team, model, tokens, cost).
- No client ever receives a provider key.

**PRD-2 — One live thread state.**
Every device viewing a chat renders the same authoritative content.

- A committed message appears on all the sender's devices, including the
  sender's own view (server echo settles the optimistic pending marker).
- A reconnecting client rebuilds its view from the server's state, never
  from local merge logic.
- A generation's progress (text, tool calls, approvals) is visible while it
  runs, from any device.
- Every live view update arrives on the member socket. A client does not
  poll for state the socket can push.

**PRD-3 — Durable runs.**
An in-flight run survives a server restart and resumes from its recorded
steps.

- A tool call waiting on a machine resumes when the machine returns the
  result, or fails with an explicit message when the machine stays gone.
- A replayed run repeats no side effect and duplicates no result.
- A user can stop a run at any point; the turn ends cleanly at the next step.

**PRD-4 — History.**
The thread log is the durable record of every chat, readable from any device.

- Sends, tool calls, results, and approvals are all in the log.
- Oversized tool results are stored as artifacts, not as verbatim history
  bulk (see PRD-22).
- Archived chats drop out of the thread list but stay reachable by direct
  link.

### 3.2 Projects and binding

**PRD-5 — A project owns a cloud Space workspace and optionally binds to a paired-machine folder.**
A project is a member-owned workstream that owns a dedicated cloud Space
(`projects.space_id`, `kind = 'project'`) usable on web, mobile, and desktop
without a paired machine, and optionally binds to one folder on one paired
machine (`machine_id`, `folder`) for local file and shell tools
(`project_read`/`write`/`edit`/`exec` and `AGENTS.md`).

- Creating a project automatically provisions its 1:1 Project Space
  (`auto_search = false` globally so it does not leak into unrelated chats,
  `agent_writable = true` by default so project agents draft and update
  documents directly in `/project/<id>/workspace/...`).
- When attached to a paired machine, one live binding exists per
  `(Machine, folder)`; the folder may be a plain OS folder or a WSL distro
  folder, and local tools run inside the distro when the folder is a distro
  path.
- The sidebar groups chats by project; projectless chats appear in a Recents
  view.
- Any member device opens the project's Space workspace and renders the
  project's paired machine and folder identity when attached.

**PRD-6 — Two chat states only.**
A chat is either project-bound or fully unbound; no third state exists.

- A project-bound chat automatically includes the project's Space workspace in
  search and Space tools; when the project is bound to a paired machine, the
  chat's executor machine comes from the project (the chat cannot name a
  machine directly).
- Unbinding (or deleting) a project clears the chat's project and machine
  binding.
- A machine-bound chat always has a project behind it; the machine pill and
  offline banner appear only when the bound project has an attached paired
  machine.

**PRD-7 — The desktop with no project is a GUI for unbound chats.**
A chat sent from a desktop app with no project bound is fully unbound.

- Its tool calls run in the server-side sandbox, like any web chat.
- It is never auto-dispatched to the sending machine.
- It shows no machine affordance.

### 3.3 Machines

**PRD-8 — Pairing and singleton liveness.**
The server issues each machine's identity at pairing, and exactly one live
connection per machine exists at any time.

- A live slot is held, not displaced: a second instance's connect is
  rejected and the holder keeps the machine. A reconnect of the same
  instance replaces its own zombie slot.
- Machine liveness equals its live connection; there is no separate
  heartbeat notion for the user.
- A machine's identity persists across app restarts; the link runs in the
  app process, or in the `Guild daemon` user unit on a headless host.

**PRD-9 — Re-pair adoption.**
Pairing again on a machine the org already knows takes over the existing
machine identity.

- A hardware-fingerprint match within the org adopts the existing row, so
  existing project bindings keep working; the previous registration is
  displaced.
- A fingerprint mismatch creates a new machine.
- The fingerprint is an adoption hint only — a live registration is never
  re-keyed because its fingerprint changed.

**PRD-10 — Machines page.**
Users see every machine registered to them, not only the live ones.

- Connected machines show a live indicator; offline machines show when last
  seen.
- An offline machine stays listed after the app exits.
- Each row shows OS, app version, and pairing metadata.

### 3.4 Approvals and exec policy

**PRD-11 — Approvals.**
Tool actions that need consent ask the user, on any device, and the run
waits for the answer.

- The account-level policy has three modes: ask, approve-for-me, and full
  access; a chat can override it.
- An approval decision from any of the user's devices settles the pending
  call.
- A stop while an approval is pending counts as a denial.
- An approval that waits too long is auto-denied with a visible reason.

**PRD-12 — Exec policy.**
Shell commands pass through static rules before any interactive gate.

- Rules classify a command as allowed (runs silently), forbidden (hard deny
  with the rule's justification), or prompt (falls through to the approval
  gate).
- Unmatched commands fall through to the approval gate.
- The admin can edit the policy guidance used for automatic approval
  decisions.

### 3.5 Skills and context assembly

**PRD-13 — Skill bundles.**
Members author, publish, install, and disable SKILL.md skill bundles.

- Installing targets the repo scope by default or the user-global scope.
- Every registry-installed or published skill carries a provenance sidecar;
  uninstall refuses directories Guild did not install.
- A per-skill disable toggle removes a skill from discovery without
  deleting it.

**PRD-14 — Skill index and `/name` invocation.**
The agent sees a bounded index of available skills, and the composer can
invoke a skill explicitly.

- The index lists each skill's name and description, within a fixed char
  budget, with an omission notice when over budget.
- Typing `/` at word start opens the skill autocomplete.
- A `/name` mention injects the full SKILL.md body as context for that turn.

**PRD-15 — Profiles and per-turn instructions.**
A Profile is a stateless execution configuration, and each turn receives its
Profile prompt and dynamic instructions.

- A Profile binds a model route, system prompt, tool policy, egress profile,
  subagent policy, and team restrictions. A change takes effect on the next turn
  or new Thread.
- The Profile `system_prompt` carries the `{{GUILD_INSTRUCTIONS}}` placeholder.
  The server fills it with Generated UI guidance, Skill discovery, and
  paired-Machine Project `AGENTS.md` for a Project-bound Thread.
- A Profile has no persistent workspace, `AGENTS.md`, or `MEMORY.md`.
- A desktop turn on a Project-bound Thread reads the Project's `AGENTS.md` from
  the paired Machine.
- Editing a Profile changes the next turn; no restart or re-pair is needed.

### 3.6 Integrations

**PRD-16 — Org-wide connectors.**
An admin connects an Integration once in Guild Gateway; every member's agent
gets its tools subject to role authorization.

- An Integration holds one or more priority-ordered Shared Connections and
  optional Member Auth. Built-in connector kinds and MCP servers expose their
  tools the same way to the agent.
- Shared Connection credentials are stored encrypted in Guild Gateway, rendered
  masked, and never returned by any API.
- A connection probe tests the configured endpoint and refreshes the discovered tool list.

**PRD-17 — Per-tool curation.**
The admin sees every tool an Integration declares and controls each tool's
exposure and approval.

- Each tool has an enabled flag, a class (`read`, `write`, or `admin`), and an
  approval setting; a Shared Connection has a tool ceiling and optional
  per-tool overrides.
- A tool the admin has not enabled is invisible to the model and to scripts.
- An admin can force an approval prompt on every call of a tool, overriding
  the user's own policy.
- A newly discovered tool uses its discovered class and stays enabled until the
  admin disables it.

**PRD-18 — Direct MCP API.**
Scripts and external MCP clients call the same Integration tools over HTTPS that
the chat loop calls.

- Authentication is an upstream OIDC bearer token or a Guild API key.
- Direct MCP calls apply the same role authorization, policy filtering, curation,
  and connection priority as chat.
- Every call is audited.

**PRD-19 — Caller identity and audit.**
Every Integration call carries an acting identity resolved from the verified
credential.

- The caller identity comes from a verified upstream OIDC token bound by issuer
  and subject, a Guild API key, or a Substrate Actor JWT mapped to
  `actor_bindings`.
- Non-human callers receive only Shared Connections with autonomous access
  enabled and never Member Auth personal connections.
- Every call appends an Integration audit event recording caller, connection,
  tool, and outcome.

### 3.7 Registry

**PRD-20 — Publish, review, install.**
Members publish registry bundles; admins review; installs pull approved
content only.

- Publishing works from the desktop and the CLI.
- Review approval binds to an exact version and bundle hash; later content
  changes un-approve the item until re-reviewed.
- Installing an unapproved item is refused.

**PRD-21 — Client releases.**
The server offers the signed desktop release that matches its deployed build.

- GitHub hosts installers and updater artifacts. Clients verify updater signatures
  against their baked public key.
- The deployed version and source commit identify the release. Clients update
  themselves when its verified manifest becomes available.

### 3.8 Tool artifacts

**PRD-22 — Download cards.**
An oversized tool result becomes a first-class artifact the user can
download.

- The chat shows a download card with filename, size, and type.
- The model receives short pointer text naming the materialized path; text
  results keep a short head excerpt inline.

**PRD-23 — Materialized workspace files.**
An artifact materializes as a real file inside the workspace.

- The model reads it with the ordinary file tools, no special knowledge.
- The file is fetched lazily on first touch and prefetched opportunistically
  while the machine is connected.
- Materialized copies persist.

### 3.9 Routines and triggers

**PRD-24 — Routines.**
Members create durable recurring routines — a cron schedule, timezone, and
prompt — that run unattended on the server and deliver output to a linked
Thread.

- Schedules use cron expressions with an explicit timezone and are claimed
  durably in PostgreSQL.
- Routine runs execute via the organization's configured Routine Profile
  acting for the Routine owner, auto-deny approval-required tool calls, and
  expose full run history.
- Three consecutive failed scheduled runs automatically pause the routine and
  post a failure notice in its delivery thread.

### 3.10 Web UI and admin surfaces

**PRD-25 — Web chat.**
A browser tab is a full chat client.

- Web chats support projects (including each project's cloud Space workspace),
  standalone Spaces, approvals, tools, attachments, and artifacts.
- The work app includes Spaces, Projects, Skills, Apps, Machines, personal
  routines, and personal preferences. Members choose a Profile in conversations.
- A project-bound web chat includes the project's Space workspace and, when a
  paired machine is attached, dispatches local tools to the project's machine
  with machine-mediated workspace instructions.
- A web chat with no project (or bound to a cloud-only project without a paired
  machine) runs tools in the server sandbox.

**PRD-26 — Admin surfaces.**
Only Guild admins (members holding the configured upstream Identity Provider
admin role, default `guild-admin`) may open the web Control Center at
`/control`. Non-admin members are denied access (`403 Forbidden` on Control
Center API and WebSocket routes, and an access-denied screen in the Control
Center SPA) and stay in the Work client, which hides Control Center navigation
from non-admins.

- Workspace settings (name, logo, remote-image policy), Profiles
  (including default Thread and Routine Profiles), Space creation policy
  (`space_creation_policy`), embedding/reranking/OCR settings and quotas,
  upstream identity providers and SCIM tokens, integrations, registry review,
  Skills, Apps, org API keys, and read-only Identity-Provider-synced users and
  teams are surfaced in Control Center.
- Desktop releases are not managed here; they are published from the release
  workflow and matched to the deployed server version and commit.
- Control Center shows org events, Activity conversation transcripts, and
  PostgreSQL-backed token usage surfaces.

### 3.11 Usage and cost

**PRD-27 — Usage and cost dashboards.**
Admins see token usage per user, team, model, and day from PostgreSQL usage
records; Guild Gateway records authoritative per-request spend and cost
accounting.

- Token usage is persisted once per completed execution in PostgreSQL, keeping
  unknown readings distinct from zero.
- Guild Gateway records per-request usage with model, provider, and cost. Guild
  Runtime records a turn-level fallback row only when Guild Gateway recorded
  none.
- Dashboards answer roll-ups directly from PostgreSQL usage records.
- Members see their own usage.

**PRD-28 — Spend limits.**
Organizations cap monthly spend per model route in Guild Gateway.

- A request that would exceed a model route's monthly spend limit is rejected
  with an explicit error before reaching an upstream model provider.
- Quota state reflects Guild Gateway-recorded usage.

### 3.12 Spaces

**PRD-29 — Shared Spaces and Project workspaces (two surfaces, one shared engine).**
Org document workspaces share one collaborative authoring, durable ingestion, and
hybrid RAG engine across standalone Spaces (`/spaces`) and per-Project
workspaces (`/project/<id>/workspace/...`).

- A Space holds folders, immutable versioned files in S3, collaborative
  Markdown pages with per-author unpublished drafts in PostgreSQL and named
  checkpoints, inline `guild-asset://` images, and regular
  `/spaces/<space_id>/doc/<document_id>` wiki-links with automatic backlinks.
- Standalone Spaces (`kind = 'standalone'`) follow Org `space_creation_policy`
  (`admins` default, configurable to `members`), share via Access lists
  (`org` read, `team`/`user` read or edit), and default to `auto_search = true`
  and `agent_writable = false`.
- Project Spaces (`kind = 'project'`, owned 1:1 via `projects.space_id`) set
  `auto_search = false` globally while Project-bound Turns automatically
  include `project.space_id`, and default to `agent_writable = true`.
- Documents ingest durably through Restate (PDFium/Docling + OCR + contextual
  parent-child chunking) and index in PostgreSQL (`pgvector` + FTS +
  `pg_trgm`) with optional reranking; agents use `spaces_list`,
  `spaces_search`, `space_list_documents`, `space_read_document`, and
  double-gated `space_create_document` / `space_update_document`.

## Non-goals

**Assistant inbox and Agent coordinator.** A dedicated personal Assistant inbox,
a private coordinator per Agent, and background worker Threads are not part of
the product. The coordinator write and worker routes return `410 Gone`.
Historical coordinator records are read-only. Personal email screening is a
Member responsibility and Routine, not a built-in harness feature.
