// Shared file-type classification, CSV/TSV parsing, and status presentation
// helpers for Space views.

import type { DocumentStatus, SpaceDocument, SpaceDocumentVersion } from "../../lib/api/spaces";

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

export interface ActiveVersionMetadata {
  filename: string;
  content_type: string;
  file_ext: string;
  is_markdown: boolean;
}

function normalizedMimeType(contentType: string | null | undefined): string {
  return (contentType ?? "").split(";", 1)[0].trim().toLowerCase();
}

export function normalizedExt(doc: Pick<SpaceDocument, "file_ext" | "filename">): string {
  const fromField = (doc.file_ext ?? "").trim().replace(/^\./, "").toLowerCase();
  if (fromField) return fromField;
  const idx = doc.filename.lastIndexOf(".");
  return idx >= 0 ? doc.filename.slice(idx + 1).toLowerCase() : "";
}

/**
 * Resolves the effective file metadata for the currently viewed version of a
 * document. When previewing a historical version whose file format differs from
 * the latest version (for example, a CSV later replaced with a PDF), file
 * classification and raw-text loading use the selected version's metadata.
 */
export function resolveActiveVersionMetadata(
  doc: Pick<SpaceDocument, "filename" | "content_type" | "file_ext" | "is_markdown">,
  activeVersion: Pick<SpaceDocumentVersion, "filename" | "content_type"> | null | undefined,
  isHistoricalVersion: boolean,
): ActiveVersionMetadata {
  if (!isHistoricalVersion || !activeVersion) {
    return {
      filename: doc.filename,
      content_type: doc.content_type,
      file_ext: normalizedExt(doc),
      is_markdown: doc.is_markdown,
    };
  }

  const filename = activeVersion.filename || doc.filename;
  const contentType = activeVersion.content_type || doc.content_type;
  const fileExt = normalizedExt({ file_ext: "", filename });
  const ct = normalizedMimeType(contentType);
  const isMarkdown = MARKDOWN_EXTS.has(fileExt) || ct === "text/markdown";

  return {
    filename,
    content_type: contentType,
    file_ext: fileExt,
    is_markdown: isMarkdown,
  };
}

export function classifyDocument(
  doc: Pick<SpaceDocument, "is_markdown" | "file_ext" | "filename" | "content_type">,
): DocumentKind {
  const ext = normalizedExt(doc);
  const ct = normalizedMimeType(doc.content_type);
  if (doc.is_markdown || MARKDOWN_EXTS.has(ext) || ct === "text/markdown") return "markdown";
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

export function isDelimitedFile(doc: Pick<SpaceDocument, "file_ext" | "filename" | "content_type">): boolean {
  const ext = normalizedExt(doc);
  const ct = normalizedMimeType(doc.content_type);
  return DELIMITED_EXTS.has(ext) || ct === "text/csv" || ct === "text/tab-separated-values";
}

export function isReadmeDocument(doc: Pick<SpaceDocument, "is_markdown" | "file_ext" | "filename" | "title">): boolean {
  const ext = normalizedExt(doc);
  if (!doc.is_markdown && !MARKDOWN_EXTS.has(ext)) return false;
  const base = doc.filename.trim().toLowerCase();
  const title = doc.title.trim().toLowerCase();
  return (
    base === "readme.md" || base === "index.md" || title === "readme" || title === "readme.md" || title === "index"
  );
}

export function fileExtBadgeLabel(doc: Pick<SpaceDocument, "is_markdown" | "file_ext" | "filename">): string {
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
    case "converting":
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

/**
 * Deterministic O(N) state-machine stripper that removes HTML comments
 * (including nested `<!-- ... -->` sequences), `<...>` tags (respecting quoted
 * attributes), and any remaining bare `<` / `>` characters without regex
 * multi-character sanitization.
 */
export function stripHtmlToPlainText(input: string, replacement = ""): string {
  if (!input.includes("<") && !input.includes(">")) return input;
  let out = "";
  let i = 0;
  const len = input.length;

  while (i < len) {
    if (input.startsWith("<!--", i)) {
      let depth = 1;
      i += 4;
      while (i < len && depth > 0) {
        if (input.startsWith("<!--", i)) {
          depth += 1;
          i += 4;
        } else if (input.startsWith("-->", i)) {
          depth -= 1;
          i += 3;
        } else {
          i += 1;
        }
      }
      if (replacement) out += replacement;
      continue;
    }

    const ch = input[i];
    if (ch === "<") {
      i += 1;
      let quote: "'" | '"' | null = null;
      while (i < len) {
        const c = input[i];
        if (quote !== null) {
          if (c === quote) quote = null;
        } else if (c === "'" || c === '"') {
          quote = c;
        } else if (c === ">") {
          i += 1;
          break;
        }
        i += 1;
      }
      if (replacement) out += replacement;
      continue;
    }

    if (ch === ">") {
      i += 1;
      continue;
    }

    out += ch;
    i += 1;
  }

  return out;
}

/** Strips HTML comments/tags from plain-text search snippets defensively. */
export function stripSnippetHtml(text: string): string {
  return stripHtmlToPlainText(text, "").trim();
}

function normalizeMatchText(s: string): string {
  return stripHtmlToPlainText(s, " ")
    .replace(/```[^\n]*\n?/g, " ")
    .replace(/\[([^\]]+)\]\([^)]+\)/g, "$1")
    .replace(/[#*_~`>|]/g, " ")
    .toLowerCase()
    .replace(/[^\p{L}\p{N}]+/gu, " ")
    .trim();
}

function significantWords(norm: string): Set<string> {
  const out = new Set<string>();
  for (const w of norm.split(" ")) {
    if (w.length >= 3) out.add(w);
  }
  return out;
}

/**
 * Highlights rendered blocks matching a cited chunk inline inside a document
 * container (TipTap view mode or ProgressiveMarkdown) and scrolls the first
 * highlighted block smoothly into view. Returns a cleanup function.
 */
export function applyInlineCitationHighlight(
  container: HTMLElement,
  citedContent: string | null | undefined,
): () => void {
  const prev = container.querySelectorAll(".guild-cited-block");
  for (const el of prev) el.classList.remove("guild-cited-block");

  if (!citedContent?.trim()) return () => {};

  const normCited = normalizeMatchText(citedContent);
  if (normCited.length < 4) return () => {};

  const citedLines = citedContent
    .split(/\n+/)
    .map((ln) => normalizeMatchText(ln))
    .filter((ln) => ln.length >= 8);
  const citedWords = significantWords(normCited);

  // Also capture 6-word head/tail boundary phrases for mid-paragraph chunk boundaries.
  const allWords = normCited.split(" ");
  const citedHead = allWords.length >= 6 ? allWords.slice(0, 6).join(" ") : "";
  const citedTail = allWords.length >= 6 ? allWords.slice(-6).join(" ") : "";

  const candidates = Array.from(
    container.querySelectorAll<HTMLElement>("p, h1, h2, h3, h4, h5, h6, li, blockquote, pre, tr"),
  );
  const matched: HTMLElement[] = [];

  for (const el of candidates) {
    // Avoid double-highlighting nested block parents (e.g., blockquote wrapping p).
    if (el.tagName === "BLOCKQUOTE" && el.querySelector("p")) continue;
    if (el.tagName === "LI" && el.querySelector("p")) continue;

    const normEl = normalizeMatchText(el.textContent ?? "");
    if (normEl.length < 4) continue;

    let hit = false;
    if (normEl.length >= 8 && normCited.includes(normEl)) {
      hit = true;
    } else if (citedLines.some((ln) => ln.length >= 12 && normEl.includes(ln))) {
      hit = true;
    } else if (
      (citedHead.length >= 24 && normEl.includes(citedHead)) ||
      (citedTail.length >= 24 && normEl.includes(citedTail))
    ) {
      hit = true;
    } else {
      const elWords = significantWords(normEl);
      if (elWords.size >= 4 && citedWords.size > 0) {
        let overlap = 0;
        for (const w of elWords) {
          if (citedWords.has(w)) overlap++;
        }
        if (overlap / elWords.size >= 0.65) hit = true;
      }
    }

    if (hit) {
      el.classList.add("guild-cited-block");
      matched.push(el);
    }
  }

  if (matched.length > 0) {
    requestAnimationFrame(() => {
      matched[0].scrollIntoView({ behavior: "smooth", block: "center" });
    });
  }

  return () => {
    for (const el of matched) el.classList.remove("guild-cited-block");
  };
}
