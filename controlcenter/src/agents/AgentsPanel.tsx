import { ActivityPage, ConversationPage, ActivityRunLink } from "./ActivityPage";
import type { AgentsRoute } from "../../../client/src/views/agents/agents-route";

export interface Viewer {
  id?: string;
  email: string;
  displayName?: string | null;
  role: string;
}

/** The Control Center monitoring surface's main-column page. Every visible
 *  page derives from the URL route; user navigation goes back through onNavigate. */
export function AgentsPanel({
  route,
  viewer,
  onNavigate,
  onOpenChat,
  onRefreshConversation,
}: {
  route: AgentsRoute;
  viewer: Viewer;
  /** `replace` corrects the current address instead of adding a step. */
  onNavigate: (route: AgentsRoute, options?: { replace?: boolean }) => void;
  onOpenChat?: (chatId: string) => void;
  onRefreshConversation: () => void;
}) {
  switch (route.view) {
    case "directory":
    case "agent":
      return null;
    case "activity":
      return (
        <ActivityPage
          filters={route.filters}
          role={viewer.role}
          onFiltersChange={(filters, options) => onNavigate({ view: "activity", filters }, options)}
          onNavigate={onNavigate}
          onOpenChat={onOpenChat}
        />
      );
    case "run":
      return <ActivityRunLink runId={route.runId} onNavigate={onNavigate} />;
    case "trace":
      return <ActivityRunLink runId={route.traceId} onNavigate={onNavigate} />;
    case "chat":
      return (
        <ConversationPage
          key={route.chatId}
          onResync={onRefreshConversation}
          chatId={route.chatId}
          activityReturn={route.activityReturn}
          preview={route.preview}
          previewFull={route.previewFull}
          role={viewer.role}
          onNavigate={onNavigate}
          onOpenChat={onOpenChat}
        />
      );
  }
}
