import {
  Activity01Icon,
  ArrowLeft02Icon,
  CpuIcon,
  DashboardSquare01Icon,
  Layers01Icon,
  PackageIcon,
  Plug01Icon,
  Robot01Icon,
  ServerStack01Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Button } from "@guild/ui/components/button";
import { OVERLAY_TITLE_BAR, titleBarDragDeep } from "../../lib/titlebar";
import { APPS_HOME } from "../apps/apps-route";
import { AGENTS_ACTIVITY } from "../agents/agents-route";
import { SPACES_HOME } from "../spaces/spaces-route";
import { SKILLS_CATALOG } from "../skills/skills-route";
import { SETTINGS_SECTIONS } from "../settings/settings-catalog";
import { LEGACY_PROFILE_SECTIONS } from "../settings/section-nav";
import { CHAT_ROOT, type ChatRoute, type RoutePatch } from "../thread/route";
import { CloseSidebarButton } from "./chrome";
import { FadeText } from "@guild/ui/components/fade-text";

const ORG_CATALOG = { ...SKILLS_CATALOG, management: true } as const;
const ORG_APPS = { ...APPS_HOME, management: true } as const;
const ORG_SPACES = { ...SPACES_HOME, management: true } as const;

const ORG_SECTIONS = [
  ...SETTINGS_SECTIONS.filter(({ group }) => group === "workspace"),
  { id: "profiles" as const, label: "Profiles", icon: <Icon icon={Robot01Icon} className="size-4" />, admin: true },
  {
    id: "executors" as const,
    label: "Team Executors",
    icon: <Icon icon={ServerStack01Icon} className="size-4" />,
    admin: true,
  },
  {
    id: "integrations" as const,
    label: "Integrations",
    icon: <Icon icon={Plug01Icon} className="size-4" />,
    admin: true,
  },
  { id: "llm-gateway" as const, label: "Models & LLM", icon: <Icon icon={CpuIcon} className="size-4" />, admin: true },
];

function BackToAppButton({ onBackToApp, onClose }: { onBackToApp: () => void; onClose?: () => void }) {
  return (
    <div
      {...titleBarDragDeep}
      className={`flex shrink-0 items-center gap-1 pl-1.5 pr-1.5 pb-1 ${OVERLAY_TITLE_BAR ? "pt-[44px]" : "pt-2"}`}
    >
      <Button
        variant="ghost"
        size="sm"
        className="h-8 min-w-0 flex-1 justify-start px-2 text-sm font-normal text-muted-foreground hover:text-sidebar-foreground pointer-coarse:h-10"
        onClick={onBackToApp}
      >
        <Icon icon={ArrowLeft02Icon} aria-hidden="true" />
        <FadeText>Back to app</FadeText>
      </Button>
      {onClose && <CloseSidebarButton onClose={onClose} />}
    </div>
  );
}

export function SettingsPanel({
  activeSection,
  onSelectSection,
  onBackToApp,
  onClose,
}: {
  /** The section rendered in the main pane; null = none picked yet. */
  activeSection: string | null;
  /** A section pick renders that section in the main pane. */
  onSelectSection: (id: string) => void;
  /** Returns from Settings mode back to the main app. */
  onBackToApp?: () => void;
  /** Mobile drawer close action, placed alongside Back to app. */
  onClose?: () => void;
}) {
  const visible = SETTINGS_SECTIONS.filter((section) => section.group === "user");
  return (
    <div className="flex min-h-0 w-full flex-1 flex-col">
      {onBackToApp && <BackToAppButton onBackToApp={onBackToApp} onClose={onClose} />}
      <div className="mx-1.5 mb-2 border-b border-border/60 px-2 pb-2.5 pt-2 font-semibold text-sidebar-foreground">
        Settings
      </div>
      <nav aria-label="Settings sections" className="min-h-0 w-full flex-1 space-y-0.5 pl-1.5 pr-0.5 pb-4">
        {visible.map((section) => (
          <Button
            key={section.id}
            variant="ghost"
            size="sm"
            onClick={() => onSelectSection(section.id)}
            aria-current={activeSection === section.id ? "page" : undefined}
            className="guild-sidebar-current h-8 w-full justify-start px-2 text-sm font-normal pointer-coarse:h-10"
          >
            {section.icon}
            <FadeText>{section.label}</FadeText>
          </Button>
        ))}
      </nav>
    </div>
  );
}

export function OrgSettingsPanel({
  route,
  workspaceName,
  onNavigate,
  onBackToApp,
  onClose,
}: {
  route: ChatRoute;
  workspaceName?: string;
  onNavigate: (patch: RoutePatch) => void;
  onBackToApp: () => void;
  onClose?: () => void;
}) {
  const settingsItems = (ids: string[]) =>
    ORG_SECTIONS.filter(({ id }) => ids.includes(id)).map(({ id, label, icon }) => ({
      id,
      label,
      icon,
      active:
        route.tab === "settings" &&
        (route.settingsSection === id ||
          (id === "profiles" && route.settingsSection !== null && LEGACY_PROFILE_SECTIONS.has(route.settingsSection))),
      destination: { ...CHAT_ROOT, tab: "settings", settingsSection: id, settingsDetail: null } satisfies RoutePatch,
    }));

  const isActivityRoute = route.agents !== null && ["activity", "run", "trace", "chat"].includes(route.agents.view);

  const groups = [
    {
      label: "Runtime",
      items: settingsItems(["profiles", "executors"]),
    },
    {
      label: "Configuration",
      items: settingsItems(["integrations", "llm-gateway"]),
    },
    {
      label: "Organization",
      items: settingsItems(["workspace", "identity", "users", "teams"]),
    },
    {
      label: "Workspace",
      items: [
        {
          id: "org-skills",
          label: "Skills",
          icon: <Icon icon={PackageIcon} className="size-4" />,
          active: route.skills?.management === true,
          destination: { ...CHAT_ROOT, skills: ORG_CATALOG } satisfies RoutePatch,
        },
        {
          id: "org-apps",
          label: "Apps",
          icon: <Icon icon={DashboardSquare01Icon} className="size-4" />,
          active: route.apps?.management === true,
          destination: { ...CHAT_ROOT, apps: ORG_APPS } satisfies RoutePatch,
        },
        {
          id: "org-spaces",
          label: "Spaces",
          icon: <Icon icon={Layers01Icon} className="size-4" />,
          active: route.spaces?.management === true,
          destination: { ...CHAT_ROOT, spaces: ORG_SPACES } satisfies RoutePatch,
        },
      ],
    },
    {
      label: "Monitoring",
      items: [
        {
          id: "org-activity",
          label: "Activity",
          icon: <Icon icon={Activity01Icon} className="size-4" />,
          active: isActivityRoute,
          destination: { ...CHAT_ROOT, agents: AGENTS_ACTIVITY } satisfies RoutePatch,
        },
        ...settingsItems(["usage"]),
      ],
    },
  ];

  return (
    <div className="flex min-h-0 w-full flex-1 flex-col">
      <BackToAppButton onBackToApp={onBackToApp} onClose={onClose} />
      <div className="mx-1.5 mb-3 border-b border-border/60 px-2 pb-2.5 pt-2">
        <FadeText as="div" className="font-semibold text-sidebar-foreground">
          Organization settings
        </FadeText>
        {workspaceName && (
          <FadeText as="div" className="text-muted-foreground" title={workspaceName}>
            {workspaceName}
          </FadeText>
        )}
      </div>
      <nav aria-label="Organization settings navigation" className="min-h-0 w-full flex-1 space-y-4 pl-1.5 pr-0.5 pb-4">
        {groups.map(({ label, items }) => (
          <section key={label} aria-label={label} className="space-y-0.5">
            <h2 className="px-2 pb-1 font-medium text-muted-foreground">{label}</h2>
            {items.map((item) => (
              <Button
                key={item.id}
                variant="ghost"
                size="sm"
                onClick={() => onNavigate(item.destination)}
                aria-current={item.active ? "page" : undefined}
                className="guild-sidebar-current h-8 w-full justify-start px-2 text-sm font-normal pointer-coarse:h-10"
              >
                {item.icon}
                <FadeText>{item.label}</FadeText>
              </Button>
            ))}
          </section>
        ))}
      </nav>
    </div>
  );
}
