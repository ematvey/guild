#!/usr/bin/env python3
"""Import MCP integration catalog definitions from obot-platform/mcp-catalog.

Imports vendor remote servers (`remotes/*.yaml`) and safe self-hosted container
definitions (`obot-images/*.yaml`) into `server/assets/integrations-catalog.json`,
explicitly excluding third-party vendor-hosted cloud proxies (`obot-remotes/*`
and any URL hosted on `*.obot.ai`). Also appends first-party self-hosted entries
for internal databases and workspace connectors.
"""

from __future__ import annotations

import argparse
import concurrent.futures
import json
import sys
import urllib.parse
import urllib.request
from pathlib import Path

import yaml

REPO = "obot-platform/mcp-catalog"
API_BASE = f"https://api.github.com/repos/{REPO}/contents"
RAW_BASE = f"https://raw.githubusercontent.com/{REPO}/main"
BLOCKED_HOSTS = ("obot.ai",)

BUILTIN_SELF_HOSTED = [
    {
        "key": "google-workspace",
        "name": "Google Workspace",
        "short_description": "Search Gmail, Drive, Calendar, and Directory via self-hosted Google OAuth or internal workspace MCP",
        "category": "Productivity",
        "runtime": "remote",
        "default_mode": "per_user_oauth",
        "fixed_url": "",
        "static_oauth_required": True,
        "source": "builtin",
        "icon_url": "",
    },
    {
        "key": "clickhouse",
        "name": "ClickHouse",
        "short_description": "Query analytical ClickHouse clusters via self-hosted read-only MCP",
        "category": "Databases",
        "runtime": "containerized",
        "default_mode": "shared",
        "fixed_url": "",
        "static_oauth_required": False,
        "source": "builtin",
        "icon_url": "",
    },
    {
        "key": "postgres-analytics",
        "name": "PostgreSQL Analytics",
        "short_description": "Query read-only PostgreSQL databases via self-hosted DBHub MCP",
        "category": "Databases",
        "runtime": "containerized",
        "default_mode": "shared",
        "fixed_url": "",
        "static_oauth_required": False,
        "source": "builtin",
        "icon_url": "",
    },
    {
        "key": "posthog-self-hosted",
        "name": "PostHog (Self-Hosted)",
        "short_description": "Query product analytics, insights, and feature flags on a self-hosted PostHog instance",
        "category": "Analytics",
        "runtime": "remote",
        "default_mode": "shared",
        "fixed_url": "",
        "static_oauth_required": False,
        "source": "builtin",
        "icon_url": "",
    },
    {
        "key": "custom-mcp",
        "name": "Custom MCP Server",
        "short_description": "Connect any internal or external Streamable HTTP MCP server with shared credentials or OAuth 2.1",
        "category": "Custom",
        "runtime": "remote",
        "default_mode": "shared",
        "fixed_url": "",
        "static_oauth_required": False,
        "source": "builtin",
        "icon_url": "",
    },
]


def is_blocked_url(raw_url: str) -> bool:
    if not raw_url:
        return False
    host = (urllib.parse.urlparse(raw_url).hostname or "").lower()
    return any(host == b or host.endswith("." + b) for b in BLOCKED_HOSTS)


def fetch_json(url: str) -> object:
    req = urllib.request.Request(url, headers={"User-Agent": "guild-catalog-importer/1.0"})
    with urllib.request.urlopen(req, timeout=20) as resp:
        return json.loads(resp.read().decode("utf-8"))


def fetch_yaml(folder: str, filename: str) -> dict | None:
    url = f"{RAW_BASE}/{folder}/{filename}"
    req = urllib.request.Request(url, headers={"User-Agent": "guild-catalog-importer/1.0"})
    try:
        with urllib.request.urlopen(req, timeout=20) as resp:
            doc = yaml.safe_load(resp.read().decode("utf-8"))
    except Exception:
        return None
    if not isinstance(doc, dict):
        return None

    rc = doc.get("remoteConfig") or {}
    fixed_url = str(rc.get("fixedURL") or "").strip()
    if is_blocked_url(fixed_url):
        return None

    desc = str(doc.get("description") or "")
    if "**DEPRECATED**" in desc:
        return None

    key = str(doc.get("entryKey") or filename.removesuffix(".yaml")).strip().lower()
    key = key.removeprefix("obot-")
    name = str(doc.get("name") or key).strip()
    short_desc = str(doc.get("shortDescription") or "").strip()[:280]
    meta = doc.get("metadata") or {}
    cats = str(meta.get("categories") or "General").split(",")[0].strip() or "General"
    runtime = str(doc.get("runtime") or ("remote" if folder == "remotes" else "containerized")).strip()
    static_oauth = bool(rc.get("staticOAuthRequired", False))
    headers = [str(h.get("key") or "").strip() for h in (rc.get("headers") or []) if isinstance(h, dict) and h.get("key")]
    # Remote endpoints without static API headers default to per-user OAuth 2.1.
    default_mode = "per_user_oauth" if (runtime == "remote" and (static_oauth or (fixed_url and not headers))) else "shared"
    icon = str(doc.get("icon") or "").strip()
    if is_blocked_url(icon):
        icon = ""

    tools_preview = []
    for t in (doc.get("toolPreview") or [])[:12]:
        if isinstance(t, dict) and t.get("name"):
            tools_preview.append(
                {
                    "name": str(t["name"]),
                    "description": str(t.get("description") or "").strip()[:200],
                }
            )

    return {
        "key": key,
        "name": name,
        "short_description": short_desc,
        "category": cats,
        "runtime": runtime,
        "default_mode": default_mode,
        "fixed_url": fixed_url,
        "static_oauth_required": static_oauth,
        "headers": headers,
        "tool_preview": tools_preview,
        "source": f"obot-catalog/{folder}",
        "icon_url": icon,
    }


ORG_ONLY_KEYS = {
    "firecrawl", "grafana", "grafana-cloud", "postgres", "postgresql", "postgres-analytics",
    "clickhouse", "mysql", "mariadb", "mongodb", "mongodb-database", "redis", "snowflake",
    "bigquery", "bigquery-toolbox", "databricks", "duckdb", "sqlite", "elasticsearch",
    "opensearch", "prometheus", "datadog", "new-relic", "dynatrace", "splunk", "sumo-logic",
    "aws", "gcp", "azure", "kubernetes", "terraform", "cloudflare", "fastly",
    "tavily", "tavily-search", "exa", "exa-search", "perplexity", "brave-search",
    "duckduckgo-search", "serpapi", "browserbase", "browserless", "playwright",
    "apify", "brightdata", "scrapingbee", "zyte", "google-maps-grounding-lite",
}

USER_IDENTITY_KEYS = {
    "github", "github-enterprise", "gitlab", "bitbucket", "jira", "confluence", "atlassian",
    "linear", "notion", "slack", "hubspot", "salesforce", "zendesk", "intercom", "stripe",
    "posthog", "google", "google-workspace", "figma", "asana", "trello", "airtable",
    "dropbox", "box", "microsoft-365", "outlook", "teams", "gmail", "calendar", "drive",
}


def classify_capabilities(entry: dict) -> dict:
    key = str(entry.get("key") or "").lower()
    if key == "custom-mcp":
        entry["allow_member_auth"] = True
        entry["supported_member_auth_modes"] = ["oauth_dcr", "oauth_static", "personal_token"]
        entry["auth_summary"] = "Custom"
        return entry
    is_org_only = (
        key in ORG_ONLY_KEYS
        or key.startswith(("aws-", "databricks-", "clickhouse-", "postgres"))
        or (entry.get("default_mode") == "shared" and entry.get("runtime") == "containerized" and key not in USER_IDENTITY_KEYS)
    )
    if is_org_only:
        entry["allow_member_auth"] = False
        entry["supported_member_auth_modes"] = []
        entry["auth_summary"] = "Shared only"
    elif entry.get("default_mode") == "per_user_oauth":
        entry["allow_member_auth"] = True
        if entry.get("static_oauth_required"):
            entry["supported_member_auth_modes"] = ["oauth_static"]
            entry["auth_summary"] = "OAuth App required"
        else:
            modes = ["oauth_dcr"]
            if entry.get("headers"):
                modes.append("personal_token")
            entry["supported_member_auth_modes"] = modes
            entry["auth_summary"] = "App-less OAuth"
    else:
        entry["allow_member_auth"] = True
        if key in ("github", "github-enterprise", "gitlab"):
            entry["supported_member_auth_modes"] = ["personal_token", "oauth_static"]
        else:
            entry["supported_member_auth_modes"] = ["personal_token"]
        entry["auth_summary"] = "Personal token"
    return entry


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument(
        "--out",
        type=Path,
        default=Path(__file__).resolve().parent.parent / "server/assets/integrations-catalog.json",
    )
    args = ap.parse_args()

    jobs: list[tuple[str, str]] = []
    for folder in ("remotes", "obot-images"):
        items = fetch_json(f"{API_BASE}/{folder}")
        for it in items:
            if isinstance(it, dict) and str(it.get("name", "")).endswith(".yaml"):
                jobs.append((folder, it["name"]))

    entries_by_key: dict[str, dict] = {}
    with concurrent.futures.ThreadPoolExecutor(max_workers=12) as pool:
        futs = [pool.submit(fetch_yaml, folder, fn) for folder, fn in jobs]
        for fut in concurrent.futures.as_completed(futs):
            entry = fut.result()
            if entry is None:
                continue
            key = entry["key"]
            # Prefer remote OAuth entry if a duplicate key exists in obot-images.
            if key not in entries_by_key or entry["source"] == "obot-catalog/remotes":
                entries_by_key[key] = entry

    for b in BUILTIN_SELF_HOSTED:
        entries_by_key.setdefault(b["key"], b)

    catalog = sorted((classify_capabilities(e) for e in entries_by_key.values()), key=lambda e: (e["name"].lower(), e["key"]))
    args.out.parent.mkdir(parents=True, exist_ok=True)
    args.out.write_text(json.dumps({"version": 1, "entries": catalog}, indent=2) + "\n", encoding="utf-8")
    print(f"Wrote {len(catalog)} catalog entries to {args.out}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
