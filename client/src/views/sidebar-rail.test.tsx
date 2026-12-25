import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { SidebarMenu, WorkSidebarHeader } from "./sidebar-rail";
import { MobileNavBar } from "./thread/surfaces/route-page";

function menu(extra: Partial<Parameters<typeof SidebarMenu>[0]> = {}) {
  return renderToStaticMarkup(
    <SidebarMenu
      onOpenSettings={() => {}}
      onSetupDevice={() => {}}
      onOpenOrgSettings={() => {}}
      onOpenHelp={() => {}}
      email="member@example.com"
      onSignOut={() => {}}
      {...extra}
    />,
  );
}

describe("SidebarMenu", () => {
  it("uses a single account trigger in the open sidebar", () => {
    const html = menu();
    expect(html).toContain('title="Account"');
    expect(html).not.toContain('aria-label="Expand sidebar"');
  });

  it("keeps the top row on the fixed Medium layout tokens", () => {
    const html = renderToStaticMarkup(<WorkSidebarHeader onToggle={() => {}} />);
    expect(html).toContain("h-11");
    expect(html).toContain("[--ui-scale:1]");
    expect(html).toContain("[--spacing:0.25rem]");
    expect(html).toContain("[--text-sm:14px]");
  });

  it("keeps the same desktop header controls in both sidebar states", () => {
    const collapsed = renderToStaticMarkup(<WorkSidebarHeader expanded={false} onToggle={() => {}} />);
    const expanded = renderToStaticMarkup(<WorkSidebarHeader expanded onToggle={() => {}} />);
    expect(collapsed).toContain('aria-expanded="false"');
    expect(expanded).toContain('aria-expanded="true"');
    for (const html of [collapsed, expanded]) {
      expect(html).toContain('aria-label="Toggle sidebar"');
      expect(html).toContain('aria-label="Go back"');
      expect(html).toContain('aria-label="Go forward"');
    }
  });

  it("includes back and forward controls in the mobile drawer header", () => {
    const mobile = renderToStaticMarkup(<WorkSidebarHeader onClose={() => {}} />);
    expect(mobile).toContain('aria-label="Go back"');
    expect(mobile).toContain('aria-label="Go forward"');
    expect(mobile).toContain('aria-label="Close sidebar"');
  });

  it("includes sidebar, back, and forward controls in the mobile nav bar", () => {
    const bar = renderToStaticMarkup(<MobileNavBar onOpenDrawer={() => {}} title="Spaces" />);
    expect(bar).toContain('aria-label="Open sidebar"');
    expect(bar).toContain('aria-label="Go back"');
    expect(bar).toContain('aria-label="Go forward"');
    expect(bar).toContain("Spaces");
  });
});
