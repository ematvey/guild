// Member's personal OAuth and org-managed integration connections, driven live
// by the `member_connections` WebSocket frame (and seeded via GET /api/v1/connections).

import type { MemberConnection } from "@guild/wire/rest";
import { createStore } from "../../lib/store";
import { registerSessionReset } from "../../lib/session-reset";

export interface MemberConnectionsState {
  requiredMissingCount: number;
  connections: MemberConnection[];
  loaded: boolean;
  revision: number;
}

const INITIAL: MemberConnectionsState = {
  requiredMissingCount: 0,
  connections: [],
  loaded: false,
  revision: 0,
};

const store = createStore<MemberConnectionsState>(INITIAL);

export const applyMemberConnections = (requiredMissingCount: number, connections: MemberConnection[]): void => {
  store.set({ requiredMissingCount, connections, loaded: true, revision: store.get().revision + 1 });
};

export const resetMemberConnections = (): void => {
  store.set(INITIAL);
};

registerSessionReset(resetMemberConnections);

export const useMemberConnections = () => store.use();
