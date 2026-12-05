// Built-in MCP integration manifests, in catalog and trait priority order.

import grafana from "./grafana/integration.js";
import searxng from "./searxng/integration.js";
import firecrawl from "./firecrawl/integration.js";
import hubspot from "./hubspot/integration.js";
import langfuse from "./langfuse/integration.js";
import posthog from "./posthog/integration.js";
import atlassian from "./atlassian/integration.js";
import slack from "./slack/integration.js";
import github from "./github/integration.js";
import stripe from "./stripe/integration.js";
import clickhouse from "./guild_clickhouse_mcp/integration.js";
import postgres from "./guild_postgres_dbhub/integration.js";
import type { McpIntegrationPlugin } from "@guild/integration-sdk";

export const PLUGINS: McpIntegrationPlugin[] = [
  grafana,
  searxng,
  firecrawl,
  hubspot,
  langfuse,
  posthog,
  atlassian,
  slack,
  github,
  stripe,
  clickhouse,
  postgres,
];
