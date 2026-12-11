import { SettingsSectionPane } from "../../settings/settings-sections";

export function SettingsPage(props: {
  section: string;
  email: string;
  displayName?: string | null;
  avatarUrl?: string | null;
  role: string;
  onSetupDevice?: () => void;
  detail?: string | null;
  onDetailChange?: (detail: string | null) => void;
}) {
  return (
    <div
      className="min-h-0 min-w-0 flex-1 overflow-y-auto bg-card [--page-section-background:var(--card)]"
      data-scrollable
    >
      <SettingsSectionPane
        sectionId={props.section}
        email={props.email}
        displayName={props.displayName}
        avatarUrl={props.avatarUrl}
        role={props.role}
        onSetupDevice={props.onSetupDevice}
        detail={props.detail}
        onDetailChange={props.onDetailChange}
      />
    </div>
  );
}
