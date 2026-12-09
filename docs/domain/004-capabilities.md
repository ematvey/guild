# 004 Capabilities

Capabilities cover hosted model routing, paired-Machine Project tools, Guild Actor tools, personal and organization MCP connections, Skills, Generated UI, Apps, and desktop releases. This document builds on [001 Domain model](001-domain.md) through [003 Execution](003-execution.md).

## Concepts

| Concept | Definition | Rules it keeps | Why it exists |
| --- | --- | --- | --- |
| Provider and Gateway route | An upstream model service and routing policy | Owned and configured by Agent Gateway, including provider credentials, spend tracking, and quota enforcement | Centralized model governance without secrets in Guild |
| ModelConfig | A kagent model resource | Links an `AgentTemplate` to an Agent Gateway model route | Selects the model for hosted Turns and Routines |
| Usage event | Token counts attributed to work | Projected from kagent Task usage (`https://kagent.dev/extensions/usage/v1`) and aggregated in PostgreSQL | Usage and Activity reporting |
| Tool | One capability an Agent can call | Built-in runtime tools, paired-Machine Project tools, Guild Actor tools, organization MCP tools, or Member personal MCP tools | Everything an Agent does outside the model |
| Personal MCP connection | A Member-configured remote MCP server | Stored per Member with AES-256-GCM encrypted credentials in PostgreSQL; exposed to hosted Turns through one member-filtered Gateway route | Member-owned tools under strict isolation |
| Skill | A versioned English instruction bundle (`SKILL.md` and supporting files) | Published content-addressed by sha256 in the Org registry, discovered per Turn, tracked in PostgreSQL `read_stats`, and synced to paired Machines | Reusable procedures with provenance |
| Generated UI | Interactive components in an `openui` fenced block | OpenUI fence grammar and component guidance inject automatically per Turn via `{{GUILD_INSTRUCTIONS}}` when enabled | Rich structured replies and interactive forms |
| App | A published HTML view with named live data functions | Owned by the Member the publishing Thread acts for; functions execute via Agent Gateway under viewer reach and version-scoped grants | Live views of org data that outlast a Thread |
| Data function | One named Gateway tool call declared by an App | Fixed tool and argument template with typed, bounded parameters; runs under the viewer's own reach with confirmation for writes | Safe, auditable live data access from sandboxed pages |
| Registry item | A reviewed Org catalog entry (such as a `skill`) | Unique per `(Org, kind, slug)`; approval covers one version and sha256 | Reviewed catalog for installable bundles |

## Models and Agent Gateway

Agent Gateway owns all LLM proxying, provider credentials, model routing, spend accounting, and quota enforcement. Guild does not proxy raw LLM APIs or expose a Member model picker. Each kagent `AgentTemplate` references a `ModelConfig` targeting an Agent Gateway route. Guild persists kagent-reported Task token counts in PostgreSQL to power `/api/v1/usage*` and `/api/v1/activity/conversations*`, keeping unknown token counts distinct from zero.

## Paired-Machine Project Tools

Hosted Turns bound to a Member's paired-Machine Project access local files and commands through `/api/v1/internal/machine-tools` (authenticated with Actor JWT audience `guild-machine-tools`):

| Tool | Behavior | Access & safety |
| --- | --- | --- |
| `project_status` | Inspects metadata for a path in the bound Project | Scoped to Project root; rejects symlinks escaping the root |
| `project_read` | Reads paged UTF-8 text or exact bytes/binary files (`fs.read_raw_v1`) | Scoped to Project root and installed skill read roots |
| `project_write` | Writes UTF-8 text or staged binary files (`fs.fetch_v1`) | Requires exact-call approval claim; confined to bound Project |
| `project_edit` | Applies targeted text edits to a file in the bound Project | Requires exact-call approval claim; confined to bound Project |
| `project_exec` | Executes a shell command in the Project working directory | Requires `GUILD_ALLOW_SHELL_TOOLS=1`, passes `server/assets/exec_policy_base.rules`, and claims exact-call approval |

## Guild Actor Tools (`/api/v1/internal/guild-tools`)

Hosted Agents call Guild-owned capabilities through `/api/v1/internal/guild-tools` (authenticated with Actor JWT audience `guild-tools`):

- **Thread history:** `thread_history` and `thread_search` query the Thread's complete durable PostgreSQL transcript, including history prior to Session restoration.
- **App authoring and execution:** `list_apps`, `read_app`, `publish_app`, `set_app_access`, and `call_app` manage Apps visible to the active Member. Publishing pushes live `app_list` frames over the member WebSocket.
- **Skills:** Discover, read (`read_skill`), install, and publish (`push_skill`) Org Skills on behalf of the active Member.

## Organization and Personal MCP Connections

Organization MCP endpoints run behind Agent Gateway and authenticate Actor calls using Substrate Actor JWTs and optional RFC 8693 token exchange (`GUILD_CORPORATE_MCP_AUDIENCE`).

Members manage their own personal MCP connections in Guild Settings (`/api/v1/mcp/servers`, `/api/v1/mcp/oauth/start`, `/api/v1/mcp/oauth/complete`, `/api/v1/mcp/probe`, `/api/v1/mcp/servers/:id/tools`):

- Connections support static headers or OAuth browser authorization with dynamic client registration and automatic token refresh.
- Server URLs pass SSRF validation (`GUILD_MCP_ALLOWED_HOSTS` / private-IP guard), and credentials are encrypted at rest with AES-256-GCM in PostgreSQL.
- Hosted Turns reach the active Member's enabled personal MCP servers through one member-filtered Agent Gateway route (`/api/v1/internal/personal-mcp`, Actor JWT audience `guild-personal-mcp`). Guild verifies the Actor's active Session and owning Member, namespaces tools by connection, injects only that Member's credentials, and enforces revocation immediately.

## Skills

A Skill's slug, description, and body are English. Members read the catalog across teams, so one language is the convention.

### Publishing

Publishing uploads a `tar.gz` bundle with a manifest, validates against path traversal and size limits, stores it in S3 under its sha256, and records the version with its `SKILL.md` text and file list in PostgreSQL. HTTP routes (`POST/PUT /api/v1/skills`, `POST /api/v1/registry/skill`), the Skills editor, and the `push_skill` Actor tool all publish through this single path. Publishing is refused when the item is tombstoned, when it is maintainer-gated and the publisher is neither owner, owning-team member, nor admin, or when the version is older than the latest.

### Discovery, Reading, and PostgreSQL `read_stats`

On each Turn, Guild injects automatic Skills discovery guidance and the Member's installed/catalog Skills summary via `{{GUILD_INSTRUCTIONS}}`. When an Agent invokes `read_skill`:

1. A `skills/<slug>` folder in the Thread's own files wins without installing or recording a read.
2. Otherwise Guild resolves the Org Skill at the Member's pinned version or latest, installing it unpinned on first read and returning a provenance line (version, publisher, date, owner, fork origin, sha256).

Every Org Skill read is recorded directly in PostgreSQL with Org, Member, Team, and Thread, and `GET /api/v1/skills/:slug` serves `read_stats` directly from PostgreSQL.

### Machine Sync

A Member's installed Skills converge to `~/.agents/skills` on every paired Machine. Guild pushes `skills.sync_v1` over the Machine socket when installs, pins, gates, or unpublishes change, and Machines pull `GET /api/v1/skills/sync-payload` on connect. The Machine verifies each bundle's sha256, extracts it with a provenance file, and removes only managed folders whose provenance file is no longer listed.

## Generated UI

When Generated UI is enabled, Guild automatically injects OpenUI fence grammar and component guidance into per-Turn system instructions via `https://guild.dev/extensions/turn-instructions/v1` (`{{GUILD_INSTRUCTIONS}}`).

Replies remain Markdown. Fenced blocks tagged `openui` stream and render in place using the `packages/genui` component library (layout, content, charts/tables, and interactive forms). Programs can use local `$variables` with `@Set`/`@Reset`, `@ToAssistant(message)` (sends a Member message into the Thread queue), and `@OpenUrl(url)` (`http`, `https`, or `mailto` only). Blocks never execute tools directly.

Images in Generated UI and Markdown render from Guild attachments (`attachment:<id>`), inline `data:image` URLs, or remote `http(s)` URLs governed by the **remote-image policy** (`GUILD_REMOTE_IMAGES`, default `auto`, with per-Org override via Control Center `PUT /api/v1/org/remote-images`): `auto` loads immediately, `click` shows a placeholder with the full URL until clicked, and `never` displays the description and full URL only.

A block behaves as a single-turn dialog: once a subsequent Member message appears in the Thread, its inputs settle while tabs and `@OpenUrl` links remain usable.

## Apps

An App is an HTML bundle with declared live data functions published by an Agent through `/api/v1/internal/guild-tools` (`publish_app`, `read_app`, `list_apps`, `set_app_access`, `call_app`). Every publish creates a new version and pushes `app_list` live over the member WebSocket.

- **Sandboxed framing:** Opening an App serves its page from a signed ten-minute link (`GET /api/v1/apps/:id/page_link` → `/api/v1/apps/:id/page`) with an opaque origin and strict CSP blocking direct network fetches, sockets, remote images, popups, and top-level navigation. Guild injects a bridge script exposing `guild.call(name, params)` through the parent client.
- **Live data functions:** `POST /api/v1/apps/:id/functions/:name` executes the declared Gateway MCP tool call under the viewer's own reach, validating typed bounded parameters (`{"$param": "<name>"}`), enforcing a rate limit of 120 calls per minute per Member per App and a 4 MiB response cap, and recording an audit event.
- **Viewer confirmation and grants:** `write`-class, `admin`-class, or confirmation-required functions prompt the viewer (**Decline**, **Allow once**, or **Always allow for this app**). Remembered grants are scoped to `(viewer, App, version, function)`, reset on a new version, and can be revoked via `DELETE /api/v1/apps/:id/grants`.
- **Sharing:** An App's Access list (`org`, `team`, `user` with `read` or `edit`) controls who can open and edit it; only the owner or an admin can delete it.

## Rejected

| Rejected | Reason |
| --- | --- |
| A Guild-owned LLM proxy or Member model picker | Agent Gateway and kagent `ModelConfig` own model routing, credentials, spend, and quotas |
| Generated UI executing tools directly from a block | Tool calls must pass through Turn execution, Approvals, and exec policy |
| An App calling arbitrary tools or acting as its author | Data functions fix the tool and argument template and always run under the viewer's own reach |
| An Agent inheriting a viewer's standing App grant | Agent calls via `call_app` follow the Thread's approval policy; page grants stay scoped to the page |
| Removing unmanaged skill folders on a paired Machine | Only folders carrying Guild's provenance file are managed by sync |

## Desktop Releases

A Release names signed desktop artifacts for one product version. GitHub Releases hosts six artifacts across four platforms. The running server's embedded `Version` and `Commit` identify the exact release it can offer; `GET /api/v1/releases` and `GET /api/v1/updates/latest.json` verify tag, commit, artifact names, sizes, digests, and signatures before serving URLs.

Stable product versions change only on `master` via `scripts/bump-version.sh`. Branch and local builds stamp a temporary `-dev.<build-number>` version in an isolated checkout.
