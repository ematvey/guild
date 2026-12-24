import type { ChatSummary } from "../../lib/api/chats";
import { sidebarGrouping } from "../projects/projects";
// Sidebar markup contracts: the chat row's status affordances, the project
// row's machine label and fold-out toggle, and the panel headers' controls.

import { describe, expect, it } from "vitest";
import { renderToStaticMarkup } from "react-dom/server";
import { ChatListItem, ProjectHeader } from "./rows";
import { ChatsPanel } from "./chats-panel";
import { WorkNavigation } from "../sidebar-rail";
import { OrgSettingsPanel, SettingsPanel } from "./settings-panel";
import { parseChatRoute } from "../thread/route";

const idle = { generating: false, unread: false };

describe("ChatListItem", () => {
  it("marks the open chat and offers rename and archive", () => {
    const html = renderToStaticMarkup(
      <ChatListItem
        title="Deploy notes"
        active
        status={idle}
        onClick={() => {}}
        onRename={() => {}}
        onArchive={() => {}}
      />,
    );
    expect(html).toContain("Deploy notes");
    expect(html).toContain("bg-sidebar-accent");
    expect(html).toContain("Row actions");
  });

  it("leads a routine's chat with the routine mark", () => {
    const marked = renderToStaticMarkup(
      <ChatListItem title="Jira digest" active={false} status={idle} onClick={() => {}} routine="Jira digest" />,
    );
    expect(marked).toContain("data-routine-mark");
    expect(marked).toContain("Scheduled task: Jira digest");
    const plain = renderToStaticMarkup(
      <ChatListItem title="Deploy notes" active={false} status={idle} onClick={() => {}} />,
    );
    expect(plain).not.toContain("data-routine-mark");
  });

  it("shows a spinner while a descendant is working", () => {
    const html = renderToStaticMarkup(
      <ChatListItem
        title="t"
        active={false}
        status={{ generating: false, working: true, unread: false }}
        onClick={() => {}}
      />,
    );
    expect(html).toContain("animate-spin");
    expect(html).toContain('aria-label="Working"');
    expect(html).not.toContain("unseen replies");
  });

  it("keeps a fixed row height and a title line box when the title is empty", () => {
    const html = renderToStaticMarkup(<ChatListItem title="" active={false} status={idle} onClick={() => {}} />);
    expect(html).toContain("h-8");
    expect(html).toContain("data-title-placeholder");
  });

  it("shows a spinner while generating and a dot when unread", () => {
    const generating = renderToStaticMarkup(
      <ChatListItem title="t" active={false} status={{ generating: true, unread: true }} onClick={() => {}} />,
    );
    expect(generating).toContain("animate-spin");
    expect(generating).not.toContain("unseen replies");
    const unread = renderToStaticMarkup(
      <ChatListItem title="t" active={false} status={{ generating: false, unread: true }} onClick={() => {}} />,
    );
    expect(unread).toContain("unseen replies");
  });

  it("hides the row menu when no action is available", () => {
    const html = renderToStaticMarkup(<ChatListItem title="t" active={false} status={idle} onClick={() => {}} />);
    expect(html).not.toContain("Row actions");
  });

  it("omits folder icons and hides the row menu on mobile when requested", () => {
    const html = renderToStaticMarkup(
      <ChatListItem
        title="Project thread"
        project
        active={false}
        status={idle}
        hideMenuOnMobile
        onClick={() => {}}
        onRename={() => {}}
      />,
    );
    expect(html).not.toContain('aria-label="Project chat"');
    expect(html).toContain("max-md:hidden");
    expect(html).not.toContain("pointer-coarse:max-w-none");
  });
});

describe("ProjectHeader", () => {
  const base = {
    name: "guild",
    folder: "/home/u/guild",
    status: idle,
    open: false,
    onToggle: () => {},
    onRename: () => {},
    onArchive: () => {},
  };

  it("carries the machine name and its online dot", () => {
    const html = renderToStaticMarkup(
      <ProjectHeader {...base} open={undefined} machine={{ name: "dev-1", online: true }} />,
    );
    expect(html).toContain("dev-1");
    expect(html).toContain("bg-emerald-500");
    expect(html.indexOf('aria-label="Online"')).toBeLessThan(html.indexOf(">dev-1<"));
    expect(html).toContain('title="/home/u/guild"');
  });

  it("hides the dot while the machine state is unknown", () => {
    const html = renderToStaticMarkup(
      <ProjectHeader {...base} open={undefined} machine={{ name: "dev-1", online: undefined }} />,
    );
    expect(html).toContain("dev-1");
    expect(html).not.toContain("bg-emerald-500");
    expect(html).not.toContain("bg-muted-foreground/40");
  });

  it("shows a persistent new-chat action without folder icon or machine details in the sidebar", () => {
    const html = renderToStaticMarkup(
      <ProjectHeader
        {...base}
        open
        hideMenuOnMobile
        machine={{ name: "dev-1", online: true }}
        onNewChat={() => {}}
        onPin={() => {}}
      />,
    );
    expect(html).not.toContain('data-icon="folder-open"');
    expect(html).not.toContain('data-icon="folder"');
    expect(html).not.toContain("dev-1");
    expect(html).not.toContain("bg-emerald-500");
    expect(html.indexOf("New chat in this project")).toBeLessThan(html.indexOf("max-w-0 shrink-0"));
    expect(html).toContain("max-md:hidden");
    expect(html).not.toContain("pointer-coarse:max-w-none");
    expect(html).not.toContain('aria-label="Pin"');
    const pinned = renderToStaticMarkup(<ProjectHeader {...base} pinned onPin={() => {}} />);
    expect(pinned).not.toContain('aria-label="Unpin"');
    expect(pinned).not.toContain('aria-label="Pinned"');
  });
});

describe("panels", () => {
  it("shows the former personal inbox as a regular thread ordered by activity", () => {
    const ordinary: ChatSummary = {
      id: "regular",
      org_id: "org",
      user_id: "member",
      title: "Assistant",
      created_at: "2026-11-21T10:00:00Z",
      last_activity_at: "2026-11-21T12:00:00Z",
      generating: false,
      working: false,
      unread: false,
      blocked: false,
      machine_online: false,
      type: "user",
      archived: false,
      deleted: false,
    };
    const inbox: ChatSummary = {
      ...ordinary,
      id: "inbox",
      title: "My renamed assistant",
      last_activity_at: "2026-11-21T09:00:00Z",
    };
    const render = (chats: ChatSummary[]) =>
      renderToStaticMarkup(
        <ChatsPanel
          grouping={sidebarGrouping(chats)}
          loadingChats={false}
          chatId={null}
          onOpenChat={() => {}}
          onRenameChat={() => {}}
          onArchiveChat={() => {}}
          onDeleteChat={() => {}}
        />,
      );
    const html = render([ordinary, inbox]);
    expect(html).not.toContain('aria-label="Assistant conversations"');
    expect(html.indexOf(">My renamed assistant<")).toBeGreaterThan(html.indexOf(">Assistant<"));
    expect(html.split(">My renamed assistant<")).toHaveLength(2);
    expect(html.match(/title="Row actions"/g)).toHaveLength(2);
  });

  it("keeps New and Search above history and Projects on its own page", () => {
    const props = {
      grouping: sidebarGrouping([]),
      projects: [],
      onNewProject: () => {},
      loadingChats: false,
      chatId: null,
      onOpenChat: () => {},
    };
    const history = renderToStaticMarkup(<ChatsPanel {...props} />);
    const projects = renderToStaticMarkup(<ChatsPanel {...props} mode="projects" />);
    const navigation = renderToStaticMarkup(
      <WorkNavigation
        active="projects"
        onNewChat={() => {}}
        onSearch={() => {}}
        onProjects={() => {}}
        onTabChange={() => {}}
      />,
    );
    expect(navigation).toContain(">New<");
    expect(navigation).toContain('aria-haspopup="dialog"');
    expect(navigation).toContain(">Search<");
    expect(history).toContain("No conversations yet.");
    expect(history).not.toContain('aria-label="Projects"');
    expect(projects).toContain("New project");
    expect(projects).toContain('aria-label="Projects"');
  });

  it("omits workspace administration from Work settings", () => {
    const html = renderToStaticMarkup(<SettingsPanel activeSection={null} onSelectSection={() => {}} />);
    expect(html).not.toContain(">User<");
    expect(html).not.toContain("Workspace");
  });

  it("marks the active settings section and renders Back to app", () => {
    const html = renderToStaticMarkup(
      <SettingsPanel activeSection="appearance" onSelectSection={() => {}} onBackToApp={() => {}} />,
    );
    expect(html).not.toContain("Workspace");
    expect(html).toContain("Back to app");
    expect(html).not.toContain('aria-label="Close sidebar"');
    expect(html).toContain('aria-current="page"');
    expect(html).toContain("guild-sidebar-current");

    const mobileHtml = renderToStaticMarkup(
      <SettingsPanel activeSection="appearance" onSelectSection={() => {}} onBackToApp={() => {}} onClose={() => {}} />,
    );
    expect(mobileHtml).toContain('aria-label="Close sidebar"');
  });

  it("renders Organization settings sidebar with Back to app and grouped org sections", () => {
    const route = parseChatRoute("/org/integrations");
    const html = renderToStaticMarkup(
      <OrgSettingsPanel route={route} workspaceName="Acme Corp" onNavigate={() => {}} onBackToApp={() => {}} />,
    );
    expect(html).toContain("Back to app");
    expect(html).not.toContain('aria-label="Close sidebar"');
    expect(html).toContain("Organization settings");
    expect(html).toContain("Acme Corp");
    expect(html).toContain("Profiles");
    expect(html).toContain("Integrations");
    expect(html).toContain("Models &amp; LLM");
    expect(html).toContain("Workspace");
    expect(html).toContain("Identity &amp; Provisioning");
    expect(html).toContain("Users");
    expect(html).toContain("Teams");
    expect(html).toContain("Skills");
    expect(html).toContain("Apps");
    expect(html).toContain("Activity");
    expect(html).toContain("Usage");
    expect(html).toContain('aria-current="page"');

    const mobileHtml = renderToStaticMarkup(
      <OrgSettingsPanel
        route={route}
        workspaceName="Acme Corp"
        onNavigate={() => {}}
        onBackToApp={() => {}}
        onClose={() => {}}
      />,
    );
    expect(mobileHtml).toContain('aria-label="Close sidebar"');
  });
});
