// Workspace settings API: display name and
// logo of the caller's organization. The logo endpoint is public — <img>
// tags cannot send bearer tokens, and a logo is not sensitive.

import type { FastifyInstance } from "fastify";
import type { IdentityCtx } from "../route-contexts.js";
import type { ObjectStore } from "../s3.js";
import { ApiError } from "../errors.js";
import { AGENT_AVAILABILITY, AGENT_DISPLAY_NAMES, GUILD_TOOLS_CATALOG, agentDisplayNames, configureAgentHooks, configureManagedToolBinding, managedToolCatalog, inspectKagentAgent, kagentRegistry, reconcileGuildPrompt, MANAGED_AGENT_SETTINGS, managedAgentHarnesses, managedAgentModelConfigs, managedAgentRevision, managedAgentSettings, reconcileGuildAgent, waitForManagedAgentRevision } from "../../harness/kagent.js";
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
    const [saved, harnesses] = await Promise.all([
      identity.kv.get(MANAGED_AGENT_SETTINGS),
      managedAgentHarnesses(managed),
    ]);
    return { enabled: true, ...managedAgentSettings(managed, saved), harnesses } as const;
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
      const previous = managedAgentSettings(managed, await identity.kv.get(MANAGED_AGENT_SETTINGS));
      const harness = requestedHarness ?? previous.harness;
      const harnesses = await managedAgentHarnesses(managed);
      if (!harnesses.includes(harness)) throw ApiError.badRequest("Select an existing Harness");
      const inspect = await managedAgentRevision(managed);
      const prior = await inspect();
      await reconcileGuildAgent({ ...managed, harness }, prompt);
      await identity.kv.put(MANAGED_AGENT_SETTINGS, JSON.stringify({ prompt, harness }));
      const propagation = await reconcileGuildPrompt(managed, prompt);
      const rollout = await waitForManagedAgentRevision(
        inspect, prior, previous.harness !== harness || previous.prompt !== prompt,
      ).catch(() => ({ state: "pending" as const }));
      return { enabled: true, prompt, harness, harnesses, rollout, propagation: { updated: propagation.updated + 1, failed: propagation.failed } } as const;
    } finally {
      saving = false;
    }
  });

  const registryPath = "/api/v1/org/assistant-registry";
  const readNames = () => identity.kv.get(AGENT_DISPLAY_NAMES).then(agentDisplayNames);
  const writeName = (uid: string, name: string) => identity.kv.pool.query(
    `INSERT INTO server_kv (key, value, updated_at) VALUES ($1, jsonb_build_object($2::text, $3::text)::text, now())
     ON CONFLICT (key) DO UPDATE SET value = (server_kv.value::jsonb || EXCLUDED.value::jsonb)::text, updated_at = now()`,
    [AGENT_DISPLAY_NAMES, uid, name],
  );
  app.get(registryPath, async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) return { agents: [], harnesses: [], modelConfigs: [], defaultModelConfig: null };
    const [agents, harnesses, modelConfigs] = await Promise.all([
      Promise.all([identity.kv.get(AGENT_AVAILABILITY), readNames()]).then(([saved, names]) => kagentRegistry(managed, saved, names)),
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
    const names = await readNames();
    const agent = await inspectKagentAgent(identity.config, uid, names);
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
    return inspectKagentAgent(identity.config, uid, names);
  });

  app.put(registryPath + "/:uid/hooks", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const uid = parseUuidParam(req, "uid");
    const { firstPrompt, successfulTurn } = requireJsonBody(req);
    if (typeof firstPrompt !== "boolean" || typeof successfulTurn !== "boolean") {
      throw ApiError.badRequest("Supply both memory hook settings");
    }
    const names = await readNames();
    const agent = await inspectKagentAgent(identity.config, uid, names);
    if (!agent?.guildProvisioned) throw ApiError.forbidden("Only Guild-provisioned Agents can be changed here");
    await configureAgentHooks(agent.target, uid, { firstPrompt, successfulTurn });
    return inspectKagentAgent(identity.config, uid, names);
  });

  app.get(registryPath + "/:uid", async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    const agent = await inspectKagentAgent(identity.config, parseUuidParam(req, "uid"), await readNames());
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
    const [saved, names] = await Promise.all([identity.kv.get(AGENT_AVAILABILITY), readNames()]);
    const agent = (await kagentRegistry(managed, saved, names)).find((entry) => entry.uid === uid);
    if (!agent) throw ApiError.notFound("No such kagent Agent");
    const name = displayName?.trim() ?? (agent.target === managed.target ? "Guild Assistant" : null);
    if (displayName === null) {
      await identity.kv.pool.query(
        "UPDATE server_kv SET value = (value::jsonb - $2::text)::text, updated_at = now() WHERE key = $1",
        [AGENT_DISPLAY_NAMES, uid],
      );
    } else await writeName(uid, displayName.trim());
    await notifyOrgIdentity(identity.orgKv.pool, admin.org_id);
    return { ...agent, displayName: name, available: agent.override ?? (agent.guildProvisioned || name !== null) };
  });

  let changingRegistry = false;
  app.put(registryPath, async (req) => {
    const admin = await requireAdminUser(identity, req);
    if (admin.org_id !== await identity.oidc.firstOrgId()) throw ApiError.forbidden("Installation administrator required");
    const managed = identity.config.kagent.managedAgent;
    if (!managed) throw ApiError.notFound("Managed Assistant is disabled");
    const { uid, available } = requireJsonBody(req);
    if (typeof uid !== "string" || (available !== null && typeof available !== "boolean")) {
      throw ApiError.badRequest("An Agent ID and availability decision are required");
    }
    if (changingRegistry) throw ApiError.conflict("registry_update_in_progress", "Another update is in progress");
    changingRegistry = true;
    try {
      const saved = await identity.kv.get(AGENT_AVAILABILITY);
      const agents = await kagentRegistry(managed, saved, await readNames());
      const agent = agents.find((entry) => entry.uid === uid);
      if (!agent) throw ApiError.notFound("No such kagent Agent");
      const overrides = JSON.parse(saved ?? "{}") as Record<string, boolean>;
      if (available === null) delete overrides[uid];
      else overrides[uid] = available;
      await identity.kv.put(AGENT_AVAILABILITY, JSON.stringify(overrides));
      await notifyOrgIdentity(identity.orgKv.pool, admin.org_id);
      return { ...agent, available: available ?? (agent.guildProvisioned || !!agent.displayName), override: available };
    } finally {
      changingRegistry = false;
    }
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
      const { prompt } = managedAgentSettings(managed, await identity.kv.get(MANAGED_AGENT_SETTINGS));
      if (!(await managedAgentHarnesses(managed)).includes(harness)) throw ApiError.badRequest("Select an existing Harness");
      if ((await kagentRegistry(managed, null)).some((agent) => agent.target === target)) {
        throw ApiError.conflict("agent_exists", "An Agent with this name already exists");
      }
      if (!(await managedAgentModelConfigs(managed)).includes(modelConfig)) throw ApiError.badRequest("Select an existing ModelConfig");
      const additional = { ...managed, target, harness, modelConfig };
      await reconcileGuildAgent(additional, prompt, true);
      if (typeof displayName === "string") {
        const created = (await kagentRegistry(managed, null)).find((entry) => entry.target === target);
        if (!created) throw ApiError.notFound("The provisioned Agent could not be found");
        await writeName(created.uid, displayName.trim());
      }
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
