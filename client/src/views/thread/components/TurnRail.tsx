// Message-to-message navigation rail floating along the left edge of the
// transcript pane. Each horizontal tick represents one user turn; hovering
// reveals a compact prompt preview list for jumping directly to any message.

import { memo, useState } from "react";
import { FadeText } from "@guild/ui/components/fade-text";

export interface TurnRailItem {
  key: string;
  index: number;
  preview: string;
  working: boolean;
}

export const TurnRail = memo(function TurnRail({
  items,
  activeKey,
  onSelect,
}: {
  items: TurnRailItem[];
  activeKey: string | null;
  onSelect: (turnKey: string) => void;
}) {
  const [hovered, setHovered] = useState(false);

  if (items.length < 2) return null;

  return (
    <nav
      aria-label="Conversation messages"
      data-turn-rail
      onMouseEnter={() => setHovered(true)}
      onMouseLeave={() => setHovered(false)}
      className="pointer-events-auto absolute left-2.5 top-1/2 z-10 hidden -translate-y-1/2 items-center md:flex"
    >
      <div className="flex max-h-[60vh] flex-col items-start gap-0.5 overflow-y-auto py-2 pr-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden">
        {items.map((item) => {
          const isActive = item.key === activeKey;
          return (
            <button
              key={item.key}
              type="button"
              aria-label={`Jump to message ${item.index}: ${item.preview}`}
              aria-current={isActive ? "true" : undefined}
              onClick={() => onSelect(item.key)}
              className="group/tick flex h-3.5 w-7 items-center py-1 outline-none"
            >
              <span
                className={`block rounded-full transition-all duration-200 ${
                  isActive
                    ? "h-[2.5px] w-5 bg-foreground/85"
                    : item.working
                      ? "h-[2px] w-3.5 animate-pulse bg-foreground/65"
                      : "h-[2px] w-2.5 bg-muted-foreground/35 group-hover/tick:w-4 group-hover/tick:bg-foreground/70"
                }`}
              />
            </button>
          );
        })}
      </div>

      {hovered && (
        <div
          role="list"
          className="ml-1 flex max-h-[60vh] w-64 flex-col gap-0.5 overflow-y-auto rounded-xl border border-border/80 bg-popover/95 p-1.5 shadow-lg backdrop-blur-md"
        >
          {items.map((item) => {
            const isActive = item.key === activeKey;
            return (
              <button
                key={item.key}
                type="button"
                role="listitem"
                onClick={() => {
                  onSelect(item.key);
                  setHovered(false);
                }}
                className={`flex w-full items-center gap-2.5 rounded-lg px-2.5 py-1.5 text-left text-sm transition-colors outline-none ${
                  isActive
                    ? "bg-muted/80 font-medium text-foreground"
                    : "text-muted-foreground hover:bg-muted/50 hover:text-foreground"
                }`}
              >
                <span
                  aria-hidden="true"
                  className={`block h-[2px] shrink-0 rounded-full transition-colors ${
                    isActive
                      ? "w-3 bg-foreground/85"
                      : item.working
                        ? "w-2.5 animate-pulse bg-foreground/60"
                        : "w-2 bg-muted-foreground/40"
                  }`}
                />
                <FadeText className="min-w-0 flex-1">{item.preview}</FadeText>
              </button>
            );
          })}
        </div>
      )}
    </nav>
  );
});
