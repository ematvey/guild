import type { PlatformPool } from "../db.js";

// Display metadata for imported model names.
export class GatewayStore {
  constructor(readonly pool: PlatformPool) {}

  /** Enabled routes selectable in chats; the alias is the user-visible
   *  label, empty when the admin has not named the route. */
  async listModels(orgId: string): Promise<{ model: string; alias: string; context_window: number | null }[]> {
    const res = await this.pool.query<{ model: string; alias: string; context_window: number | null }>(
      "SELECT model, alias, context_window FROM model_routes WHERE org_id = $1 AND enabled ORDER BY model",
      [orgId],
    );
    return res.rows;
  }

  /** The route's display name, or null when the route is gone or unnamed. */
  async aliasOf(orgId: string, model: string): Promise<string | null> {
    const res = await this.pool.query<{ alias: string }>(
      "SELECT alias FROM model_routes WHERE org_id = $1 AND model = $2",
      [orgId, model],
    );
    const alias = res.rows[0]?.alias ?? null;
    return alias === "" ? null : alias;
  }

  /** The model's context window (thread gauge); null when no route or the
   *  column is unset. */
  async contextWindow(orgId: string, model: string): Promise<number | null> {
    const res = await this.pool.query<{ context_window: number | null }>(
      "SELECT context_window FROM model_routes WHERE org_id = $1 AND model = $2",
      [orgId, model],
    );
    return res.rows[0]?.context_window ?? null;
  }
}
