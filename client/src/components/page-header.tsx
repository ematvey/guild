// The one page header: a page's title (the section-title role, `text-lg`),
// an optional description, right-aligned actions, a back link for detail
// pages and a tab row. `bar` spans the column over a bottom border (the
// agents and skills pages); `section` sits at the top of a scrolling
// section (settings).
//
// The title keeps room for itself: when the actions do not fit beside it,
// they drop to their own line at the right end instead of squeezing the
// title into a column too narrow to read.

import type { ReactNode } from "react";
import { ArrowLeft02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { CAPTION_BUTTONS_INSET, TOP_ROW, titleBarDragDeep } from "../lib/titlebar";
import { FadeText } from "@guild/ui/components/fade-text";
import { MobileShellHeaderLeading } from "../views/thread/surfaces/mobile-shell-context";

export function PageHeader({
  title,
  description,
  actions,
  inlineActions = false,
  compact = false,
  back,
  tabs,
  variant = "section",
}: {
  title: ReactNode;
  description?: ReactNode;
  actions?: ReactNode;
  inlineActions?: boolean;
  /** Compact single-row work header (used for full-bleed running app frames). */
  compact?: boolean;
  /** Renders a back link labelled `back` above the title (detail pages). */
  back?: { label: string; onClick: () => void };
  /** A row under the title: tabs, filters. */
  tabs?: ReactNode;
  variant?: "section" | "bar" | "work";
}) {
  const work = variant === "work";
  const workPage = work && !compact;
  const bar = variant !== "section";
  const backLink = back && (
    <button
      onClick={back.onClick}
      className={`${work && compact ? "shrink-0" : workPage ? "mb-2" : "mb-3"} flex items-center gap-1.5 text-sm text-muted-foreground transition-colors hover:text-foreground`}
    >
      {(!work || workPage) && <Icon icon={ArrowLeft02Icon} className="size-4" aria-hidden="true" />}
      {back.label}
    </button>
  );
  const body = (
    <>
      {(!work || workPage) && backLink}
      {bar ? (
        <div
          className={
            workPage
              ? "flex items-center gap-2"
              : work
                ? `flex items-center gap-1.5 ${TOP_ROW}`
                : "flex flex-wrap items-center gap-3 pb-3"
          }
        >
          {work && compact && <MobileShellHeaderLeading />}
          {work && compact && backLink && (
            <nav aria-label="Breadcrumb" className="flex shrink-0 items-center gap-1.5">
              {backLink}
              <span aria-hidden="true" className="text-muted-foreground">
                /
              </span>
            </nav>
          )}
          <div className={work ? "min-w-0" : "min-w-0 w-full sm:w-auto sm:flex-1"}>
            <FadeText
              as="h1"
              className={
                workPage
                  ? "text-lg font-bold tracking-tight"
                  : work
                    ? "text-sm font-bold"
                    : "text-lg font-semibold tracking-tight"
              }
            >
              {title}
            </FadeText>
            {description !== undefined && description !== "" && (
              <FadeText as="p" className="mt-0.5 text-sm text-muted-foreground">
                {description}
              </FadeText>
            )}
          </div>
          {actions !== undefined && (
            <div
              className={`flex shrink-0 flex-wrap items-center gap-2 ${work && compact && back && !inlineActions ? "ml-auto" : ""}`}
            >
              {actions}
            </div>
          )}
        </div>
      ) : (
        <>
          <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
            <h1 className="min-w-0 grow basis-32 text-lg font-bold tracking-tight">{title}</h1>
            {actions !== undefined && (
              <div className={`flex flex-wrap items-center gap-2 ${inlineActions ? "" : "ml-auto"}`}>{actions}</div>
            )}
          </div>
          {description !== undefined && description !== "" && (
            <p className="mt-1 max-w-2xl text-sm text-muted-foreground">{description}</p>
          )}
        </>
      )}
      {tabs !== undefined && (
        <div className={workPage ? "mt-3 flex flex-wrap items-center gap-3" : "flex flex-wrap items-center gap-3"}>
          {tabs}
        </div>
      )}
    </>
  );

  return (
    <header
      {...titleBarDragDeep}
      className={
        workPage
          ? `shrink-0 pt-7 pb-3 sm:pt-10 sm:pb-4 ${CAPTION_BUTTONS_INSET}`
          : work
            ? `shrink-0 bg-background px-3 ${CAPTION_BUTTONS_INSET}`
            : bar
              ? `shrink-0 border-b border-border bg-background px-4 pt-5 sm:px-6 sm:pt-3 ${CAPTION_BUTTONS_INSET}`
              : `mb-6 flex flex-col justify-center border-b border-border pb-4 ${CAPTION_BUTTONS_INSET}`
      }
    >
      {workPage ? <div className="work-page-content">{body}</div> : body}
    </header>
  );
}
