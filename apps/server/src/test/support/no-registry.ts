// A connector source with an empty registry: only the built-ins resolve.

import type { IntegrationGateway } from "../../integrations/plugins.js";

export const NO_REGISTRY: Pick<IntegrationGateway, "registry"> = {
  registry: {
    approvedBundle: async () => null,
    getVersion: async () => {
      throw new Error("no registry in this test");
    },
  },
};
