import { useEffect, useMemo, useRef, useState } from "react";
import { ArrowLeft02Icon, ArrowRight01Icon, Search01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { Button } from "@guild/ui/components/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import {
  ACTIVITY_CONVERSATION_PAGE,
  ACTIVITY_LIST_MAX,
  ACTIVITY_LIST_PAGE,
  type ConversationSnapshot,
} from "@guild/wire/rest";
import {
  AGENTS_ACTIVITY,
  activityListQuery,
  agentsRoutePath,
  parseAgentsRoute,
  type ActivityFilters,
  type ActivityPeriod,
  type AgentsRoute,
} from "../../agents/agents-route";
import { getConversation, getRun } from "../../agents/agents-api";
import {
  retryActivityList,
  useActivityConversationUpdates,
  useActivityList,
  useActivityListError,
} from "../../agents/agents-store";
import { ErrorState, InlineLoading, PageBody } from "../../agents/agent-ui";
import { PageHeader } from "../../../components/page-header";
import { count } from "../../../lib/format";
import { money, time } from "../../agents/activity-format";
import { eventsToBlocks } from "../../../lib/thread-reducer";
import { ThreadPane } from "../../thread/thread-pane";
import { captureEarlierAnchor, type EarlierAnchor, useScrollPin } from "../../thread/hooks/use-scroll-pin";

import { PreviewPane } from "../../thread/preview/PreviewPane";
import { PreviewProvider } from "../../thread/preview/PreviewContext";
import type { PreviewRef } from "../../thread/route";
import { FadeText } from "@guild/ui/components/fade-text";

const PERIODS: ActivityPeriod[] = ["24h", "7d", "30d"];
/** How long typing pauses before the search moves the route. */
const SEARCH_DEBOUNCE_MS = 300;

export function ActivityPage({
  filters,
  onFiltersChange,
  onNavigate,
  agentId,
  embedded = false,
  role,
}: {
  filters: ActivityFilters;
  onFiltersChange: (filters: ActivityFilters, options?: { replace?: boolean }) => void;
  onNavigate: (route: AgentsRoute) => void;
  onOpenChat?: (chatId: string) => void;
  agentId?: string;
  embedded?: boolean;
  role: string;
}) {
  const listRoute: AgentsRoute =
    agentId === undefined ? { view: "activity", filters } : { view: "agent", agentId, tab: "activity", filters };
  const query = activityListQuery(listRoute, role)!;
  const result = useActivityList(query);
  const listFailed = useActivityListError(query);
  const activityReturn = agentsRoutePath(listRoute);
  const changeFilters = (next: ActivityFilters, options?: { replace?: boolean }) =>
    onFiltersChange({ ...next, limit: undefined }, options);
  // Typing moves the route, and a route move resyncs the socket: wait for a
  // pause so one search does not queue a query per keystroke.
  const [search, setSearch] = useState(filters.q);
  useEffect(() => setSearch(filters.q), [filters.q]);
  // A period or background change inside the pause must survive it.
  const latestFilters = useRef(filters);
  latestFilters.current = filters;
  useEffect(() => {
    if (search === latestFilters.current.q) return;
    const timer = setTimeout(
      () => changeFilters({ ...latestFilters.current, q: search }, { replace: true }),
      SEARCH_DEBOUNCE_MS,
    );
    return () => clearTimeout(timer);
  }, [search, agentId, filters.q, filters.period, filters.background]);

  const content = (
    <div className="space-y-4">
      {!embedded && (
        <PageHeader title="Activity" description="Inspect conversations, model calls, and tool activity." />
      )}
      <section className="min-w-0 rounded-xl border border-border bg-card">
        <div
          className="flex flex-wrap items-center gap-2 border-b border-border px-4 py-3 sm:px-5"
          aria-label="Activity filters"
        >
          <label className="flex min-w-0 items-center gap-2 rounded-md border px-3">
            <Icon icon={Search01Icon} className="size-4 text-muted-foreground" />
            <input
              aria-label="Search conversations"
              placeholder="Search conversations"
              className="h-9 min-w-0 bg-transparent text-sm outline-none"
              maxLength={256}
              value={search}
              onChange={(event) => setSearch(event.target.value)}
            />
          </label>
          <Select
            value={filters.period}
            onValueChange={(period) => changeFilters({ ...filters, period: period as ActivityPeriod })}
          >
            <SelectTrigger aria-label="Activity period" className="w-24">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              {PERIODS.map((period) => (
                <SelectItem key={period} value={period}>
                  {period}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
          {role === "admin" && (
            <label className="flex items-center gap-2 text-sm">
              <input
                type="checkbox"
                checked={query.background}
                onChange={(event) => changeFilters({ ...filters, background: event.target.checked })}
              />
              Include background threads
            </label>
          )}
        </div>
        {listFailed ? (
          <ErrorState
            title="Could not load conversations"
            message="The activity list could not be read."
            onRetry={retryActivityList}
          />
        ) : result === null ? (
          <div className="p-4">
            <InlineLoading label="Loading conversations" />
          </div>
        ) : result.conversations.length === 0 ? (
          <p className="p-5 text-sm text-muted-foreground">No conversations match the current filters.</p>
        ) : (
          <>
            <ul className="divide-y divide-border">
              {result.conversations.map((row) => (
                <li key={row.id}>
                  <button
                    type="button"
                    className="grid w-full grid-cols-[minmax(0,1fr)_auto_auto] items-center gap-3 px-4 py-3 text-left hover:bg-accent focus-visible:bg-accent sm:grid-cols-[minmax(0,1fr)_7rem_5rem_5rem_auto] lg:grid-cols-[minmax(0,1fr)_7rem_10rem_5rem_5rem_auto]"
                    onClick={() => onNavigate({ view: "chat", chatId: row.id, activityReturn })}
                  >
                    <span className="min-w-0 flex-1">
                      <FadeText className="block text-sm font-medium">
                        {stripMarkdown(row.title) || "Untitled thread"}
                      </FadeText>
                      <span className="mt-0.5 flex min-w-0 items-center gap-1.5 text-sm text-muted-foreground">
                        <Avatar
                          src={row.owner.avatar_url}
                          name={row.owner.display_name}
                          email={row.owner.email}
                          className="size-5 text-[9px]"
                        />
                        <FadeText>
                          {[
                            row.owner.display_name || row.owner.email,
                            row.agent?.name,
                            row.internal ? "Background" : null,
                          ]
                            .filter(Boolean)
                            .join(" · ")}
                        </FadeText>
                      </span>
                    </span>
                    <span className="hidden text-sm tabular-nums text-muted-foreground sm:block">
                      {count(row.messages, "message")}
                    </span>
                    <span className="hidden text-sm tabular-nums text-muted-foreground lg:block">
                      {count(row.calls, "model call")} · {count(row.tool_calls, "tool call")}
                      {row.errors > 0 && ` · ${row.errors} failed`}
                    </span>
                    <span className="hidden text-sm tabular-nums text-muted-foreground sm:block">
                      {money(row.cost_usd)}
                    </span>
                    <time className="text-sm text-muted-foreground" dateTime={row.last_activity_at}>
                      {time(row.last_activity_at)}
                    </time>
                    <Icon icon={ArrowRight01Icon} className="size-4 shrink-0 text-muted-foreground" />
                  </button>
                </li>
              ))}
            </ul>
            {result.conversations.length < result.total &&
              (query.limit < ACTIVITY_LIST_MAX ? (
                <Button
                  variant="ghost"
                  onClick={() =>
                    onFiltersChange({
                      ...filters,
                      limit: Math.min(ACTIVITY_LIST_MAX, query.limit + ACTIVITY_LIST_PAGE),
                    })
                  }
                >
                  Load more conversations
                </Button>
              ) : (
                <p className="text-sm text-muted-foreground">Narrow the filters to see more conversations.</p>
              ))}
          </>
        )}
      </section>
    </div>
  );

  return embedded ? content : <PageBody className="work-page-content py-6 sm:py-10">{content}</PageBody>;
}

export function ConversationPage({
  chatId,
  onNavigate,
  preview,
  previewFull,
  activityReturn,
  onResync,
}: {
  chatId: string;
  activityReturn?: string;
  preview?: PreviewRef;
  previewFull?: true;
  role: string;
  onNavigate: (route: AgentsRoute) => void;
  onOpenChat?: (chatId: string) => void;
  onResync?: () => void;
}) {
  const [snapshot, setSnapshot] = useState<{ detail: ConversationSnapshot | null; socket: boolean } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [loadingEarlier, setLoadingEarlier] = useState(false);
  const [prependVersion, setPrependVersion] = useState(0);
  const [atBottom, setAtBottom] = useState(true);
  const pane = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const restore = useRef<{ chatId: string | null; top: number; atBottom: boolean } | null>({
    chatId,
    top: 0,
    atBottom: true,
  });
  const anchor = useRef<EarlierAnchor | null>(null);
  const detail = snapshot?.detail;
  const blocks = useMemo(() => eventsToBlocks(detail?.events ?? []), [detail?.events]);
  const scroll = useScrollPin({
    pane,
    stick,
    setAtBottom,
    scrollRestoreRef: restore,
    earlierAnchor: anchor,
    prependVersion,
    displayedChatId: chatId,
    blocks,
    repinKeys: [detail?.has_more],
    onNearTop: () => {},
  });

  useActivityConversationUpdates(({ chat_id, detail: newest }) => {
    if (chat_id !== chatId) return;
    setError(null);
    setSnapshot((current) => {
      const older = current?.detail;
      const first = newest?.events[0]?.seq;
      if (!newest || !older || first === undefined || !older.events.some((event) => event.seq === first)) {
        return { detail: newest, socket: true };
      }
      const prefix = older.events.filter((event) => event.seq < first);
      return {
        detail: {
          ...newest,
          events: [...prefix, ...newest.events],
          has_more: prefix.length ? older.has_more : newest.has_more,
        },
        socket: true,
      };
    });
  });

  useEffect(() => {
    let live = true;
    void getConversation(chatId, { limit: ACTIVITY_CONVERSATION_PAGE })
      .then((page) => {
        if (live) setSnapshot((current) => (current?.socket ? current : { detail: page, socket: false }));
      })
      .catch((cause: unknown) => {
        if (live) setError(cause instanceof Error ? cause.message : String(cause));
      });
    return () => {
      live = false;
    };
  }, [chatId]);

  function loadEarlier() {
    const first = detail?.events[0]?.seq;
    if (loadingEarlier || first === undefined) return;
    setLoadingEarlier(true);
    void getConversation(chatId, { before: first, limit: ACTIVITY_CONVERSATION_PAGE })
      .then((page) => {
        const el = pane.current;
        if (el) anchor.current = captureEarlierAnchor(el, chatId);
        setSnapshot((current) => {
          const existing = current?.detail;
          if (!existing || existing.events[0]?.seq !== first) return current;
          return {
            ...current,
            detail: { ...existing, events: [...page.events, ...existing.events], has_more: page.has_more },
          };
        });
        setPrependVersion((v) => v + 1);
      })
      .catch(() => {})
      .finally(() => setLoadingEarlier(false));
  }

  const row = detail?.conversation;
  const origin =
    activityReturn ??
    (row?.internal
      ? agentsRoutePath({ ...AGENTS_ACTIVITY, filters: { ...AGENTS_ACTIVITY.filters, background: true } })
      : undefined);
  const open = (id: string, ref?: PreviewRef, full?: true) =>
    onNavigate({ view: "chat", chatId: id, activityReturn: origin, preview: ref, previewFull: full });
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex flex-wrap items-center gap-3 border-b px-4 py-3">
        <Button
          variant="ghost"
          size="icon"
          aria-label="Back to Activity"
          onClick={() => onNavigate((origin && parseAgentsRoute(origin)) || AGENTS_ACTIVITY)}
        >
          <Icon icon={ArrowLeft02Icon} />
        </Button>
        <div className="min-w-0">
          <FadeText as="h1" className="text-sm font-medium">
            {stripMarkdown(row?.title) || "Conversation"}
          </FadeText>
          {row && (
            <div className="mt-0.5 flex min-w-0 items-center gap-1.5 text-sm text-muted-foreground">
              <Avatar
                src={row.owner.avatar_url}
                name={row.owner.display_name}
                email={row.owner.email}
                className="size-5 text-[9px]"
              />
              <FadeText>
                {[row.owner.display_name || row.owner.email, row.agent?.name].filter(Boolean).join(" · ")}
              </FadeText>
            </div>
          )}
        </div>
        {!!detail?.related_threads?.length && (
          <Select onValueChange={(id) => open(id)}>
            <SelectTrigger aria-label="Related conversations" className="w-40">
              <SelectValue placeholder="Related threads" />
            </SelectTrigger>
            <SelectContent>
              {detail.related_threads.map((thread) => (
                <SelectItem key={thread.id} value={thread.id}>
                  {stripMarkdown(thread.title) || "Untitled thread"}
                </SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
        {row?.thread?.parent_chat_id && (
          <Button variant="ghost" size="sm" onClick={() => open(row.thread!.parent_chat_id!)}>
            Parent thread
          </Button>
        )}
      </div>
      {snapshot?.detail === null || (snapshot === null && error !== null) ? (
        <div className="p-4">
          <ErrorState
            title="Conversation unavailable"
            message={error ?? "This conversation is unavailable."}
            onRetry={onResync}
          />
        </div>
      ) : (
        <div className="flex min-h-0 flex-1">
          <div className={previewFull ? "hidden" : "flex min-w-0 flex-1 flex-col"}>
            <PreviewProvider value={(ref) => open(chatId, ref)}>
              <ThreadPane
                readOnly
                blocks={blocks}
                loading={snapshot === null}
                viewChatId={chatId}
                navigating={false}
                hasMore={detail?.has_more ?? false}
                loadingEarlier={loadingEarlier}
                onLoadEarlier={loadEarlier}
                compacting={false}
                busy={false}
                stopping={{}}
                subagentNodes={[]}
                originLink={null}
                onOpenChat={open}
                onOpenChildChat={open}
                scroll={{ ...scroll, pane, atBottom, composerH: 0 }}
              />
            </PreviewProvider>
          </div>
          {preview && (
            <PreviewPane
              tabs={[{ ref: preview }]}
              active={preview}
              full={previewFull === true}
              isMobile={false}
              onSelect={(ref) => open(chatId, ref)}
              onClose={() => open(chatId)}
              onCloseAll={() => open(chatId)}
              onToggleFull={() => open(chatId, preview, previewFull ? undefined : true)}
            />
          )}
        </div>
      )}
    </div>
  );
}

/** Older Activity links open the conversation that contains the Run. */
export function ActivityRunLink({
  runId,
  onNavigate,
}: {
  runId: string;
  onNavigate: (route: AgentsRoute, options?: { replace?: boolean }) => void;
}) {
  useEffect(() => {
    let live = true;
    void getRun(runId)
      .then(({ thread }) => {
        if (live) onNavigate(thread ? { view: "chat", chatId: thread.chat_id } : AGENTS_ACTIVITY, { replace: true });
      })
      .catch(() => {
        if (live) onNavigate(AGENTS_ACTIVITY, { replace: true });
      });
    return () => {
      live = false;
    };
  }, [runId, onNavigate]);
  return <InlineLoading label="Opening conversation" />;
}
