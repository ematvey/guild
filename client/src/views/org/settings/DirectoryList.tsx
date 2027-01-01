import { useState, type ReactNode } from "react";
import { Add01Icon, Search01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { SkeletonRows } from "@guild/ui/components/skeleton";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { PageHeader } from "../../../components/page-header";

export function DirectoryList<T extends { id: string }>({
  title,
  items,
  managed,
  onOpen,
  search,
  sorts,
  children,
  error,
}: {
  title: "Users" | "Teams";
  items: T[] | null;
  managed: boolean;
  onOpen: (id: string) => void;
  search: (item: T) => string;
  sorts: Record<string, (a: T, b: T) => number>;
  children: (item: T, sort: string) => ReactNode;
  error: string | null;
}) {
  const [query, setQuery] = useState("");
  const [sort, setSort] = useState("Name");
  const noun = title === "Users" ? "user" : "team";
  const needle = query.trim().toLowerCase();
  const rows = items?.filter((item) => search(item).toLowerCase().includes(needle)).sort(sorts[sort]);
  return (
    <div className="@container min-w-0">
      <PageHeader
        title={
          <span className="flex items-center gap-1">
            {title}
            {managed && (
              <Button
                type="button"
                variant="ghost"
                size="sm"
                className="size-7 p-0 text-muted-foreground"
                title={`New ${noun}`}
                aria-label={`New ${noun}`}
                onClick={() => onOpen("new")}
              >
                <Icon icon={Add01Icon} className="size-4" />
              </Button>
            )}
          </span>
        }
      />
      <div className="flex items-center gap-2 border-b border-border/50 py-2">
        <Icon icon={Search01Icon} className="size-4 shrink-0 text-muted-foreground" />
        <Input
          type="search"
          aria-label={`Search ${title.toLowerCase()}`}
          placeholder={noun === "user" ? "Search name, email or team" : "Search teams"}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          className="h-8 min-w-0 flex-1 border-0 px-0 shadow-none"
        />
        <Select value={sort} onValueChange={setSort}>
          <SelectTrigger
            aria-label="Sort by"
            className="h-8 w-auto border-0 px-1 text-muted-foreground shadow-none hover:text-foreground"
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {Object.keys(sorts).map((label) => (
              <SelectItem key={label} value={label}>
                {label}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      {error ? (
        <p role="alert" className="py-4 text-sm text-destructive">
          {error}
        </p>
      ) : !rows ? (
        <SkeletonRows rows={5} />
      ) : rows.length === 0 ? (
        <div className="py-10 text-center text-sm text-muted-foreground">
          {needle ? (
            <>
              No matches.{" "}
              <button type="button" className="text-foreground hover:underline" onClick={() => setQuery("")}>
                Clear search
              </button>
            </>
          ) : managed ? (
            `No ${title.toLowerCase()} yet.`
          ) : (
            "Waiting for directory sync."
          )}
        </div>
      ) : (
        <ul className="divide-y divide-border/40">
          {rows.map((item) => (
            <li key={item.id}>
              <button
                type="button"
                className="-mx-2 flex w-[calc(100%+1rem)] items-center gap-3 rounded-md px-2 py-3 text-left text-sm hover:bg-muted/60"
                onClick={() => onOpen(item.id)}
              >
                {children(item, sort)}
              </button>
            </li>
          ))}
        </ul>
      )}
      <p className="py-3 text-sm text-muted-foreground">
        {rows && `${rows.length} ${noun}${rows.length === 1 ? "" : "s"}`}
        {!managed && items && " · Managed by your identity provider"}
      </p>
    </div>
  );
}
