// Workspace settings API: display name and
// logo of the caller's organization. The logo endpoint is public — <img>
// tags cannot send bearer tokens, and a logo is not sensitive.

import type { FastifyInstance } from "fastify";
import type { IdentityCtx } from "../route-contexts.js";
import type { ObjectStore } from "../s3.js";
import { ApiError } from "../errors.js";
import { MANAGED_AGENT_SETTINGS, managedAgentHarnesses, managedAgentRevision, managedAgentSettings, reconcileGuildAgent, waitForManagedAgentRevision } from "../../harness/kagent.js";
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
    const { prompt, harness } = requireJsonBody(req);
    if (typeof prompt !== "string" || !prompt.trim() || prompt.length > 32768 || typeof harness !== "string") {
      throw ApiError.badRequest("A Harness and a prompt of up to 32768 characters are required");
    }
    if (saving) throw ApiError.conflict("assistant_save_in_progress", "Another Assistant update is in progress");
    saving = true;
    try {
      const harnesses = await managedAgentHarnesses(managed);
      if (!harnesses.includes(harness)) throw ApiError.badRequest("Select an existing Harness");
      const [saved, inspect] = await Promise.all([
        identity.kv.get(MANAGED_AGENT_SETTINGS),
        managedAgentRevision(managed),
      ]);
      const previous = managedAgentSettings(managed, saved);
      const prior = await inspect();
      await reconcileGuildAgent({ ...managed, harness }, prompt);
      await identity.kv.put(MANAGED_AGENT_SETTINGS, JSON.stringify({ prompt, harness }));
      const rollout = await waitForManagedAgentRevision(
        inspect, prior, previous.harness !== harness || previous.prompt !== prompt,
      ).catch(() => ({ state: "pending" as const }));
      return { enabled: true, prompt, harness, harnesses, rollout } as const;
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
