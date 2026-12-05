// The integration dispatcher (call_plugin): resolves an integration slug to
// its execute function, re-resolves the secrets (snapshots never carry
// values), and runs the built-in integration directly or the MCP peer. The
// built-in connectors live under src/integrations/ (one directory per
// vendor; shared request helpers in integrations/shared.ts, the generic
// `api` tool in integrations/api-tool.ts).

import type { McpPeer } from "./mcp.js";
import { connectMcp, mcpEndpoint } from "./mcp-gateway.js";
import type { PluginSecretSource, IntegrationTurn } from "./plugins.js";
import { mcpRequestHeaders } from "./mcp-headers.js";
import { assertPublicFetchTarget, callSignals, type JsonObject, type ToolOutcome } from "./shared.js";
import { connectorFor, type ConnectorSource } from "./connectors.js";

// ---------- the plugin dispatcher (call_plugin) ----------

/** Runs one tool on an org's connector directly (the script API and tests
 *  dispatch through callPlugin; this is the raw connector surface). */
export async function executeConnectorTool(
  source: ConnectorSource,
  orgId: string,
  kind: string,
  config: JsonObject,
  tool: string,
  args: JsonObject,
  secrets: [string, string][],
  actingAs: string | null,
  signal?: AbortSignal,
): Promise<ToolOutcome> {
  signal?.throwIfAborted();
  const integration = await connectorFor(source, orgId, kind);
  if (integration === undefined) throw new Error(`unknown integration ${kind}`);
  return callSignals.run(signal, () => integration.execute(config, tool, args, secrets, actingAs));
}

/** Secrets the connector needs — the resolved store values ride only to
 *  execute(); the names come from the turn snapshot's declared list. */
export interface IntegrationCallIdentity {
  orgId: string;
  callerId: string;
  callId: string;
  actingAs: string | null;
  traceparent?: string;
}

/** Executes one call against a resolved plugin (call_plugin): re-resolves
 *  the secrets (snapshots never
 *  carry values), then runs the built-in connector directly or connects to
 *  the MCP server with the identity envelope and calls the raw tool name. */
export async function callPlugin(
  source: PluginSecretSource & ConnectorSource,
  turn: IntegrationTurn,
  rawTool: string,
  args: JsonObject,
  identity: IntegrationCallIdentity,
  signal?: AbortSignal,
  stageFile?: (file: NonNullable<ToolOutcome["file"]>) => Promise<string>,
): Promise<ToolOutcome> {
  signal?.throwIfAborted();
  if (turn.executor === "mcp" && turn.kind === "firecrawl" && (rawTool === "firecrawl_scrape" || rawTool === "firecrawl_map")) {
    await assertPublicFetchTarget(typeof args["url"] === "string" ? args["url"] : "");
  }
  const masterKey = source.masterKey();
  if (turn.executor === "connector") {
    // Every stored secret of the slug rides to execute — the connector
    // picks what it needs (an optional credential included);
    // values never reach logs or events.
    const names = await source.integrationSecrets.names(identity.orgId, turn.slug);
    const secrets = await source.integrationSecrets.resolve(identity.orgId, turn.slug, names, masterKey);
    signal?.throwIfAborted();
    return executeConnectorTool(
      source,
      identity.orgId,
      turn.kind,
      turn.rowConfig,
      rawTool,
      args,
      secrets,
      identity.actingAs,
      signal,
    );
  }
  // MCP plugin: a short-lived call connection keeps caller and call ID
  // exact.
  const secrets = await source.integrationSecrets.resolve(identity.orgId, turn.slug, turn.secretNames, masterKey);
  const mcpUrl = mcpEndpoint(turn.rowConfig);
  if (!mcpUrl) throw new Error("mcp url missing");
  const headers = mcpRequestHeaders(
    turn.rowConfig,
    { callId: identity.callId, orgId: identity.orgId, caller: identity.callerId, actingAs: identity.actingAs },
    secrets,
  );
  if (source.config?.mcpGateway && identity.traceparent) headers.traceparent = identity.traceparent;
  let peer: McpPeer;
  try {
    peer = await connectMcp(source.config?.mcpGateway, mcpUrl, headers, signal);
  } catch (error) {
    throw new Error(`integration ${turn.slug} unreachable: ${(error as Error).message}`);
  }
  let result;
  try {
    result = await peer.callTool(rawTool, args, Boolean(stageFile));
  } catch (error) {
    throw new Error((error as Error).message);
  }
  if (result.isError) {
    throw new Error(`mcp tool error: ${result.content}`);
  }
  const structured = result.structuredContent;
  const content = structured?.["content"];
  const meta = structured?.["meta"];
  if (typeof content === "string" && meta && typeof meta === "object") {
    if (turn.kind === "searxng" && rawTool === "web_search"
        && "card" in meta && meta.card === "web" && "kind" in meta && meta.kind === "search") {
      return { content, meta };
    }
    if (turn.kind === "gitlab" && rawTool === "create_issue"
        && "iid" in meta && typeof meta.iid === "number" && Number.isSafeInteger(meta.iid)
        && "url" in meta && typeof meta.url === "string") {
      return { content, meta: { iid: meta.iid, url: meta.url } };
    }
  }
  if (!stageFile || !result.files) return { content: result.content };
  const attachments: string[] = [];
  for (const file of result.files) attachments.push(await stageFile(file));
  return { content: [...attachments, result.content].filter(Boolean).join("\n") };
}

/** A failed call's error message as the audit event keeps it: capped, so
 *  a vendor's error page does not land in the event log whole. */
export function auditError(error: unknown): string {
  const message = error instanceof Error ? error.message : String(error);
  return message.length > 500 ? `${message.slice(0, 500)}…` : message;
}
