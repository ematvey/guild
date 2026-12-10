// The Apps page: the member's Apps and the open one, addressed by the apps
// route.
import { AppsPage } from "../../apps/AppsPage";
import type { AppsRoute } from "../../apps/apps-route";
import { CHAT_ROOT, SURFACE_BASE } from "../route";
import type { PushRoute } from "../hooks/use-thread-route";

export function AppsSurface({
  route,
  pushRoute,
  onOpenChat,
  onCreateApp,
}: {
  route: AppsRoute;
  pushRoute: PushRoute;
  onOpenChat: (chatId: string) => void;
  onCreateApp?: () => void;
}) {
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <AppsPage
        route={route}
        onOpenChat={onOpenChat}
        onCreateApp={onCreateApp}
        onOpenConnections={
          route.management
            ? undefined
            : () => pushRoute({ ...CHAT_ROOT, tab: "chats", agents: null, connectionsPage: true })
        }
        navigate={(next, options) =>
          pushRoute(
            {
              ...SURFACE_BASE,
              skills: null,
              agents: null,
              apps: route.management ? { ...next, management: true } : next,
            },
            options,
          )
        }
      />
    </div>
  );
}
