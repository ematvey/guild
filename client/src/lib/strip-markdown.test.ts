import { describe, expect, it } from "vitest";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";

describe("stripMarkdown", () => {
  it("returns empty string for null, undefined, and blank inputs", () => {
    expect(stripMarkdown(null)).toBe("");
    expect(stripMarkdown(undefined)).toBe("");
    expect(stripMarkdown("")).toBe("");
    expect(stripMarkdown("   \n\t  ")).toBe("");
  });

  it("strips the subagent command/stdout/stderr markdown summary cleanly", () => {
    const input = "**Command:** `python3 --version` **stdout:** ``` Python 3.11.2 ``` **stderr:** *(empty)*";
    expect(stripMarkdown(input)).toBe("Command: python3 --version stdout: Python 3.11.2 stderr: (empty)");
  });

  it("strips fenced code blocks with and without language tags", () => {
    expect(stripMarkdown("Result:\n```python\nprint('hi')\n```\nDone.")).toBe("Result: print('hi') Done.");
    expect(stripMarkdown("~~~\nfoo = 1\n~~~")).toBe("foo = 1");
    expect(stripMarkdown("~~~bash\necho ok\n~~~")).toBe("echo ok");
  });

  it("handles unclosed trailing fences from truncated summaries", () => {
    expect(stripMarkdown('Output:\n```json\n{"ok": true}')).toBe('Output: {"ok": true}');
    expect(stripMarkdown("Output: ``` Python 3.11.2")).toBe("Output: Python 3.11.2");
    expect(stripMarkdown("Trace:\n~~~sh\nexit 1")).toBe("Trace: exit 1");
    expect(stripMarkdown("Truncated ```python")).toBe("Truncated");
  });

  it("strips inline code and stray unmatched backticks", () => {
    expect(stripMarkdown("Run `npm test` and check `dist/app.js`")).toBe("Run npm test and check dist/app.js");
    expect(stripMarkdown("Unclosed `snippet here")).toBe("Unclosed snippet here");
  });

  it("strips bold, italic, nested emphasis, and strikethrough while preserving snake_case", () => {
    expect(stripMarkdown("**bold** and __also bold__")).toBe("bold and also bold");
    expect(stripMarkdown("*italic* and _also italic_")).toBe("italic and also italic");
    expect(stripMarkdown("***bold italic*** and ~~old~~")).toBe("bold italic and old");
    expect(stripMarkdown("Check *snake_case_var* and plain my_var_name")).toBe(
      "Check snake_case_var and plain my_var_name",
    );
    expect(stripMarkdown("Truncated **bold text")).toBe("Truncated bold text");
  });

  it("strips headings, blockquotes, horizontal rules, and list markers", () => {
    const md = [
      "# Summary",
      "### Details",
      "> Important note",
      "---",
      "- First item",
      "* Second item",
      "1. Step one",
      "2. Step two",
    ].join("\n");
    expect(stripMarkdown(md)).toBe("Summary Details Important note First item Second item Step one Step two");
  });

  it("strips links and images while keeping readable labels", () => {
    expect(stripMarkdown("See [the docs](https://example.com/docs) and [ref][1].")).toBe("See the docs and ref.");
    expect(stripMarkdown("Diagram: ![Architecture](https://example.com/arch.png) ![](https://example.com/x.png)")).toBe(
      "Diagram: Architecture",
    );
  });

  it("flattens markdown tables to readable single-line text", () => {
    const table = ["| Service | Status |", "| :--- | ---: |", "| api | **healthy** |", "| worker | `idle` |"].join(
      "\n",
    );
    expect(stripMarkdown(table)).toBe("Service Status api healthy worker idle");
  });
});
