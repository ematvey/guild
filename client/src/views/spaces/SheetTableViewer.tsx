// Clean interactive table viewer for CSV/TSV files and multi-sheet Excel/ODS
// spreadsheets parsed from extracted Markdown (`<!-- sheet: Name -->` or `## SheetName`).

import { useEffect, useMemo, useState } from "react";
import { Download01Icon, FileCodeIcon, TableIcon, Upload01Icon, Xls01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { FadeText } from "@guild/ui/components/fade-text";
import { SkeletonRows, SkeletonText } from "@guild/ui/components/skeleton";
import { Spinner } from "@guild/ui/components/spinner";
import { formatBytes } from "../../lib/format";
import { parseDelimitedTable } from "./file-helpers";
import { ProgressiveMarkdown } from "./ProgressiveMarkdown";

export interface ParsedSheet {
  name: string;
  rows: string[][] | null;
  truncated: boolean;
  markdown: string;
}

const SHEET_COMMENT_RE = /^\s*<!--\s*sheet\s*:\s*(.+?)\s*-->\s*$/i;
const PAGE_COMMENT_RE = /^\s*<!--\s*page\s*:\s*\d+\s*-->\s*$/i;
const H2_HEADING_RE = /^##\s+(.+?)\s*#*$/;
const TABLE_SEP_RE = /^\s*\|?(?:\s*:?-+:?\s*\|)+\s*:?-+:?\s*\|?\s*$/;

function splitPipeRow(line: string): string[] {
  let trimmed = line.trim();
  if (trimmed.startsWith("|")) trimmed = trimmed.slice(1);
  if (trimmed.endsWith("|")) trimmed = trimmed.slice(0, -1);
  const cells: string[] = [];
  let cur = "";
  for (let i = 0; i < trimmed.length; i++) {
    if (trimmed[i] === "\\" && trimmed[i + 1] === "|") {
      cur += "|";
      i++;
    } else if (trimmed[i] === "|") {
      cells.push(cur.trim());
      cur = "";
    } else {
      cur += trimmed[i];
    }
  }
  cells.push(cur.trim());
  return cells;
}

export function extractFirstMarkdownTable(
  markdown: string,
  maxRows = 500,
): { headers: string[]; rows: string[][]; truncated: boolean } | null {
  const lines = markdown.split(/\r?\n/);
  for (let i = 0; i < lines.length - 1; i++) {
    const headerLine = lines[i].trim();
    const sepLine = lines[i + 1].trim();
    if (!headerLine.includes("|") || !TABLE_SEP_RE.test(sepLine)) continue;

    const headers = splitPipeRow(headerLine);
    const rows: string[][] = [];
    let truncated = false;
    for (let j = i + 2; j < lines.length; j++) {
      const rowLine = lines[j].trim();
      if (!rowLine?.includes("|")) break;
      if (rows.length >= maxRows) {
        truncated = true;
        break;
      }
      rows.push(splitPipeRow(rowLine));
    }
    return { headers, rows, truncated };
  }
  return null;
}

/** Splits extracted spreadsheet Markdown into named sheets (`<!-- sheet: Name -->` or `## Name`). */
export function parseMarkdownSheets(markdown: string): ParsedSheet[] {
  const trimmed = markdown.trim();
  if (!trimmed) return [];

  const lines = trimmed.split(/\r?\n/);
  const rawSections: { name: string; lines: string[] }[] = [];
  let current: { name: string; lines: string[] } | null = null;
  let pendingCommentName: string | null = null;

  for (const line of lines) {
    if (PAGE_COMMENT_RE.test(line)) continue;

    const sheetMatch = SHEET_COMMENT_RE.exec(line);
    if (sheetMatch) {
      const name = sheetMatch[1].trim();
      if (name) {
        if (current) rawSections.push(current);
        current = { name, lines: [] };
        pendingCommentName = name;
        continue;
      }
    }

    const h2Match = H2_HEADING_RE.exec(line);
    if (h2Match) {
      const heading = h2Match[1].trim();
      // If we just saw a `<!-- sheet: Name -->` with the same name right above, don't create a duplicate sheet.
      if (pendingCommentName && current?.lines.every((l) => l.trim() === "")) {
        if (!current.name) current.name = heading;
        pendingCommentName = null;
        continue;
      }
      if (current) rawSections.push(current);
      current = { name: heading || `Sheet ${rawSections.length + 1}`, lines: [] };
      pendingCommentName = null;
      continue;
    }

    if (line.trim() !== "") pendingCommentName = null;
    if (!current) {
      current = { name: "Sheet 1", lines: [] };
    }
    current.lines.push(line);
  }

  if (current) rawSections.push(current);

  const nonEmpty = rawSections.filter((s) => s.lines.some((l) => l.trim() !== ""));
  if (nonEmpty.length === 0) return [];

  return nonEmpty.map((sec) => {
    const md = sec.lines.join("\n").trim();
    const parsed = extractFirstMarkdownTable(md);
    return {
      name: sec.name,
      rows: parsed ? [parsed.headers, ...parsed.rows] : null,
      truncated: parsed?.truncated ?? false,
      markdown: md,
    };
  });
}

function DataGrid({ rows, truncated }: { rows: string[][]; truncated?: boolean }) {
  const header = rows[0] ?? [];
  const body = rows.slice(1);
  const colCount = Math.max(header.length, ...body.map((r) => r.length));

  return (
    <div className="space-y-2">
      <div data-scrollable className="overflow-auto rounded-xl border border-border bg-card shadow-2xs">
        <table className="w-full border-collapse text-sm">
          <thead className="sticky top-0 z-10 bg-muted/70 backdrop-blur-xs">
            <tr className="border-b border-border">
              <th className="w-10 select-none border-r border-border/70 px-2.5 py-2 text-right font-mono text-sm font-normal text-muted-foreground">
                #
              </th>
              {Array.from({ length: colCount }).map((_, idx) => (
                <th
                  key={idx}
                  className="whitespace-nowrap border-r border-border/50 px-3 py-2 text-left font-semibold text-foreground last:border-r-0"
                >
                  {header[idx] ?? ""}
                </th>
              ))}
            </tr>
          </thead>
          <tbody className="divide-y divide-border/70">
            {body.map((row, rIdx) => (
              <tr key={rIdx} className="transition-colors odd:bg-background even:bg-muted/15 hover:bg-accent/40">
                <td className="select-none border-r border-border/70 px-2.5 py-1.5 text-right font-mono text-sm tabular-nums text-muted-foreground">
                  {rIdx + 1}
                </td>
                {Array.from({ length: colCount }).map((_, cIdx) => (
                  <td
                    key={cIdx}
                    className="max-w-xs border-r border-border/40 px-3 py-1.5 align-top text-foreground last:border-r-0"
                  >
                    {row[cIdx] ?? ""}
                  </td>
                ))}
              </tr>
            ))}
          </tbody>
        </table>
      </div>
      {truncated && (
        <p className="text-right text-sm text-muted-foreground">
          Showing first 500 rows. Download the original file to inspect all rows.
        </p>
      )}
    </div>
  );
}

export interface SheetTableViewerProps {
  filename: string;
  sizeBytes: number;
  versionNum: number;
  isDelimited: boolean;
  delimiter: "," | "\t";
  rawText: string | null;
  extractedMarkdown: string;
  isIndexing: boolean;
  canEdit: boolean;
  replacing: boolean;
  onDownload: () => void;
  onReplace: () => void;
}

export function SheetTableViewer({
  filename,
  sizeBytes,
  versionNum,
  isDelimited,
  delimiter,
  rawText,
  extractedMarkdown,
  isIndexing,
  canEdit,
  replacing,
  onDownload,
  onReplace,
}: SheetTableViewerProps) {
  const [showRaw, setShowRaw] = useState(false);
  const [activeSheetIdx, setActiveSheetIdx] = useState(0);

  const delimitedParsed = useMemo(() => {
    if (!isDelimited || rawText === null) return null;
    return parseDelimitedTable(rawText, delimiter);
  }, [isDelimited, rawText, delimiter]);

  const sheets = useMemo(() => {
    if (isDelimited) return [];
    return parseMarkdownSheets(extractedMarkdown);
  }, [isDelimited, extractedMarkdown]);

  useEffect(() => {
    setActiveSheetIdx(0);
    setShowRaw(false);
  }, [filename, versionNum]);

  const activeSheet = sheets[activeSheetIdx] ?? sheets[0] ?? null;

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      {/* Discreet original file & sheet tabs bar */}
      <div className="flex shrink-0 flex-wrap items-center justify-between gap-2 border-b border-border/70 bg-muted/15 px-4 py-2 sm:px-8">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Icon icon={Xls01Icon} className="size-3.5 shrink-0 text-muted-foreground" />
          <FadeText className="text-sm font-medium text-foreground">{filename}</FadeText>
          <span className="text-sm text-muted-foreground">
            ({formatBytes(sizeBytes)} · v{versionNum})
          </span>
        </div>

        <div className="flex shrink-0 flex-wrap items-center gap-1.5">
          {isDelimited && (
            <div className="mr-1 inline-flex items-center rounded-md border border-border bg-background p-0.5">
              <button
                type="button"
                onClick={() => setShowRaw(false)}
                className={`inline-flex items-center gap-1 rounded px-2 py-0.5 text-sm font-medium transition-colors ${
                  !showRaw ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <Icon icon={TableIcon} className="size-3" />
                Table
              </button>
              <button
                type="button"
                onClick={() => setShowRaw(true)}
                className={`inline-flex items-center gap-1 rounded px-2 py-0.5 text-sm font-medium transition-colors ${
                  showRaw ? "bg-secondary text-foreground" : "text-muted-foreground hover:text-foreground"
                }`}
              >
                <Icon icon={FileCodeIcon} className="size-3" />
                Raw
              </button>
            </div>
          )}
          <Button type="button" variant="ghost" size="sm" className="h-7 gap-1 px-2 text-sm" onClick={onDownload}>
            <Icon icon={Download01Icon} className="size-3.5" />
            Download
          </Button>
          {canEdit && (
            <Button
              type="button"
              variant="ghost"
              size="sm"
              className="h-7 gap-1 px-2 text-sm"
              disabled={replacing}
              onClick={onReplace}
            >
              {replacing ? <Spinner className="size-3.5" /> : <Icon icon={Upload01Icon} className="size-3.5" />}
              Replace
            </Button>
          )}
        </div>
      </div>

      {/* Multi-sheet tabs for Excel / ODS */}
      {!isDelimited && sheets.length > 1 && (
        <div
          data-scrollable
          className="flex shrink-0 items-center gap-1 overflow-x-auto border-b border-border/70 bg-background px-4 py-1.5 sm:px-8"
        >
          {sheets.map((sheet, idx) => {
            const active = idx === activeSheetIdx;
            return (
              <button
                key={`${sheet.name}-${idx}`}
                type="button"
                onClick={() => setActiveSheetIdx(idx)}
                className={`shrink-0 rounded-md px-2.5 py-1 text-sm font-medium transition-colors ${
                  active
                    ? "bg-secondary text-foreground"
                    : "text-muted-foreground hover:bg-accent/60 hover:text-foreground"
                }`}
              >
                {sheet.name}
              </button>
            );
          })}
        </div>
      )}

      {/* Table / Sheet Canvas */}
      <div data-scrollable className="min-h-0 flex-1 overflow-auto px-4 py-5 sm:px-8 sm:py-6">
        {isDelimited ? (
          showRaw ? (
            rawText !== null ? (
              <pre
                data-scrollable
                className="overflow-x-auto rounded-xl border border-border bg-muted/25 p-4 font-mono text-sm leading-relaxed text-foreground"
              >
                {rawText}
              </pre>
            ) : (
              <div className="rounded-xl border border-border bg-muted/25 p-4">
                <SkeletonText lines={6} />
              </div>
            )
          ) : delimitedParsed && delimitedParsed.rows.length > 0 ? (
            <DataGrid rows={delimitedParsed.rows} truncated={delimitedParsed.truncated} />
          ) : rawText !== null ? (
            <div className="rounded-xl border border-dashed border-border p-8 text-center text-sm text-muted-foreground">
              This table is empty.
            </div>
          ) : (
            <div className="overflow-hidden rounded-xl border border-border bg-card">
              <SkeletonRows rows={6} />
            </div>
          )
        ) : activeSheet ? (
          activeSheet.rows && activeSheet.rows.length > 0 ? (
            <DataGrid rows={activeSheet.rows} truncated={activeSheet.truncated} />
          ) : (
            <div className="mx-auto max-w-4xl">
              <ProgressiveMarkdown content={activeSheet.markdown} />
            </div>
          )
        ) : extractedMarkdown.trim() ? (
          <div className="mx-auto max-w-4xl">
            <ProgressiveMarkdown content={extractedMarkdown} />
          </div>
        ) : (
          <div className="mx-auto max-w-md rounded-xl border border-dashed border-border p-8 text-center">
            <p className="text-sm text-muted-foreground">
              {isIndexing
                ? "Extracting spreadsheet sheets for preview and search…"
                : "Spreadsheet preview unavailable. Download the original file to view it locally."}
            </p>
          </div>
        )}
      </div>
    </div>
  );
}
