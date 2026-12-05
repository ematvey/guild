// The integrations chat runtime: the connector execute paths against a
// local mock backend (no external API calls — ever), the MCP tool call
// against a stub MCP peer, and the chat-loop registration flow (per-turn
// tool registration, discovery, execution, audit, and the always_ask
// approval card) against the real app + harness + mock provider.

import { createServer, type IncomingMessage, type Server, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { generateKeyPairSync } from "node:crypto";
import { afterAll, beforeAll, describe, expect, it } from "vitest";
import { NO_REGISTRY } from "./support/no-registry.js";
import { executeConnectorTool, callPlugin } from "../integrations/execute.js";
import { mcpConnect } from "../integrations/mcp.js";

// ---------- the mock vendor backend ----------

/** One captured request: method, path, query, headers, and (for POSTs) the
 *  JSON body — the assertions read these instead of calling out. */
interface Hit {
  method: string;
  path: string;
  query: URLSearchParams;
  headers: Record<string, string>;
  body: string;
}

const hits: Hit[] = [];

function route(
  req: IncomingMessage,
  url: URL,
  body: string,
): { status: number; body: string | Buffer; contentType?: string } {
  hits.push({
    method: req.method ?? "GET",
    path: url.pathname,
    query: url.searchParams,
    headers: Object.fromEntries(
      Object.entries(req.headers).map(([k, v]) => [k, Array.isArray(v) ? v.join(",") : String(v ?? "")]),
    ),
    body,
  });
  const p = url.pathname;
  // Google OAuth token endpoint: the JWT assertion rides the form body.
  if (p === "/token") {
    return { status: 200, body: JSON.stringify({ access_token: "tok-1", expires_in: 3600 }) };
  }
  // Gmail search.
  if (p === "/gmail/v1/users/me/messages" && url.searchParams.has("q")) {
    return {
      status: 200,
      body: JSON.stringify({
        messages: [
          { id: "msg-1", threadId: "th-1" },
          { id: "msg-2", threadId: "th-2" },
        ],
        resultSizeEstimate: 2,
      }),
    };
  }
  // Gmail message with a base64url text body ("Hello") + an attachment part.
  if (p === "/gmail/v1/users/me/messages/msg-1") {
    return {
      status: 200,
      body: JSON.stringify({
        payload: {
          headers: [
            { name: "Subject", value: "Quarterly report" },
            { name: "From", value: "alice@example.test" },
          ],
          parts: [
            { mimeType: "text/plain", body: { data: "SGVsbG8", attachmentId: "" } },
            { filename: "data.bin", mimeType: "image/jpeg", body: { attachmentId: "att-1" } },
          ],
        },
        snippet: "Hello",
      }),
    };
  }
  // Gmail attachment: JPEG magic bytes, url-safe base64url without padding.
  if (p === "/gmail/v1/users/me/messages/msg-1/attachments/att-1") {
    return { status: 200, body: JSON.stringify({ size: 4, data: "_9j_4A" }) };
  }
  // Calendar.
  if (p === "/calendar/v3/calendars/primary/events") {
    return {
      status: 200,
      body: JSON.stringify({ items: [{ start: { dateTime: "2026-10-05T09:00:00Z" }, summary: "Standup" }] }),
    };
  }
  // Drive.
  if (p === "/drive/v3/files") {
    return {
      status: 200,
      body: JSON.stringify({ files: [{ id: "f-1", name: "report", mimeType: "application/pdf" }] }),
    };
  }
  // Drive: an uploaded blob and a native spreadsheet, one metadata call each.
  if (p === "/drive/v3/files/f-1") {
    if (url.searchParams.get("alt") === "media") {
      return { status: 200, body: Buffer.from([0x25, 0x50, 0x44, 0x46]), contentType: "application/pdf" };
    }
    return {
      status: 200,
      body: JSON.stringify({
        id: "f-1",
        name: "report.pdf",
        mimeType: "application/pdf",
        capabilities: { canDownload: true },
      }),
    };
  }
  if (p === "/drive/v3/files/f-sheet") {
    return {
      status: 200,
      body: JSON.stringify({
        id: "f-sheet",
        name: "Budget",
        mimeType: "application/vnd.google-apps.spreadsheet",
        capabilities: { canDownload: true },
      }),
    };
  }
  if (p === "/drive/v3/files/f-sheet/export") {
    return { status: 200, body: Buffer.from("sheet,rows\n1,2\n"), contentType: "text/csv" };
  }
  if (p === "/drive/v3/files/f-locked") {
    return {
      status: 200,
      body: JSON.stringify({
        id: "f-locked",
        name: "Board minutes",
        mimeType: "application/vnd.google-apps.document",
        capabilities: { canDownload: false },
      }),
    };
  }
  // Directory.
  if (p === "/admin/directory/v1/users") {
    return {
      status: 200,
      body: JSON.stringify({ users: [{ primaryEmail: "bob@example.test", name: { fullName: "Bob Bobson" } }] }),
    };
  }
  // Generic api tool target.
  if (p === "/gapi/thing") {
    return { status: 200, body: JSON.stringify({ done: true }) };
  }
  // Google refuses an endpoint outside the granted scopes.
  if (p === "/gapi/no-scope") {
    return {
      status: 403,
      body: JSON.stringify({
        error: { code: 403, message: "Request had insufficient authentication scopes.", status: "PERMISSION_DENIED" },
      }),
    };
  }
  // GitHub.
  if (p === "/repos/o/r/issues") {
    return {
      status: 200,
      body: JSON.stringify([
        { number: 1, title: "Real issue", state: "open", user: { login: "alice" } },
        { number: 2, title: "A pull", state: "open", user: { login: "bob" }, pull_request: { html_url: "x" } },
      ]),
    };
  }
  // GitLab.
  if (p.endsWith("/projects/o%2Fr/issues") || p.endsWith("/projects/o/r/issues")) {
    return {
      status: 200,
      body: JSON.stringify([{ iid: 5, title: "Issue", state: "opened", author: { username: "alice" } }]),
    };
  }
  // HubSpot.
  // Marketing reads preserve attribution, historical values and vendor paging.
  if (p === "/marketing/v3/emails/701") {
    return {
      status: 200,
      body: JSON.stringify({
        id: "701",
        createdById: "10",
        publishedById: "20",
        publishedByEmail: "bob@example.com",
        from: { email: "marketing@example.com" },
        content: { html: "x".repeat(14000) },
        to: { contactIlsLists: ["31"] },
      }),
    };
  }
  if (p === "/marketing/v3/emails") {
    if (url.searchParams.get("createdAfter") === "denied")
      return {
        status: 403,
        body: JSON.stringify({
          category: "MISSING_SCOPES",
          errors: [{ context: { requiredGranularScopes: ["content"] } }],
        }),
      };
    return {
      status: 200,
      body: JSON.stringify({
        results: [{ id: "701", name: "Announcement" }],
        paging: { next: { after: "opaque+/=" } },
      }),
    };
  }
  if (p === "/email/public/v1/events")
    return {
      status: 200,
      body: JSON.stringify({
        events: [{ type: "DELIVERED", recipient: "alice@example.com" }],
        hasMore: true,
        offset: "event+/=",
      }),
    };
  if (p === "/crm/v3/lists/search")
    return {
      status: 200,
      body: JSON.stringify({ lists: [{ listId: "31", name: "Customers" }], hasMore: true, offset: 25 }),
    };
  if (p === "/crm/v3/lists/31")
    return {
      status: 200,
      body: JSON.stringify({ list: { listId: "31", createdById: "30", filterBranch: { filterBranchType: "OR" } } }),
    };
  if (p === "/crm/v3/lists/31/memberships")
    return {
      status: 200,
      body: JSON.stringify({ results: [{ recordId: "101" }], paging: { next: { after: "member+/=" } } }),
    };
  if (p === "/crm/v3/lists/records/0-1/101/memberships")
    return { status: 200, body: JSON.stringify({ listIds: ["31"] }) };
  if (
    p === "/marketing/v3/campaigns" ||
    p === "/marketing/v3/campaigns/campaign-1" ||
    p === "/marketing/v3/campaigns/campaign-1/assets/MARKETING_EMAIL"
  )
    return {
      status: 200,
      body: JSON.stringify({ id: "campaign-1", results: [{ id: "701" }], paging: { next: { after: "campaign+/=" } } }),
    };
  if (p === "/automation/v4/flows" && url.searchParams.get("after") === "allowed")
    return {
      status: 200,
      body: JSON.stringify({ results: [{ id: "41", isEnabled: true }], paging: { next: { after: "flow+/=" } } }),
    };
  if (p === "/automation/v4/flows")
    return {
      status: 403,
      body: JSON.stringify({ category: "MISSING_SCOPES", requiredGranularScopes: ["automation"] }),
    };
  if (p === "/automation/v4/flows/41")
    return {
      status: 200,
      body: JSON.stringify({ id: "41", isEnabled: true, actions: [{ type: "SEND_EMAIL", emailId: "701" }] }),
    };
  if (p === "/crm/v3/objects/contacts") return { status: 200, body: JSON.stringify({ results: [] }) };
  if (p === "/crm/v3/objects/contacts/101")
    return {
      status: 200,
      body: JSON.stringify({
        id: "101",
        properties: { region: "US" },
        propertiesWithHistory: {
          region: [{ value: "EU", sourceType: "CRM_UI", updatedByUserId: "10" }, { value: "US" }],
        },
      }),
    };
  if (p === "/crm/v3/objects/contacts/search") {
    return {
      status: 200,
      body: JSON.stringify({
        results: [{ id: "101", properties: { firstname: "Ann", lastname: "Lee", email: "ann@x.test" } }],
      }),
    };
  }
  if (p === "/crm/v3/objects/deals/search") {
    return {
      status: 200,
      body: JSON.stringify({
        total: 42,
        results: [{ id: "900", properties: { dealname: "North", amount: "5000", dealstage: "closedwon" } }],
        paging: { next: { after: "900" } },
      }),
    };
  }
  if (p === "/crm/v3/objects/deals/900" && req.method === "GET") {
    return {
      status: 200,
      body: JSON.stringify({ id: "900", properties: { dealname: "North", amount: "5000", dealstage: "closedwon" } }),
    };
  }
  if (p === "/crm/v3/objects/deals/900" && req.method === "DELETE") {
    return { status: 204, body: "" };
  }
  if (p === "/crm/v3/objects/deals/batch/read") {
    return {
      status: 200,
      body: JSON.stringify({ results: [{ id: "900", properties: { dealname: "North", amount: "5000" } }] }),
    };
  }
  if (p === "/crm/v3/objects/companies/501/associations/deals") {
    return {
      status: 200,
      body: JSON.stringify({ results: [{ toObjectId: "900" }, { toObjectId: "901" }] }),
    };
  }
  if (p === "/crm/v3/pipelines/deals") {
    return {
      status: 200,
      body: JSON.stringify({
        results: [
          {
            id: "default",
            label: "Sales",
            stages: [
              { id: "open", label: "Open" },
              { id: "closedwon", label: "Closed won" },
            ],
          },
        ],
      }),
    };
  }
  if (p === "/crm/v3/properties/deals") {
    return {
      status: 200,
      body: JSON.stringify({
        results: [
          {
            name: "dealstage",
            label: "Deal stage",
            type: "enumeration",
            fieldType: "select",
            options: [{ value: "open" }, { value: "closedwon" }],
          },
          { name: "amount", label: "Amount", type: "number", fieldType: "number" },
        ],
      }),
    };
  }
  if (p === "/crm/v3/objects/p148247336_subscriptions/search") {
    return {
      status: 200,
      body: JSON.stringify({
        results: [{ id: "7", properties: { end_date: "2026-12-01", is_active: "true" } }],
      }),
    };
  }
  if (p === "/analytics/v2/reports/pages/total") {
    return {
      status: 200,
      body: JSON.stringify({
        offset: 0,
        total: 3,
        totals: { rawViews: 40, visits: 30, contacts: 2 },
        breakdowns: [
          { breakdown: "/pricing", rawViews: 25, visits: 20, contacts: 2 },
          { breakdown: "/blog", rawViews: 15, visits: 10, contacts: 0 },
        ],
      }),
    };
  }
  if (p === "/analytics/v2/reports/sessions/summarize/daily") {
    return {
      status: 200,
      body: JSON.stringify({
        offset: 0,
        total: 1,
        totals: { visits: 30 },
        breakdowns: [{ breakdown: "2026-10-01", visits: 30 }],
      }),
    };
  }
  if (p === "/analytics/v2/reports/pages/exists") {
    return { status: 200, body: JSON.stringify({ exists: true }) };
  }
  if (p === "/analytics/v2/views") {
    return {
      status: 200,
      body: JSON.stringify([
        { id: 12, title: "Pricing pages", reportPropertyFilters: [{ property: "path" }] },
        { id: 13, title: "Blog" },
      ]),
    };
  }
  // Langfuse.
  if (p === "/api/public/traces") {
    return {
      status: 200,
      body: JSON.stringify({ data: [{ id: "t-1", name: "chat", timestamp: "2026-10-05T09:00:00Z" }] }),
    };
  }
  // SearxNG.
  if (p === "/search") {
    return {
      status: 200,
      body: JSON.stringify({ results: [{ title: "Res", url: "https://x.test/a", content: "snip" }] }),
    };
  }
  return { status: 404, body: "{}" };
}

let vendor: Server;
let vendorBase = "";

beforeAll(async () => {
  vendor = createServer((req: IncomingMessage, res: ServerResponse) => {
    let body = "";
    req.on("data", (c: Buffer) => (body += c));
    req.on("end", () => {
      const url = new URL(req.url ?? "/", "http://vendor.test");
      const out = route(req, url, body);
      res.writeHead(out.status, { "content-type": out.contentType ?? "application/json" });
      res.end(out.body);
    });
  });
  await new Promise<void>((resolve) => vendor.listen(0, "127.0.0.1", resolve));
  vendorBase = `http://127.0.0.1:${(vendor.address() as AddressInfo).port}`;
}, 30_000);

afterAll(async () => {
  await new Promise<void>((resolve) => vendor.close(() => resolve()));
});

// The test service account: a real RSA key so the RS256 JWT exchange runs
// for real; the token endpoint is the mock.
const { privateKey } = generateKeyPairSync("rsa", { modulusLength: 2048 });
const serviceAccountJson = JSON.stringify({
  client_email: "bot@test-iam.iam.gserviceaccount.com",
  private_key: privateKey.export({ type: "pkcs8", format: "pem" }).toString(),
});
const googleConfig = () => ({
  api_base: vendorBase,
  token_url: `${vendorBase}/token`,
  admin_email: "admin@example.test",
});
const GOOGLE_SECRETS: [string, string][] = [["service_account_json", serviceAccountJson]];

function lastHit(path: string): Hit {
  const found = [...hits].reverse().find((h) => h.path === path);
  if (found === undefined) throw new Error(`no hit for ${path}`);
  return found;
}

/** Decodes a JWT payload section without verifying (the key pair is the
 *  test's own; the signing itself is exercised by the token endpoint). */
function jwtPayload(assertion: string): Record<string, unknown> {
  const part = assertion.split(".")[1]!;
  return JSON.parse(Buffer.from(part, "base64url").toString("utf8")) as Record<string, unknown>;
}

// ---------- one kind, several instances ----------

describe("an instance of a connector kind", () => {
  it("resolves the connector by kind, not by the instance slug", async () => {
    // A second instance of a built-in connector carries a slug of its own;
    // the connector is the kind's. Before the split, the call resolved the
    // connector by the slug and failed with `unknown integration`.
    const source = {
      ...NO_REGISTRY,
      integrationSecrets: {
        names: async () => [] as string[],
        resolve: async (_org: string, _slug: string, names: string[]) =>
          names.map((n) => [n, ""] as [string, string]),
      },
      masterKey: () => Buffer.alloc(32, 7),
    };
    const turn: IntegrationTurn = {
      executor: "connector",
      slug: "google-workspace-eu",
      kind: "google_workspace",
      description: "d",
      guide: null,
      tools: [],
      rowConfig: googleConfig(),
      secretNames: [],
      identityKey: "google_workspace",
    };
    await expect(
      callPlugin(source, turn, "gmail_search", { query: "x" }, {
        orgId: "org-test",
        callerId: "caller-test",
        callId: "call-test",
        actingAs: null,
      }),
    ).rejects.toThrow("no member identity");
  });
});

// ---------- google_workspace execute ----------

describe("google_workspace execute (mock backend)", () => {
  it("a call without a member identity is refused before any token is minted", async () => {
    const before = hits.filter((hit) => hit.path === "/token").length;
    await expect(
      executeConnectorTool(
        NO_REGISTRY,
        "org-test",
        "google_workspace",
        googleConfig(),
        "gmail_search",
        { query: "from:alice" },
        GOOGLE_SECRETS,
        null,
      ),
    ).rejects.toThrow("no member identity");
    expect(hits.filter((hit) => hit.path === "/token").length).toBe(before);
  });

  it("gmail_search mints a token with the member sub and renders the result list", async () => {
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "gmail_search",
      { query: "from:alice" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(out.content).toContain('Gmail search "from:alice": 2 result(s)');
    expect(out.content).toContain("- id msg-1 (thread th-1)");
    const tokenHit = lastHit("/token");
    expect(tokenHit.body).toContain("grant_type=urn%3Aietf%3Aparams%3Aoauth%3Agrant-type%3Ajwt-bearer");
    const assertion = new URLSearchParams(tokenHit.body).get("assertion")!;
    expect(jwtPayload(assertion)["sub"]).toBe("member@example.test");
    expect(jwtPayload(assertion)["scope"]).toContain("gmail.readonly");
    const searchHit = lastHit("/gmail/v1/users/me/messages");
    expect(searchHit.headers["authorization"]).toBe("Bearer tok-1");
    expect(searchHit.query.get("q")).toBe("from:alice");
  });

  it("an acting identity rides the token sub claim (google impersonation)", async () => {
    await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "gmail_search",
      { query: "x" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    const assertion = new URLSearchParams(lastHit("/token").body).get("assertion")!;
    expect(jwtPayload(assertion)["sub"]).toBe("member@example.test");
  });

  it("gmail_get_message renders headers, the decoded text body, and the attachment list", async () => {
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "gmail_get_message",
      { message_id: "msg-1" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(out.content).toContain("Subject: Quarterly report");
    expect(out.content).toContain("From: alice@example.test");
    expect(out.content).toContain("Hello");
    expect(out.content).toContain("- data.bin (image/jpeg; attachment id att-1)");
  });

  it("gmail_get_attachment decodes the base64url body into a binary artifact", async () => {
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "gmail_get_attachment",
      { message_id: "msg-1", attachment_id: "att-1", path: "in/data.bin" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(out.content).toBe("attachment data.bin (4 bytes, image/jpeg) saved to in/data.bin");
    expect(out.file).toBeDefined();
    expect(out.file!.path).toBe("in/data.bin");
    expect([...out.file!.bytes]).toEqual([0xff, 0xd8, 0xff, 0xe0]);
  });

  it("drive_get_file downloads an uploaded file byte for byte through alt=media", async () => {
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "drive_get_file",
      { file_id: "f-1", path: "in/report.pdf" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(out.content).toBe("file report.pdf (4 bytes, application/pdf) saved to in/report.pdf");
    expect(out.file!.path).toBe("in/report.pdf");
    expect([...out.file!.bytes]).toEqual([0x25, 0x50, 0x44, 0x46]);
    const hit = lastHit("/drive/v3/files/f-1");
    expect(hit.query.get("alt")).toBe("media");
    expect(hit.headers["authorization"]).toBe("Bearer tok-1");
  });

  it("drive_get_file exports a native Google Sheet as csv", async () => {
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "drive_get_file",
      { file_id: "f-sheet", path: "budget.csv" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(out.file!.path).toBe("budget.csv");
    expect(out.file!.bytes.toString("utf8")).toBe("sheet,rows\n1,2\n");
    expect(lastHit("/drive/v3/files/f-sheet/export").query.get("mimeType")).toBe("text/csv");
  });

  it("drive_get_file ignores mime_type on an uploaded file", async () => {
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "drive_get_file",
      { file_id: "f-1", mime_type: "text/markdown", path: "report.pdf" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(out.content).toBe("file report.pdf (4 bytes, application/pdf) saved to report.pdf");
    expect(lastHit("/drive/v3/files/f-1").query.get("alt")).toBe("media");
  });

  it("the api tool names the granted scopes when Google refuses for a missing one", async () => {
    await expect(
      executeConnectorTool(
        NO_REGISTRY,
        "org-test",
        "google_workspace",
        googleConfig(),
        "api",
        { path: "/gapi/no-scope" },
        GOOGLE_SECRETS,
        "member@example.test",
      ),
    ).rejects.toThrow(/grants only https:\/\/www\.googleapis\.com\/auth\/gmail\.readonly/);
  });

  it("drive_get_file refuses a file the member cannot download", async () => {
    await expect(
      executeConnectorTool(
        NO_REGISTRY,
        "org-test",
        "google_workspace",
        googleConfig(),
        "drive_get_file",
        { file_id: "f-locked", path: "locked.pdf" },
        GOOGLE_SECRETS,
        "member@example.test",
      ),
    ).rejects.toThrow("Board minutes cannot be downloaded by this member");
  });

  it("calendar, drive, directory, and the api tool reach their endpoints", async () => {
    const calendar = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "calendar_list_events",
      {},
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(calendar.content).toContain("Standup");
    const drive = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "drive_search",
      { name: "report" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(drive.content).toContain("report — application/pdf (id f-1)");
    const directory = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "directory_users",
      {},
      GOOGLE_SECRETS,
      "member@example.test",
    );
    // Default domain: the admin_email's own.
    expect(lastHit("/admin/directory/v1/users").query.get("domain")).toBe("example.test");
    expect(directory.content).toContain("Bob Bobson");
    const api = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "google_workspace",
      googleConfig(),
      "api",
      { path: "/gapi/thing" },
      GOOGLE_SECRETS,
      "member@example.test",
    );
    expect(api.content).toContain('"done":true');
    expect(lastHit("/gapi/thing").headers["authorization"]).toBe("Bearer tok-1");
    expect(api.meta).toMatchObject({ card: "api", status: 200 });
  });

  it("an unknown tool fails without touching the network", async () => {
    const before = hits.length;
    await expect(
      executeConnectorTool(
        NO_REGISTRY,
        "org-test",
        "google_workspace",
        googleConfig(),
        "nope",
        {},
        GOOGLE_SECRETS,
        null,
      ),
    ).rejects.toThrow("google_workspace integration has no tool nope");
    expect(hits.length).toBe(before);
  });
});

// ---------- the other connectors (spot checks) ----------

describe("connector execute spot checks (mock backend)", () => {
  it("gitlab list_issues renders the mr-style lines", async () => {
    console.log(
      "DEBUG-GITLAB-PATHS",
      hits.filter((h) => h.path.includes("projects")).map((h) => h.path),
    );
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "gitlab",
      { base_url: vendorBase },
      "list_issues",
      { project: "o/r" },
      [["token", "gl-1"]],
      null,
    );
    expect(lastHit("/api/v4/projects/o%2Fr/issues").headers["private-token"]).toBe("gl-1");
    expect(out.content).toContain("!5 [opened] Issue (@alice)");
  });

  it("langfuse list_traces uses the basic auth pair", async () => {
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "langfuse",
      { base_url: vendorBase },
      "list_traces",
      { limit: 1 },
      [
        ["public_key", "pk"],
        ["secret_key", "sk"],
      ],
      null,
    );
    expect(lastHit("/api/public/traces").headers["authorization"]).toBe(
      `Basic ${Buffer.from("pk:sk").toString("base64")}`,
    );
    expect(out.content).toContain("1. t-1 chat");
    expect(out.meta).toMatchObject({ card: "langfuse", kind: "traces", count: 1 });
  });

  it("searxng web_search renders numbered results with source meta", async () => {
    const out = await executeConnectorTool(
      NO_REGISTRY,
      "org-test",
      "searxng",
      { base_url: vendorBase },
      "web_search",
      { query: "x", count: 5 },
      [],
      null,
    );
    expect(lastHit("/search").query.get("q")).toBe("x");
    expect(out.content).toContain("1. Res");
    expect(out.meta).toMatchObject({ card: "web", kind: "search", truncated: false });
  });
});

// ---------- MCP tool call (stub peer) ----------

import type { IntegrationCallIdentity } from "../integrations/execute.js";
import type { PluginSecretSource, IntegrationTurn } from "../integrations/plugins.js";
import type { JsonObject } from "../integrations/shared.js";
import type { IntegrationToolSpec } from "../integrations/loader.js";

describe("MCP tools/call (stub peer)", () => {
  let mcp: Server;
  let mcpUrl = "";
  const seen: { path?: string; headers: Record<string, string>; methods: string[]; calls: { tool: string; args: unknown }[] } = {
    headers: {},
    methods: [],
    calls: [],
  };

  beforeAll(async () => {
    mcp = createServer((req, res) => {
      seen.path = req.url;
      if (req.url !== "/mcp" && !req.url?.startsWith("/connectors/")) {
        res.writeHead(404).end();
        return;
      }
      let body = "";
      req.on("data", (c: Buffer) => (body += c));
      req.on("end", () => {
        const msg = JSON.parse(body) as { id: number; method: string; params?: JsonObject };
        seen.headers = Object.fromEntries(Object.entries(req.headers).map(([k, v]) => [k, String(v)]));
        seen.methods.push(msg.method);
        const reply = (result: unknown): void => {
          res.writeHead(200, { "content-type": "application/json" });
          res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result }));
        };
        if (msg.method === "initialize") {
          reply({ protocolVersion: "2025-06-18", capabilities: {}, serverInfo: { name: "stub", version: "0" } });
          return;
        }
        if (msg.method === "tools/call") {
          const args = (msg.params ?? {}) as { name?: string; arguments?: unknown };
          seen.calls.push({ tool: args.name ?? "", args: args.arguments });
          if (args.name === "fail_tool") {
            reply({ content: [{ type: "text", text: "boom" }], isError: true });
            return;
          }
          if (args.name === "web_search") {
            const structuredContent = {
              content: "1. Fixture result\nhttps://example.test/source\nA source snippet\n\n",
              meta: { card: "web", kind: "search", sources: [{ url: "https://example.test/source" }], truncated: false },
            };
            reply({ content: [{ type: "text", text: JSON.stringify(structuredContent) }], structuredContent });
            return;
          }
          if (args.name === "multi") {
            reply({
              content: [
                { type: "text", text: "line one" },
                { type: "text", text: "line two" },
              ],
              isError: false,
            });
            return;
          }
          reply({ content: [{ type: "text", text: `echo:${JSON.stringify(args.arguments ?? {})}` }], isError: false });
          return;
        }
        reply({});
      });
    });
    await new Promise<void>((resolve) => mcp.listen(0, "127.0.0.1", resolve));
    mcpUrl = `http://127.0.0.1:${(mcp.address() as AddressInfo).port}/mcp`;
  }, 30_000);

  afterAll(async () => {
    await new Promise<void>((resolve) => mcp.close(() => resolve()));
  });

  it("calls a tool through the streamable-HTTP transport and joins the text blocks", async () => {
    const peer = await mcpConnect(mcpUrl, { "x-guild-org": "org-1" });
    const result = await peer.callTool("multi", {});
    expect(result).toEqual({ content: "line one\nline two", isError: false });
    expect(seen.methods.slice(0, 3)).toEqual(["initialize", "notifications/initialized", "tools/call"]);
  });

  it("rides the identity envelope and secret headers onto the transport", async () => {
    const peer = await mcpConnect(mcpUrl, {
      "x-guild-org": "org-1",
      "x-guild-caller": "caller-1",
      "x-guild-acting-as": "member@example.test",
      "x-guild-secret-api_key": "sekret",
    });
    await peer.callTool("echo", { text: "hi" });
    expect(seen.headers["x-guild-org"]).toBe("org-1");
    expect(seen.headers["x-guild-acting-as"]).toBe("member@example.test");
    expect(seen.headers["x-guild-secret-api_key"]).toBe("sekret");
    expect(seen.calls.at(-1)).toEqual({ tool: "echo", args: { text: "hi" } });
  });

  it("maps isError to the result contract, never a thrown transport error", async () => {
    const peer = await mcpConnect(mcpUrl, {});
    const result = await peer.callTool("fail_tool", {});
    expect(result.isError).toBe(true);
    expect(result.content).toBe("boom");
  });

  it("callPlugin sends the organization tool and re-resolved identity through agentgateway", async () => {
    const resolved: string[][] = [];
    const source: PluginSecretSource = {
      config: { mcpGateway: new URL(mcpUrl).origin },
      integrationSecrets: {
        names: async () => ["api_key"],
        resolve: async (_org, _slug, names) => {
          resolved.push(names);
          return [["api_key", "sekret"]];
        },
      },
      masterKey: () => Buffer.alloc(32, 7),
    };
    const spec = {
      name: "echo",
      description: "Echo",
      input_schema: { type: "object" },
    } as unknown as IntegrationToolSpec;
    const turn: IntegrationTurn = {
      executor: "mcp",
      slug: "test-mcp",
      kind: "test-mcp",
      description: "test",
      guide: null,
      tools: [{ spec, class: "read", raw: "echo" }],
      rowConfig: { mcp: { url: "https://remote.example.test/mcp" } },
      secretNames: ["api_key"],
      identityKey: "test-mcp",
    };
    const identity: IntegrationCallIdentity = {
      orgId: "org-1",
      callerId: "caller-1",
      callId: "call-1",
      actingAs: "member@example.test",
    };
    const out = await callPlugin({ ...source, ...NO_REGISTRY }, turn, "echo", { text: "hi" }, identity);
    expect(seen.path).toMatch(/^\/connectors\/[a-f0-9]{64}$/);
    expect(out.content).toBe('echo:{"text":"hi"}');
    expect(out.meta).toBeUndefined();
    // Secrets were re-resolved at call time (snapshots never carry values).
    expect(resolved).toEqual([["api_key"]]);
    expect(seen.headers["x-guild-caller"]).toBe("caller-1");
    expect(seen.headers["x-guild-call-id"]).toBe("call-1");

    const search = await callPlugin({ ...source, ...NO_REGISTRY }, { ...turn, slug: "searxng", kind: "searxng" },
      "web_search", { query: "fixture", count: 1 }, identity);
    expect(seen.calls.at(-1)).toEqual({ tool: "web_search", args: { query: "fixture", count: 1 } });
    expect(search).toEqual({
      content: "1. Fixture result\nhttps://example.test/source\nA source snippet\n\n",
      meta: { card: "web", kind: "search", sources: [{ url: "https://example.test/source" }], truncated: false },
    });
  });
});
