import { describe, expect, it, vi } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { AboutSection } from "./AboutSection";

vi.mock("../../../lib/session", () => ({
  HAS_SHELL: false,
  HAS_ENGINE: false,
  apiUrl: (path: string) => path,
  serverUrl: () => "http://localhost:18080",
  serverBase: () => "",
}));
vi.mock("../../../lib/api/approvals", () => ({
  getApproval: vi.fn(),
  setApproval: vi.fn(),
  getAssistantPrompt: vi.fn(),
  setAssistantPrompt: vi.fn(),
  getApprovalPolicyPrompt: vi.fn(),
  setApprovalPolicyPrompt: vi.fn(),
}));
vi.mock("../../../lib/telemetry", () => ({
  traceEvent: vi.fn(),
  applyTelemetrySetting: vi.fn(),
  telemetryEnabled: () => true,
}));

describe("first paint before settings requests resolve", () => {
  it("does not claim no desktop release exists before checking the manifest", () => {
    const html = renderToStaticMarkup(<AboutSection />);
    expect(html).toContain('data-slot="skeleton"');
    expect(html).not.toContain(">none<");
    expect(html).not.toContain("Unavailable");
  });
});
