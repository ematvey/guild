# AGENTS.md — Guild

Self-hosted org-level Codex/Cowork replacement: a Go cloud server (`server/`)
backed by PostgreSQL and S3-compatible object storage, a Work web and Tauri
desktop client with its Rust local engine and shared protocol/core crates
(`client/`, `client/Cargo.toml`, `client/crates/`), and a Control Center web
application (`controlcenter/`).

Layout and build/test commands live in `README.md`; API examples live in
`docs/api.md`. Those files are the source of truth for them; this file carries
only what the repo cannot tell you.

## Read before touching the code

- **`docs/domain/`** — the domain model: concepts, the rules each keeps,
  access, execution, capabilities and live state, in numbered documents
  read in order. Its terms are the project's vocabulary; a change to a
  concept or rule updates the matching document in the same commit.
- **`docs/deploy-nuances.md`** — the cluster installation, the `Dockerfile.server`
  image build and rollout, and the frontend-embedding model. Read before shipping
  anything. `deploy/kubernetes/README.md` is the chart procedure.
- **`docs/clients.md`** — building, signing, and releasing desktop clients.
- **`docs/PRD.md`**, **`docs/SRS.md`**, **`docs/work-ui.md`**, and **`DESIGN.md`** — what the
  product is, the system contracts that satisfy it, the Guild UI principles, and
  the concrete visual & interaction craft behind Guild's modern Work surfaces
  (Boards, Cards/Drawers, Workspace Rail, and Agents).

## Conventions

- **Always fix the root cause at the architectural boundary — never paper over
  bugs with surface patches.** When something looks wrong in the UI, trace the
  invariant all the way down to the data model, event bus, or server contract
  before touching a component. Do not add client-side filters to hide leaked
  server frames (e.g., fix `GetSidebarChatRow` in the hub feed instead of
  filtering internal threads in React), do not mask prompt pollution with extra
  instructions (fix `PromptAudience` composition at the source), and do not add
  fallback workarounds for broken routing or missing schema fields. If a fix
  only hides a symptom downstream, keep digging until the upstream invariant
  holds for every caller and surface.
- **Every chat/thread UI update arrives over the member WebSocket.** Any
  state the user sees change live — messages, run status, the subagent
  tree, the chat list, routines, apps, skills, presence — is pushed as a
  `ServerFrame` (`WsServerMsg` in Rust and the Go server hub) on the member
  socket: inside the `sync` bracket for the first view, then over the Core
  NATS real-time bus (`guild.notify.*`, `guild.live.*`, `guild.stop.*`,
  `guild.machine.*`). Clients do not poll HTTP for state the socket carries,
  and a grandchild's event is pushed to every ancestor chat that displays it.
  New display state gets a frame variant in `protocol/socket.schema.json`
  (the contract) with a fixture in `protocol/fixtures/socket.ServerFrame.json`,
  the matching variant in `client/crates/protocol/src/ws.rs`, `packages/wire/src/types.ts`,
  and `server/pkg/hub/`, its tag in `SERVER_TAG_NAMES`
  (`packages/wire/src/parse.ts`), a Core NATS `guild.notify.*` channel, a feed
  handler, and its place in the sync gate's deferred-frame classification in
  `server/pkg/hub/` (held during a `sync` bracket or not).
  The client applies the frame; it never re-fetches.
- **The server pushes all operational, status and chat state; clients never
  poll for it.** Machine online/offline, run status, unread, approvals,
  presence, registry lists — any fact the UI shows and that can change
  while the app is open — must reach the client as a server-initiated
  `ServerFrame` the moment it changes. An HTTP snapshot may seed the
  first paint, but it is never the live source: no timers, no interval
  refetches, no "refresh on focus" for state the socket can carry. A new
  operational fact is not done until it has a frame, a push site in the
  server, and a client handler.
- **All navigation state is URL state.** Every page, tab, panel and
  sub-page the user can reach has its own fixed URL (rail tabs, threads,
  projects, new chats per surface, skills pages, routines, apps, settings
  sections and sub-pages). Navigation never mutates local state without a
  matching history entry: deep link, reload and back/forward must land exactly
  where the user was. The route model is `ChatRoute`/`applyRoutePatch` in
  `client/src/views/thread/route.ts` (driven by
  `client/src/views/thread/hooks/use-thread-route.ts`); the reference
  implementation of the contract is `client/src/views/skills/skills-route.ts`.
- **Local iterations use local tools.** Run builds and checks on the
  development host (`(cd server && go test ./...)`, `scripts/check.sh`). For
  app changes, build the server image with `Dockerfile.server` and roll the
  dev installation through Helm (`docs/deploy-nuances.md` §1). Run the build
  detached and verify the served bundle. Run GitHub Actions or other CI only
  when the user explicitly requests CI or a release.
- **Signed desktop releases require an explicit request.** For a requested dev
  release, publish a prerelease from the working branch, approve it on the dev
  stack, and verify all four platforms in its updater manifest
  (`docs/clients.md` §4).
- **A production server always has a matching desktop release.** Publish the
  stable signed desktop release first for all four platforms. Build the server
  from the exact source commit in its `release.json`, with the same stable
  version. Do not deploy a branch commit, a preview stamp, or a local image to
  production. Before opening traffic, verify `/api/v1/health` and
  `/api/v1/updates/latest.json` report that version, commit, and four platforms.
  A `204` response is a missing release and blocks production deployment.
- **Promote stable releases from a dedicated `release/X.Y.Z` branch titled
  `Release X.Y.Z`.** Always cut `release/X.Y.Z` in its own worktree from the
  exact intended cutoff commit on `origin/develop` — never open a release PR
  directly from `develop` to `master`. Isolating `release/X.Y.Z` prevents
  concurrent merges to `develop` from entering the release while checks and
  review run. If a release fix is needed, land it via a PR to `develop` and
  bring only that fix into `release/X.Y.Z` without pulling newer unrelated
  `develop` commits. The master release workflow reads and validates the merged
  PR title `Release X.Y.Z` (`docs/clients.md` §4).
- **Committed versions change only in the master release workflow.**
  `scripts/bump-version.sh` updates the synchronized product version on `master`.
  Branch/local builds use `scripts/release.mjs preview` to stamp a temporary
  `-dev.<build-number>` version in an isolated worktree. Keep source version
  files unchanged on development branches; synchronize released versions from
  `master`. The **Version policy** CI check enforces these rules.
- **Review-loop branch topology:** `review/roundN-<agent>`, `fix/roundN`,
  `verify/roundN` worktrees, merged `--no-ff`; branches and worktrees are
  retired after merge, and orchestrator prompt/report files stay out of the
  repo root (reports live in git history).
- **Every change reaches `develop` and `master` through a pull request.**
  Commit on a task branch, push it, and merge it with a PR. Never commit or
  merge directly on `develop` or `master`. After the PR merges, update the
  local branch from `origin`.
- **Codex PR review requires a manual trigger.** Automatic review on PR open
  is off; comment `@codex review` on a PR when a Codex review is needed (such
  as a release promotion PR or a requested review pass).
- **UI proof of functionality is a browser recording from the real deployment.**
  For every change that affects the user interface, deploy the branch to the dev
  installation and record a video there while moving the cursor and performing
  the changed actions. Move the cursor quickly between targets, and keep the
  recording short. Do not use a mock, fixture, or local preview page for this
  proof. Use real sign-in and real data on the deployed origin. Remove any test
  data and revoke any test session when the recording is complete. Attach the
  recording to the pull request so it is visible inline, not only as a bare
  link. If native upload is unavailable, embed an animated preview and link the
  full video. When a UI change makes an earlier recording obsolete, replace or
  delete it. The pull request must show only recordings that match the current
  deployed UI. Remove obsolete proof sections from the pull request and delete
  obsolete proof releases or attachments.
- **Sessions run this repo concurrently.** Check `git log` / `git status`
  for fresh commits before and after editing; pull/rebase rather than
  clobber.
- **Choose the task worktree before the first edit.** When starting from
  local `develop`, create a task branch in an isolated worktree from the
  intended base and switch your working directory to it before editing.
  If the task already has a worktree, use it. Edit, verify, and commit
  from that same worktree. If the base changes, move the existing task
  branch onto the new base. Before finishing, check that the starting
  worktree has no leftover edits from the task and preserve other work.
- **Never touch prod while developing.** Use the dev installation
  and its release registry for development. Deploy or release to prod only
  when the user explicitly requests it. A production deployment also requires
  the matching published stable desktop release and exact source commit.
- **No badges or pill tags anywhere.** Bordered or filled `Badge` components,
  file-type pills (`PDF`, `DOCX`), status pills, and rounded-full metadata
  chips are forbidden across Work and Control Center (`docs/work-ui.md`).
  Render status, visibility, counts, and metadata as plain muted or
  semantic-colored text, subtle status dots, icons, or `·`-separated lines.
- **Every top-edge element clears platform window controls.** Reserve
  `TRAFFIC_LIGHTS_INSET` (macOS top-left) on any first row starting at the
  window's left edge, and `CAPTION_BUTTONS_INSET` (Windows top-right) on any
  first row reaching the window's right edge, in both expanded and collapsed
  sidebar states.
- **Single-line overflow fades at the trailing edge — never ellipsis.**
  Fixed-width labels, sidebar rows, breadcrumbs, titles, and menu items fade
  out smoothly at the trailing edge via `FadeText` (`@guild/ui/components/fade-text`)
  when they overflow (`docs/work-ui.md`). Do not use CSS `truncate` /
  `text-overflow: ellipsis` for UI labels; let longer content wrap where space
  permits and preserve full text for assistive technology and tooltips.
- **No focus outlines or focus borders on input fields.**
  Text inputs, search bars, command inputs, and textareas never draw a browser
  focus outline, focus ring, or extra focus border (`outline: none`,
  `box-shadow: none`, no `focus:ring` / `focus-visible:ring` / `focus:border`
  highlight). `packages/ui/src/theme.css` suppresses `:focus` and
  `:focus-visible` outlines globally on text fields; never re-introduce them
  in component classes or custom CSS (`docs/work-ui.md`).
- **Type sizes come from the theme scale.** `packages/ui/src/theme.css`
  declares the only steps (`text-3xs` … `text-2xl`). Views use those names;
  no raw `text-[Npx]`/`text-[Nrem]` sizes. Resize text by editing the token.
  Do not scale the interface with `html { font-size }` or `zoom`: both move
  layout and spacing, not just text. `docs/type-scale.md` maps every role —
  prose, chrome, titles, metadata, dense data, micro labels — to a step and
  an icon size; a new element takes a role from that table.
- **Integration icons use official brand assets.** Copy the icon from the
  provider's brand kit, website, or official repository into the integration's
  `logo.svg` and record the source URL in an SVG comment. When the provider
  publishes no icon, use the existing generic fallback.
- **No personal identifier in a document, a comment, a fixture or a test.**
  A person, a machine, a company or a host is a placeholder: `alice`/`bob`,
  `user@example.com`, `/home/user`, `C:\Users\alice`, `WORKSTATION-A`,
  `guild.example.com`. A real address, name, home directory, mount point or
  hostname lives in the deployment configuration on the host and never in a
  commit — an example that needs to look real uses the documentation
  domains (`example.com`, `example.org`, `example.test`).
  `scripts/check-identifiers.py` fails the gate on a listed identifier or on
  an email domain outside those.
- **Each Guild deployment has isolated data and hosted execution.**
  Use a distinct Substrate namespace, PostgreSQL database, and application
  object bucket for each deployment. Manage persistent backing services in
  Kubernetes.
- **One installation's data never enters this repository.** Addresses,
  cluster and host names, DSNs, credentials and the deployment manifests of
  a particular installation belong to that installation: its own repository
  or the deploy host. This repository carries the product — code, the chart
  with placeholder values, and documents. An integration the installation
  runs itself (an MCP server in front of its data sources, a plugin for its
  own CRM) ships from its repository, and the product only carries the
  mechanism that runs it.
- **Harness design: no artificial limiters; always deliver tool/judge errors to the model.**
  Never add arbitrary limiters anywhere — no default model step limits, no
  default per-turn USD cost circuit breakers, no default swarm turn caps, no
  `machine_exec` command-length limits, no arbitrary wall-clock run guillotines,
  and no hard `stuck_loop` run aborts. Tool validation failures, execution
  errors, output truncation, and approval-judge refusals (including the judge's
  reason) must be delivered to the model as `is_error: true` tool results
  rather than terminating the run — runs must complete if at all possible.
  Background/unattended agents skip the LLM approval judge and rely on static
  exec policy and explicit `deny`/`never` rules (`docs/domain/003-execution.md`,
  `docs/SRS.md` `SRS-46a`). Unattended headless runs must be internal threads
  and never pollute a user's personal Chats sidebar.
- **Run evaluations end-to-end through channels, isolated VM executors, and no wall-clock timeouts.**
  Never initiate eval tasks by calling `POST /api/v1/runs` directly (creating
  artificial personal threads) or bypassing the channel/coordinator workflow.
  Initiate eval tasks end-to-end by posting in a dedicated channel tagging the
  coordinator (or target agent) so the real channel -> coordinator -> board
  task -> swarm/agent -> reply path is exercised. Always provision a dedicated
  eval Team linked to a dedicated isolated VM executor (capped at 32 GiB RAM,
  with `pi` and `guild-runner` set up inside the VM, and workers explicitly
  instructed about the 32 GiB VM RAM ceiling) — never run untrusted benchmark
  agents directly on a shared workstation host. Do not impose artificial wall-clock
  timeouts on eval runs (`timeout_sec = 0`, unbounded); judge whether a model
  is stuck by inspecting live logs. Before rerunning after a harness or
  topology change, wipe prior eval data on `guild-dev` and re-provision cleanly.
- **Documents and comments describe the present.** A document states what
  the system is and does now. It does not narrate a migration, name a
  retired component, explain why an earlier design was dropped, or carry a
  changelog; git history holds that. When a rule changes, rewrite the
  sentence that states it — do not append a note about the change.

## Traps

- **Wire types are hand-written**: `packages/wire` on the TypeScript side,
  `client/crates/protocol/src` on the Rust side, and Go types in `server/pkg/hub/`,
  all from `protocol/*.schema.json`. Nothing generates TypeScript or Go from Rust.
  A shipped shape leaves only through its `protocol/deprecations.json` cooldown
  (see `docs/clients.md` §4).
- **Default cargo members exclude the Tauri app** (`client/src-tauri`): its
  dependency tree dominates compile time. `(cd client && cargo test)` skips it —
  target it explicitly with `(cd client && cargo test -p guild-desktop)`.
- **PostgreSQL is Guild's only database.** Usage token aggregates, Activity
  conversation totals, Skill `read_stats`, Routines, and Thread history all live
  in PostgreSQL.
- **Restate owns durable hosted execution.** The Guild worker runs hosted
  Turns, provisions Substrate sandbox Actors on demand, and calls Guild
  Gateway directly for model and MCP routing.
  Paired-Machine shell calls (`machine_exec`) pass the static policy in
  `server/assets/exec_policy_base.rules` and claim an exact approval when not
  allowlisted.
