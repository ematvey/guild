// The org-skills HTTP surface the client-side context assembly consumes
// (spec §2.3), and the turn preparation built on it.

import { HAS_ENGINE } from "../session";
import { rpcCall } from "../machine-rpc";
import { browserFs, daemonFs } from "../fs-bridge";
import { assembleTurnContext, type OrgSkillsApi } from "../skills";
import { fetchInstalls, skillsSource } from "../../views/skills/skills-api";

function orgSkillsApi(): OrgSkillsApi {
  return {
    // The context assembly reads a failed request as "no org skills".
    installs: async () => {
      const rows = await fetchInstalls().catch(() => null);
      if (rows === null) return null;
      return rows.map((row) => ({
        slug: row.slug,
        pinned_version: row.pinned_version,
      }));
    },
    skillBody: async (slug, version) => {
      const source = await skillsSource(slug, version).catch(() => null);
      return source?.skill_md ?? null;
    },
  };
}
export { orgSkillsApi };

/** Expand explicit skill mentions using the sender's available skill files. */
export async function prepareTurn(prompt: string, projectDir?: string): Promise<{ prompt: string }> {
  const fs = HAS_ENGINE ? daemonFs(rpcCall) : browserFs;
  const scopes = await fs.scopes();
  return assembleTurnContext(fs, scopes, prompt, projectDir, orgSkillsApi());
}
