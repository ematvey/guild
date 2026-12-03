import { useEffect, useMemo, useRef, useState } from "react";
import { ArrowLeft, ChevronRight, Search } from "lucide-react";
import { Button } from "@guild/ui/components/button";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import { ACTIVITY_CONVERSATION_PAGE, type ConversationSnapshot } from "@guild/wire/rest";
import {
  AGENTS_ACTIVITY, type ActivityFilters, type ActivityPeriod, type AgentsRoute,
} from "../../../desktop/src/views/agents/agents-route";
import { getConversation, getRun, listConversations, type ConversationRow } from "../../../desktop/src/views/agents/agents-api";
import { useActivityConversationUpdates, useAgentConnectionEpoch } from "../../../desktop/src/views/agents/agents-store";
import { ErrorState, InlineLoading, PageBody } from "../../../desktop/src/views/agents/agent-ui";
import { PageHeader } from "../../../desktop/src/components/page-header";
import { useDebounced } from "../../../desktop/src/lib/use-debounced";
import { count } from "../../../desktop/src/lib/format";
import { money, time } from "../../../desktop/src/views/agents/activity-format";
import { eventsToBlocks } from "../../../desktop/src/lib/thread-reducer";
import { ThreadPane } from "../../../desktop/src/views/thread/thread-pane";
import { useScrollPin } from "../../../desktop/src/views/thread/hooks/use-scroll-pin";

import { PreviewPane } from "../../../desktop/src/views/thread/preview/PreviewPane";
import { PreviewProvider } from "../../../desktop/src/views/thread/preview/PreviewContext";
import type { PreviewRef } from "../../../desktop/src/views/thread/route";

const PERIOD_DAYS: Record<ActivityPeriod, number> = { "24h": 1, "7d": 7, "30d": 30 };
const LIST_PAGE_SIZE = 50;

export function ActivityPage({
  filters, onFiltersChange, onNavigate, agentId, embedded = false, role,
}: {
  filters: ActivityFilters;
  onFiltersChange: (filters: ActivityFilters, options?: { replace?: boolean }) => void;
  onNavigate: (route: AgentsRoute) => void;
  onOpenChat?: (chatId: string) => void;
  agentId?: string;
  embedded?: boolean;
  role: string;
}) {
  const [result, setResult] = useState<{ conversations: ConversationRow[]; total: number } | null>(null);
  const [error, setError] = useState<string | null>(null);
  const [refresh, setRefresh] = useState(0);
  const [loadingMore, setLoadingMore] = useState(false);
  const scope = useRef(0);
  const range = useRef<{ from: string; to: string } | null>(null);
  const query = useDebounced(filters.q.trim(), 300);
  const background = role === "admin" && filters.background;
  const epoch = useAgentConnectionEpoch();
  useEffect(() => {
    const request = ++scope.current;
    const now = Date.now();
    const from = new Date(now - PERIOD_DAYS[filters.period] * 86_400_000).toISOString();
    const to = new Date(now + 60_000).toISOString();
    range.current = { from, to };
    setResult(null);
    setError(null);
    setLoadingMore(false);
    void listConversations({ from, to, agent: agentId, q: query, background, limit: LIST_PAGE_SIZE })
      .then((value) => { if (scope.current === request) setResult(value); })
      .catch((cause: unknown) => {
        if (scope.current === request) setError(cause instanceof Error ? cause.message : String(cause));
      });
    return () => { scope.current++; };
  }, [agentId, query, background, filters.period, epoch, refresh]);

  function loadMore() {
    if (result === null || loadingMore || range.current === null) return;
    const request = scope.current;
    setLoadingMore(true);
    void listConversations({
      ...range.current, agent: agentId, q: query, background,
      limit: LIST_PAGE_SIZE, offset: result.conversations.length,
    }).then((value) => {
      if (scope.current !== request) return;
      setResult({ conversations: [...result.conversations, ...value.conversations], total: value.total });
    }).catch((cause: unknown) => {
      if (scope.current === request) setError(cause instanceof Error ? cause.message : String(cause));
    }).finally(() => { if (scope.current === request) setLoadingMore(false); });
  }

  const content = (
    <div className="space-y-4">
      {!embedded && <PageHeader title="Activity" />}
      <div className="flex flex-wrap items-center gap-2">
        <label className="flex min-w-0 items-center gap-2 rounded-md border px-3">
          <Search className="size-4 text-muted-foreground" />
          <input
            aria-label="Search conversations"
            placeholder="Search conversations"
            className="h-9 min-w-0 bg-transparent text-sm outline-none"
            value={filters.q}
            onChange={(event) => onFiltersChange({ ...filters, q: event.target.value }, { replace: true })}
          />
        </label>
        <Select value={filters.period} onValueChange={(period) => onFiltersChange({ ...filters, period: period as ActivityPeriod })}>
          <SelectTrigger aria-label="Activity period" className="w-24"><SelectValue /></SelectTrigger>
          <SelectContent>
            {Object.keys(PERIOD_DAYS).map((period) => <SelectItem key={period} value={period}>{period}</SelectItem>)}
          </SelectContent>
        </Select>
        {role === "admin" && (
          <label className="flex items-center gap-2 text-sm">
            <input
              type="checkbox"
              checked={background}
              onChange={(event) => onFiltersChange({ ...filters, background: event.target.checked })}
            />
            Include background threads
          </label>
        )}
        <Button variant="ghost" size="sm" onClick={() => setRefresh((value) => value + 1)}>Refresh</Button>
      </div>
      {error !== null ? (
        <ErrorState title="Could not load conversations" message={error} onRetry={() => setRefresh((value) => value + 1)} />
      ) : result === null ? (
        <InlineLoading label="Loading conversations" />
      ) : result.conversations.length === 0 ? (
        <p className="text-sm text-muted-foreground">No conversations found.</p>
      ) : (
        <>
          <ul className="divide-y divide-border rounded-lg border">
            {result.conversations.map((row) => (
              <li key={row.id}>
                <button
                  type="button"
                  className="flex w-full items-center gap-3 px-3 py-3 text-left hover:bg-accent focus-visible:bg-accent"
                  onClick={() => onNavigate({ view: "chat", chatId: row.id })}
                >
                  <span className="min-w-0 flex-1">
                    <span className="block truncate text-sm font-medium">{row.title || "Untitled thread"}</span>
                    <span className="block truncate text-xs text-muted-foreground">
                      {[row.owner.display_name || row.owner.email, row.agent?.name, row.internal ? "Background" : null].filter(Boolean).join(" · ")}
                    </span>
                  </span>
                  <span className="hidden text-xs tabular-nums text-muted-foreground sm:block">{count(row.messages, "message")}</span>
                  <span className="hidden text-xs tabular-nums text-muted-foreground lg:block">
                    {count(row.calls, "model call")} · {count(row.tool_calls, "tool call")}
                    {row.errors > 0 && ` · ${row.errors} failed`}
                  </span>
                  <span className="hidden text-xs tabular-nums text-muted-foreground sm:block">{money(row.cost_usd)}</span>
                  <time className="text-xs text-muted-foreground" dateTime={row.last_activity_at}>{time(row.last_activity_at)}</time>
                  <ChevronRight className="size-4 shrink-0 text-muted-foreground" />
                </button>
              </li>
            ))}
          </ul>
          {result.conversations.length < result.total && (
            <Button variant="ghost" disabled={loadingMore} onClick={loadMore}>Load more conversations</Button>
          )}
        </>
      )}
    </div>
  );

  return embedded ? content : <PageBody>{content}</PageBody>;
}

export function ConversationPage({
  chatId, onNavigate, preview, previewFull,
}: {
  chatId: string;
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
  const [atBottom, setAtBottom] = useState(true);
  const pane = useRef<HTMLDivElement>(null);
  const stick = useRef(true);
  const restore = useRef<{ chatId: string | null; top: number; atBottom: boolean } | null>({ chatId, top: 0, atBottom: true });
  const anchor = useRef<{ height: number; top: number } | null>(null);
  const detail = snapshot?.detail;
  const blocks = useMemo(() => eventsToBlocks(detail?.events ?? []), [detail?.events]);
  const scroll = useScrollPin({
    pane, stick, setAtBottom, scrollRestoreRef: restore, earlierAnchor: anchor,
    displayedChatId: chatId, blocks, repinKeys: [detail?.has_more], onNearTop: () => {},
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
      return { detail: { ...newest, events: [...prefix, ...newest.events], has_more: prefix.length ? older.has_more : newest.has_more }, socket: true };
    });
  });

  useEffect(() => {
    let live = true;
    void getConversation(chatId, { limit: ACTIVITY_CONVERSATION_PAGE })
      .then((page) => {
        if (live) setSnapshot((current) => current?.socket ? current : { detail: page, socket: false });
      })
      .catch((cause: unknown) => {
        if (live) setError(cause instanceof Error ? cause.message : String(cause));
      });
    return () => { live = false; };
  }, [chatId]);

  function loadEarlier() {
    const first = detail?.events[0]?.seq;
    if (loadingEarlier || first === undefined) return;
    setLoadingEarlier(true);
    void getConversation(chatId, { before: first, limit: ACTIVITY_CONVERSATION_PAGE })
      .then((page) => {
        const el = pane.current;
        if (el) anchor.current = { height: el.scrollHeight, top: el.scrollTop };
        setSnapshot((current) => {
          const existing = current?.detail;
          if (!existing || existing.events[0]?.seq !== first) return current;
          return {
            ...current,
            detail: { ...existing, events: [...page.events, ...existing.events], has_more: page.has_more },
          };
        });
      })
      .catch(() => {})
      .finally(() => setLoadingEarlier(false));
  }

  const open = (id: string) => onNavigate({ view: "chat", chatId: id });
  const row = detail?.conversation;
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <div className="flex flex-wrap items-center gap-3 border-b px-4 py-3">
        <Button variant="ghost" size="icon" aria-label="Back to Activity" onClick={() => onNavigate(AGENTS_ACTIVITY)}>
          <ArrowLeft />
        </Button>
        <div className="min-w-0">
          <h1 className="truncate text-base font-medium">{row?.title || "Conversation"}</h1>
          {row && <p className="text-xs text-muted-foreground">
            {[row.owner.display_name || row.owner.email, row.agent?.name].filter(Boolean).join(" · ")}
          </p>}
        </div>
        {!!detail?.related_threads?.length && (
          <Select onValueChange={open}>
            <SelectTrigger aria-label="Related conversations" className="w-40"><SelectValue placeholder="Related threads" /></SelectTrigger>
            <SelectContent>
              {detail.related_threads.map((thread) => (
                <SelectItem key={thread.id} value={thread.id}>{thread.title || "Untitled thread"}</SelectItem>
              ))}
            </SelectContent>
          </Select>
        )}
        {row?.thread?.parent_chat_id && (
          <Button variant="ghost" size="sm" onClick={() => open(row.thread!.parent_chat_id!)}>Parent thread</Button>
        )}
      </div>
      {snapshot?.detail === null || (snapshot === null && error !== null) ? (
        <div className="p-4"><ErrorState title="Conversation unavailable" message={error ?? "This conversation is unavailable."} /></div>
      ) : (
        <div className="flex min-h-0 flex-1">
          <div className={previewFull ? "hidden" : "flex min-w-0 flex-1 flex-col"}>
            <PreviewProvider value={(ref) => onNavigate({ view: "chat", chatId, preview: ref })}>
              <ThreadPane
                readOnly
                blocks={blocks}
                loading={snapshot === null}
                viewChatId={chatId}
                noModels={false}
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
          {preview && <PreviewPane
            tabs={[{ ref: preview }]}
            active={preview}
            full={previewFull === true}
            isMobile={false}
            onSelect={(ref) => onNavigate({ view: "chat", chatId, preview: ref })}
            onClose={() => open(chatId)}
            onCloseAll={() => open(chatId)}
            onToggleFull={() => onNavigate({ view: "chat", chatId, preview, ...(previewFull ? {} : { previewFull: true }) })}
          />}
        </div>
      )}
    </div>
  );
}

/** Older Activity links open the conversation that contains the Run. */
export function ActivityRunLink({ runId, onNavigate }: {
  runId: string;
  onNavigate: (route: AgentsRoute, options?: { replace?: boolean }) => void;
}) {
  useEffect(() => {
    let live = true;
    void getRun(runId).then(({ thread }) => {
      if (live) onNavigate(thread ? { view: "chat", chatId: thread.chat_id } : AGENTS_ACTIVITY, { replace: true });
    }).catch(() => { if (live) onNavigate(AGENTS_ACTIVITY, { replace: true }); });
    return () => { live = false; };
  }, [runId, onNavigate]);
  return <InlineLoading label="Opening conversation" />;
}
