// Connected external MCP clients arrive live over the member socket
// (`mcp_server_clients`) and update the cached Guild MCP server info.

import { SETTINGS_PATHS, type GuildMcpClient, type GuildMcpServerInfo } from "../../lib/api/settings";
import { updateCached } from "./use-cached-api";

export function applyGuildMcpServerClients(clients: GuildMcpClient[]): void {
  updateCached<GuildMcpServerInfo>(SETTINGS_PATHS.guildMcpServer, (current) => ({ ...current, clients }));
}
