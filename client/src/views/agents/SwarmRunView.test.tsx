import { renderToStaticMarkup } from "react-dom/server";
import { expect, it } from "vitest";
import { exchanges, excerpt, resolveView, SwarmRunView } from "./SwarmRunView";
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
it("uses the brief on entry and folds code in previews", () => {
  expect(resolveView("unknown")).toBe("brief");
  expect(resolveView("timeline")).toBe("timeline");
  expect(excerpt("Test\n```json\n{}\n``` done")).toBe("Test [code] done");
});

it.each(["brief", "team", "timeline"] as const)("allows mobile swipes in %s", (view) => {
  const html = renderToStaticMarkup(
    <SwarmRunView
      view={view}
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
  expect(html).toMatch(/^<div [^>]*data-scrollable/);
});
