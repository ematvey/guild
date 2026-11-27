import { execFile } from "node:child_process";
import { randomUUID } from "node:crypto";
import { mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { promisify } from "node:util";
import { afterAll, beforeAll, expect, it } from "vitest";
import { AGENTS_TEMPLATE } from "../agents/templates.js";
import { agentWorkspaceDir } from "../agents/workspace-config.js";
import { createTestDatabase, type TestDatabase } from "./support/postgres.js";

const run = promisify(execFile);
const root = fileURLToPath(new URL("../../../../", import.meta.url));
let db: TestDatabase;
beforeAll(async () => {
  db = await createTestDatabase("guild_maintenance_test_", { migrate: false });
});
afterAll(async () => {
  await db?.drop();
});

it("resets only AGENTS.md for the selected organization", async () => {
  const org = randomUUID();
  const id = randomUUID();
  const otherOrg = randomUUID();
  await db.pool.query("CREATE TABLE agents (id uuid, org_id uuid, name text, status text, created_at timestamptz)");
  await db.pool.query(
    "INSERT INTO agents VALUES ($1, $2, 'Agent A', 'active', now()), ($1, $3, 'Agent B', 'active', now())",
    [id, org, otherOrg],
  );
  const workspaces = await mkdtemp(path.join(tmpdir(), "guild-templates-"));
  const dir = agentWorkspaceDir(workspaces, org, id);
  const otherDir = agentWorkspaceDir(workspaces, otherOrg, id);
  const reset = (...args: string[]) =>
    run(process.execPath, ["--import", "tsx", "scripts/agents-reinit.ts", ...args], {
      cwd: root,
      env: { ...process.env, GUILD_PG_URL: db.url, GUILD_AGENT_WORKSPACE_ROOT: workspaces },
    });
  try {
    await mkdir(path.join(dir, "memories"), { recursive: true });
    await mkdir(otherDir, { recursive: true });
    const files = ["AGENTS.md", "AGENTS.override.md", "MEMORY.md", "memories/note.md"];
    for (const name of files) await writeFile(path.join(dir, name), name);
    await writeFile(path.join(otherDir, "AGENTS.md"), "Other instructions");
    for (const scope of [["--org"], ["--org", ""], ["--org", "--dry-run"], ["--org", "invalid"]]) {
      await expect(reset(...scope)).rejects.toThrow(/--org requires an organization UUID/);
    }
    await expect(reset("--rog", org)).rejects.toThrow(/Unknown argument/);
    await reset("--org", org, "--dry-run");
    expect(await readFile(path.join(dir, "AGENTS.md"), "utf8")).toBe("AGENTS.md");
    await reset("--org", org);
    expect(await readFile(path.join(dir, "AGENTS.md"), "utf8")).toBe(AGENTS_TEMPLATE);
    for (const name of files.slice(1)) expect(await readFile(path.join(dir, name), "utf8")).toBe(name);
    expect(await readFile(path.join(otherDir, "AGENTS.md"), "utf8")).toBe("Other instructions");
  } finally {
    await rm(workspaces, { recursive: true, force: true });
  }
});

it("plans image conversion without writes and resumes projected events from converted entries", async () => {
  const org = randomUUID();
  const chat = randomUUID();
  await db.pool.query(`
    CREATE TABLE orgs (id uuid PRIMARY KEY);
    CREATE TABLE chats (id uuid PRIMARY KEY, org_id uuid);
    CREATE TABLE chat_conversations (chat_id uuid, conversation_id bigint);
    CREATE TABLE entries (id bigint PRIMARY KEY, conversation_id bigint, record text);
    CREATE TABLE thread_events (id bigint PRIMARY KEY, chat_id uuid, type text, payload jsonb);
  `);
  await db.pool.query(await readFile(path.join(root, "apps/server/migrations/0052_tool_artifacts.sql"), "utf8"));
  await db.pool.query("INSERT INTO orgs VALUES ($1)", [org]);
  await db.pool.query("INSERT INTO chats VALUES ($1, $2)", [chat, org]);
  await db.pool.query("INSERT INTO chat_conversations VALUES ($1, 1)", [chat]);
  const image = { type: "image", mimeType: "image/jpeg", data: "YWJj" };
  const attachment = { ...image, mimeType: "image/png", data: `guild-media:attachment:${randomUUID()}` };
  const record = JSON.stringify(
    { model: [{ role: "toolResult", toolCallId: "call", toolName: "read", content: [attachment, image] }] },
    null,
    2,
  );
  const asUri = (part: typeof image) => `data:${part.mimeType};base64,${part.data}`;
  const initialImages = [asUri(attachment), asUri(image)];
  const differentImages = [asUri(attachment), asUri({ ...image, data: "ZGVm" })];
  await db.pool.query("INSERT INTO entries VALUES (1, 1, $1)", [record]);
  await db.pool.query(
    "INSERT INTO thread_events VALUES (1, $1, 'tool_result', $2), (2, $1, 'tool_result', $3), (3, $1, 'tool_result', $4), (4, $1, 'tool_result', $5)",
    [
      chat,
      { call_id: "call", images: initialImages },
      { call_id: "missing", images: initialImages },
      { call_id: "call", images: [asUri(image)] },
      { call_id: "call", images: differentImages },
    ],
  );
  const writes: Buffer[] = [];
  const stored = new Map<string, Buffer>();
  const server = createServer(async (req, res) => {
    const key = req.url!.split("?")[0]!;
    if (req.method === "GET") {
      const bytes = stored.get(key);
      res.writeHead(bytes === undefined ? 404 : 200).end(bytes);
      return;
    }
    const chunks: Buffer[] = [];
    for await (const chunk of req) chunks.push(Buffer.from(chunk));
    const bytes = Buffer.concat(chunks);
    stored.set(key, bytes);
    writes.push(bytes);
    res.writeHead(200).end();
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const convert = (...args: string[]) =>
    run("bun", ["scripts/spill-entry-images.mjs", "--database-url", db.url, ...args], {
      cwd: root,
      env: {
        ...process.env,
        GUILD_S3_URL: `http://127.0.0.1:${(server.address() as AddressInfo).port}`,
        GUILD_S3_BUCKET: "test-media",
        GUILD_S3_ACCESS_KEY_ID: "test-key",
        GUILD_S3_SECRET_ACCESS_KEY: "test-secret",
      },
    });
  const entries = async () => (await db.pool.query("SELECT record FROM entries")).rows[0]!.record as string;
  const events = async () =>
    (await db.pool.query("SELECT payload FROM thread_events ORDER BY id")).rows.map((row) => row.payload.images);
  try {
    expect((await convert("--dry-run")).stdout).toContain("entries 1 (images 1), events 1");
    expect(writes).toHaveLength(0);
    expect((await db.pool.query("SELECT id FROM tool_artifacts")).rows).toHaveLength(0);
    expect(await entries()).toBe(record);
    expect(await events()).toEqual([initialImages, initialImages, [asUri(image)], differentImages]);

    // Fail the event write after the artifact and durable entry have committed.
    await db.pool.query("ALTER TABLE thread_events ADD CONSTRAINT interrupt CHECK (id <> 1) NOT VALID");
    await expect(convert()).rejects.toThrow(/interrupt/);
    const parts = JSON.parse(await entries()).model[0].content as (typeof image)[];
    expect(parts[0]).toEqual(attachment);
    const artifact = (await db.pool.query("SELECT id, content_type FROM tool_artifacts")).rows;
    expect(artifact).toHaveLength(1);
    expect(parts[1]).toMatchObject({
      type: "image",
      mimeType: "image/jpeg",
      data: `guild-media:artifact:${artifact[0]!.id}`,
    });
    expect(writes).toEqual([Buffer.from("abc")]);
    expect(await events()).toEqual([initialImages, initialImages, [asUri(image)], differentImages]);

    await db.pool.query("ALTER TABLE thread_events DROP CONSTRAINT interrupt");
    expect((await convert()).stdout).toContain("entries 0 (images 0), events 1");
    expect(await events()).toEqual([parts.map(asUri), initialImages, [asUri(image)], differentImages]);
    expect((await convert()).stdout).toContain("entries 0 (images 0), events 0");
    expect(writes).toHaveLength(1);

    // Both raw owners of a reused tool call and a raw sibling of the
    // already converted first call must retain their individual bytes.
    const duplicateRecord = (call: string, data: string) =>
      JSON.stringify({
        model: [{ role: "toolResult", toolCallId: call, toolName: "read", content: [{ ...image, data }] }],
      });
    const duplicates = [
      duplicateRecord("reused", "b25l"),
      duplicateRecord("reused", "dHdv"),
      duplicateRecord("call", "dGhyZWU="),
    ];
    await db.pool.query("INSERT INTO entries VALUES (2, 1, $1), (3, 1, $2), (4, 1, $3)", duplicates);
    const ambiguousEvent = { call_id: "reused", images: [asUri({ ...image, data: "b25l" })] };
    await db.pool.query("INSERT INTO thread_events VALUES (5, $1, 'tool_result', $2)", [chat, ambiguousEvent]);
    for (const args of [["--dry-run"], []]) {
      const result = await convert(...args);
      expect(result.stdout).toContain("entries 0 (images 0), events 0");
      expect(result.stdout).toContain("3 ambiguous inline entry images");
      const records = await db.pool.query("SELECT record FROM entries WHERE id >= 2 ORDER BY id");
      expect(records.rows.map((row) => row.record)).toEqual(duplicates);
      expect((await events()).at(-1)).toEqual(ambiguousEvent.images);
      expect((await db.pool.query("SELECT id FROM tool_artifacts")).rows).toHaveLength(1);
      expect(writes).toHaveLength(1);
    }
  } finally {
    await new Promise<void>((resolve) => server.close(() => resolve()));
  }
});
