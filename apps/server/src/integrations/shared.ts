// Guild integration call shapes and authenticated repository URL settings.

export type JsonObject = Record<string, unknown>;

export interface ToolOutcome {
  content: string;
  meta?: unknown;
  /** A file the hosted call stages as a Thread attachment. */
  file?: { path: string; bytes: Buffer; contentType?: string };
}

const GITHUB_DEFAULT_API = "https://api.github.com";
const GITLAB_DEFAULT_API = "https://gitlab.com/api/v4";

export function githubApiUrl(config: JsonObject): string {
  const value = config["api_url"];
  return typeof value === "string" ? value.replace(/\/+$/, "") : GITHUB_DEFAULT_API;
}

export function gitlabBaseUrl(config: JsonObject): string {
  const raw = config["base_url"];
  const trimmed = typeof raw === "string" ? raw.trim().replace(/\/+$/, "") : null;
  if (trimmed === null || trimmed === "") return GITLAB_DEFAULT_API;
  // has_url_path: a string without `://` always counts as carrying a path;
  // a URL whose authority is followed by `/…` keeps its path as-is, a bare
  // host gains the /api/v4 prefix.
  const schemeSplit = trimmed.split("://");
  const hasUrlPath = schemeSplit.length === 1 ? true : schemeSplit[1]!.includes("/");
  return hasUrlPath ? trimmed : `${trimmed}/api/v4`;
}
