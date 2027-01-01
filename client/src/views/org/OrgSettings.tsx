import { ArrowRight01Icon, Robot01Icon } from "@hugeicons/core-free-icons";
import { Button } from "@guild/ui/components/button";
import { Icon } from "@guild/ui/components/icon";
import { PageHeader } from "../../components/page-header";
import type { PushRoute } from "../thread/hooks/use-thread-route";
import type { ChatRoute } from "../thread/route";
import { LEGACY_PROFILE_SECTIONS } from "../settings/section-nav";
import { IntegrationsSection } from "./integrations/IntegrationsSection";
import { LLMGatewaySection } from "./integrations/LLMGatewaySection";
import { TeamExecutorsSection } from "./sections/TeamExecutorsSection";
import IdentitySection from "./settings/IdentitySection";
import TeamsSection from "./settings/TeamsSection";
import UsageSection from "./settings/UsageSection";
import UsersSection from "./settings/UsersSection";
import WorkspaceSection from "./settings/WorkspaceSection";

export { LEGACY_PROFILE_SECTIONS };

export function OrgSettings({ route, pushRoute }: { route: ChatRoute; pushRoute: PushRoute }) {
  const detail = route.settingsDetail;
  const onDetailChange = (settingsDetail: string | null) =>
    pushRoute({
      tab: "settings",
      settingsDetail,
      ...(route.settingsSection && LEGACY_PROFILE_SECTIONS.has(route.settingsSection)
        ? { settingsSection: "profiles" }
        : {}),
    });
  const onOpenAgentsWorkspace = (profileId: string | null = null) =>
    pushRoute({
      tab: "chats",
      agents: null,
      agentsPage: true,
      agentsProfileId: profileId,
    });

  if (route.settingsSection === "integrations") {
    return (
      <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
        <IntegrationsSection
          detail={detail}
          onDetailChange={(settingsDetail) =>
            pushRoute({ tab: "settings", settingsSection: "integrations", settingsDetail })
          }
        />
      </div>
    );
  }

  return (
    <div className="min-h-0 min-w-0 flex-1 overflow-y-auto overscroll-none bg-background" data-scrollable>
      <div className="work-page-content py-6 sm:py-10">
        <SettingsBody
          section={route.settingsSection}
          detail={detail}
          onDetailChange={onDetailChange}
          onOpenAgentsWorkspace={onOpenAgentsWorkspace}
          onOpenDirectory={(settingsSection) => pushRoute({ tab: "settings", settingsSection, settingsDetail: null })}
          usage={route.usage}
          onUsageChange={(usage) => pushRoute({ usage })}
        />
      </div>
    </div>
  );
}

export const ControlSettings = OrgSettings;

function AgentsWorkspaceHandoff({
  detail,
  onOpenAgentsWorkspace,
}: {
  detail: string | null;
  onOpenAgentsWorkspace: (profileId?: string | null) => void;
}) {
  return (
    <section className="space-y-5">
      <PageHeader
        title="Agents & Swarms"
        description="Agent profiles, external harnesses, memory, and swarms are now managed in the unified Agents workspace."
      />
      <div className="max-w-2xl rounded-xl border border-border bg-card p-5">
        <div className="flex items-start gap-3">
          <Icon icon={Robot01Icon} className="mt-0.5 size-5 shrink-0 text-muted-foreground" aria-hidden="true" />
          <div className="min-w-0 flex-1 space-y-3">
            <div className="space-y-1">
              <h2 className="text-sm font-semibold text-foreground">Managed in the Agents workspace</h2>
              <p className="text-sm text-muted-foreground">
                Configure instructions, persistence, external harnesses, Team Machine placement, memory consolidation,
                MCP tool policies, and multi-agent swarms in one place.
              </p>
            </div>
            <div className="flex flex-wrap items-center gap-2">
              <Button type="button" size="sm" onClick={() => onOpenAgentsWorkspace(detail)}>
                {detail && detail !== "new" ? "Open agent in Agents workspace" : "Open Agents workspace"}
                <Icon icon={ArrowRight01Icon} className="size-3.5" aria-hidden="true" />
              </Button>
              {detail && (
                <Button type="button" variant="ghost" size="sm" onClick={() => onOpenAgentsWorkspace(null)}>
                  View all agents
                </Button>
              )}
            </div>
          </div>
        </div>
      </div>
    </section>
  );
}

function SettingsBody({
  section,
  detail,
  onDetailChange,
  onOpenAgentsWorkspace,
  onOpenDirectory,
  usage,
  onUsageChange,
}: {
  section: string | null;
  detail: string | null;
  onDetailChange: (detail: string | null) => void;
  onOpenAgentsWorkspace: (profileId?: string | null) => void;
  onOpenDirectory: (section: "users" | "teams") => void;
  usage: ChatRoute["usage"];
  onUsageChange: (usage: ChatRoute["usage"]) => void;
}) {
  switch (section) {
    case "workspace":
      return <WorkspaceSection onOpenProfiles={(profileId) => onOpenAgentsWorkspace(profileId ?? null)} />;
    case "usage":
      return (
        <UsageSection detail={detail} onDetailChange={onDetailChange} usage={usage} onUsageChange={onUsageChange} />
      );
    case "profiles":
    case "guild-agents":
    case "kagent-registry":
    case "managed-assistant":
    case "harnesses":
      return (
        <AgentsWorkspaceHandoff
          detail={section === "profiles" ? detail : null}
          onOpenAgentsWorkspace={onOpenAgentsWorkspace}
        />
      );
    case "executors":
      return <TeamExecutorsSection />;
    case "users":
      return <UsersSection detail={detail} onDetailChange={onDetailChange} />;
    case "teams":
      return <TeamsSection detail={detail} onDetailChange={onDetailChange} />;
    case "identity":
      return <IdentitySection detail={detail} onDetailChange={onDetailChange} onOpenDirectory={onOpenDirectory} />;
    case "integrations":
      return <IntegrationsSection detail={detail} onDetailChange={onDetailChange} />;
    case "llm-gateway":
      return <LLMGatewaySection />;
    default:
      return null;
  }
}
