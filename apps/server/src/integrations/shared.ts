// The built-in integrations' shared surface: the SDK every plugin builds on
// (re-exported, so a built-in imports one module) plus the vendor base-URL
// resolvers and constants only the built-ins use.

import { configString, trimTrailingSlash, type JsonObject } from "@guild/integration-sdk";

export * from "@guild/integration-sdk";

// ---------- vendor base-URL resolvers (the runtime path) ----------

const GITHUB_DEFAULT_API = "https://api.github.com";
const GITLAB_DEFAULT_API = "https://gitlab.com/api/v4";

export function githubApiUrl(config: JsonObject): string {
  const v = configString(config, "api_url");
  return v !== undefined ? trimTrailingSlash(v) : GITHUB_DEFAULT_API;
}

export function gitlabBaseUrl(config: JsonObject): string {
  const raw = configString(config, "base_url");
  const trimmed = raw !== undefined ? raw.trim().replace(/\/+$/, "") : null;
  if (trimmed === null || trimmed === "") return GITLAB_DEFAULT_API;
  // has_url_path: a string without `://` always counts as carrying a path;
  // a URL whose authority is followed by `/…` keeps its path as-is, a bare
  // host gains the /api/v4 prefix.
  const schemeSplit = trimmed.split("://");
  const hasUrlPath = schemeSplit.length === 1 ? true : schemeSplit[1]!.includes("/");
  return hasUrlPath ? trimmed : `${trimmed}/api/v4`;
}
