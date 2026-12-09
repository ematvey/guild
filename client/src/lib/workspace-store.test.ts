import { describe, expect, it } from "vitest";
import { applyWorkspaceIdentity, clearWorkspaceIdentity, runningWebBundle, webBundleOutdated } from "./workspace-store";

const page = (src: string | null) => ({
  querySelector: () => (src === null ? null : ({ getAttribute: () => src } as unknown as Element)),
});

describe("web bundle identity", () => {
  it("reads the running bundle from the entry script", () => {
    expect(runningWebBundle(page("/assets/index-Bx3k9aQd.js"))).toBe("Bx3k9aQd");
    expect(runningWebBundle(page(null))).toBeNull();
    expect(runningWebBundle(undefined)).toBeNull();
  });

  it("is outdated only when both sides are known and differ", () => {
    expect(webBundleOutdated("new", "old")).toBe(true);
    expect(webBundleOutdated("same", "same")).toBe(false);
    expect(webBundleOutdated(undefined, "old")).toBe(false);
    expect(webBundleOutdated("new", null)).toBe(false);
  });

  it("the identity store accepts a push and clears on sign-out", () => {
    applyWorkspaceIdentity({ name: "Acme", telemetry: true });
    clearWorkspaceIdentity();
  });
});
