// Connected external MCP clients arrive live over the member socket
// (`mcp_server_clients`). The store keeps the latest pushed list so a pushed
// frame is never lost when an HTTP seed arrives later.

import { createStore } from "../../lib/store";
import { registerSessionReset } from "../../lib/session-reset";
import type { GuildMcpClient } from "../../lib/api/settings";

interface GuildMcpServerClientsState {
  clients: GuildMcpClient[] | null;
}

const INITIAL: GuildMcpServerClientsState = { clients: null };
const store = createStore<GuildMcpServerClientsState>(INITIAL);

export function applyGuildMcpServerClients(clients: GuildMcpClient[]): void {
  store.set({ clients });
}

export function resetGuildMcpServerClients(): void {
  store.set(INITIAL);
}

registerSessionReset(resetGuildMcpServerClients);

export const useGuildMcpServerClients = () => store.use();
