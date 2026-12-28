// @vitest-environment happy-dom
import { describe, expect, it, vi } from "vitest";

const shell = vi.hoisted(() => ({ has: false }));

vi.mock("./session", () => ({
  get HAS_SHELL() {
    return shell.has;
  },
}));

async function loadTitlebar(hasShell: boolean, platform: string) {
  shell.has = hasShell;
  Object.defineProperty(window.navigator, "platform", { value: platform, configurable: true });
  vi.resetModules();
  return import("./titlebar");
}

describe("TITLE_BAR_FIXED", () => {
  it("scopes the Medium lock to md: on web so mobile headers inherit mobile font and icon scaling", async () => {
    const { TITLE_BAR_FIXED } = await loadTitlebar(false, "iPhone");
    expect(TITLE_BAR_FIXED).toContain("md:[--ui-scale:1]");
    expect(TITLE_BAR_FIXED).toContain("md:[--spacing:0.25rem]");
    expect(TITLE_BAR_FIXED).toContain("md:[--text-sm:14px]");
    expect(TITLE_BAR_FIXED).not.toMatch(/(?<![:\w])\[--ui-scale:1\]/);
  });

  it("keeps the Medium lock unconditional on macOS and Windows desktop shells", async () => {
    for (const platform of ["MacIntel", "Win32"]) {
      const { TITLE_BAR_FIXED } = await loadTitlebar(true, platform);
      expect(TITLE_BAR_FIXED).toContain("[--ui-scale:1]");
      expect(TITLE_BAR_FIXED).toContain("[--spacing:0.25rem]");
      expect(TITLE_BAR_FIXED).toContain("[--text-sm:14px]");
      expect(TITLE_BAR_FIXED).not.toContain("md:[--ui-scale:1]");
    }
  });
});
