// Shared file-type classification, CSV/TSV parsing, and status presentation
// helpers for Library views.

import type { DocumentStatus, LibraryDocument } from "../../lib/api/libraries";

export type DocumentKind = "markdown" | "pdf" | "image" | "tabular" | "code" | "office";

const IMAGE_EXTS = new Set(["png", "jpg", "jpeg", "gif", "webp", "svg", "bmp", "avif"]);
const DELIMITED_EXTS = new Set(["csv", "tsv"]);
const SPREADSHEET_EXTS = new Set(["xlsx", "xls", "ods"]);
const TABULAR_EXTS = new Set([...DELIMITED_EXTS, ...SPREADSHEET_EXTS]);
const CODE_EXTS = new Set([
  "txt",
  "json",
  "yaml",
  "yml",
  "toml",
  "xml",
  "html",
  "htm",
  "css",
  "scss",
  "js",
  "jsx",
  "ts",
  "tsx",
  "mjs",
  "cjs",
  "py",
  "go",
  "rs",
  "java",
  "kt",
  "rb",
  "php",
  "c",
  "h",
  "cpp",
  "hpp",
  "cs",
  "swift",
  "sh",
  "bash",
  "zsh",
  "sql",
  "ini",
  "env",
  "log",
  "diff",
  "patch",
]);
const MARKDOWN_EXTS = new Set(["md", "markdown", "mdx"]);

export function normalizedExt(doc: Pick<LibraryDocument, "file_ext" | "filename">): string {
  const fromField = (doc.file_ext ?? "").trim().replace(/^\./, "").toLowerCase();
  if (fromField) return fromField;
  const idx = doc.filename.lastIndexOf(".");
  return idx >= 0 ? doc.filename.slice(idx + 1).toLowerCase() : "";
}

export function classifyDocument(
  doc: Pick<LibraryDocument, "is_markdown" | "file_ext" | "filename" | "content_type">,
): DocumentKind {
  const ext = normalizedExt(doc);
  const ct = (doc.content_type ?? "").toLowerCase();
  if (doc.is_markdown || MARKDOWN_EXTS.has(ext) || ct.startsWith("text/markdown")) return "markdown";
  if (ext === "pdf" || ct === "application/pdf") return "pdf";
  if (IMAGE_EXTS.has(ext) || ct.startsWith("image/")) return "image";
  if (
    TABULAR_EXTS.has(ext) ||
    ct === "text/csv" ||
    ct === "text/tab-separated-values" ||
    ct === "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet" ||
    ct === "application/vnd.ms-excel" ||
    ct === "application/vnd.oasis.opendocument.spreadsheet"
  ) {
    return "tabular";
  }
  if (CODE_EXTS.has(ext) || ct.startsWith("text/") || ct === "application/json" || ct.endsWith("+xml")) return "code";
  return "office";
}

export function isDelimitedFile(doc: Pick<LibraryDocument, "file_ext" | "filename" | "content_type">): boolean {
  const ext = normalizedExt(doc);
  const ct = (doc.content_type ?? "").toLowerCase();
  return DELIMITED_EXTS.has(ext) || ct === "text/csv" || ct === "text/tab-separated-values";
}

export function isReadmeDocument(
  doc: Pick<LibraryDocument, "is_markdown" | "file_ext" | "filename" | "title">,
): boolean {
  const ext = normalizedExt(doc);
  if (!doc.is_markdown && !MARKDOWN_EXTS.has(ext)) return false;
  const base = doc.filename.trim().toLowerCase();
  const title = doc.title.trim().toLowerCase();
  return (
    base === "readme.md" || base === "index.md" || title === "readme" || title === "readme.md" || title === "index"
  );
}

export function fileExtBadgeLabel(doc: Pick<LibraryDocument, "is_markdown" | "file_ext" | "filename">): string {
  const ext = normalizedExt(doc);
  if (ext) return ext.toUpperCase();
  return doc.is_markdown ? "MD" : "FILE";
}

export function isIndexingStatus(status: DocumentStatus): boolean {
  return status === "pending" || status === "converting" || status === "embedding";
}

export function statusLabel(status: DocumentStatus): string {
  switch (status) {
    case "pending":
      return "Queued…";
    case "converting":
      return "Converting…";
    case "embedding":
      return "Indexing…";
    case "ready":
      return "Indexed";
    case "failed":
      return "Failed";
  }
}

/** Parses RFC 4180 CSV or TSV text into a 2D array of cell strings (capped for UI responsiveness). */
export function parseDelimitedTable(
  text: string,
  delimiter: "," | "\t",
  maxRows = 500,
): { rows: string[][]; truncated: boolean } {
  const rows: string[][] = [];
  let row: string[] = [];
  let cell = "";
  let inQuotes = false;
  let truncated = false;

  for (let i = 0; i < text.length; i++) {
    const ch = text[i];
    if (inQuotes) {
      if (ch === '"') {
        if (text[i + 1] === '"') {
          cell += '"';
          i++;
        } else {
          inQuotes = false;
        }
      } else {
        cell += ch;
      }
      continue;
    }

    if (ch === '"') {
      inQuotes = true;
    } else if (ch === delimiter) {
      row.push(cell);
      cell = "";
    } else if (ch === "\r" || ch === "\n") {
      if (ch === "\r" && text[i + 1] === "\n") i++;
      row.push(cell);
      cell = "";
      if (row.some((c) => c !== "")) {
        rows.push(row);
        if (rows.length >= maxRows) {
          truncated = true;
          row = [];
          break;
        }
      }
      row = [];
    } else {
      cell += ch;
    }
  }

  if (!truncated && (cell !== "" || row.length > 0)) {
    row.push(cell);
    if (row.some((c) => c !== "")) rows.push(row);
  }

  return { rows, truncated };
}
