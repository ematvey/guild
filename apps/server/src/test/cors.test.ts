import { mkdtemp, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import path from "node:path";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { buildApp } from "../app.js";
import { loadConfig } from "../config.js";
import { createDisposableDatabase, dropDisposableDatabase, type DisposableDatabase } from "./support/postgres.js";
let database: DisposableDatabase;
beforeAll(async () => {
  database = await createDisposableDatabase();
});
afterAll(async () => {
  await dropDisposableDatabase(database.name);
});

// The CORS layer port: preflights answered
// 204 with ACAO only for the allow-listed webview origins.
function cfg() {
  return loadConfig({
    GUILD_MASTER_KEY_HEX: "00".repeat(32),
    GUILD_JWT_SECRET: "s",
    GUILD_DATABASE_URL: database.url,
    GUILD_LOG_LEVEL: "silent",
  });
}

describe("cors", () => {
  it("answers an allowed-origin preflight with 204 + ACAO", async () => {
    const app = await buildApp(cfg());
    const res = await app.inject({
      method: "OPTIONS",
      url: "/api/v1/ws/ticket",
      headers: {
        origin: "tauri://localhost",
        "access-control-request-method": "POST",
      },
    });
    expect(res.statusCode).toBe(204);
    expect(res.headers["access-control-allow-origin"]).toBe("tauri://localhost");
    expect(res.headers["access-control-allow-methods"]).toBe("*");
    await app.close();
  });

  it("answers a non-allowed-origin preflight with 204 and no ACAO", async () => {
    const app = await buildApp(cfg());
    const res = await app.inject({
      method: "OPTIONS",
      url: "/faro/collect",
      headers: {
        origin: "https://evil.example",
        "access-control-request-method": "POST",
      },
    });
    expect(res.statusCode).toBe(204);
    expect(res.headers["access-control-allow-origin"]).toBeUndefined();
    await app.close();
  });

  it("rides ACAO on real responses for allowed origins only", async () => {
    const app = await buildApp(cfg());
    const ok = await app.inject({
      method: "GET",
      url: "/api/v1/health",
      headers: { origin: "http://tauri.localhost" },
    });
    expect(ok.headers["access-control-allow-origin"]).toBe("http://tauri.localhost");
    const no = await app.inject({ method: "GET", url: "/api/v1/health", headers: { origin: "https://evil.example" } });
    expect(no.headers["access-control-allow-origin"]).toBeUndefined();
    await app.close();
  });
});

describe("web security headers", () => {
  it("serves the SPA shell with a CSP and nosniff", async () => {
    const webDistDir = await mkdtemp(path.join(tmpdir(), "guild-csp-"));
    try {
      await writeFile(path.join(webDistDir, "index.html"), "<!doctype html><title>Guild</title>");
      const app = await buildApp({ ...cfg(), webDistDir });
      try {
        const res = await app.inject({ method: "GET", url: "/" });
        expect(res.statusCode).toBe(200);
        expect(res.headers["x-content-type-options"]).toBe("nosniff");
        expect(res.headers["x-frame-options"]).toBe("DENY");
        expect(res.headers["referrer-policy"]).toBe("no-referrer");
        expect(String(res.headers["content-security-policy"])).toContain("default-src 'self'");
        expect(String(res.headers["content-security-policy"])).toContain("frame-ancestors 'none'");
      } finally {
        await app.close();
      }
    } finally {
      await rm(webDistDir, { recursive: true, force: true });
    }
  });
});
