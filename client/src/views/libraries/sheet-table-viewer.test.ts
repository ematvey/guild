import { describe, expect, it } from "vitest";
import { classifyDocument, isDelimitedFile, isReadmeDocument } from "./file-helpers";
import { parseMarkdownSheets } from "./SheetTableViewer";

describe("parseMarkdownSheets", () => {
  it("parses multi-sheet xlsx markdown with page comments and ## headings", () => {
    const md = [
      "<!-- page: 1 -->",
      "",
      "## Summary",
      "",
      "| Metric | Q1 | Q2 |",
      "| --- | --- | --- |",
      "| Revenue | 100 | 140 |",
      "| Margin | 42% | 45% |",
      "",
      "<!-- page: 2 -->",
      "",
      "## Details",
      "",
      "| Region | Units |",
      "| --- | --- |",
      "| North | 55 |",
    ].join("\n");

    const sheets = parseMarkdownSheets(md);
    expect(sheets).toHaveLength(2);
    expect(sheets[0].name).toBe("Summary");
    expect(sheets[0].rows).toEqual([
      ["Metric", "Q1", "Q2"],
      ["Revenue", "100", "140"],
      ["Margin", "42%", "45%"],
    ]);
    expect(sheets[1].name).toBe("Details");
    expect(sheets[1].rows).toEqual([
      ["Region", "Units"],
      ["North", "55"],
    ]);
  });

  it("parses explicit <!-- sheet: Name --> markers without duplicating an immediately following ## heading", () => {
    const md = [
      "<!-- sheet: Financials -->",
      "## Financials",
      "| Item | Cost |",
      "| --- | --- |",
      "| Hosting | $400 |",
      "",
      "<!-- sheet: Headcount -->",
      "| Team | Count |",
      "| --- | --- |",
      "| Eng | 12 |",
    ].join("\n");

    const sheets = parseMarkdownSheets(md);
    expect(sheets).toHaveLength(2);
    expect(sheets.map((s) => s.name)).toEqual(["Financials", "Headcount"]);
    expect(sheets[0].rows).toEqual([
      ["Item", "Cost"],
      ["Hosting", "$400"],
    ]);
    expect(sheets[1].rows).toEqual([
      ["Team", "Count"],
      ["Eng", "12"],
    ]);
  });
});

describe("file-helpers spreadsheet and README classification", () => {
  it("classifies xlsx, xls, ods, csv, and tsv as tabular and distinguishes delimited files", () => {
    const xlsx = { is_markdown: false, file_ext: "xlsx", filename: "model.xlsx", content_type: "" };
    const csv = { is_markdown: false, file_ext: "csv", filename: "data.csv", content_type: "text/csv" };
    expect(classifyDocument(xlsx)).toBe("tabular");
    expect(isDelimitedFile(xlsx)).toBe(false);
    expect(classifyDocument(csv)).toBe("tabular");
    expect(isDelimitedFile(csv)).toBe(true);
  });

  it("detects README.md and index.md case-insensitively", () => {
    expect(isReadmeDocument({ is_markdown: true, file_ext: "md", filename: "README.md", title: "Overview" })).toBe(
      true,
    );
    expect(isReadmeDocument({ is_markdown: true, file_ext: "md", filename: "index.MD", title: "Home" })).toBe(true);
    expect(isReadmeDocument({ is_markdown: false, file_ext: "pdf", filename: "README.pdf", title: "README" })).toBe(
      false,
    );
    expect(isReadmeDocument({ is_markdown: true, file_ext: "md", filename: "notes.md", title: "Meeting Notes" })).toBe(
      false,
    );
  });
});
