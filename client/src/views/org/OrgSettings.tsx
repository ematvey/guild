import type { PushRoute } from "../thread/hooks/use-thread-route";
import type { ChatRoute } from "../thread/route";
import { LEGACY_PROFILE_SECTIONS } from "../settings/section-nav";
import { IntegrationsSection } from "./integrations/IntegrationsSection";
import { LLMGatewaySection } from "./integrations/LLMGatewaySection";
import { ProfilesSection } from "./runtime/ProfilesSection";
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
  const onOpenSection = (settingsSection: string, settingsDetail: string | null = null) =>
    pushRoute({ tab: "settings", settingsSection, settingsDetail });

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
          onOpenSection={onOpenSection}
          usage={route.usage}
          onUsageChange={(usage) => pushRoute({ usage })}
        />
      </div>
    </div>
  );
}

export const ControlSettings = OrgSettings;

function SettingsBody({
  section,
  detail,
  onDetailChange,
  onOpenSection,
  usage,
  onUsageChange,
}: {
  section: string | null;
  detail: string | null;
  onDetailChange: (detail: string | null) => void;
  onOpenSection: (section: string, detail?: string | null) => void;
  usage: ChatRoute["usage"];
  onUsageChange: (usage: ChatRoute["usage"]) => void;
}) {
  switch (section) {
    case "workspace":
      return <WorkspaceSection onOpenProfiles={(profileId) => onOpenSection("profiles", profileId ?? null)} />;
    case "usage":
      return (
        <UsageSection detail={detail} onDetailChange={onDetailChange} usage={usage} onUsageChange={onUsageChange} />
      );
    case "profiles":
    case "guild-agents":
    case "kagent-registry":
    case "managed-assistant":
    case "harnesses":
      return <ProfilesSection detail={section === "profiles" ? detail : null} onDetailChange={onDetailChange} />;
    case "executors":
      return <TeamExecutorsSection />;
    case "users":
      return <UsersSection detail={detail} onDetailChange={onDetailChange} />;
    case "teams":
      return <TeamsSection detail={detail} onDetailChange={onDetailChange} />;
    case "identity":
      return <IdentitySection detail={detail} onDetailChange={onDetailChange} />;
    case "integrations":
      return <IntegrationsSection detail={detail} onDetailChange={onDetailChange} />;
    case "llm-gateway":
      return <LLMGatewaySection />;
    default:
      return null;
  }
}
