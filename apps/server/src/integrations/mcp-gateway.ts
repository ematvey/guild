import { createHash } from "node:crypto";
import { mcpConnect } from "./mcp.js";

export function mcpEndpoint(config: unknown): string | undefined {
  if (!config || typeof config !== "object" || !("mcp" in config)) return undefined;
  const mcp = config.mcp;
  if (!mcp || typeof mcp !== "object" || !("url" in mcp)) return undefined;
  return typeof mcp.url === "string" && mcp.url !== "" ? mcp.url : undefined;
}

export function mcpGatewayRoute(gateway: string, endpoint: string): string {
  const url = new URL(endpoint);
  if (!["http:", "https:"].includes(url.protocol) || url.username || url.password || url.hash || url.search) {
    throw new Error("Invalid MCP gateway endpoint");
  }
  const id = createHash("sha256").update(url.href).digest("hex");
  return `${gateway}/connectors/${id}`;
}

const reservedHeaders = new Set([
  "host", "connection", "content-length", "transfer-encoding", "proxy-authorization", "forwarded", "upgrade",
  "te", "trailer", "keep-alive", "accept", "content-type", "mcp-session-id", "mcp-protocol-version",
]);

function connectorHeaders(headers: Record<string, string>): Record<string, string> {
  return Object.fromEntries(Object.entries(headers).filter(([name]) => {
    const lower = name.trim().toLowerCase();
    return !reservedHeaders.has(lower) && !lower.startsWith("x-forwarded-") && !lower.startsWith("x-envoy-");
  }));
}

/** The configured gateway owns destination routing. A failed gateway
 * route must never fall through to a direct connector request. */
export function connectMcp(
  gateway: string | undefined, endpoint: string, headers: Record<string, string>, signal?: AbortSignal,
) {
  return gateway
    ? mcpConnect(mcpGatewayRoute(gateway, endpoint), connectorHeaders(headers), signal, "error")
    : mcpConnect(endpoint, headers, signal);
}
