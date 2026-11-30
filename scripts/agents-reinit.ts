// Resets every agent's AGENTS.md from its template. Member-authored
// overrides, memory, skills and other workspace files are preserved.
//
//   npx tsx scripts/agents-reinit.ts                 # every org
//   npx tsx scripts/agents-reinit.ts --org <uuid>    # one org
//   npx tsx scripts/agents-reinit.ts --dry-run       # print, write nothing
//
// Env: GUILD_PG_URL (default postgres://guild:guild@127.0.0.1:5432/guild),
// GUILD_AGENT_WORKSPACE_ROOT (default /workspaces).

import { randomUUID } from "node:crypto";
import { mkdir, rename, rm } from "node:fs/promises";
import path from "node:path";
import pg from "pg";
import { isUuid } from "../apps/server/src/platform/time.js";
import { AGENTS_TEMPLATE } from "../apps/server/src/agents/templates.js";
import { agentWorkspaceDir } from "../apps/server/src/agents/workspace-config.js";
import { writeWorkspaceFile } from "../apps/server/src/agents/workspace-fs.js";

interface AgentRow {
  id: string;
  org_id: string;
  name: string;
  status: string;
}

async function main(): Promise<void> {
  const args = process.argv.slice(2);
  let dryRun = false;
  let orgId: string | null = null;
  for (let i = 0; i < args.length; i++) {
    const arg = args[i];
    if (arg === "--dry-run") {
      dryRun = true;
    } else if (arg === "--org") {
      const value = args[++i];
      if (!value || !isUuid(value)) throw new Error("--org requires an organization UUID");
      if (orgId !== null) throw new Error("--org can be supplied only once");
      orgId = value;
    } else {
      throw new Error(`Unknown argument: ${arg}`);
    }
  }
  const url = process.env.GUILD_PG_URL ?? "postgres://guild:guild@127.0.0.1:5432/guild";
  const root = process.env.GUILD_AGENT_WORKSPACE_ROOT ?? "/workspaces";

  const client = new pg.Client({ connectionString: url });
  await client.connect();
  try {
    const res = await client.query<AgentRow>(
      `SELECT id, org_id, name, status FROM agents
       WHERE status <> 'deleted'${orgId === null ? "" : " AND org_id = $1"}
       ORDER BY created_at`,
      orgId === null ? [] : [orgId],
    );
    console.log(`${res.rows.length} agent(s)${orgId === null ? "" : ` in org ${orgId}`}${dryRun ? " (dry run)" : ""}`);
    for (const agent of res.rows) {
      const dir = agentWorkspaceDir(root, agent.org_id, agent.id);
      const label = `${agent.name} (${agent.id})`;
      if (dryRun) {
        console.log(`  would reset ${label} at ${dir}`);
        continue;
      }
      await mkdir(dir, { recursive: true });
      const temporary = `.agents-reinit-${randomUUID()}`;
      if (!(await writeWorkspaceFile(dir, temporary, AGENTS_TEMPLATE, { exclusive: true }))) {
        throw new Error("Could not stage the Agent instructions");
      }
      try {
        await rename(path.join(dir, temporary), path.join(dir, "AGENTS.md"));
      } finally {
        await rm(path.join(dir, temporary), { force: true });
      }
      console.log(`  reset ${label} at ${dir}: AGENTS.md`);
    }
  } finally {
    await client.end();
  }
}

main().catch((error: unknown) => {
  console.error(error);
  process.exit(1);
});
