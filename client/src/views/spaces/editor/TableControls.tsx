// Notion-style contextual table controls for RichMarkdownEditor:
//   - Floating toolbar above the active table (insert/delete rows & columns,
//     toggle header row, delete table)
//   - Subtle bottom `+` strip to append a row at the bottom of the table
//   - Subtle right `+` strip to append a column on the right of the table

import type { Editor } from "@tiptap/core";
import {
  Add01Icon,
  BrowserIcon,
  Delete02Icon,
  InsertColumnLeftIcon,
  InsertColumnRightIcon,
  InsertRowDownIcon,
  InsertRowUpIcon,
  MinusSignIcon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { useCallback, useEffect, useState } from "react";

export interface TableControlsProps {
  editor: Editor;
  containerRef: React.RefObject<HTMLDivElement | null>;
  editable: boolean;
  disabled?: boolean;
}

interface TableBox {
  top: number;
  left: number;
  width: number;
  height: number;
  hasHeaderRow: boolean;
}

function findActiveTableElement(editor: Editor): HTMLTableElement | null {
  if (!editor.isEditable || !editor.isActive("table")) return null;
  try {
    const { from } = editor.state.selection;
    const domAt = editor.view.domAtPos(from);
    const node = domAt.node;
    const el = node instanceof HTMLElement ? node : node.parentElement;
    return el?.closest("table") ?? null;
  } catch {
    return null;
  }
}

/** Finds the document start position of the enclosing table node around the current selection. */
function findActiveTablePos(editor: Editor): { pos: number; node: import("@tiptap/pm/model").Node } | null {
  const { $from } = editor.state.selection;
  for (let depth = $from.depth; depth >= 0; depth -= 1) {
    const node = $from.node(depth);
    if (node.type.name === "table") {
      return { pos: $from.before(depth), node };
    }
  }
  return null;
}

/** Computes a text selection position inside the last row / last column cell of the active table. */
function getLastTableCellPos(editor: Editor, mode: "lastRow" | "lastCol"): number | null {
  const found = findActiveTablePos(editor);
  if (!found) return null;
  const { pos: tableStart, node: tableNode } = found;
  if (tableNode.childCount === 0) return null;

  if (mode === "lastRow") {
    let rowPos = tableStart + 1;
    for (let i = 0; i < tableNode.childCount - 1; i += 1) {
      rowPos += tableNode.child(i).nodeSize;
    }
    const lastRow = tableNode.child(tableNode.childCount - 1);
    if (lastRow.childCount === 0) return null;
    // First cell of last row: rowPos + 1 (enter row) + 1 (enter cell) + 1 (enter paragraph)
    return Math.min(rowPos + 3, editor.state.doc.content.size);
  }

  // Last column of first row
  const firstRow = tableNode.child(0);
  if (firstRow.childCount === 0) return null;
  let cellPos = tableStart + 2; // tableStart + 1 (enter table) + 1 (enter first row)
  for (let i = 0; i < firstRow.childCount - 1; i += 1) {
    cellPos += firstRow.child(i).nodeSize;
  }
  return Math.min(cellPos + 2, editor.state.doc.content.size);
}

function TableActionButton({
  label,
  active = false,
  danger = false,
  onClick,
  children,
}: {
  label: string;
  active?: boolean;
  danger?: boolean;
  onClick: () => void;
  children: React.ReactNode;
}) {
  return (
    <button
      type="button"
      title={label}
      aria-label={label}
      aria-pressed={active}
      onMouseDown={(e) => {
        e.preventDefault();
        onClick();
      }}
      className={`inline-flex h-6 items-center justify-center gap-1 rounded px-1.5 text-sm transition-colors ${
        active
          ? "bg-secondary text-foreground font-medium"
          : danger
            ? "text-muted-foreground hover:bg-destructive/10 hover:text-destructive"
            : "text-muted-foreground hover:bg-muted hover:text-foreground"
      }`}
    >
      {children}
    </button>
  );
}

export function TableControls({ editor, containerRef, editable, disabled = false }: TableControlsProps) {
  const [box, setBox] = useState<TableBox | null>(null);

  const recompute = useCallback(() => {
    if (disabled || !editable || !editor.isActive("table")) {
      setBox(null);
      return;
    }
    const tableEl = findActiveTableElement(editor);
    const containerEl = containerRef.current;
    if (!tableEl || !containerEl) {
      setBox(null);
      return;
    }
    const tableRect = tableEl.getBoundingClientRect();
    const containerRect = containerEl.getBoundingClientRect();
    const firstRow = tableEl.querySelector("tr");
    const hasHeaderRow = Boolean(firstRow?.querySelector("th"));

    setBox({
      top: tableRect.top - containerRect.top,
      left: tableRect.left - containerRect.left,
      width: tableRect.width,
      height: tableRect.height,
      hasHeaderRow,
    });
  }, [containerRef, disabled, editable, editor]);

  useEffect(() => {
    recompute();
    editor.on("selectionUpdate", recompute);
    editor.on("transaction", recompute);
    window.addEventListener("resize", recompute);
    window.addEventListener("scroll", recompute, true);
    return () => {
      editor.off("selectionUpdate", recompute);
      editor.off("transaction", recompute);
      window.removeEventListener("resize", recompute);
      window.removeEventListener("scroll", recompute, true);
    };
  }, [editor, recompute]);

  const appendRowAtBottom = useCallback(() => {
    const pos = getLastTableCellPos(editor, "lastRow");
    if (pos !== null) {
      editor.chain().focus().setTextSelection(pos).addRowAfter().run();
    } else {
      editor.chain().focus().addRowAfter().run();
    }
  }, [editor]);

  const appendColumnAtRight = useCallback(() => {
    const pos = getLastTableCellPos(editor, "lastCol");
    if (pos !== null) {
      editor.chain().focus().setTextSelection(pos).addColumnAfter().run();
    } else {
      editor.chain().focus().addColumnAfter().run();
    }
  }, [editor]);

  if (!box) return null;

  return (
    <>
      {/* Contextual table toolbar floating cleanly above the table */}
      <div
        role="toolbar"
        aria-label="Table controls"
        style={{
          top: Math.max(0, box.top - 36),
          left: box.left,
        }}
        className="absolute z-30 flex items-center gap-0.5 rounded-lg border border-border bg-card px-1 py-0.5 text-foreground shadow-md"
      >
        <TableActionButton label="Insert row above" onClick={() => editor.chain().focus().addRowBefore().run()}>
          <Icon icon={InsertRowUpIcon} className="size-3.5" aria-hidden="true" />
        </TableActionButton>
        <TableActionButton label="Insert row below" onClick={() => editor.chain().focus().addRowAfter().run()}>
          <Icon icon={InsertRowDownIcon} className="size-3.5" aria-hidden="true" />
        </TableActionButton>
        <TableActionButton label="Delete current row" danger onClick={() => editor.chain().focus().deleteRow().run()}>
          <Icon icon={MinusSignIcon} className="size-3" aria-hidden="true" />
          <span className="text-sm">Row</span>
        </TableActionButton>

        <span className="mx-0.5 h-3.5 w-px bg-border" aria-hidden="true" />

        <TableActionButton label="Insert column left" onClick={() => editor.chain().focus().addColumnBefore().run()}>
          <Icon icon={InsertColumnLeftIcon} className="size-3.5" aria-hidden="true" />
        </TableActionButton>
        <TableActionButton label="Insert column right" onClick={() => editor.chain().focus().addColumnAfter().run()}>
          <Icon icon={InsertColumnRightIcon} className="size-3.5" aria-hidden="true" />
        </TableActionButton>
        <TableActionButton
          label="Delete current column"
          danger
          onClick={() => editor.chain().focus().deleteColumn().run()}
        >
          <Icon icon={MinusSignIcon} className="size-3" aria-hidden="true" />
          <span className="text-sm">Col</span>
        </TableActionButton>

        <span className="mx-0.5 h-3.5 w-px bg-border" aria-hidden="true" />

        <TableActionButton
          label="Toggle header row"
          active={box.hasHeaderRow}
          onClick={() => editor.chain().focus().toggleHeaderRow().run()}
        >
          <Icon icon={BrowserIcon} className="size-3.5" aria-hidden="true" />
          <span className="hidden text-sm sm:inline">Header</span>
        </TableActionButton>

        <span className="mx-0.5 h-3.5 w-px bg-border" aria-hidden="true" />

        <TableActionButton label="Delete table" danger onClick={() => editor.chain().focus().deleteTable().run()}>
          <Icon icon={Delete02Icon} className="size-3.5" aria-hidden="true" />
        </TableActionButton>
      </div>

      {/* Notion-style bottom "+" bar to append a row */}
      <button
        type="button"
        title="Add row"
        aria-label="Add row at bottom of table"
        onMouseDown={(e) => {
          e.preventDefault();
          appendRowAtBottom();
        }}
        style={{
          top: box.top + box.height + 4,
          left: box.left,
          width: box.width,
        }}
        className="absolute z-20 flex h-5 items-center justify-center rounded-md border border-dashed border-border/70 bg-muted/35 text-muted-foreground transition-colors hover:border-border hover:bg-muted hover:text-foreground"
      >
        <Icon icon={Add01Icon} className="size-3" aria-hidden="true" />
      </button>

      {/* Notion-style right "+" bar to append a column */}
      <button
        type="button"
        title="Add column"
        aria-label="Add column on right of table"
        onMouseDown={(e) => {
          e.preventDefault();
          appendColumnAtRight();
        }}
        style={{
          top: box.top,
          left: box.left + box.width + 4,
          height: box.height,
        }}
        className="absolute z-20 flex w-5 items-center justify-center rounded-md border border-dashed border-border/70 bg-muted/35 text-muted-foreground transition-colors hover:border-border hover:bg-muted hover:text-foreground"
      >
        <Icon icon={Add01Icon} className="size-3" aria-hidden="true" />
      </button>
    </>
  );
}
