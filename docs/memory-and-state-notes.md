# Memory and persistent state architecture notes

This note records the current state of the Guild architecture discussion on
conversation recall, Member memory, and cross-run working state. [Domain](domain/001-domain.md)
and [Execution](domain/003-execution.md) define implemented behavior; sections
marked as open proposals below are not implemented runtime concepts.

## Implemented baseline

Guild separates ephemeral execution compute from durable records:

- **Substrate sandboxes** are disposable compute scratchpads rooted at
  `/data/workspace`. Routine runs use ephemeral sandboxes deleted at turn end.
  Even on interactive Threads, sandbox Actor reuse keys on template and egress
  hashes, so image or egress updates provision a fresh sandbox.
- **Conversation recall** is pull-only over PostgreSQL via `guild-tools`
  (`recent_threads`, `thread_search` using indexed multilingual full-text search
  over message text and Thread titles, and `thread_history` with backward,
  forward, and centered sequence pagination) and `GET /api/v1/threads/search`.
- **Thread artifacts** (`upload_file`, `stage_attachment`) persist immutable
  per-turn deliverables in S3-compatible storage and attach automatically to
  Routine delivery Threads.
- **Procedures, code, and secrets** belong outside ad-hoc sandbox disks:
  reusable instructions in **Skills**, code and build scripts in **Git** or a
  **paired-Machine Project**, and credentials in **Guild Gateway** integrations.

## Proposed four-plane persistence model

Future persistence work divides cleanly into four non-overlapping planes so
mutable state, soft memory, deliverables, and code do not bleed into one
another:

| Plane | Purpose | Concurrency and durability | Access path |
| --- | --- | --- | --- |
| **1. Conversational Memory** *(proposed)* | Soft semantic context and preferences (`org`/`team` vs `user`/`project` scope open below) | Single serialized writer for consolidation (Restate Virtual Object) plus explicit Member edits; opt-out via temporary chats | Frozen Turn-1 session prefix (prompt-cache safe) + pull-only `recent_threads` / `thread_search` / `thread_history` |
| **2. Durable Working Files** *(proposed)* | Exact, deterministic cross-run and cross-routine working state (for example dedup cursors, trackers, structured JSON/CSV) | Compare-and-swap revision checks and immutable version history in PostgreSQL/S3; never summarized or decayed | On-demand tools only (never auto-injected into the system prompt), with an optional sandbox sync bridge when shell scripts need POSIX files |
| **3. Thread Artifacts** *(implemented)* | Immutable point-in-time reports and file outputs | Write-once per Turn attachment | `upload_file` / `stage_attachment` |
| **4. Code, Procedures, and Secrets** *(implemented)* | Reusable playbooks, repositories, and integration credentials | Version-controlled (Skills, Git) or admin-managed (Gateway) | Skill catalog, MCP, `project_*` tools |

## Frontier-lab memory patterns evaluated

Comparing consumer and agentic assistants highlights two opposing bets and one
universal engineering constraint:

1. **Push-heavy ambient personalization (ChatGPT pattern):** Injects explicit
   saved facts, an offline-compiled user profile ("Dreaming"), and recent
   conversation summaries directly into every new chat's system prompt. Feels
   seamless on Turn 1, but risks cross-project context bleed, stale-profile
   drift, and low editability.
2. **Pull-first, transparent, project-isolated memory (Claude.ai pattern):**
   Keeps past-chat retrieval strictly pull-only (`conversation_search`,
   `recent_chats`), isolates Project memory from global memory, exposes editable
   memory topics in Settings, and offers an Incognito/Temporary opt-out.
3. **Pointer index + topic files + idle consolidation (Claude Code pattern):**
   Loads only a strictly capped `MEMORY.md` index at session start while keeping
   detailed notes in topic files read on demand, cleaned periodically by an idle
   background consolidation pass (`Auto Dream`) that resolves contradictions,
   converts relative dates to absolute dates, and prunes stale entries.
4. **Prompt-cache discipline (universal constraint):** Any dynamic mutation or
   per-turn injection inside the system prompt prefix silently busts provider KV
   prompt caches (eroding 50–90% input token savings on multi-step turns). Any
   pushed memory must be loaded once and frozen for the life of the Thread, with
   all dynamic retrieval and writes happening via tool calls at the tail.

## Open decisions (deferred for a future milestone)

1. **Member memory storage shape:**
   - **Flat saved facts:** Simple list with per-item delete in Settings, but
     accumulates contradictions and prompt bloat over time.
   - **Single synthesized dossier:** Compact and self-cleaning via periodic
     consolidation, but lossy for reference details and hard to hand-edit
     without drift on the next rewrite.
   - **`MEMORY.md` pointer index + topic files:** Small pinned index at Turn 1
     plus lossless on-demand files; can share the exact same PostgreSQL/S3
     versioned file store as Plane 2 (Durable Working Files).
2. **Organization and team context ownership:** Whether org/team standing
   context should stay exclusively in Profile system prompts and Skills (leaving
   memory strictly Member- and Project-scoped) to avoid creating a third admin
   instruction surface.
3. **Plane 2 sandbox bridge:** Whether Durable Working Files start as built-in
   MCP tools only (avoiding sandbox cold starts for state-only Routines) or also
   materialize/sync into `/data/workspace/` when a sandbox runs.
4. **Routines and personal memory isolation:** Whether unattended Routine runs
   should remain isolated from personal conversational memory by default,
   reading only org/team Skills and Plane 2 Working Files.
5. **Hybrid `pgvector` recall and async consolidation:** Full-text search is the
   chosen baseline for conversation recall. If bilingual semantic recall or
   automated dossier consolidation is added later, Restate services in
   `guild-worker` (debounced idle thread summarization, serialized per-user
   Virtual Object consolidation, and optional Gateway `/v1/embeddings` indexing
   over settled Q&A pairs and summaries) avoid introducing separate
   PostgreSQL-polled background workers.
