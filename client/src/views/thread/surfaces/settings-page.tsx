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
    <div className="min-h-0 min-w-0 flex-1 overflow-y-auto overscroll-contain bg-background" data-scrollable>
      <div className="work-page-content py-6 sm:py-10">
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
    </div>
  );
}
