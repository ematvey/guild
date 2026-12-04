import { namespacedTool } from "../platform/domain/mcp.js";
export { namespacedTool } from "../platform/domain/mcp.js";
// Turn-start integration resolution (resolve_integrations): the snapshot
// shape built-in integrations and MCP plugins resolve through — the tool
// list with manifest classes, policy-filtered by role. Secrets are checked
// (declared names must be stored) but only their presence — values are
// re-resolved at call time.

import { randomUUID } from "node:crypto";
import { builtinMcpByName, type IntegrationToolSpec, type Connector } from "./loader.js";
import { traitSpec } from "@guild/integration-sdk";
import { connectorFor, readTraitBindings, type ConnectorSource, type TraitBindings } from "./connectors.js";
import type { OrgKvStore } from "../platform/store/org-kv.js";
import { mcpRequestHeaders } from "./mcp-headers.js";
import { connectorToolClass, mcpToolClass } from "./policy.js";
import { singleLineDescription } from "../platform/registry-manifest.js";
import type { Config } from "../config.js";
import type { McpTool } from "./mcp.js";
import { connectMcp, mcpEndpoint } from "./mcp-gateway.js";
import type { JsonObject } from "./shared.js";

/** The narrow store surface the dispatcher re-resolves secrets through
 *  (structurally the GatewayCtx slice; no store values ride the snapshot). */
export interface PluginSecretSource {
  readonly config?: Pick<Config, "mcpGateway">;
  integrationSecrets: {
    names(orgId: string, integration: string): Promise<string[]>;
    resolve(orgId: string, integration: string, names: string[], masterKey: Buffer): Promise<[string, string][]>;
  };
  masterKey(): Buffer;
}

/** The gateway slice plugin resolution needs (structurally the GatewayCtx
 *  slice): the integration rows, the secret store, the registry whose
 *  approvals gate MCP manifests and code plugins, the object store the code
 *  bundles load from, and the org KV holding the trait bindings. */
export interface IntegrationGateway extends PluginSecretSource, ConnectorSource {
  integrations: {
    listEnabled(
      orgId: string,
    ): Promise<{ name: string; kind: string; label: string; config: unknown; enabled: boolean }[]>;
  };
  orgKv: Pick<OrgKvStore, "get">;
}

/** How a plugin executes: an in-process connector (a built-in or an
 *  approved registry code plugin) or a remote MCP server. */
export type IntegrationExecutor = "connector" | "mcp";

export interface IntegrationToolInfo {
  /** The declaration the model sees. */
  spec: IntegrationToolSpec;
  class: string;
  /** The provider's own tool name — what the connector receives. */
  raw: string;
  /** The trait this tool implements, when it implements one. */
  trait?: string;
}

/** The trait a connector's tool implements, when its manifest maps one to
 *  it. */
function traitOfTool(traits: unknown, raw: string): string | undefined {
  if (traits === null || typeof traits !== "object" || Array.isArray(traits)) return undefined;
  for (const [trait, tool] of Object.entries(traits)) {
    if (tool === raw && traitSpec(trait) !== undefined) return trait;
  }
  return undefined;
}

/** Resolution snapshot for one enabled plugin — everything the script API
 *  routes need: the executor kind, the tool list, and the row config. */
export interface IntegrationTurn {
  executor: IntegrationExecutor;
  /** The instance slug: the secret key, the tool prefix, the audit name. */
  slug: string;
  /** The catalog item this instance instantiates: what resolves a connector
   *  and a manifest. Equal to `slug` for a single-instance kind. */
  kind: string;
  description: string;
  instructions?: string;
  tools: IntegrationToolInfo[];
  /** The skill slug that documents this integration, from its manifest's
   *  `skills` list. `null` when it names none: the Turn then has no guide
   *  tool at all. */
  guide: string | null;
  rowConfig: JsonObject;
  secretNames: string[];
  identityKey: string;
  impersonated?: boolean;
}

/** The first skill slug a manifest names, or null. One resolver for a
 *  built-in's manifest and a registry bundle's alike. */
export function firstSkill(manifest: { skills?: unknown }): string | null {
  const list = manifest.skills;
  if (!Array.isArray(list)) return null;
  return list.find((slug): slug is string => typeof slug === "string" && slug !== "") ?? null;
}

/** The one line the prompt index shows for an integration: the manifest's
 *  summary when it has one, else its description collapsed to one line. The
 *  full prose belongs in the guide, not the prompt. */
export function indexDescription(manifest: JsonObject): string {
  const summary = manifest["summary"];
  if (typeof summary === "string" && summary.trim() !== "") return singleLineDescription(summary);
  const description = manifest["description"];
  return typeof description === "string" ? singleLineDescription(description) : "";
}

/** Strips the `<slug>_` namespace back off. Tolerates the legacy
 *  `int_<slug>_` shape so journals recorded before the prefix drop still
 *  resolve. */
export function unnamespacedTool(slug: string, tool: string): string | null {
  const prefix = `${slug}_`;
  if (tool.startsWith(prefix)) return tool.slice(prefix.length);
  const legacy = `int_${slug}_`;
  if (tool.startsWith(legacy)) return tool.slice(legacy.length);
  return null;
}

/** The manifest an integration is served under: a built-in MCP plugin's
 *  (shipping with Guild is its approval), else the registry manifest whose
 *  content an admin's approval covers — resolved only while the item is
 *  approved AND the approval's recorded version is still the latest (a
 *  republish resets the review status). */
export async function approvedManifest(
  gateway: Pick<IntegrationGateway, "registry">,
  orgId: string,
  slug: string,
): Promise<JsonObject | null> {
  const builtin = builtinMcpByName(slug);
  if (builtin !== undefined) return builtin.manifest;
  const approved = await gateway.registry.approvedBundle(orgId, "integration", slug);
  if (approved === null) return null;
  const [version, bundleSha256] = approved;
  const stored = await gateway.registry.getVersion(orgId, "integration", slug, version);
  if (stored.bundle_sha256 !== bundleSha256) {
    throw new Error(`registry item ${slug}: stored bundle no longer matches the approved hash`);
  }
  return (stored.manifest ?? {}) as JsonObject;
}

export async function requireApprovedManifest(
  gateway: Pick<IntegrationGateway, "registry">,
  orgId: string,
  slug: string,
): Promise<JsonObject> {
  const manifest = await approvedManifest(gateway, orgId, slug);
  if (manifest === null) {
    throw new Error(`registry item ${slug} has no approval covering its latest version and bundle`);
  }
  return manifest;
}

/** Secret names a v2 manifest declares: the settings schema's secret-kind
 *  fields when it yields any, else the auth block's list. */
export function manifestSecretNames(manifest: JsonObject): string[] {
  const settings = manifest["settings"];
  if (settings !== null && typeof settings === "object" && Array.isArray((settings as JsonObject)["fields"])) {
    const derived = ((settings as JsonObject)["fields"] as JsonObject[])
      .filter((f) => f["kind"] === "secret" && typeof f["name"] === "string")
      .map((f) => f["name"] as string);
    if (derived.length > 0) return derived;
  }
  const auth = manifest["auth"];
  if (auth !== null && typeof auth === "object" && Array.isArray((auth as JsonObject)["secret_names"])) {
    return (auth as JsonObject)["secret_names"] as string[];
  }
  return [];
}

/** The secrets a registry manifest needs before it enables: its required
 *  secret-kind settings fields, else every `auth.secret_names` entry. */
export function requiredSecretNames(manifest: JsonObject): string[] {
  const settings = manifest["settings"];
  if (settings !== null && typeof settings === "object" && Array.isArray((settings as JsonObject)["fields"])) {
    const fields = ((settings as JsonObject)["fields"] as JsonObject[]).filter(
      (f) => f["kind"] === "secret" && typeof f["name"] === "string",
    );
    if (fields.length > 0) return fields.filter((f) => f["required"] !== false).map((f) => f["name"] as string);
  }
  return manifestSecretNames(manifest);
}

/** The secrets an MCP plugin's calls carry: its required secret fields,
 *  plus each optional one that is stored. Resolving them fails only when a
 *  required secret is missing; an optional one left empty drops its header. */
export async function mcpSecretNames(
  source: Pick<PluginSecretSource, "integrationSecrets">,
  orgId: string,
  slug: string,
  manifest: JsonObject,
): Promise<string[]> {
  const required = new Set(requiredSecretNames(manifest));
  const stored = new Set(await source.integrationSecrets.names(orgId, slug));
  return manifestSecretNames(manifest).filter((name) => required.has(name) || stored.has(name));
}

function toMcpToolInfo(slug: string, manifest: JsonObject, rowConfig: JsonObject, tool: McpTool): IntegrationToolInfo {
  const trait = traitOfTool(manifest["traits"], tool.name);
  return {
    ...(trait === undefined ? {} : { trait }),
    spec: {
      name: namespacedTool(slug, tool.name),
      description: tool.description,
      parameters: tool.inputSchema,
    },
    class: mcpToolClass(rowConfig, manifest, tool),
    raw: tool.name,
  };
}

/** Turn-start resolution for the enabled plugins of one org: connectors
 *  (built-ins and approved code plugins) declare their tools from the
 *  manifest; MCP plugins connect
 *  live and merge the discovered tools. A broken plugin degrades: skipped
 *  with a warning, the caller continues without it. */
export async function resolveIntegrations(
  gateway: IntegrationGateway,
  orgId: string,
  warn: (message: string) => void = () => {},
  onlyMcpSlug?: string,
): Promise<IntegrationTurn[]> {
  const rows = await gateway.integrations.listEnabled(orgId);
  const masterKey = gateway.masterKey();
  const out: IntegrationTurn[] = [];
  for (const row of rows) {
    if (onlyMcpSlug !== undefined && row.name !== onlyMcpSlug) continue;
    const config = (row.config ?? {}) as JsonObject;
    // An installed v2 bundle is the admin's explicit choice — a row
    // carrying an mcp.url resolves as MCP even when a compiled-in connector
    // of the same kind exists.
    const mcpUrl = mcpEndpoint(config);
    if (mcpUrl === undefined) {
      if (onlyMcpSlug !== undefined) continue;
      let connector: Connector | undefined;
      try {
        connector = await connectorFor(gateway, orgId, row.kind);
      } catch (error) {
        warn(`${(error as Error).message}, skipping`);
        continue;
      }
      if (connector === undefined) continue; // unknown kind with no mcp.url — nothing to resolve
      const secretNames = connector.secret_names;
      // Presence check only — values never ride the snapshot.
      try {
        await gateway.integrationSecrets.resolve(orgId, row.name, secretNames, masterKey);
      } catch {
        warn(`integration ${row.name}: secrets unresolved, skipping`);
        continue;
      }
      let specs: IntegrationToolSpec[];
      try {
        specs = await connector.toolSpecs(config);
      } catch {
        warn(`integration ${row.name}: broken config, skipping`);
        continue;
      }
      const resolved = connector;
      out.push({
        executor: "connector",
        slug: row.name,
        kind: row.kind,
        description: resolved.summary,
        guide: firstSkill(resolved),
        tools: specs.map((spec) => {
          const trait = traitOfTool(resolved.traits, spec.name);
          return {
            spec: { ...spec, name: namespacedTool(row.name, spec.name) },
            class: connectorToolClass(config, resolved, spec.name),
            raw: spec.name,
            ...(trait !== undefined ? { trait } : {}),
          };
        }),
        rowConfig: config,
        secretNames,
        identityKey: resolved.identity_key,
        impersonated: resolved.auth_kind === "org_secret_impersonated",
      });
      continue;
    }
    // MCP plugin: tools come from the plugin server's list_tools, classes
    // from the registry manifest. The connect happens before curation
    // filtering deliberately: drift detection (new remote tools landing
    // disabled) requires the live list.
    let manifest: JsonObject;
    try {
      manifest = await requireApprovedManifest(gateway, orgId, row.kind);
    } catch {
      warn(`integration ${row.name}: no registry manifest, skipping`);
      continue;
    }
    let secretNames: string[];
    let secrets: [string, string][];
    try {
      secretNames = await mcpSecretNames(gateway, orgId, row.name, manifest);
      secrets = await gateway.integrationSecrets.resolve(orgId, row.name, secretNames, masterKey);
    } catch {
      warn(`integration ${row.name}: secrets unresolved, skipping`);
      continue;
    }
    let peer;
    try {
      peer = await connectMcp(
        gateway.config?.mcpGateway, mcpUrl,
        mcpRequestHeaders(config, { callId: randomUUID(), orgId, caller: null, actingAs: null }, secrets),
      );
    } catch {
      warn(`integration ${row.name} unreachable, skipping`);
      continue;
    }
    let listed: McpTool[];
    try {
      listed = await peer.listTools();
    } catch {
      warn(`integration ${row.name}: list_tools failed, skipping`);
      continue;
    }
    const auth = manifest["auth"];
    out.push({
      executor: "mcp",
      impersonated:
        auth !== null &&
        typeof auth === "object" &&
        ["org_secret_impersonated", "impersonated"].includes(String((auth as JsonObject)["kind"])),
      slug: row.name,
      kind: row.kind,
      description: indexDescription(manifest),
      ...(peer.instructions === undefined ? {} : { instructions: peer.instructions }),
      guide: firstSkill(manifest as { skills?: unknown }),
      tools: listed.map((t) => toMcpToolInfo(row.name, manifest, config, t)),
      rowConfig: config,
      secretNames,
      identityKey:
        auth !== null && typeof auth === "object" && typeof (auth as JsonObject)["identity_key"] === "string"
          ? ((auth as JsonObject)["identity_key"] as string)
          : "email",
    });
  }
  assignTraits(out, await readTraitBindings(gateway.orgKv, orgId));
  return out;
}

/** One integration answers each trait: the org's bound provider when it is
 *  among the resolved integrations, else the first one declaring it. Its
 *  namespaced tool uses the MCP server's schema or the Guild connector
 *  schema. Other providers keep their non-trait tools. */
export function assignTraits(turns: IntegrationTurn[], bindings: TraitBindings = {}): void {
  const winner = new Map<string, string>();
  for (const turn of turns) {
    for (const info of turn.tools) {
      if (info.trait === undefined) continue;
      const bound = bindings[info.trait];
      const boundPresent =
        bound !== undefined && turns.some((t) => t.slug === bound && t.tools.some((i) => i.trait === info.trait));
      if (boundPresent) winner.set(info.trait, bound);
      else if (!winner.has(info.trait)) winner.set(info.trait, turn.slug);
    }
  }
  for (const turn of turns) {
    const kept: IntegrationToolInfo[] = [];
    for (const info of turn.tools) {
      if (info.trait === undefined) {
        kept.push(info);
        continue;
      }
      const spec = traitSpec(info.trait);
      if (spec === undefined || winner.get(info.trait) !== turn.slug) continue;
      kept.push(turn.executor === "mcp" ? info : {
        ...info,
        spec: { name: info.spec.name, description: spec.description, parameters: spec.parameters },
      });
    }
    turn.tools = kept;
  }
}
