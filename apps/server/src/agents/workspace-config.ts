// promptFiles: the agent config files (AGENTS.md or its override, plus
// MEMORY.md) that seed the workspace and ride the system prompt. The server
// owns the volume path, so no sandbox round trip is needed; reads and writes
// go through workspace-fs, which refuses the symlinks and non-regular files
// the sandbox may plant.

import { createHash } from "node:crypto";
import { mkdir } from "node:fs/promises";
import path from "node:path";
import { seedFiles, supersedeSeededFile } from "./templates.js";
import { ensureWorkspaceDir, readWorkspaceFile, writeWorkspaceFile, WorkspaceFsError } from "./workspace-fs.js";
import { withTransaction, type PlatformPool } from "../platform/db.js";

/** Total prompt budget across every config file: the same 32 KiB rule the
 *  desktop applies to its project chain. */
export const TOTAL_MAX_CHARS = 32 * 1024;

/** Byte cap on one config file read. A UTF-8 character is at most four
 *  bytes, so the cap never cuts text the prompt budget would show. */
export const CONFIG_MAX_BYTES = TOTAL_MAX_CHARS * 4;

/** Byte cap on the read that precedes a superseded-section replacement. A
 *  larger file is left alone. */
const SUPERSEDE_MAX_BYTES = 4 * 1024 * 1024;

/** Serializes a workspace write with the memory tools that hold the same
 *  `memory:` advisory lock. */
export interface WorkspaceSeedLock {
  pool: PlatformPool;
}

/** The config files, in prompt order, with whether a missing one is noted.
 *  The override shadows the plain AGENTS.md. */
export const CONFIG_FILES: ReadonlyArray<{ name: string; required: boolean }> = [
  { name: "AGENTS.override.md", required: false },
  { name: "AGENTS.md", required: true },
  { name: "MEMORY.md", required: false },
];

export interface AgentConfigFiles {
  /** File name → text, only for files that exist. */
  files: Map<string, string>;
  /** Required files that are absent. */
  missing: string[];
  /** Hash of the full workspace memory bytes, when available. */
  memoryRevision?: string;
}

/** The agent workspace subpath, relative to the workspace volume. */
export function agentWorkspaceSubpath(orgId: string, agentId: string): string {
  return `agents/${orgId}/${agentId}`;
}

export function agentWorkspaceDir(writeRoot: string, orgId: string, agentId: string): string {
  return path.resolve(writeRoot, agentWorkspaceSubpath(orgId, agentId));
}

/** Seeds the workspace with the template files it does not have yet. An
 *  existing entry is never overwritten — the agent may have edited it — and
 *  one the sandbox replaced with a symlink is left alone. A file that still
 *  holds a superseded template section verbatim is rewritten. The
 *  `memories/` directory is created empty. Returns the names it wrote. */
export async function seedAgentWorkspace(dir: string, lock?: WorkspaceSeedLock): Promise<string[]> {
  await mkdir(dir, { recursive: true });
  await ensureWorkspaceDir(dir, "memories").catch(ignoreRefusal);
  const written: string[] = [];
  for (const file of seedFiles()) {
    if (await supersedeWorkspaceFile(dir, file.path, lock)) {
      written.push(file.path);
      continue;
    }
    const wrote = await writeWorkspaceFile(dir, file.path, file.text, { exclusive: true }).catch((error: unknown) => {
      ignoreRefusal(error);
      return false;
    });
    if (wrote) written.push(file.path);
  }
  return written;
}

/** Rewrites one existing file whose text still holds a superseded section.
 *  A missing file, a symlink, a non-regular file or a failed write is a
 *  refusal and leaves the file alone. The lock holds the read and the write
 *  together with any concurrent memory-tool edit. */
async function supersedeWorkspaceFile(dir: string, name: string, lock?: WorkspaceSeedLock): Promise<boolean> {
  const current = await readText(dir, name);
  if (current === null || supersedeSeededFile(name, current) === null) return false;
  if (lock === undefined) return rewriteSuperseded(dir, name);
  return withTransaction(lock.pool, async (client) => {
    await client.query("SELECT pg_advisory_xact_lock(hashtext($1))", [`memory:${dir}`]);
    return rewriteSuperseded(dir, name);
  });
}

/** The file's text, or null when it cannot be read in full. */
async function readText(dir: string, name: string): Promise<string | null> {
  try {
    const { bytes, truncated } = await readWorkspaceFile(dir, name, {
      maxBytes: SUPERSEDE_MAX_BYTES,
      overflow: "truncate",
    });
    return truncated ? null : bytes.toString("utf8");
  } catch (error) {
    ignoreRefusal(error);
    return null;
  }
}

async function rewriteSuperseded(dir: string, name: string): Promise<boolean> {
  const text = await readText(dir, name);
  if (text === null) return false;
  const next = supersedeSeededFile(name, text);
  if (next === null) return false;
  return writeWorkspaceFile(dir, name, next).catch((error: unknown) => {
    ignoreRefusal(error);
    return false;
  });
}

function ignoreRefusal(error: unknown): void {
  if (!(error instanceof WorkspaceFsError)) throw error;
}

/** Reads the config files, each capped at `CONFIG_MAX_BYTES`; a capped file
 *  ends with a truncation marker. A symlink, a non-regular file or a missing
 *  workspace directory reads as absent. */
export async function readAgentConfig(dir: string): Promise<AgentConfigFiles> {
  const files = new Map<string, string>();
  const missing: string[] = [];
  let memoryRevision: string | undefined;
  const read = async (name: string): Promise<string | null> => {
    try {
      const { bytes, truncated } = await readWorkspaceFile(dir, name, {
        maxBytes: CONFIG_MAX_BYTES,
        overflow: "truncate",
      });
      const text = bytes.toString("utf8");
      if (name === "MEMORY.md" && !truncated && Buffer.from(text).equals(bytes)) {
        memoryRevision = createHash("sha256").update(bytes).digest("hex");
      }
      return truncated ? `${text}\n\n(truncated at ${CONFIG_MAX_BYTES} bytes — read the file for the rest)` : text;
    } catch {
      return null;
    }
  };
  // One AGENTS file per directory: the override shadows the plain file.
  let agents: string | null = null;
  for (const name of ["AGENTS.override.md", "AGENTS.md"]) {
    agents = await read(name);
    if (agents !== null) {
      files.set(name, agents);
      break;
    }
  }
  if (agents === null) missing.push("AGENTS.md");
  const memory = await read("MEMORY.md");
  if (memory !== null) files.set("MEMORY.md", memory);
  return { files, missing, memoryRevision };
}

/** The agent's workspace path inside its sandbox (the sandbox cwd). */
export const AGENT_WORKSPACE_PATH = "/workspace";

/** The prompt block for one file: tagged with its full path, trimmed,
 *  capped, with a truncation marker that tells the agent the rest is on
 *  disk. The tag carries the path so the model can name the file it edits. */
export function renderFileBlock(name: string, text: string, budget: number): string {
  const body = text.trim();
  const limit = budget;
  const open = `<agent_workspace_file path="${AGENT_WORKSPACE_PATH}/${name}">`;
  if (body.length <= limit) return `${open}\n${body}\n</agent_workspace_file>`;
  const cut = body.slice(0, limit);
  return (
    `${open}\n${cut}\n\n` + `(truncated at ${limit} characters — read the file for the rest)\n</agent_workspace_file>`
  );
}
