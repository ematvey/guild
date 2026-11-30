// Code plugins run in a worker: the bundle hash is checked, the plugin's
// own manifest must match the bundle, tools execute, and a hung or crashed
// plugin fails its call and comes back on the next one.

import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, expect, it } from "vitest";
import { loadCodePlugin, PluginHost } from "../integrations/code-plugins.js";
import { fixtureBundle, fixtureManifest, fixtureSource } from "./support/code-plugin-fixture.js";

const SECRETS: [string, string][] = [["token", "good"]];

describe("code plugins", () => {
  it("load from the bundle and run their tools in a worker", async () => {
    const { bytes, sha256 } = fixtureBundle("acme-run", "1.0.0");
    const connector = await loadCodePlugin(async () => bytes, sha256, "acme-run", "1.0.0");
    expect(connector.origin).toBe("registry");
    expect(connector.logo).toBe("<svg/>");
    expect(connector.secret_names).toEqual(["token"]);
    expect(connector.traits).toEqual({ web_search: "search" });
    expect((await connector.toolSpecs({})).map((t) => t.name)).toEqual(["echo", "search", "hang", "crash"]);
    await expect(connector.toolSpecs({ greeting: "invalid" })).rejects.toThrow(/greeting is invalid/);
    await connector.testConnection({}, SECRETS);
    await expect(connector.testConnection({}, [["token", "bad"]])).rejects.toThrow(/rejected the token/);
    const out = await connector.execute({ greeting: "yo" }, "echo", { text: "x" }, SECRETS, "a@b.test");
    expect(out.content).toBe("yo:x:a@b.test");
  });

  it("refuse bytes that do not match the approved hash", async () => {
    const { bytes } = fixtureBundle("acme-hash", "1.0.0");
    await expect(loadCodePlugin(async () => bytes, "0".repeat(64), "acme-hash", "1.0.0")).rejects.toThrow(
      /do not match the approved hash/,
    );
  });

  it("refuse a plugin.js whose manifest names another slug or version", async () => {
    const other = fixtureSource(fixtureManifest("someone-else", "1.0.0"));
    const a = fixtureBundle("acme-slug", "1.0.0", { source: other });
    await expect(loadCodePlugin(async () => a.bytes, a.sha256, "acme-slug", "1.0.0")).rejects.toThrow(
      /declares slug someone-else/,
    );
    const older = fixtureSource(fixtureManifest("acme-ver", "0.9.0"));
    const b = fixtureBundle("acme-ver", "1.0.0", { source: older });
    await expect(loadCodePlugin(async () => b.bytes, b.sha256, "acme-ver", "1.0.0")).rejects.toThrow(
      /declares version 0.9.0/,
    );
  });

  it("come back after a crash", async () => {
    const { bytes, sha256 } = fixtureBundle("acme-crash", "1.0.0");
    const connector = await loadCodePlugin(async () => bytes, sha256, "acme-crash", "1.0.0");
    await expect(connector.execute({}, "crash", {}, SECRETS, null)).rejects.toThrow(/exited/);
    const out = await connector.execute({}, "search", { query: "q" }, SECRETS, null);
    expect(out.content).toBe("results for q");
  });

  it("delivers pending calls on a replacement worker when its predecessor exits", async () => {
    const dir = await mkdtemp(path.join(tmpdir(), "guild-worker-test-"));
    const entry = path.join(dir, "plugin.mjs");
    const release = path.join(dir, "continue");
    await writeFile(
      entry,
      `import { existsSync } from 'node:fs';
      import { setTimeout } from 'node:timers/promises';
      export default {manifest:{}, testConnection(){}, async execute(_, name, args){
        while (!existsSync(args.release)) await setTimeout(5);
        return name;
      }};`,
    );
    const host = new PluginHost(entry, "fixture");
    try {
      await host.call("manifest", {});
      const exiting = host.close();
      const replacement = expect(host.call("execute", { tool: "fresh", args: { release } })).resolves.toBe("fresh");
      await exiting;
      await writeFile(release, "");
      await replacement;
    } finally {
      await host.close();
      await rm(dir, { recursive: true, force: true });
    }
  });

  it("do not start when plugin.js throws at import", async () => {
    const { bytes, sha256 } = fixtureBundle("acme-broken", "1.0.0", { source: "throw new Error('boom at import');" });
    await expect(loadCodePlugin(async () => bytes, sha256, "acme-broken", "1.0.0")).rejects.toThrow(/boom at import/);
  });
});
