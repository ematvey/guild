// Pure helpers for keeping a Markdown document's top-level `# Title` H1 in sync
// with the document's metadata title inside the single unified editor canvas.

/** Ensures a Markdown document begins with a top-level `# Title` heading so the
 *  document title lives inline inside the single TipTap canvas without duplication. */
export function ensureMarkdownTitleHeading(markdown: string, fallbackTitle: string): string {
  const trimmedStart = markdown.replace(/^\s+/, "");
  if (/^#\s+/.test(trimmedStart) || /^#(?:\r?\n|$)/.test(trimmedStart)) {
    return markdown;
  }
  const cleanTitle = fallbackTitle.trim();
  const heading = cleanTitle && cleanTitle.toLowerCase() !== "untitled" ? `# ${cleanTitle}` : "# ";
  if (!trimmedStart) {
    return `${heading}\n\n`;
  }
  return `${heading}\n\n${markdown}`;
}

/** Extracts the document title from the first `# H1` heading (or first non-empty line)
 *  of a Markdown document so edits to the inline canvas heading stay in sync with metadata. */
export function extractTitleFromMarkdown(markdown: string, fallback: string): string {
  let inFence = false;
  let firstLineFallback = "";
  for (const rawLine of markdown.split(/\r?\n/)) {
    const line = rawLine.trim();
    if (/^(?:```|~~~)/.test(line)) {
      inFence = !inFence;
      continue;
    }
    if (inFence || !line) continue;
    const h1 = /^#\s+(.+?)\s*#*$/.exec(line);
    if (h1) {
      const cleaned = h1[1]
        .replace(/\[([^\]]+)\]\([^)]+\)/g, "$1")
        .replace(/[`*_~]/g, "")
        .trim();
      if (cleaned) return cleaned.slice(0, 240);
    }
    if (!firstLineFallback && !/^#{1,6}$/.test(line)) {
      firstLineFallback = line
        .replace(/^#{1,6}\s+/, "")
        .replace(/\[([^\]]+)\]\([^)]+\)/g, "$1")
        .replace(/[`*_~]/g, "")
        .trim()
        .slice(0, 120);
    }
  }
  return firstLineFallback || fallback.trim() || "Untitled";
}
