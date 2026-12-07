// Workspace settings API: display name and
// logo of the caller's organization. The logo endpoint is public — <img>
// tags cannot send bearer tokens, and a logo is not sensitive.

import type { FastifyInstance } from "fastify";
import type { IdentityCtx } from "../route-contexts.js";
import type { ObjectStore } from "../s3.js";
import { ApiError } from "../errors.js";
import { GUILD_TOOLS_CATALOG, configureAgentHooks, configureKagentRegistryAgent, configureManagedToolBinding, managedToolCatalog, inspectKagentAgent, kagentRegistry, reconcileGuildPrompt, managedAgentHarnesses, managedAgentModelConfigs, managedAgentRevision, managedAgentSettings, provisionGuildAgent, updateManagedAgentSettings, waitForManagedAgentRevision } from "../../harness/kagent.js";
import { notifyOrgIdentity } from "../store/orgs.js";
import { sortedJson } from "../domain/json.js";
import { parseUuidParam, requireJsonBody, requireUser, requireAdminUser, queryParam, bodyBytes } from "./error.js";

/** Accepted logo content types → file extension in the object key. */
const LOGO_TYPES: ReadonlyArray<readonly [string, string]> = [
  ["image/png", "png"],
  ["image/jpeg", "jpg"],
  ["image/webp", "webp"],
  ["image/gif", "gif"],
  ["image/svg+xml", "svg"],
];
const LOGO_MAX_BYTES = 2 * 1024 * 1024;

export function registerOrgRoutes(app: FastifyInstance, identity: IdentityCtx, objects: ObjectStore): void {
  let saving = false;
  app.get("/api/v1/org/managed-assistant", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) {
      throw ApiError.forbidden("Only administrators of the installation organization can manage the Assistant");
    }
    const managed = identity.config.kagent.managedAgent;
    if (!managed) return { enabled: false } as const;
    const [settings, harnesses] = await Promise.all([
      managedAgentSettings(managed),
      managedAgentHarnesses(managed),
    ]);
    return { enabled: true, ...settings, harnesses } as const;
  });

  app.put("/api/v1/org/managed-assistant", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) {
      throw ApiError.forbidden("Only administrators of the installation organization can manage the Assistant");
    }
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    const { prompt, harness: requestedHarness } = requireJsonBody(req);
    if (typeof prompt !== "string" || !prompt.trim() || prompt.length > 32768
      || (requestedHarness !== undefined && typeof requestedHarness !== "string")) {
      throw ApiError.badRequest("A prompt of up to 32768 characters is required");
    }
    if (saving) throw ApiError.conflict("assistant_save_in_progress", "Another Agent update is in progress");
    saving = true;
    try {
      const harnesses = await managedAgentHarnesses(managed);
      if (requestedHarness !== undefined && !harnesses.includes(requestedHarness)) {
        throw ApiError.badRequest("Select an existing Harness");
      }
      const inspect = await managedAgentRevision(managed);
      const prior = await inspect();
      const { harness, changed } = await updateManagedAgentSettings(managed, prompt, requestedHarness);
      const propagation = await reconcileGuildPrompt(managed, prompt);
      const rollout = await waitForManagedAgentRevision(inspect, prior, changed)
        .catch(() => ({ state: "pending" as const }));
      return { enabled: true, prompt, harness, harnesses, rollout, propagation: { updated: propagation.updated + 1, failed: propagation.failed } } as const;
    } finally {
      saving = false;
    }
  });

  const registryPath = "/api/v1/org/assistant-registry";
  app.get(registryPath, async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) return { agents: [], harnesses: [], modelConfigs: [], defaultModelConfig: null };
    const [agents, harnesses, modelConfigs] = await Promise.all([
      kagentRegistry(managed),
      managedAgentHarnesses(managed),
      managedAgentModelConfigs(managed),
    ]);
    return { agents, harnesses, modelConfigs, defaultModelConfig: managed.modelConfig };
  });

  app.get(registryPath + "/tool-catalog", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    return { servers: await managedToolCatalog(managed, await identity.idpRecheck.exchangeMcpToken(admin)) };
  });

  app.put(registryPath + "/:uid/tools", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    const uid = parseUuidParam(req, "uid");
    const { server, tools } = requireJsonBody(req);
    if (typeof server !== "string" || (server !== GUILD_TOOLS_CATALOG && !/^[a-z0-9][a-z0-9.-]*$/.test(server)) ||
      !Array.isArray(tools) || tools.length > 512 || tools.some((name) => typeof name !== "string" || !name || name.length > 256)) {
      throw ApiError.badRequest("Supply an MCP server and a list of tool names");
    }
    const agent = await inspectKagentAgent(identity.config, uid);
    if (!agent?.guildProvisioned || agent.templateName !== agent.target.split("/")[1]) {
      throw ApiError.forbidden("Only Guild-provisioned AgentTemplates can be changed here");
    }
    if (tools.length) {
      const catalog = await managedToolCatalog(managed, server === managed.organizationMcpServer
        ? await identity.idpRecheck.exchangeMcpToken(admin) : undefined);
      const available = catalog.find(({ name }) => name === server)?.tools;
      if (!available || tools.some((tool) => !available.some(({ name }) => name === tool))) {
        throw ApiError.badRequest("Select tools from the current MCP server catalog");
      }
    }
    await configureManagedToolBinding(managed, agent.target, server, [...new Set<string>(tools)]);
    return inspectKagentAgent(identity.config, uid);
  });

  app.put(registryPath + "/:uid/hooks", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const uid = parseUuidParam(req, "uid");
    const { firstPrompt, successfulTurn } = requireJsonBody(req);
    if (typeof firstPrompt !== "boolean" || typeof successfulTurn !== "boolean") {
      throw ApiError.badRequest("Supply both memory hook settings");
    }
    const agent = await inspectKagentAgent(identity.config, uid);
    if (!agent?.guildProvisioned) throw ApiError.forbidden("Only Guild-provisioned Agents can be changed here");
    await configureAgentHooks(agent.target, uid, { firstPrompt, successfulTurn });
    return inspectKagentAgent(identity.config, uid);
  });

  app.get(registryPath + "/:uid", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    const agent = await inspectKagentAgent(identity.config, parseUuidParam(req, "uid"));
    if (!agent) throw ApiError.notFound("No such kagent Agent");
    return agent;
  });

  app.put(registryPath + "/:uid", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    const { displayName } = requireJsonBody(req);
    if (displayName !== null && (typeof displayName !== "string" || !displayName.trim()
        || displayName.trim().length > 80 || /[\u0000-\u001f\u007f]/.test(displayName))) {
      throw ApiError.badRequest("Supply a display name of up to 80 characters or null");
    }
    const uid = parseUuidParam(req, "uid");
    const agent = await configureKagentRegistryAgent(managed, uid, { displayName: displayName?.trim() ?? null });
    if (!agent) throw ApiError.notFound("No such kagent Agent");
    await notifyOrgIdentity(identity.orgKv.pool, admin.org_id);
    return agent;
  });

  app.put(registryPath, async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    const { uid, available } = requireJsonBody(req);
    if (typeof uid !== "string" || (available !== null && typeof available !== "boolean")) {
      throw ApiError.badRequest("An Agent ID and availability decision are required");
    }
    const agent = await configureKagentRegistryAgent(managed, uid, { available });
    if (!agent) throw ApiError.notFound("No such kagent Agent");
    await notifyOrgIdentity(identity.orgKv.pool, admin.org_id);
    return agent;
  });

  app.post(registryPath, async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    const { name, displayName, harness, modelConfig = managed.modelConfig } = requireJsonBody(req);
    if (typeof name !== "string" || !/^[a-z0-9]+(?:-[a-z0-9]+)*$/.test(name)
        || typeof harness !== "string" || typeof modelConfig !== "string") {
      throw ApiError.badRequest("A lowercase Agent name and a Harness are required");
    }
    if (displayName !== undefined && (typeof displayName !== "string" || !displayName.trim()
        || displayName.trim().length > 80 || /[\u0000-\u001f\u007f]/.test(displayName))) {
      throw ApiError.badRequest("Supply a display name of up to 80 characters");
    }
    const target = `${managed.target}-${name}`;
    if (target.split("/")[1]!.length > 63) throw ApiError.badRequest("Agent name is too long");
    if (saving) throw ApiError.conflict("assistant_save_in_progress", "Another Agent update is in progress");
    saving = true;
    try {
      const { prompt } = await managedAgentSettings(managed);
      if (!(await managedAgentHarnesses(managed)).includes(harness)) throw ApiError.badRequest("Select an existing Harness");
      if ((await kagentRegistry(managed)).some((agent) => agent.target === target)) {
        throw ApiError.conflict("agent_exists", "An Agent with this name already exists");
      }
      if (!(await managedAgentModelConfigs(managed)).includes(modelConfig)) throw ApiError.badRequest("Select an existing ModelConfig");
      const additional = { ...managed, target, harness, modelConfig };
      await provisionGuildAgent(additional, prompt, displayName?.trim());
      const inspect = await managedAgentRevision(additional);
      await waitForManagedAgentRevision(inspect, {}, false).catch(() => undefined);
      await notifyOrgIdentity(identity.orgKv.pool, admin.org_id);
      return { target };
    } finally {
      saving = false;
    }
  });

  app.get("/api/v1/org", async (req, reply) => {
    const user = await requireUser(identity, req);
    const [org, telemetry] = await Promise.all([
      identity.orgs.get(user.org_id),
      identity.orgKv.telemetryEnabled(user.org_id),
    ]);
    return reply
      .status(200)
      .send(sortedJson({ name: org.name, logo_url: org.logo_url, telemetry, remote_images: identity.config.remoteImages }));
  });

  // The workspace telemetry switch: admin-only, on by default. Members see
  // the value on the workspace-identity frame and have no local control.
  app.put("/api/v1/org/telemetry", async (req, reply) => {
    const user = await requireAdminUser(identity, req);
    const body = requireJsonBody(req);
    const enabled = body["enabled"];
    if (typeof enabled !== "boolean") throw ApiError.badRequest('missing "enabled" boolean');
    await identity.orgKv.setTelemetryEnabled(user.org_id, enabled);
    return reply.status(200).send(sortedJson({ ok: true, telemetry: enabled }));
  });

  app.put("/api/v1/org", async (req, reply) => {
    const user = await requireAdminUser(identity, req);
    const body = requireJsonBody(req);
    const name = typeof body["name"] === "string" ? body["name"].trim() : "";
    if (name === "") throw ApiError.badRequest("missing name");
    if (Buffer.byteLength(name, "utf8") > 100) {
      throw ApiError.badRequest("name too long (max 100 chars)");
    }
    await identity.orgs.setName(user.org_id, name);
    return reply.status(200).send(sortedJson({ ok: true, name }));
  });

  app.put("/api/v1/org/logo", { bodyLimit: LOGO_MAX_BYTES }, async (req, reply) => {
    const user = await requireAdminUser(identity, req);
    const contentType = queryParam(req, "content_type") ?? "image/png";
    const ext = LOGO_TYPES.find(([ct]) => ct === contentType)?.[1];
    if (ext === undefined) {
      throw ApiError.badRequest("unsupported image type (png, jpeg, webp, gif, svg)");
    }
    const bytes = bodyBytes(req);
    if (bytes.length === 0) throw ApiError.badRequest("empty upload");
    if (bytes.length > LOGO_MAX_BYTES) throw ApiError.badRequest("logo too large (max 2 MiB)");
    const key = `orgs/${user.org_id}/logo.${ext}`;
    try {
      await objects.put(key, bytes);
    } catch (error) {
      throw ApiError.internal(`object store write failed: ${(error as Error).message}`);
    }
    const url = `/api/v1/orgs/${user.org_id}/logo`;
    await identity.orgs.setLogoUrl(user.org_id, url);
    return reply.status(200).send(sortedJson({ ok: true, logo_url: url }));
  });

  app.delete("/api/v1/org/logo", async (req, reply) => {
    const user = await requireAdminUser(identity, req);
    await identity.orgs.setLogoUrl(user.org_id, null);
    return reply.status(200).send({ ok: true });
  });

  // Serves the logo bytes publicly. A stale object after a re-upload with a
  // different extension 404s only until the new key is written — the URL is
  // stable, so <img> tags never need refreshing.
  app.get("/api/v1/orgs/:orgId/logo", async (req, reply) => {
    const orgId = parseUuidParam(req, "orgId");
    const org = await identity.orgs.get(orgId);
    if (org.logo_url === null) throw ApiError.notFound("no logo set");
    for (const [, ext] of LOGO_TYPES) {
      const key = `orgs/${orgId}/logo.${ext}`;
      let bytes: Buffer;
      try {
        bytes = await objects.get(key);
      } catch {
        continue;
      }
      const ct = LOGO_TYPES.find(([, e]) => e === ext)?.[0] ?? "application/octet-stream";
      return reply.status(200).type(ct).header("cache-control", "public, max-age=60").send(bytes);
    }
    throw ApiError.notFound("no logo set");
  });
}
