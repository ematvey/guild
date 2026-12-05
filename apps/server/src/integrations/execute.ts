// Dispatches Guild integration tools through MCP using the current caller and credentials.

import type { McpPeer } from "./mcp.js";
import { connectMcp, mcpEndpoint } from "./mcp-gateway.js";
import type { PluginSecretSource, IntegrationTurn } from "./plugins.js";
import { mcpRequestHeaders } from "./mcp-headers.js";
import { assertPublicFetchTarget } from "@guild/integration-sdk";
import type { JsonObject, ToolOutcome } from "./shared.js";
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
 *  the secrets and connects to the MCP server with the caller identity envelope. */
export async function callPlugin(
  source: PluginSecretSource,
  turn: IntegrationTurn,
  rawTool: string,
  args: JsonObject,
  identity: IntegrationCallIdentity,
  signal?: AbortSignal,
  stageFile?: (file: NonNullable<ToolOutcome["file"]>) => Promise<string>,
): Promise<ToolOutcome> {
  signal?.throwIfAborted();
  if (turn.kind === "firecrawl" && (rawTool === "firecrawl_scrape" || rawTool === "firecrawl_map")) {
    await assertPublicFetchTarget(typeof args["url"] === "string" ? args["url"] : "");
  }
  const masterKey = source.masterKey();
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
    if (turn.kind === "gitlab" && rawTool === "api"
        && "card" in meta && meta.card === "api" && "kind" in meta && meta.kind === "api"
        && "status" in meta && typeof meta.status === "number" && Number.isInteger(meta.status)
        && "truncated" in meta && typeof meta.truncated === "boolean") {
      return { content, meta: { card: "api", kind: "api", status: meta.status, truncated: meta.truncated } };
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
