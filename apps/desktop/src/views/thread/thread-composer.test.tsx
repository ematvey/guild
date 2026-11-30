// @vitest-environment happy-dom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { useRef } from "react";
import { afterEach, expect, it, vi } from "vitest";
import { BrowserSendStore } from "../../lib/browser-send-store";
import { useComposer } from "./hooks/use-composer";
import { ThreadComposer } from "./thread-composer";

vi.mock("../skills/skills-api", () => ({ fetchInstalls: async () => [] }));

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

const action = async () => {};
function Composer({
  locked,
  lock,
  pickApprovalMode,
}: {
  locked: boolean;
  lock: "holdingFirstSend" | "navigating";
  pickApprovalMode: () => void;
}) {
  const chatId = lock === "holdingFirstSend" ? null : "previous";
  const openChatIdRef = useRef(chatId);
  const composer = useComposer({ email: "alice@example.test", chatId, onSignOut: vi.fn(), openChatIdRef });
  return (
    <ThreadComposer
      assistantInbox={false}
      composer={composer}
      sending={{
        steeringMessage: null,
        steerChip: action,
        withdrawChip: action,
        deliverOutgoing: action,
        send: action,
        requestStop: action,
      }}
      approval={{ approvalMode: "full_access", accountDefault: "Approve for me", pickApprovalMode }}
      viewChatId={chatId}
      blocks={[]}
      busy={false}
      navigating={lock === "navigating" && locked}
      holdingFirstSend={lock === "holdingFirstSend" && locked}
      openGenerating={false}
      stopping={{}}
      models={["model"]}
      model="model"
      access={{
        readOnly: false,
        unknown: false,
        foreign: false,
        deletingAgent: null,
        onUnarchive: vi.fn(),
        facts: { type: "user", owned: true, deleted: false, archived: false },
      }}
      currentProject={null}
      setComposerEl={() => {}}
      agentModelUnavailable={false}
    />
  );
}

it.each(["holdingFirstSend", "navigating"] as const)(
  "keeps the approval visible and closes its menu while %s",
  async (lock) => {
    vi.spyOn(BrowserSendStore.prototype, "restore").mockResolvedValue({ drafts: new Map(), commands: new Map() });
    const pickApprovalMode = vi.fn();
    const { rerender } = render(<Composer lock={lock} pickApprovalMode={pickApprovalMode} locked={false} />);
    const trigger = () => screen.getByRole<HTMLButtonElement>("button", { name: "Full access" });
    const openMenu = () => fireEvent.keyDown(trigger(), { key: "ArrowDown" });

    openMenu();
    await screen.findByRole("menu");
    rerender(<Composer lock={lock} pickApprovalMode={pickApprovalMode} locked />);
    expect(trigger().disabled).toBe(true);
    openMenu();
    expect(screen.queryByRole("menu")).toBeNull();
    expect(pickApprovalMode).not.toHaveBeenCalled();

    rerender(<Composer lock={lock} pickApprovalMode={pickApprovalMode} locked={false} />);
    openMenu();
    fireEvent.click(await screen.findByRole("menuitem", { name: /Ask for approval/ }));
    expect(pickApprovalMode).toHaveBeenCalledExactlyOnceWith("ask");
  },
);
