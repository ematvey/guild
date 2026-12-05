// web_fetch/map targets are model-chosen: the guard refuses non-http(s)
// schemes and private, loopback, link-local, CGNAT and metadata targets
// before the URL reaches the scraping service. The shared body reader caps
// what a vendor response can put in memory.

import { createServer, type Server } from "node:http";
import type { AddressInfo } from "node:net";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { assertPublicFetchTarget } from "@guild/integration-sdk";
import { readCatalogFile } from "../integrations/catalogs.js";
import { callPlugin } from "../integrations/execute.js";
import type { IntegrationTurn } from "../integrations/plugins.js";

describe("assertPublicFetchTarget", () => {
  it.each([
    "file:///etc/passwd",
    "gopher://example.com/",
    "http://127.0.0.1/",
    "http://2130706433/",
    "http://localhost:8080/",
    "http://api.localhost/",
    "http://10.0.0.5/",
    "http://172.20.1.1/",
    "http://192.168.1.1/",
    "http://169.254.169.254/latest/meta-data/",
    "http://metadata.google.internal/computeMetadata/v1/",
    "http://100.64.0.1/",
    "http://0.0.0.0/",
    "http://[::1]/",
    "http://[fd00::1]/",
    "http://[::ffff:127.0.0.1]/",
    "not a url",
  ])("refuses %s", async (url) => {
    await expect(assertPublicFetchTarget(url)).rejects.toThrow();
  });

  it("accepts public literals and reserved test names", async () => {
    await expect(assertPublicFetchTarget("https://93.184.215.14/")).resolves.toBeInstanceOf(URL);
    await expect(assertPublicFetchTarget("https://docs.example/page")).resolves.toBeInstanceOf(URL);
  });

  it("firecrawl refuses a private target before calling the service", async () => {
    const turn = { kind: "firecrawl" } as IntegrationTurn;
    const source = {} as Parameters<typeof callPlugin>[0];
    const identity = { orgId: "org", callerId: "member", callId: "call", actingAs: null };
    await expect(
      callPlugin(source, turn, "firecrawl_scrape", { url: "http://127.0.0.1:5432/" }, identity),
    ).rejects.toThrow(/not allowed/);
    await expect(
      callPlugin(source, turn, "firecrawl_map", { url: "file:///etc/passwd" }, identity),
    ).rejects.toThrow(/http\(s\)/);
  });
});

describe("bounded catalog downloads", () => {
  let server: Server;
  let base: string;

  beforeAll(async () => {
    server = createServer((req, res) => {
      if (req.url === "/huge") {
        res.writeHead(200, { "content-type": "application/json" });
        const chunk = Buffer.alloc(64 * 1024, 0x61);
        let sent = 0;
        const pump = (): void => {
          while (sent < 64 && res.write(chunk)) sent += 1;
          if (sent >= 64) res.end();
          else res.once("drain", pump);
        };
        res.on("close", () => {
          sent = 64;
        });
        pump();
        return;
      }
      if (req.url === "/fail") {
        res.writeHead(502);
        res.end("upstream exploded");
        return;
      }
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ ok: true }));
    });
    await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
    base = `http://127.0.0.1:${(server.address() as AddressInfo).port}`;
  });

  afterAll(async () => {
    server.closeAllConnections();
    await new Promise<void>((resolve) => server.close(() => resolve()));
  });

  const read = (file: string, max: number) => readCatalogFile(
    {} as Parameters<typeof readCatalogFile>[0],
    "fixture",
    { kind: "url", url: `${base}/${file}` }, null, max,
  );

  it("rejects a streamed catalog body at the byte cap", async () => {
    await expect(read("huge", 1000)).rejects.toThrow("exceeds 1000 bytes");
  });

  it("returns small files and reports upstream status errors", async () => {
    expect((await read("ok", 1000)).toString()).toBe('{"ok":true}');
    await expect(read("fail", 1000)).rejects.toThrow("502");
  });
});
