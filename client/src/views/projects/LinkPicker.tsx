// Shared link-picker list for Spaces and local folders: the same search box,
// bounded preview with a count hint, and a new-item action in every surface.
import { Add01Icon, Folder01Icon, Layers01Icon, Search01Icon, Tick02Icon } from "@hugeicons/core-free-icons";
import { DropdownMenuItem } from "@guild/ui/components/dropdown-menu";
import { FadeText } from "@guild/ui/components/fade-text";
import { Icon } from "@guild/ui/components/icon";

export type LinkPickerKind = "space" | "folder";

export interface LinkPickerOption {
  id: string;
  label: string;
  meta: string;
  kind: LinkPickerKind;
  searchText?: string;
}

export const LINK_PICKER_PREVIEW_LIMIT = 5;

export function LinkPickerList({
  options,
  query,
  onQueryChange,
  placeholder,
  searchLabel,
  selectedIds,
  onPick,
  inMenu = false,
  limit = LINK_PICKER_PREVIEW_LIMIT,
  loading = false,
  emptyText,
  noMatchText,
  noun,
  newLabel,
  onNew,
  newDisabled = false,
  newHint,
  autoFocusSearch = false,
}: {
  options: LinkPickerOption[];
  query: string;
  onQueryChange: (value: string) => void;
  placeholder: string;
  searchLabel: string;
  selectedIds?: readonly string[];
  onPick: (id: string) => void;
  inMenu?: boolean;
  limit?: number;
  loading?: boolean;
  emptyText: string;
  noMatchText: string;
  noun: string;
  newLabel: string;
  onNew: () => void;
  newDisabled?: boolean;
  newHint?: string;
  autoFocusSearch?: boolean;
}) {
  const q = query.trim().toLowerCase();
  const filtered = q
    ? options.filter((option) => (option.searchText ?? `${option.label} ${option.meta}`).toLowerCase().includes(q))
    : options;
  const visible = filtered.slice(0, limit);

  const rowBody = (option: LinkPickerOption) => {
    const selected = selectedIds?.includes(option.id) ?? false;
    return (
      <>
        <Icon
          icon={option.kind === "space" ? Layers01Icon : Folder01Icon}
          className="size-3.5 shrink-0 text-muted-foreground"
          aria-hidden="true"
        />
        <FadeText className="min-w-0 flex-1 text-sm text-foreground" fadeWidth={12}>
          {option.label}
        </FadeText>
        {option.meta && <span className="shrink-0 text-sm text-muted-foreground">{option.meta}</span>}
        {selectedIds && (
          <span className="inline-flex size-4 shrink-0 items-center justify-center">
            {selected && <Icon icon={Tick02Icon} className="size-3.5 text-foreground" aria-hidden="true" />}
          </span>
        )}
      </>
    );
  };

  return (
    <div className="min-w-0">
      <div className="mb-1.5 flex items-center gap-1.5 rounded-md bg-foreground/[0.04] px-2 py-1">
        <Icon icon={Search01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
        <input
          autoFocus={autoFocusSearch}
          type="text"
          value={query}
          onChange={(e) => onQueryChange(e.target.value)}
          onKeyDown={(e) => e.stopPropagation()}
          placeholder={placeholder}
          aria-label={searchLabel}
          className="min-w-0 flex-1 bg-transparent text-sm text-foreground placeholder:text-muted-foreground/60 outline-none"
        />
      </div>

      <div data-scrollable className="max-h-56 overflow-y-auto">
        {loading ? (
          <div className="px-2 py-3 text-center text-sm text-muted-foreground">Loading…</div>
        ) : options.length === 0 ? (
          <div className="px-2 py-3 text-center text-sm text-muted-foreground">{emptyText}</div>
        ) : filtered.length === 0 ? (
          <div className="px-2 py-3 text-center text-sm text-muted-foreground">{noMatchText}</div>
        ) : inMenu ? (
          visible.map((option) => (
            <DropdownMenuItem key={option.id} onSelect={() => onPick(option.id)} className="flex items-center gap-2">
              {rowBody(option)}
            </DropdownMenuItem>
          ))
        ) : (
          visible.map((option) => {
            const selected = selectedIds?.includes(option.id) ?? false;
            return (
              <button
                key={option.id}
                type="button"
                onClick={() => onPick(option.id)}
                aria-pressed={selectedIds ? selected : undefined}
                className={`flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-sm transition-colors hover:bg-accent/60 ${
                  selectedIds && selected ? "bg-foreground/[0.05]" : ""
                }`}
              >
                {rowBody(option)}
              </button>
            );
          })
        )}
      </div>

      {!loading && filtered.length > visible.length && (
        <p className="px-2 pb-1 pt-1.5 text-sm text-muted-foreground">
          Showing {visible.length} of {filtered.length} {noun}. Type to search the rest.
        </p>
      )}

      <div className="my-1.5 h-px bg-border/60" />

      {inMenu ? (
        <DropdownMenuItem disabled={newDisabled} onSelect={onNew} className="flex items-center gap-2">
          <Icon icon={Add01Icon} className="size-3.5 shrink-0 text-muted-foreground" aria-hidden="true" />
          <span className="min-w-0 flex-1 text-sm text-foreground">{newLabel}</span>
          {newHint && <span className="shrink-0 text-sm text-muted-foreground">{newHint}</span>}
        </DropdownMenuItem>
      ) : (
        <button
          type="button"
          disabled={newDisabled}
          onClick={onNew}
          className="flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-sm text-muted-foreground transition-colors hover:bg-accent/60 hover:text-foreground disabled:opacity-50"
        >
          <Icon icon={Add01Icon} className="size-3.5 shrink-0" aria-hidden="true" />
          <span className="min-w-0 flex-1">{newLabel}</span>
          {newHint && <span className="shrink-0 text-sm">{newHint}</span>}
        </button>
      )}
    </div>
  );
}
