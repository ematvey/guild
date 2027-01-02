import { renderToStaticMarkup } from "react-dom/server";
import { expect, it } from "vitest";
import { exchanges, excerpt, resolveView, panelRoute, SwarmRunView } from "./SwarmRunView";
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
