import type { PushRoute } from "../../client/src/views/thread/hooks/use-thread-route";
import type { ChatRoute } from "../../client/src/views/thread/route";
import { IntegrationsSection } from "./integrations/IntegrationsSection";
import { LLMGatewaySection } from "./integrations/LLMGatewaySection";
import { HarnessesSection } from "./runtime/HarnessesSection";
import { ProfilesSection } from "./runtime/ProfilesSection";
import IdentitySection from "./settings/IdentitySection";
import TeamsSection from "./settings/TeamsSection";
import UsageSection from "./settings/UsageSection";
import UsersSection from "./settings/UsersSection";
import WorkspaceSection from "./settings/WorkspaceSection";

const LEGACY_PROFILE_SECTIONS = new Set(["guild-agents", "kagent-registry", "managed-assistant"]);

export function ControlSettings({ route, pushRoute }: { route: ChatRoute; pushRoute: PushRoute }) {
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
  return (
    <div className="min-h-0 min-w-0 flex-1 overflow-y-auto">
      <div className="console-content">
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
      return (
        <ProfilesSection
          detail={section === "profiles" ? detail : null}
          onDetailChange={onDetailChange}
          onOpenHarnesses={() => onOpenSection("harnesses")}
        />
      );
    case "harnesses":
      return <HarnessesSection detail={detail} onDetailChange={onDetailChange} />;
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
