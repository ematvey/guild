// @vitest-environment happy-dom
// @vitest-environment-options {"settings":{"enableIframePageLoading":true}}
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { AppFrame } from "./AppFrame";
import { callAppFunction, getAppPageLink, type ViewerFunction } from "./apps-api";

vi.mock("./apps-api", () => ({ callAppFunction: vi.fn(), getAppPageLink: vi.fn() }));
vi.mock("../../lib/session", () => ({ apiUrl: (path: string) => path }));
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
});

const app = { id: "app-id", name: "Invoices", version: 3 };
const fn: ViewerFunction = {
  name: "submit",
  description: "Submit invoice",
  integration: "billing",
  tool: "submit_invoice",
  params: {},
  class: "write",
  available: true,
  confirm: true,
  granted: false,
  args: {},
  reason: null,
};

it("shows a separate decision for each queued call, including calls of the same function", async () => {
  vi.mocked(getAppPageLink).mockResolvedValue({ path: "about:blank", version: 3 });
  vi.mocked(callAppFunction).mockResolvedValue({ ok: true, content: "done", meta: null });
  render(<AppFrame app={app} functions={[fn]} />);
  const frame = (await screen.findByTitle("Invoices")) as HTMLIFrameElement;
  const send = (id: number) =>
    window.dispatchEvent(
      new MessageEvent("message", {
        source: frame.contentWindow,
        data: { guild: 1, op: "call", id, name: fn.name, params: { invoice: id } },
      }),
    );
  act(() => {
    send(1);
    send(2);
    send(3);
  });
  expect(screen.getByRole("alertdialog").textContent).toContain('"invoice": 1');
  fireEvent.click(screen.getByRole("button", { name: "Allow once" }));
  expect(screen.getByRole("alertdialog").textContent).toContain('"invoice": 2');
  fireEvent.click(screen.getByRole("button", { name: "Decline" }));
  expect(screen.getByRole("alertdialog").textContent).toContain('"invoice": 3');
  fireEvent.click(screen.getByRole("button", { name: "Always allow for this app" }));
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  expect(vi.mocked(callAppFunction).mock.calls).toEqual([
    [app.id, 3, fn.name, { invoice: 1 }, true, false],
    [app.id, 3, fn.name, { invoice: 3 }, true, true],
  ]);
});

it("refuses to frame a newly published page under an older manifest", async () => {
  vi.mocked(getAppPageLink).mockResolvedValue({ path: "about:blank", version: 4 });
  render(<AppFrame app={app} functions={[fn]} />);
  expect((await screen.findByRole("alert")).textContent).toContain("App has changed");
  expect(screen.queryByTitle("Invoices")).toBeNull();
});
