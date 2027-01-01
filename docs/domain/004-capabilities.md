# 004 Capabilities

Capabilities cover hosted model, embedding, and reranking routing, paired-Machine tools, Guild Actor tools, personal and organization MCP connections, Spaces, Skills, Generated UI, Apps, and desktop releases. This document builds on [001 Domain model](001-domain.md) through [003 Execution](003-execution.md).

## Concepts

| Concept | Definition | Rules it keeps | Why it exists |
| --- | --- | --- | --- |
| Provider and Guild Gateway route | An upstream model service and routing policy | Owned and configured by Guild Gateway (`cmd/guild-gateway`, separate pod set), including encrypted provider credentials, Org model aliases, spend tracking, quota enforcement, and an immutable in-RAM `atomic.Pointer` runtime config snapshot for zero-DB `/v1/*` routing | Centralized model governance isolated from Guild Server |
| Model route | An Org model alias in Guild Gateway | Referenced by a Profile (`model_route`, or inherited from the Org default route) | Selects the model for hosted Turns, Subagents, and Routines |
| Usage event | Token counts and spend attributed to work | Recorded authoritatively in PostgreSQL by Guild Gateway per Org, Member, Team, and model and projected for Guild Usage & Activity reporting | Spend enforcement, usage, and Activity reporting |
| Tool | One capability an Agent can call | Built-in runtime tools, paired-Machine tools, Guild Actor tools, Shared Connection MCP tools, or Member personal MCP tools | Everything an Agent does outside the model |
| Integration | A third-party service container configured in Guild Gateway holding 0..N priority-ordered Shared Connections and optional Member Auth | Off until enabled; Shared Connections carry encrypted credentials, optional tool ceilings (`read`/`write`/`admin`, or unset for no ceiling), optional per-tool overrides, Guild Team authorization (`audience_mode: "org" | "teams" | "admins"` and `allowed_teams`), an explicit "Allow autonomous agents" toggle (off by default), and optional upstream URL override; Member Auth supports DCR, Static OAuth, or Personal API token/header plus Guild Team authorization; per-team onboarding prompts (`required_teams`) drive Work onboarding; secrets and Member tokens are encrypted inside Guild Gateway and served from an in-RAM snapshot | Org and personal data sources, under Org control |
| Skill | A versioned English instruction bundle (`SKILL.md` and supporting files) | Published content-addressed by sha256 in the Org registry, discovered per Turn, tracked in PostgreSQL `read_stats`, and synced to paired Machines | Reusable procedures with provenance |
| External MCP session | A third-party MCP client connected to Guild's public `/mcp` endpoint | Authenticated by OAuth access token (`gmo_`), Guild API key, or OIDC; serves the policy-filtered Integration catalog, read-only Guild tools under `guild_`, and Skills over MCP `2026-07-28` with `initialize` (`2025-03-26`) compatibility; confirmation-gated Integration tools stay hidden and refused | External agents using Guild tools, Integrations, and Org Skills under Member reach |
| Generated UI | Interactive components in an `openui` fenced block | OpenUI fence grammar and component guidance inject automatically per Turn via `{{GUILD_INSTRUCTIONS}}` when enabled | Rich structured replies and interactive forms |
| App | A published HTML view with named safe (`read`-class) live data functions | Owned by the Member the publishing Thread acts for; functions execute only safe read-only tools via Guild Gateway under viewer reach with no confirmations; displays per-Member readiness and owner per-Team access simulation | Live views of org data that outlast a Thread |
| Space | An Org document workspace with folders, versioned files, collaborative Markdown pages, inline assets, wiki-links, durable ingestion, and hybrid RAG search | Appears in `/spaces`, follows Org `space_creation_policy` (`admins` default, configurable to `members` in Control Center), uses Access lists (`org` read, `team`/`user` read or edit, where `edit` collaborators manage content and restore trashed documents, while only the owner and Org admins manage sharing via `/api/v1/access/space/{id}`, `agent_writable`, ownership transfer, moving the Space to Trash, and restoring it), is always searchable by Agents across all Spaces the active Member can read, and defaults to `agent_writable = false`. Projects link standalone Spaces via `project_spaces` so Project-bound Turns highlight linked Spaces in context while preserving strict Space Access lists. Deleting a Space or Space document moves it to Trash (hidden from default views, RAG search, backlinks, and agents) until an authorized user restores it or an Org admin permanently deletes it. Supports rich TipTap Markdown editing with per-author unpublished drafts in PostgreSQL, autosave coalescing, and named checkpoints, `guild-asset://` inline images, and regular `/spaces/<space_id>/doc/<document_id>` wiki-links with automatic backlinks; stores immutable originals in S3, converts rich documents via fast PDFium/Docling heading-hierarchy and smart auto-OCR JSON extraction (with page/bbox coordinates and optional embedded figure captioning) or parses native text/Markdown directly, builds parent-child contextual chunks, embeds via Gateway `/v1/embeddings`, indexes in PostgreSQL (`pgvector` + weighted length-normalized FTS + `pg_trgm` trigram), and supports optional second-stage reranking via Gateway `/v1/rerank` or LLM listwise reranking | Shared Org knowledge and collaborative documents powering RAG search and Projects |
| Data function | One named safe (`read`-class, non-`always_ask`) Gateway tool call declared by an App | Fixed tool and argument template with typed, bounded parameters; runs under the viewer's own Guild Team reach and deterministic connection priority with no confirmation dialogs | Safe, non-destructive, auditable live data access from sandboxed pages |
| Registry item | A reviewed Org catalog entry (such as a `skill` or `integration`) | Unique per `(Org, kind, slug)`; approval covers one version and sha256 | Reviewed catalog for installable bundles |

## Agent responsibility and memory

An administrator can assign a Profile to an active sponsor in the same Org, transfer sponsorship or clear it. Members who can see the Profile can see the sponsor’s name. Sponsorship records responsibility for the Profile. It grants no execution authority, Team membership or access to the sponsor’s connections. Administrators set the Profile’s standing instructions for future runs. A change to those instructions or the sponsor preserves the Profile’s delegation policy.

The Agent page shows the current Member’s schedules that use the Profile, including schedules using the default Routine Profile. Each schedule retains its owner, timing, delivery Thread and pause state. Pausing a schedule prevents future scheduled launches and leaves running Turns alone.

Memory notes are shared across the Profile’s Tasks. Each content or title change archives the prior text, source and timestamp for the lifetime of the note. Only an Org administrator can inspect a prior version. Restoring text prepares an editable draft. Saving a reviewed correction checks the file identity and update time so a concurrent edit or Dream cannot be silently overwritten. The saved version reaches authorized viewers through the Profile memory snapshot. Deleting a note also deletes its history.

## Models and Guild Gateway

Guild Gateway (`cmd/guild-gateway`) runs as a semi-independent Go process and separate pod set within the Guild deployment. It owns the **Hosted LLM Gateway** (OpenAI-compatible `/v1/models`, `/v1/chat/completions`, `/v1/responses`, `/v1/embeddings`, `/v1/rerank` and Anthropic-compatible `/v1/messages`), upstream provider API keys, Org model aliases, streaming, spend limits, and authoritative PostgreSQL usage and cost accounting. Hosted Substrate Actors (via their Profile's model route), Guild title/judge helpers, Space ingestion, contextual chunk enrichment, embedded figure captioning, hybrid query embedding (`/v1/embeddings`), and second-stage reranking (`/v1/rerank` or `/v1/chat/completions`) calls, and external OIDC/API-key clients route model traffic through Guild Gateway. Guild's Usage UI reads those PostgreSQL aggregates, keeping unknown token counts distinct from zero.

**In-RAM Runtime Config Cache:** `guild-gateway` caches all Integrations, priority-ordered Shared Connections (with decrypted secrets), and LLM providers/routes in an immutable `atomic.Pointer` RAM snapshot with periodic background refresh plus immediate write-through invalidation on admin mutations, so `/mcp` and `/v1/*` hot paths do not query PostgreSQL for configuration.

## Paired-Machine Tools

Any hosted Turn owned by a Member with approved local folders (`machine_roots`) on their paired Machines accesses local files and commands dynamically across any chat (inside or outside Projects) by addressing each folder's `root_id`:

| Tool | Behavior | Access & safety |
| --- | --- | --- |
| `machine_list` | Lists the Member's paired Machines/approved roots or browses directories inside a `root_id` | Strictly scoped to the calling Member's owned Machines and `machine_roots`; rejects symlink escapes |
| `machine_read` | Reads paged UTF-8 text or exact bytes/binary files (`fs.read_raw_v1`) | Scoped to the addressed `root_id` and installed skill read roots |
| `machine_write` | Writes UTF-8 text or staged binary files (`fs.fetch_v1`) | Requires exact-call approval claim; confined to the addressed `root_id` |
| `machine_edit` | Applies targeted text edits to a file in the addressed root | Requires exact-call approval claim; confined to the addressed `root_id` |
| `machine_exec` | Executes a shell command in the addressed root or a relative subdirectory. The connector resolves the subdirectory and rejects paths that escape the root | Passes `server/assets/exec_policy_base.rules`; allowlisted read-only commands execute directly, others claim exact-call approval |

## Guild Actor Tools (`/api/v1/internal/guild-tools`)

Hosted Agents call Guild-owned capabilities through `/api/v1/internal/guild-tools` (authenticated with Actor JWT audience `guild-tools`):

- **Thread history:** `thread_history` and `thread_search` query the Thread's complete durable PostgreSQL transcript, including history prior to Session restoration.
- **Spaces:** `spaces_list`, `spaces_search`, `space_list_documents`, and `space_read_document` discover Spaces visible to the active Member, run hybrid vector + full-text + trigram search across all permitted Spaces (highlighting Spaces linked to the active Project via `project_spaces`), browse folders and documents in a Space, and read bounded document sections or chunks with version and provenance metadata. When a Space has `agent_writable` enabled (toggled by the owner or an Org admin) and the active Member holds `edit` access (or owns or administers the Space), `space_create_document` and `space_update_document` create or update documents as normal immutable versions; read-only Apps never invoke write tools. `space_create` creates a new Space (and links it when called inside a Project) and `project_link_space` links an existing Space to the active Project; both always require explicit Member approval.
- **App authoring and execution:** `list_apps`, `read_app`, `publish_app`, `set_app_access`, and `call_app` manage Apps visible to the active Member. Publishing pushes live `app_list` frames over the member WebSocket.
- **Skills:** Discover, read (`read_skill`), install, and publish (`push_skill`) Org Skills on behalf of the active Member.

## Integrations and Tool Gateway (`cmd/guild-gateway`)

Guild Gateway (`cmd/guild-gateway`) is the single Tool Gateway and Integrations runtime for both hosted Substrate Actors (via its Substrate Actor MCP listener, verifying ES256 `ActorJWT` directly against `actor_bindings` and live `users` roles) and external MCP clients such as IDEs and CLIs (via the public `/mcp` endpoint, authenticated by Guild OAuth access token, Guild API key, or direct OIDC). Guild Gateway uses its own encryption key (`GATEWAY_MASTER_KEY_HEX`) and database role so Guild Server never holds connector secrets, provider API keys, or Member credentials.

### External MCP Endpoint (`/mcp`)

One external MCP endpoint serves third-party Integration tools and Guild's read-only tools for external agents. `/mcp/{slug}` serves one Integration only and carries no Guild tools and no Skills extension.

- **Authorization server:** Guild Server runs OAuth 2.1 authorization-code + PKCE with Dynamic Client Registration (RFC 7591) and a consent screen served by the Guild client at `/oauth/authorize`. The signed-in Member's session authorizes the request through `GET /api/v1/oauth/authorize/context` and `POST /api/v1/oauth/authorize/decision`; authorization responses carry `iss`. Authorization codes (`gmc_`, 5 minute TTL, single use), access tokens (`gmo_`, opaque, 1 hour TTL), and rotating refresh tokens (`gmr_`, family-revoked on rotation, revocation, or replay) are stored as SHA-256 hashes in `oauth_mcp_clients`, `oauth_mcp_codes`, and `oauth_mcp_tokens`. Token validation requires `kind='access'`, unrevoked and unexpired token, matching `auth_generation`, the token's `org_id` matching the Member's `org_id`, and an active Member; successful resolution updates `last_used_at` best-effort, and there are no client_credentials grants. Existing Guild API keys and OIDC callers continue to use `/mcp`. Missing or invalid authentication returns HTTP 401 on `/mcp` and `/mcp/{slug}` with a `WWW-Authenticate: Bearer` challenge. When `PublicOrigin` is configured, the challenge carries `resource_metadata="<origin>/.well-known/oauth-protected-resource/mcp"` and `scope="guild"`; when it is unset, the challenge carries only `scope="guild"`. Request headers do not change the advertised origin.
- **Tool catalog:** `tools/list` merges visible Integration tools under `<slug>_<tool>` with Guild read-only tools under the `guild_` prefix. A Guild tool whose name collides with an Integration tool uses `<slug>__<tool>`. The external Guild set is `thread_history`, `thread_search`, `recent_threads`, `spaces_list`, `spaces_search`, `space_list_documents`, `space_read_document`, `app_list`, `app_get`, `app_call_function`, `skill_search`, `skill_read`, and `list_routines`; write and admin tools are excluded. `tools/call` forwards only names present in the current filtered catalog.
- **No active Thread:** External callers have an empty `ChatID`. `thread_history` needs an explicit `chat_id`, and `thread_search` without an anchor searches all Threads owned by the Member.
- **Confirmation-gated tools:** Integration tools resolved as `always_ask` are hidden from `tools/list` for external callers and refused at call time with `approval_required`. Hosted Actor approval-receipt behavior is unchanged.
- **Guild Server degradation:** When the Guild Server internal URL or internal key is missing, or the Guild Server internal route is unreachable, `tools/list` still serves Integration tools without Guild tools, `skills/list` still serves the generated Guild skill without registry entries, `skills/get` for a registry URI returns not found (`-32602`), and `tools/call` for a `guild_` name returns an unavailable error. The gateway logs the first Guild backend failure once per request. During `tools/call`, only tool names with the `guild_` prefix contact the Guild Server; Integration tool calls do not wait on the Guild Server.
- **Protocol:** The endpoint keeps `initialize` (`2025-03-26`) working and implements MCP `2026-07-28`: `server/discover` advertises `tools`, `resources`, and the `io.modelcontextprotocol/skills` extension, accepts request `_meta`, returns `resultType: "complete"`, and serves `resources/list` and `resources/read`. Requests negotiate their protocol version through the `MCP-Protocol-Version` header and `_meta.io.modelcontextprotocol/protocolVersion`; header/body mismatches and missing or malformed `Mcp-Method`/`Mcp-Name` headers return JSON-RPC `-32020` with HTTP 400, unsupported versions return JSON-RPC `-32022` with `requested` and `supported` data and HTTP 400, and missing required modern metadata returns JSON-RPC `-32602` with HTTP 400. Modern requests require `io.modelcontextprotocol/clientCapabilities`, and `tools/call`, `resources/read`, and `prompts/get` require a matching `Mcp-Name` header, with Base64 sentinel encoding decoded before comparison. Unknown methods on modern requests return HTTP 404 with `-32601`; legacy `2025-03-26` `initialize` behavior is unchanged. Both `initialize` and `server/discover` return `serverInfo` with the gateway name, build version, Org-specific title and description, `websiteUrl` from the configured public origin, and `instructions` naming the Org and the caller's visible connected Integration domains; the instructions direct clients to read `skill://guild/SKILL.md` before calling any tool. Integration-only endpoints name the served Integration in `serverInfo` and `instructions`.
- **Skills extension:** On plain `/mcp`, the server publishes a per-caller generated skill at `skill://guild/SKILL.md` with one supporting file `skill://guild/domains/<slug>.md` per visible Integration domain, built from the same winning-connection catalog as `tools/list`, plus a registry mirror of every published Org Skill visible to the caller at `skill://registry/<slug>/<name>/SKILL.md` and its bundle files. The generated Guild skill description, heading, and opening paragraph name the Org and the visible connected Integration domains. Each served registry `SKILL.md` has normalized frontmatter with a valid Agent Skills `name` and a `description`; `skills/list` and `skills/get` entries carry that same frontmatter, and the listed SHA-256 digest and size match the served bytes. `skills/list` paginates at 50 entries per page with `nextCursor` and honors the request `cursor`. Registry bundle file paths are percent-encoded per URI path segment in resource URIs and decoded back for internal file reads; empty, `.`, and `..` segments are rejected with `-32602` before any file request. Registry file reads record `read_stats` for the calling Member, and the server instructions direct clients to read `skill://guild/SKILL.md` first.

An Integration uses a built-in manifest, an imported MCP catalog definition (including vendor remote and self-hosted containerized entries from `obot-platform/mcp-catalog`, explicitly excluding third-party vendor-hosted cloud proxies), or an approved registry bundle naming an MCP server. Guild Gateway discovers its Tools live, enforces SSRF validation on upstream URLs, and tracks each Tool's class (`read`, `write`, or `admin`).

### Multi-Connection Integration Container

An Integration row (`kind`, instance `name` slug, admin `label`, default upstream URL) is a **container** for a third-party service (for example, `slack` or `gitlab`). One kind runs any number of Integration instances, and each Integration container holds:

- **0..N named Shared Connections** (`default`, `basic`, `extended`, etc.) explicitly ordered by admin-defined **strength priority** (higher priority = stronger). Each Shared Connection has:
  - Its own encrypted credentials
  - An optional tool ceiling (`read`, `write`, or `admin`; unset means no ceiling, so the class check is skipped) and optional per-tool overrides
  - Guild Team authorization (`audience_mode: "org" | "teams" | "admins"` and explicit `allowed_teams` list matched case-insensitively)
  - An explicit **"Allow autonomous agents"** toggle (**off by default**), governing whether non-human (`bot`) Actors may use this connection
  - An optional collapsed upstream URL override
- **Optional Member Auth ("Members can connect their own account")** on the same Integration, supporting three authentication methods:
  1. **Automatic OAuth (DCR):** OAuth 2.1 Dynamic Client Registration + PKCE with no manual OAuth app registration required; dynamically registered client credentials are stored encrypted per integration and redirect URI in Guild Gateway and reused across members until invalidated or expired
  2. **OAuth App (Static):** Admin-configured Client ID/Secret + callback URL + PKCE
  3. **Personal API token / header:** Member-supplied personal token or header stored encrypted in Guild Gateway's isolated vault
  - Plus Guild Team authorization (`audience_mode: "org" | "teams" | "admins"` and `allowed_teams`) and per-team onboarding prompts (`required_teams`)

### Guild Team Authorization and Deterministic Priority Resolution

Access control and onboarding prompts are both managed in Guild Control Center against synced Guild Teams:

- **Guild Teams → Access control:** Each Shared Connection and Member Auth declares `audience_mode` (`org`, `teams` with `allowed_teams`, or `admins`). Synced Guild Teams (`team_members`) authorize Guild Web and hosted Agent Turns, while Direct `/mcp` verifies OIDC JWT group claims live (falling back to synced teams only when omitted).
- **Guild Teams → Onboarding prompts:** Within Guild, admins configure per Team (`required_teams`) which Integrations members are expected/prompted to connect personally (driving the Work onboarding modal and live notification badge).

For each tool call, Guild Gateway resolves the executing connection deterministically per tool (served from its immutable `atomic.Pointer` RAM config cache without querying PostgreSQL for config):

1. **Personal wins when connected & permitted:** If the Member has a connected, permitted personal connection that allows the tool, it runs on `personal`.
2. **Strongest allowed Shared Connection:** Otherwise, the highest-priority Shared Connection authorized for the Member's Guild Teams (or org-wide / admin) that permits that tool runs it (`shared:<name>`).
3. **Graceful fallback vs reconnect error:** When a Member's personal connection is expired or errored, shared-covered tools gracefully fall back to the strongest allowed Shared Connection, while personal-only tools return an explicit reconnect error.
4. **Autonomous (`bot`) Actors:** Receive only Shared Connections with **"Allow autonomous agents"** enabled (off by default) and `audience_mode` permitting the workload (`org`, or `teams` matching bound groups), and never personal connections.
5. **Audit attribution:** Every `integration.tool_called` audit record captures the executing connection (`personal` or `shared:<name>`).

### Control Center Admin Integrations UI and Access Tester

Control Center hosts the **Admin Integrations UI** backed by Guild Gateway:

- The single-pane service-grouped directory separates Personal (per-member login) and Shared (org service credential) integrations underneath each vendor with 30-day tool-call sparklines, error rates, and required active-user adoption counts, plus an org-wide **Compliance** view surfacing active and all members missing required personal connections.
- Each integration detail page leads with day-to-day governance (**Overview**, **Access & Teams** with Guild Team authorization, per-team onboarding requirements, and the interactive Access Tester by User or Team, **Tools** with 30-day call counts, `read`/`write`/`admin` class, `always_ask`, and App-safety policy), followed by **Usage** (windowed call volume, failure rate, p50/p95 latency, daily chart, per-tool/per-person breakdowns, recent failures, and raw `integration.tool_called` audit log) and **Adoption** (required active vs. all member compliance, per-team bars, and non-connecting/expired members surfaced first).
- Low-level credentials and endpoints (OAuth Client ID/Secret, personal token headers, shared API keys, upstream MCP URL, and deletion) live on the right-aligned **Connection** tab, locked in read-only mode by default until explicitly unlocked to edit.

The slugs `catalog`, `compliance`, `access`, `new`, `connect`, and `sources` are reserved addresses of the Control Center Integrations page.

### Work Member Connections & Onboarding UI

Work hosts the **Member Connections & Onboarding UI** focused on helping Members connect their own accounts for Integrations enabled for Member Auth and prompted for their Guild Group(s):

- A first-run **Onboarding modal** presents the Integrations prompted for the Member's Guild Group(s) with one-click Automatic OAuth (DCR), Static OAuth, or Personal API token / header setup.
- A dedicated **Connections** section in Work separates personal connections (grouped into prompted vs optional) from each qualified shared organization connection, showing each connection's own isolated status, access ceiling, errors, and discovered tools without conflating personal and shared connections, and carries a live **notification counter badge** (pushed over the member WebSocket via `member_connections`) reminding the Member how many prompted connections are unconnected or need re-authorization.
- Browser OAuth callbacks land directly on Guild Gateway (`/oauth/mcp/callback`), which validates state/PKCE, stores encrypted refresh/access tokens in its isolated vault, probes live tool discovery, notifies Guild Server to push updated connection status and badge counts to the Member's sockets, and renders a lightweight standalone completion page (attempting `window.close()` with a manual link back to Guild) instead of redirecting into the Work SPA and opening another persistent WebSocket.
- Connected personal accounts are available automatically to that Member's hosted Turns (through Guild Gateway's Actor MCP endpoint) and to that Member's external MCP clients (through the public `/mcp` endpoint), strictly scoped to that Member. Non-human (`bot`) Actors never receive personal connections.

Each Integration namespaces its Tools as `<slug>_<tool>` and propagates runtime trace context so connector spans join the Task trace. Guild Gateway keeps discovered tool catalogs synchronized automatically for enabled Integrations via event-triggered sync on configuration save and OAuth connect, stale-while-revalidate refresh on active use and when opening an enabled Integration's settings, and staggered periodic background sync; unchanged tool lists are skipped without emitting redundant notifications.

## Spaces

A Space is an Org document workspace holding folders (`space_folders`), versioned files and collaborative Markdown pages (`space_documents`, `space_document_versions`, `space_document_drafts`), inline assets (`space_assets`), wiki-links (`space_doc_links`), and indexed chunks (`space_chunks`):

- **Standalone Spaces (`/spaces/...`, API `/api/v1/spaces/...`):** Creation is governed by the Org's `space_creation_policy` (`admins` by default, configurable to `members` in Control Center). Access is governed by an Access list (`/api/v1/access/space/{id}`: `org` read, `team`/`user` read or edit; `edit` collaborators manage documents, folders, and assets inside the Space and restore trashed documents, while only the Space owner and Org admins manage sharing, `agent_writable`, ownership transfer, moving the Space to Trash, and restoring it). All accessible Spaces are searchable by Agents automatically, and Spaces default to `agent_writable = false`.
- **Project linking (`project_spaces`):** Projects link to 1..N standalone Spaces via `POST /api/v1/projects/{id}/spaces` (and at creation time via `space_ids` in `POST /api/v1/projects`). Linking never widens a Space's Access list; Turns in a Project highlight its accessible linked Spaces in prompt context. When Project members lack access to a linked Space, the Space owner or an Org admin can additively share it with Project members in one click (`POST /api/v1/projects/{id}/spaces/{spaceId}/share-with-project`).
- **Trash (soft-delete) and admin-only permanent deletion:** Deleting a Space or a Space document (`DELETE`) moves it to Trash (`deleted_at`, `deleted_by`) without removing stored versions or S3 objects, immediately hiding it from default views, RAG search, backlinks, reindexing, and agent tools while rejecting mutations on trashed items. Authorized users (Space owner or Org admin for a Space; editors, owner, or Org admin for a document in an active Space) restore items from Trash via `POST .../restore`. Permanent deletion (`?permanent=true`), which removes database rows and purges S3 objects, is restricted strictly to Org admins.

### Collaborative Authoring, Assets, and Wiki-Links

- **Rich TipTap Markdown editing, per-author drafts, and named checkpoints:** Native Markdown pages open in a rich TipTap editor with canonical Markdown serialization. Per-author unpublished drafts autosave in PostgreSQL (`space_document_drafts`) without mutating the live published version or triggering re-indexing until published; continuous publishes by the same author within a 10-minute window coalesce to keep revision history concise, and Members can seal explicit named checkpoints at any time.
- **Inline Space image assets (`guild-asset://`):** Authors upload and embed images as Space-scoped assets referenced by stable `guild-asset://` URIs, authorized by the Space's access rules and rendered inline in editor and read views.
- **Cross-page wiki-links and automatic backlinks (`/spaces/<space_id>/doc/<document_id>`):** Pages link to other documents using regular `/spaces/<space_id>/doc/<document_id>` URLs that remain valid across renames and folder moves and work natively in browsers, new tabs, and shared links; Guild indexes outgoing links and displays automatic backlinks on each target document.

### Storage and Durable Ingestion

- **Immutable originals and versions:** Uploaded source files and published page versions are stored immutably in S3-compatible object storage with sha256 digests and tracked per version in `space_document_versions`. Re-uploading a document or publishing a new page version preserves prior versions for audit and rollback.
- **Restate ingestion workflow:** Uploading, publishing, or re-indexing a document triggers a durable Restate workflow on `guild-worker`. Native text and Markdown files parse directly in the worker; rich document formats (such as PDF, DOCX, PPTX, XLSX, and HTML) convert through the always-enabled self-hosted **Docling** service (`GUILD_DOCLING_URL`), which runs isolated with ingress limited to `guild` and `guild-worker` and egress limited to cluster DNS and outbound HTTPS (TCP/443) for layout/OCR model weights (plus any installation-configured `extraEgress`). PDF ingestion uses fast PDFium/Docling heading-hierarchy extraction alongside smart auto-OCR JSON extraction (`ocr_mode`: `auto`, `always`, or `off`) that captures section structure, page numbers, and bounding-box coordinates (`bboxes`), and optionally captions embedded figures (`caption_embedded_images`) through the Org's configured vision route.
- **Parent-child contextual chunking, embeddings, and PostgreSQL indexing:** Extracted content splits into bounded child chunks linked to larger parent passages (`parent_index`, `parent_content`) while preserving headings, section paths, page numbers, and bounding-box coordinates. When `context_model_route` is configured, `guild-worker` enriches each chunk with a concise situational `context_prefix` via Guild Gateway `/v1/chat/completions`. `guild-worker` generates vector embeddings through Guild Gateway `/v1/embeddings` under the Org's configured embedding route and writes chunks, embeddings (`pgvector`), weighted length-normalized full-text search vectors (FTS), and `pg_trgm` trigram indexes on titles and headings into PostgreSQL.

### Hybrid Retrieval, Citations, and Chunks Inspector

- **Hybrid search and optional reranking:** Retrieval combines `pgvector` semantic similarity, weighted length-normalized PostgreSQL full-text search (FTS), and `pg_trgm` trigram title/heading matching via reciprocal rank fusion (RRF), filtered strictly to Spaces the active Member (or App viewer) has `read` access to. When `rerank_model_route` is configured, candidates pass through second-stage reranking via Guild Gateway `/v1/rerank` (or LLM listwise reranking over `/v1/chat/completions`) and optional minimum relevance filtering (`min_relevance_score`), expanding matched child chunks to their parent context.
- **Always-on Space search and Project linking:** Unscoped Agent retrieval searches across every Space the active Member can read, while explicit `@mention` references, targeted `space_ids` filters, and Project-linked Spaces (`project_spaces`) narrow or prioritize relevant context.
- **Guild Actor read and double-gated write tools:** Agents inspect permitted Spaces through `/api/v1/internal/guild-tools` using `spaces_list`, `spaces_search`, `space_list_documents`, and `space_read_document` (read-only; enforced per Member across interactive Threads, Subagents, Routines, and safe read-only App functions). Each Space also carries an `agent_writable` flag (toggled by the Space owner or Org admins) that gates `space_create_document` and `space_update_document`. Agent writes require both `agent_writable = true` on the Space and `edit` access (or ownership/admin) for the active Member; every agent edit creates a normal immutable version in `space_document_versions`. `space_create` and `project_link_space` always require explicit Member approval. Read-only Apps never invoke Space write tools.
- **Composer references, citations, and Chunks Inspector:** Members attach Space or document references directly in the Work composer to scope a Turn's context. Assistant replies render inline citations linked to the exact Space document, version, section, page/bounding-box coordinates, and chunk excerpt. `/spaces/...` includes a **Chunks Inspector** for inspecting extracted child chunks, parent passages, context prefixes, page numbers, and bounding-box metadata.
- **Control Center settings:** Org admins configure the Space `space_creation_policy` (`admins` by default, or `members`), the Org embedding, vision, rerank (`rerank_model_route`), and contextual enrichment (`context_model_route`) model routes, minimum relevance score threshold (`min_relevance_score`), Docling OCR mode (`ocr_mode`), embedded image captioning (`caption_embedded_images`), and Space storage, document size, and ingestion quotas in Control Center.

## Skills

A Skill's slug, description, and body are English. Members read the catalog across teams, so one language is the convention.

### Publishing

Publishing uploads a `tar.gz` bundle with a manifest, validates against path traversal and size limits, validates optional `SKILL.md` frontmatter as a YAML mapping whose `name` and `description` values are strings when present, stores it in S3 under its sha256, and records the version with its `SKILL.md` text and file list in PostgreSQL. HTTP routes (`POST/PUT /api/v1/skills`, `POST /api/v1/registry/skill`), the Skills editor, and the `push_skill` Actor tool all publish through this single path. Publishing is refused when the item is tombstoned, when it is maintainer-gated and the publisher is neither owner, owning-team member, nor admin, or when the version is older than the latest.

### Discovery, Reading, and PostgreSQL `read_stats`

On each Turn, Guild injects automatic Skills discovery guidance and the Member's installed/catalog Skills summary via `{{GUILD_INSTRUCTIONS}}`. When an Agent invokes `read_skill`:

1. A `skills/<slug>` folder in the Thread's own files wins without installing or recording a read.
2. Otherwise Guild resolves the Org Skill at the Member's pinned version or latest, installing it unpinned on first read and returning a provenance line (version, publisher, date, owner, fork origin, sha256).

Every Org Skill read is recorded directly in PostgreSQL with Org, Member, Team, and Thread, and `GET /api/v1/skills/:slug` serves `read_stats` directly from PostgreSQL.

### Machine Sync

A Member's installed Skills converge to `~/.agents/skills` on every paired Machine. Guild pushes `skills.sync_v1` over the Machine socket when installs, pins, gates, or unpublishes change, and Machines pull `GET /api/v1/skills/sync-payload` on connect. The Machine verifies each bundle's sha256, extracts it with a provenance file, and removes only managed folders whose provenance file is no longer listed.

## Generated UI

When Generated UI is enabled, Guild automatically injects OpenUI fence grammar and component guidance into per-Turn system instructions via `https://guild.dev/extensions/turn-instructions/v1` (`{{GUILD_INSTRUCTIONS}}`).

Replies remain Markdown. Fenced blocks tagged `openui` stream and render in place using the client's OpenUI component library (layout, content, charts/tables, and interactive forms). Programs can use local `$variables` with `@Set`/`@Reset`, `@ToAssistant(message)` (sends a Member message into the Thread queue), and `@OpenUrl(url)` (`http`, `https`, or `mailto` only). Blocks never execute tools directly.

Images in Generated UI and Markdown render from Guild attachments (`attachment:<id>`), inline `data:image` URLs, or remote `http(s)` URLs governed by the **remote-image policy** (`GUILD_REMOTE_IMAGES`, default `auto`, with per-Org override via Control Center `PUT /api/v1/org/remote-images`): `auto` loads immediately, `click` shows a placeholder with the full URL until clicked, and `never` displays the description and full URL only.

A block behaves as a single-turn dialog: once a subsequent Member message appears in the Thread, its inputs settle while tabs and `@OpenUrl` links remain usable.

## Apps

An App is an HTML bundle with declared live data functions published by an Agent through `/api/v1/internal/guild-tools` (`publish_app`, `read_app`, `list_apps`, `set_app_access`, `call_app`). Every publish creates a new version and pushes `app_list` live over the member WebSocket.

- **Safe tools only (no confirmations):** `publish_app` checks every data function against the publisher's reach and validates that every referenced tool is **safe** (`read`-class and not curated `always_ask`). Any `write`-class, `admin`-class, or confirmation-gated tool is refused at publish and at runtime; Apps never display confirmation dialogs or store standing App grants.
- **Member access visibility:** The Apps page shows each Member whether they can run each App right now (`ready`), whether they need to connect one or more personal accounts first (with direct links to Connections), or whether their Guild Teams lack access to required Integrations/tools (`unavailable`, naming the missing capability).
- **Owner Team access simulation:** For App owners, `edit` collaborators, and admins, the App view displays a **simulated access check per Guild Group/Team** evaluated against the App's declared data functions, Guild Team membership, connection priorities, and current tool curation — showing which Teams can run the App, which are blocked (and by which tool/Integration), and which require Members to connect a personal account first.
- **Sandboxed framing:** Opening an App serves its page from a signed ten-minute link (`GET /api/v1/apps/:id/page_link` → `/api/v1/apps/:id/page`) with an opaque origin and strict CSP blocking direct network fetches, sockets, remote images, popups, and top-level navigation. Guild injects a bridge script exposing `guild.call(name, params)` through the parent client.
- **Live data functions:** `POST /api/v1/apps/:id/functions/:name` executes the declared safe read-only tool through Guild Gateway under the viewer's own Guild Team authorization, deterministic connection priority resolution, curation, and connected personal account, validating typed bounded parameters (`{"$param": "<name>"}`), enforcing a rate limit of 120 calls per minute per Member per App and a 4 MiB response cap, and recording an `integration.tool_called` audit event (with executing connection `personal` or `shared:<name>`).
- **Sharing:** An App's Access list (`org`, `team`, `user` with `read` or `edit`) controls who can open and edit it; only the owner or an admin can delete it.

## Rejected

| Rejected | Reason |
| --- | --- |
| A Member model picker per Thread | The model route belongs to the Profile (or Org default route) configured in Guild Gateway |
| Generated UI executing tools directly from a block | Tool calls must pass through Turn execution, Approvals, and exec policy |
| Apps calling `write`, `admin`, or confirmation-gated Tools | Apps must not rely on tool confirmation dialogs; restricting Apps strictly to safe read-only tools keeps App execution predictable and non-destructive |
| An App calling arbitrary tools or acting as its author | Data functions fix the tool and argument template and always run under the viewer's own reach |
| Local Team or Role editing inside Guild | Authentication, Teams, and Roles belong to the upstream IdP so offboarding and group changes stay authoritative |
| Third-party cloud-hosted MCP proxies for private Org data | Org email, drive, and CRM credentials and payloads stay inside the Org's own deployment boundary |
| Removing unmanaged skill folders on a paired Machine | Only folders carrying Guild's provenance file are managed by sync |

## Machine connector releases

The installed Machine connector accepts signed worker releases for its platform independently of the desktop. The personal Machine owner or a Team Machine's Org admin can request a version through the Machine socket. Local policy controls automatic and remote updates. The connector drains active work, verifies the release against a locally pinned key, and retains its previous worker until the candidate joins the Machine socket. See [Machine connector releases](../connector-updates.md).

## Desktop Releases

A Release names signed desktop artifacts for one product version. GitHub Releases hosts six artifacts across four platforms. The running server's embedded `Version` and `Commit` identify the exact release it can offer; `GET /api/v1/releases` and `GET /api/v1/updates/latest.json` verify tag, commit, artifact names, sizes, digests, and signatures before serving URLs.

Stable product versions change only on `master` via `scripts/bump-version.sh`. Branch and local builds stamp a temporary `-dev.<build-number>` version in an isolated checkout.

### Responsibility history

An Agent’s change history opens a dated snapshot. Administrators can review sponsor, standing instruction, team, visibility and permission changes. Each Member sees only their own schedule changes, including pauses, resumptions, transfers and removals. When a schedule uses the default Agent, the entry belongs to the default at the time of the change. History excludes prompt text, credentials and run content. A note’s previous content is available separately to administrators reviewing memory.
