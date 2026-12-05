// Download headers: the name the user sees survives any script, and the
// preview path asks for rendering instead of saving.

import { Readable } from "node:stream";
import { buildTurnText } from "../chats/turn-text.js";
import { describe, expect, it } from "vitest";
import { contentDisposition } from "../platform/domain/mime.js";
import { safeFilename } from "../platform/store/attachments.js";

describe("contentDisposition", () => {
  it("carries a non-ASCII name in the RFC 5987 form", () => {
    const value = contentDisposition("Отчет.html");
    expect(value.startsWith("attachment; filename=")).toBe(true);
    expect(value).toContain(`filename*=UTF-8''${encodeURIComponent("Отчет.html")}`);
    // The ASCII fallback stays header-safe.
    expect(value).toMatch(/^[\x20-\x7e]+$/);
  });

  it("asks for rendering in inline mode", () => {
    expect(contentDisposition("report.html", "inline").startsWith("inline;")).toBe(true);
  });

  it("escapes quotes and backslashes in the fallback", () => {
    expect(contentDisposition('a"b\\c.txt')).not.toContain('filename="a"b');
  });
});

describe("safeFilename", () => {
  it("keeps letters of any script", () => {
    expect(safeFilename("Отчет.html")).toBe("Отчет.html");
    expect(safeFilename("报告.pdf")).toBe("报告.pdf");
  });

  it("still refuses a path or an empty name", () => {
    expect(safeFilename("a/b.html")).toBe("a_b.html");
    expect(safeFilename("../etc/passwd")).toBeNull(); // leading dot
    expect(safeFilename("x/../y.html")).toBe("x_.._y.html");
    expect(safeFilename("...")).toBeNull();
  });
});

describe("attachment document prefixes", () => {
  it("stops reading once the Turn budget is exhausted and keeps the attachment chips", async () => {
    const read: string[] = [];
    let consumed = 0;
    const rows = Array.from({ length: 5 }, (_, index) => ({
      id: String(index), org_id: "org", chat_id: "chat", author_id: "member",
      author_kind: "member" as const, event_id: null, source_path: null,
      filename: `file-${index}.txt`, content_type: "text/plain", size_bytes: 400_000,
      object_key: `file-${index}`, created_at: "",
    }));
    const bytes = Buffer.from("é".repeat(80_001));
    const result = await buildTurnText({
      async get() { throw new Error("an entire document must not be buffered"); },
      async getStream(key) {
        read.push(key);
        async function* chunks() {
          yield bytes.subarray(0, 1);
          yield bytes.subarray(1);
          consumed++;
          yield Buffer.from("beyond the prefix");
        }
        return Object.assign(Readable.from([]), { [Symbol.asyncIterator]: chunks });
      },
    }, "org", rows.map(row => row.id), rows);
    expect(result.chips).toHaveLength(5);
    expect(read).toHaveLength(4);
    expect(consumed).toBe(0);
    expect(result.inline).toContain("é".repeat(80_000) + "\n…[truncated]");
    expect(result.inline).not.toContain("�");
    expect(result.inline).toContain("[Attachment: file-4.txt (text/plain, 400000 bytes) — original bytes available through hosted file transfer]");
  });
});
