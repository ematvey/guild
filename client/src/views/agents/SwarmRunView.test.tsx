// @vitest-environment happy-dom
import { cleanup, fireEvent, render } from "@testing-library/react";
import { renderToStaticMarkup } from "react-dom/server";
import { afterEach, expect, it } from "vitest";
import { applyWorkspaceSync, workspaceSyncStore } from "../../lib/workspace-sync-store";
import { exchanges, excerpt, resolveView, panelRoute, SwarmRunView } from "./SwarmRunView";

afterEach(() => {
  cleanup();
});
it("keeps human requests and broadcasts visible between directed exchanges", () => {
  const peer = {
    id: "1",
    created_at: "",
    author_label: "A",
    body: "test",
    sender_handle: "a",
    addressed_handles: ["b"],
  };
  const human = { ...peer, sender_handle: undefined };
  const broadcast = { ...peer, addressed_handles: [] };
  const rows = [peer, peer, human, peer, broadcast, peer, peer];
  expect(exchanges(rows).map((group) => group.length)).toEqual([2, 1, 1, 1, 2]);
  expect(exchanges(rows).flat()).toEqual(rows);
});
it("opens activity on entry and folds code in previews", () => {
  expect(resolveView("unknown")).toBe("activity");
  expect(resolveView("timeline")).toBe("activity");
  expect(excerpt("Test\n```json\n{}\n``` done")).toBe("Test [code] done");
});

it.each(["brief", "team", "timeline"] as const)("allows mobile swipes in %s", (view) => {
  const html = renderToStaticMarkup(
    <SwarmRunView
      view={resolveView(view)}
      route={view}
      peers={[]}
      posts={[]}
      display={(h) => h}
      members={[]}
      composerHeight={80}
      mention={() => {}}
      change={() => {}}
      onTask={() => {}}
    />,
  );
  expect(html).toMatch(/<div data-scrollable="true" class="[^"]*overflow-y-auto/);
});

it("restores an expanded file revision alongside chat", () => {
  expect(panelRoute("chat:files:dir%2Fa%3Ab%7E.md:abc:wide")).toEqual({
    panel: "files",
    key: "dir/a:b~.md",
    rev: "abc",
    expanded: true,
  });
});

it("renders current state posture, focus, halt reasons, and middle-dropped messages", () => {
  const longBody = [
    "Candidate passed staging checks.",
    "",
    "```text",
    "step 1 ok",
    "step 2 ok",
    "step 3 ok",
    "step 4 ok",
    "step 5 ok",
    "step 6 ok",
    "step 7 ok",
    "step 8 ok",
    "```",
    "",
    "Ready for live cutover confirmation.",
  ].join("\n");
  const html = renderToStaticMarkup(
    <SwarmRunView
      view="activity"
      route="activity"
      peers={[
        {
          handle: "verifier-1",
          working: false,
          status: "idle",
          turn_count: 4,
          brief: "Verify search parity",
        },
        {
          handle: "lead-1",
          working: true,
          status: "working",
          turn_count: 9,
          turn_started_at: new Date().toISOString(),
          current_focus: "Reviewing parity report before cutover",
        },
        {
          handle: "dba-1",
          working: false,
          status: "paused",
          turn_count: 2,
          status_reason: "Paused with queued work",
        },
      ]}
      posts={[
        {
          id: "p1",
          created_at: "2027-01-02T00:02:00Z",
          author_label: "@lead-1",
          sender_handle: "lead-1",
          addressed_handles: [],
          human_reply: true,
          body: longBody,
        },
      ]}
      display={(h) => h}
      members={[]}
      composerHeight={80}
      mention={() => {}}
      change={() => {}}
      onTask={() => {}}
    />,
  );
  expect(html).toContain("1 working");
  expect(html).toContain("1 paused");
  expect(html).toContain("1 idle");
  expect(html).toContain("Reviewing parity report before cutover");
  expect(html).toContain("Paused with queued work");
  expect(html).not.toContain("Needs human reply");
  expect(html).not.toContain("→ You");
  expect(html).toContain("Everyone");
  expect(html).toContain("lines omitted · Show middle");
  expect(html).toContain("Ready for live cutover confirmation.");
  // Active working peer appears before paused and idle peers.
  expect(html.indexOf("@lead-1")).toBeLessThan(html.indexOf("@dba-1"));
  expect(html.indexOf("@dba-1")).toBeLessThan(html.indexOf("@verifier-1"));
});

it("collapses older dormant peers behind an on-demand Show all button", () => {
  const html = renderToStaticMarkup(
    <SwarmRunView
      view="activity"
      route="activity"
      peers={[{ handle: "lead-1", working: true, status: "working", turn_count: 2 }]}
      dormantCount={4}
      onToggleShowDormant={() => {}}
      posts={[]}
      display={(h) => h}
      members={[]}
      composerHeight={80}
      mention={() => {}}
      change={() => {}}
      onTask={() => {}}
    />,
  );
  expect(html).toContain("+ 4 dormant · Show all");
});

it("hydrates the inline SwarmMemberEditor immediately when expanding a live peer", () => {
  const html = renderToStaticMarkup(
    <SwarmRunView
      view="activity"
      route="activity:team:lead-1"
      peers={[
        {
          id: "peer-1",
          handle: "lead-1",
          profile_label: "Lead Architect",
          role_summary: "Owns architecture",
          system_prompt: "Keep modules cohesive.",
          model_route: "claude-sonnet-4-5",
          machine_pool: "box-a",
          runtime_kind: "guild",
          working: false,
          status: "idle",
          turn_count: 3,
        },
      ]}
      posts={[]}
      display={(h) => h}
      members={[]}
      composerHeight={80}
      mention={() => {}}
      change={() => {}}
      onTask={() => {}}
      onUpdatePeer={async () => {}}
      onRetirePeer={async () => {}}
    />,
  );
  expect(html).not.toContain("Loading agent");
  expect(html).toContain("Lead Architect");
  expect(html).toContain("Owns architecture");
  expect(html).toContain("claude-sonnet-4-5");
  expect(html).toContain("box-a");
  expect(html).toContain("Applies on next turn");
  expect(html).toContain("Retire");
});

it("renders live Settings tab with Name, Shared instructions, Machine pool, and Save as template", () => {
  const html = renderToStaticMarkup(
    <SwarmRunView
      view="activity"
      route="activity:settings"
      instance={{
        id: "inst-1",
        slug: "incident-triage",
        label: "Incident Triage",
        instructions: "Coordinate via shared files.",
        machine_pool: "pool-east",
        personal: true,
        peers: [],
        posts: [],
      }}
      peers={[]}
      posts={[]}
      display={(h) => h}
      members={[]}
      composerHeight={80}
      mention={() => {}}
      change={() => {}}
      onTask={() => {}}
      onUpdateInstance={async () => {}}
      onSaveAsTemplate={async () => {}}
    />,
  );
  expect(html).toContain("Swarm name");
  expect(html).toContain("Incident Triage");
  expect(html).toContain("Shared instructions");
  expect(html).toContain("Machine pool");
  expect(html).toContain("pool-east");
  expect(html).toContain("Save as template");
});

it("preserves unsaved peer edits across incoming live snapshots", () => {
  const basePeer = {
    id: "peer-1",
    handle: "lead-1",
    profile_label: "Lead Architect",
    role_summary: "Owns architecture",
    system_prompt: "Keep modules cohesive.",
    model_route: "claude-sonnet-4-5",
    machine_pool: "box-a",
    runtime_kind: "guild",
    mcp_policy: { mode: "all_allowed" as const },
    working: false,
    status: "idle" as const,
    turn_count: 3,
  };
  const { getByLabelText, queryByText, rerender } = render(
    <SwarmRunView
      view="activity"
      route="activity:team:lead-1"
      peers={[basePeer]}
      posts={[]}
      display={(h) => h}
      members={[]}
      composerHeight={80}
      mention={() => {}}
      change={() => {}}
      onTask={() => {}}
      onUpdatePeer={async () => {}}
      onRetirePeer={async () => {}}
    />,
  );

  const nameInput = getByLabelText("Name") as HTMLInputElement;
  expect(nameInput.value).toBe("Lead Architect");
  fireEvent.change(nameInput, { target: { value: "Edited Live Name" } });
  expect(nameInput.value).toBe("Edited Live Name");
  expect(queryByText("Save changes")).not.toBeNull();

  // Incoming live snapshot: peer flips to working with fresh object references and updated turn_count.
  rerender(
    <SwarmRunView
      view="activity"
      route="activity:team:lead-1"
      peers={[
        {
          ...basePeer,
          working: true,
          status: "working",
          turn_count: 4,
          mcp_policy: { mode: "all_allowed" },
        },
      ]}
      posts={[]}
      display={(h) => h}
      members={[]}
      composerHeight={80}
      mention={() => {}}
      change={() => {}}
      onTask={() => {}}
      onUpdatePeer={async () => {}}
      onRetirePeer={async () => {}}
    />,
  );

  expect((getByLabelText("Name") as HTMLInputElement).value).toBe("Edited Live Name");
  expect(queryByText("Save changes")).not.toBeNull();
});

it("keeps workspace_sync swarms as an array and applies additive swarm_instances separately", () => {
  applyWorkspaceSync("swarms", undefined, [{ id: "tpl-1", label: "Blueprint", participants: [] }]);
  applyWorkspaceSync("swarm_instances", undefined, [{ id: "inst-1", slug: "ad-hoc-1", peers: [], posts: [] }]);
  const state = workspaceSyncStore.get();
  expect(state.swarms?.map((s) => s.id)).toEqual(["tpl-1"]);
  expect(state.swarmInstances?.map((i) => i.id)).toEqual(["inst-1"]);
  // Non-array payloads on "swarms" are ignored for backward compatibility.
  applyWorkspaceSync("swarms", undefined, { swarms: [], instances: [] });
  expect(workspaceSyncStore.get().swarms?.map((s) => s.id)).toEqual(["tpl-1"]);
});

it("encodes Add participant panel and mode tabs in swarm URL route", () => {
  const routes: string[] = [];
  const profiles = [{ id: "prof-1", slug: "analyst", label: "Analyst", description: "Checks metrics" }];
  const baseProps = {
    view: "activity" as const,
    peers: [{ id: "peer-1", handle: "lead-1", working: false, status: "idle" as const, turn_count: 1 }],
    posts: [],
    profiles,
    display: (h: string) => h,
    members: [],
    composerHeight: 80,
    mention: () => {},
    onTask: () => {},
    onAddPeer: async () => {},
    change: (next: string) => routes.push(next),
  };

  const { getByText, getAllByText, queryByLabelText, rerender } = render(
    <SwarmRunView {...baseProps} route="activity:team" />,
  );
  fireEvent.click(getByText("+ Add participant"));
  expect(routes.at(-1)).toBe("activity:team:%2Badd:existing");

  rerender(<SwarmRunView {...baseProps} route={routes.at(-1)} />);
  expect(queryByLabelText("Select agent")).not.toBeNull();

  fireEvent.click(getByText("Custom peer"));
  expect(routes.at(-1)).toBe("activity:team:%2Badd:custom");

  rerender(<SwarmRunView {...baseProps} route={routes.at(-1)} />);
  expect(queryByLabelText("Select agent")).toBeNull();
  expect(queryByLabelText("Opening brief")).not.toBeNull();

  fireEvent.click(getAllByText("Cancel")[0]!);
  expect(routes.at(-1)).toBe("activity:team");
});

it("renders Channels tab and maps legacy topics route to channels", () => {
  expect(panelRoute("activity:topics:notes").panel).toBe("channels");
  const { getByText } = render(
    <SwarmRunView
      view="activity"
      route="activity:channels"
      peers={[]}
      posts={[]}
      display={(h) => h}
      members={[]}
      composerHeight={80}
      mention={() => {}}
      change={() => {}}
      onTask={() => {}}
    />,
  );
  expect(getByText("No channels yet")).not.toBeNull();
});
