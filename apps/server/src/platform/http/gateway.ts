import type { FastifyInstance, FastifyRequest } from "fastify";
import { requireUser } from "./error.js";
import type { GatewayCtx, IdentityCtx } from "../route-contexts.js";

export function registerModelCatalogRoutes(app: FastifyInstance, gateway: GatewayCtx, ctx: IdentityCtx): void {
  // User-facing: the org's enabled models. /api/v1/models is primary since
  // the 2026-10-15 thread rename freed /api/v1/gateway for the OpenAI/
  // Anthropic API-gateway surface; the old path is a deprecated alias.
  const listModels = async (req: FastifyRequest) => {
    const user = await requireUser(ctx, req);
    const list = await gateway.gatewayStore.listModels(user.org_id);
    // `models` stays the id list for older clients (and the local engine);
    // `aliases` maps ids to the admin's display name. An absent/empty entry
    // means the client falls back to the id.
    const aliases: Record<string, string> = {};
    for (const row of list) {
      if (row.alias !== "") aliases[row.model] = row.alias;
    }
    return JSON.stringify({ models: list.map((r) => r.model), aliases });
  };
  app.get("/api/v1/models", listModels);
  app.get("/api/v1/gateway/models", listModels);
}
