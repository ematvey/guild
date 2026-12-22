import { describe, expect, it } from "vitest";
import type { LLMModelRouteRow } from "../org/integrations/gateway-api";
import { filterEmbeddingRoutes, isEmbeddingRoute, routeLabel } from "./OrgSpacesSection";

function makeRoute(overrides: Partial<LLMModelRouteRow>): LLMModelRouteRow {
  return {
    model: "test-model",
    alias: "",
    upstream_model: "",
    provider: "openai",
    enabled: true,
    context_window: 0,
    price_per_mtok_in_usd: 0,
    price_per_mtok_out_usd: 0,
    reasoning: false,
    modalities: [],
    ...overrides,
  };
}

describe("OrgSpacesSection model route helpers", () => {
  it("excludes chat and vision routes (including an alias named Auto) from embedding routes", () => {
    const protocols = new Map([
      ["openai", "openai"],
      ["anthropic", "anthropic"],
    ]);
    const routes = [
      makeRoute({ model: "deepseek-v4.1-flash", alias: "Auto", modalities: ["image", "video"] }),
      makeRoute({ model: "bge-m3", alias: "bge-m3", upstream_model: "bge-m3", modalities: ["embedding"] }),
      makeRoute({ model: "text-embedding-3-small", modalities: [] }),
      makeRoute({ model: "bge-reranker-v2-m3", modalities: ["rerank"] }),
      makeRoute({ model: "claude-sonnet", provider: "anthropic", modalities: ["embedding"] }),
      makeRoute({ model: "disabled-embed", enabled: false, modalities: ["embedding"] }),
    ];

    const filtered = filterEmbeddingRoutes(routes, protocols);
    expect(filtered.map((r) => r.model)).toEqual(["bge-m3", "text-embedding-3-small"]);
  });

  it("recognizes bge-m3 by name even without an explicit embedding modality", () => {
    expect(isEmbeddingRoute(makeRoute({ model: "bge-m3" }))).toBe(true);
    expect(isEmbeddingRoute(makeRoute({ model: "bge-reranker-v2" }))).toBe(false);
    expect(isEmbeddingRoute(makeRoute({ model: "gpt-4o", alias: "Auto" }))).toBe(false);
  });

  it("formats route labels with underlying model when alias differs", () => {
    expect(routeLabel(makeRoute({ model: "deepseek-v4.1-flash", alias: "Auto" }))).toBe("Auto (deepseek-v4.1-flash)");
    expect(routeLabel(makeRoute({ model: "bge-m3", alias: "bge-m3" }))).toBe("bge-m3");
    expect(routeLabel(makeRoute({ model: "text-embedding-3-large", alias: "" }))).toBe("text-embedding-3-large");
  });
});
