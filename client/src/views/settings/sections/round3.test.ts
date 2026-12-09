/// <reference types="vite/client" />
import deviceSetupSource from "../../device-setup.tsx?raw";
import { describe, expect, it } from "vitest";

describe("round 3 device installers", () => {
  it("keeps both Mac DMGs and excludes updater archives", () => {
    const start = deviceSetupSource.indexOf("  const installers =");
    const code = deviceSetupSource.slice(start, deviceSetupSource.indexOf("  const generatePairing =", start));
    const select = new Function("releases", "os", "OS_KEY", `${code}; return installers;`);
    const releases = ["darwin-aarch64", "darwin-x86_64"].flatMap((platform) =>
      ["Guild.dmg", "Guild.app.tar.gz"].map((filename) => ({ platform, filename })),
    );
    expect(select(releases, "mac", { mac: "darwin" })).toEqual(releases.filter((row) => row.filename.endsWith(".dmg")));
    expect(select(null, "mac", { mac: "darwin" })).toBeNull();
  });
});
