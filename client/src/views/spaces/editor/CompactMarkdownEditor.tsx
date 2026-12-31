// Lightweight wrapper around Spaces' RichMarkdownEditor for inline Markdown
// form fields (task descriptions, agent/swarm instructions, board descriptions).
// Preserves full TipTap WYSIWYG Markdown formatting, `/` commands, bubble
// formatting bar, and table controls without heavy chrome or focus outlines.

import { RichMarkdownEditor } from "./RichMarkdownEditor";

export interface CompactMarkdownEditorProps {
  /** Stable identifier for the owning entity so switching entities resets editor state cleanly. */
  docKey: string;
  value: string;
  onChange: (markdown: string) => void;
  /** Optional explicit Cmd/Ctrl+S handler (never autosaves on blur or keystroke). */
  onSaveImmediate?: (markdown: string) => void;
  editable?: boolean;
  placeholder?: string;
  ariaLabel?: string;
  minHeightClassName?: string;
  className?: string;
}

export function CompactMarkdownEditor({
  docKey,
  value,
  onChange,
  onSaveImmediate,
  editable = true,
  placeholder,
  ariaLabel,
  minHeightClassName,
  className,
}: CompactMarkdownEditorProps) {
  return (
    <RichMarkdownEditor
      compact
      spaceId=""
      docId={docKey}
      initialMarkdown={value}
      editable={editable}
      onChangeMarkdown={onChange}
      onSaveImmediate={onSaveImmediate}
      placeholder={placeholder}
      ariaLabel={ariaLabel}
      minHeightClassName={minHeightClassName}
      className={className}
    />
  );
}
