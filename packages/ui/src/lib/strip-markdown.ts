/**
 * Strip common Markdown / inline code formatting for single-line plain-text previews
 * (subagent summaries, thread/chat snippets, run previews, search excerpts).
 */
export function stripMarkdown(input: string | null | undefined): string {
  if (!input) return "";
  let text = input;

  // Fenced code blocks: keep inner content, drop fence markers & optional language tag on the opening line.
  text = text.replace(/```(?:[ \t]*[A-Za-z0-9_+.-]+[ \t]*)?\r?\n([\s\S]*?)```/g, " $1 ");
  text = text.replace(/```([\s\S]*?)```/g, " $1 ");
  text = text.replace(/~~~(?:[ \t]*[A-Za-z0-9_+.-]+[ \t]*)?\r?\n([\s\S]*?)~~~/g, " $1 ");
  text = text.replace(/~~~([\s\S]*?)~~~/g, " $1 ");
  // Unclosed trailing fence markers (when server already truncated a summary mid-block).
  text = text.replace(/```[A-Za-z0-9_+.-]*(?=\r?\n|$)/g, " ");
  text = text.replace(/```/g, " ");
  text = text.replace(/~~~[A-Za-z0-9_+.-]*(?=\r?\n|$)/g, " ");
  text = text.replace(/~~~/g, " ");

  // Images ![alt](url) -> alt, Links [label](url) -> label.
  text = text.replace(/!\[([^\]]*)\]\([^)]*\)/g, "$1");
  text = text.replace(/\[([^\]]+)\]\([^)]*\)/g, "$1");
  text = text.replace(/\[([^\]]+)\]\[[^\]]*\]/g, "$1");

  // Inline code `foo` -> foo (also handle stray unmatched backticks).
  text = text.replace(/`([^`]+)`/g, "$1");
  text = text.replace(/`/g, "");

  // Headings, blockquotes, horizontal rules, and list markers at line starts.
  text = text.replace(/^\s{0,3}#{1,6}\s+/gm, "");
  text = text.replace(/^\s{0,3}>\s?/gm, "");
  text = text.replace(/^\s{0,3}(?:[-*_]\s*){3,}$/gm, " ");
  text = text.replace(/^\s*[-*+]\s+/gm, "");
  text = text.replace(/^\s*\d+\.\s+/gm, "");

  // Markdown table pipes.
  text = text.replace(/^\s*\|?(?:\s*:?-+:?\s*\|)+\s*$/gm, " ");
  text = text.replace(/\|/g, " ");

  // Emphasis & strikethrough markers (run twice to unwrap nested ***bold italic***).
  for (let i = 0; i < 2; i++) {
    text = text.replace(/(\*\*|__|~~)(?=\S)([\s\S]*?\S)\1/g, "$2");
    text = text.replace(/(^|[^\w])\*(?=\S)([^*\n]*?\S)\*(?=[^\w]|$)/g, "$1$2");
    text = text.replace(/(^|[^\w])_(?=\S)([^_\n]*?\S)_(?=[^\w]|$)/g, "$1$2");
  }
  // Clean any leftover unmatched bold/strike markers left by mid-string truncation.
  text = text.replace(/\*\*|__|~~/g, "");

  // Collapse whitespace & newlines to a clean single-line preview.
  return text.replace(/\s+/g, " ").trim();
}
