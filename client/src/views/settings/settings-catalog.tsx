import {
  Building03Icon,
  ColorsIcon,
  CpuIcon,
  InformationCircleIcon,
  Key01Icon,
  Notification01Icon,
  Plug01Icon,
  ShieldCheckIcon,
  SparklesIcon,
  UserGroupIcon,
  UserIcon,
  UserMultiple02Icon,
} from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { isAdminSection, type SettingsSectionId as SectionId } from "./section-nav";

export interface SectionDef {
  id: SectionId;
  label: string;
  icon: React.ReactNode;
  group: "user" | "workspace";
  /** Admin-only, from `isAdminSection`: hidden from a member's nav and
   *  never rendered for one. */
  admin: boolean;
}

/// The section catalog: the sidebar rail's Settings tab nav plus the inline
/// main-pane rendering.
export const SETTINGS_SECTIONS: SectionDef[] = (
  [
    { id: "account", label: "Account", icon: <Icon icon={UserIcon} className="size-4" />, group: "user" },
    { id: "appearance", label: "Appearance", icon: <Icon icon={ColorsIcon} className="size-4" />, group: "user" },
    {
      id: "notifications",
      label: "Notifications",
      icon: <Icon icon={Notification01Icon} className="size-4" />,
      group: "user",
    },
    { id: "gateway", label: "LLM Gateway", icon: <Icon icon={Key01Icon} className="size-4" />, group: "user" },
    { id: "mcp", label: "MCP servers", icon: <Icon icon={Plug01Icon} className="size-4" />, group: "user" },
    { id: "machine", label: "Devices", icon: <Icon icon={CpuIcon} className="size-4" />, group: "user" },
    { id: "about", label: "About", icon: <Icon icon={InformationCircleIcon} className="size-4" />, group: "user" },
    {
      id: "workspace",
      label: "Workspace",
      icon: <Icon icon={Building03Icon} className="size-4" />,
      group: "workspace",
    },
    { id: "usage", label: "Usage", icon: <Icon icon={SparklesIcon} className="size-4" />, group: "workspace" },
    { id: "users", label: "Users", icon: <Icon icon={UserMultiple02Icon} className="size-4" />, group: "workspace" },
    { id: "teams", label: "Teams", icon: <Icon icon={UserGroupIcon} className="size-4" />, group: "workspace" },
    {
      id: "identity",
      label: "Identity & Provisioning",
      icon: <Icon icon={ShieldCheckIcon} className="size-4" />,
      group: "workspace",
    },
  ] satisfies Omit<SectionDef, "admin">[]
).map((s) => ({ ...s, admin: isAdminSection(s.id) }));
