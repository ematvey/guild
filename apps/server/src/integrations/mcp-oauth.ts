import { initializeMcp } from "./mcp.js";
import { validateUrl } from "./mcp-url.js";
import type { JsonObject } from "./shared.js";

async function oauthUrl(raw: string): Promise<URL> {
  await validateUrl(raw);
  const url = new URL(raw);
  if (url.protocol !== "https:" || url.username || url.password || url.hash) {
    throw new Error("MCP OAuth requires HTTPS URLs without credentials or fragments");
  }
  return url;
}

async function metadata(raw: string, signal: AbortSignal): Promise<JsonObject | null> {
  const url = await oauthUrl(raw);
  const response = await fetch(url, {
    headers: { accept: "application/json" },
    redirect: "error",
    signal,
  });
  if (!response.ok) {
    await response.body?.cancel();
    return null;
  }
  const value: unknown = await response.json();
  return value !== null && typeof value === "object" && !Array.isArray(value) ? (value as JsonObject) : null;
}

export async function discoverMcpOAuth(raw: string, signal: AbortSignal) {
  const resource = await oauthUrl(raw);
  const response = await initializeMcp(resource.href, {}, signal, "error");
  const challenge = response.headers.get("www-authenticate") ?? "";
  await response.body?.cancel();
  if (response.ok) return null;
  if (response.status !== 401) throw new Error(`MCP initialization returned HTTP ${response.status}`);

  const advertised = /\bresource_metadata="([^"]+)"/i.exec(challenge)?.[1];
  const resourcePath = resource.pathname === "/" ? "" : resource.pathname;
  const resourceCandidates = [
    advertised,
    `${resource.origin}/.well-known/oauth-protected-resource${resourcePath}`,
    `${resource.origin}/.well-known/oauth-protected-resource`,
  ];
  let resourceMetadata: JsonObject | null = null;
  for (const candidate of new Set(resourceCandidates)) {
    if (candidate === undefined) continue;
    resourceMetadata = await metadata(candidate, signal);
    if (resourceMetadata !== null) break;
  }
  const servers = resourceMetadata?.["authorization_servers"];
  if (
    typeof resourceMetadata?.["resource"] !== "string" ||
    new URL(resourceMetadata["resource"]).href !== resource.href ||
    !Array.isArray(servers) ||
    typeof servers[0] !== "string"
  ) {
    throw new Error("MCP server did not publish matching protected resource metadata");
  }

  const issuer = await oauthUrl(servers[0]);
  if (issuer.search) throw new Error("Invalid OAuth issuer");
  const issuerPath = issuer.pathname === "/" ? "" : issuer.pathname.replace(/\/$/, "");
  const issuerCandidates = [
    `${issuer.origin}/.well-known/oauth-authorization-server${issuerPath}`,
    `${issuer.origin}/.well-known/openid-configuration${issuerPath}`,
    `${issuer.origin}${issuerPath}/.well-known/openid-configuration`,
  ];
  for (const candidate of new Set(issuerCandidates)) {
    const document = await metadata(candidate, signal);
    if (document === null) continue;
    if (document["issuer"] !== servers[0]) throw new Error("OAuth metadata issuer does not match");
    const authorizationEndpoint = document["authorization_endpoint"];
    const tokenEndpoint = document["token_endpoint"];
    const registrationEndpoint = document["registration_endpoint"];
    if (typeof authorizationEndpoint !== "string" || typeof tokenEndpoint !== "string") {
      throw new Error("OAuth metadata is missing authorization or token endpoint");
    }
    const methods = document["code_challenge_methods_supported"];
    if (!Array.isArray(methods) || !methods.includes("S256")) {
      throw new Error("OAuth server does not advertise S256 PKCE");
    }
    return {
      issuer: servers[0],
      resource: resourceMetadata["resource"],
      authorizationEndpoint: (await oauthUrl(authorizationEndpoint)).href,
      tokenEndpoint: (await oauthUrl(tokenEndpoint)).href,
      registrationEndpoint:
        typeof registrationEndpoint === "string" ? (await oauthUrl(registrationEndpoint)).href : null,
      scope:
        /\bscope="([^"]+)"/i.exec(challenge)?.[1] ??
        (Array.isArray(resourceMetadata["scopes_supported"])
          ? resourceMetadata["scopes_supported"].filter((value) => typeof value === "string").join(" ")
          : undefined),
    };
  }
  throw new Error("MCP authorization server did not publish OAuth metadata");
}

export async function oauthPost(
  url: string,
  body: URLSearchParams | JsonObject,
  signal: AbortSignal,
  route?: (endpoint: string) => string,
) {
  const endpoint = await oauthUrl(url);
  const form = body instanceof URLSearchParams;
  const response = await fetch(route?.(endpoint.href) ?? endpoint, {
    method: "POST",
    headers: {
      accept: "application/json",
      "content-type": form ? "application/x-www-form-urlencoded" : "application/json",
    },
    body: form ? body : JSON.stringify(body),
    redirect: "error",
    signal,
  });
  if (!response.ok) {
    await response.body?.cancel();
    throw new Error(`MCP OAuth endpoint returned HTTP ${response.status}`);
  }
  return (await response.json()) as JsonObject;
}
