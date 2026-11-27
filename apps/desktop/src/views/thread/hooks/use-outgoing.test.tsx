// @vitest-environment happy-dom
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import { useRef } from "react";
import { afterEach, expect, it, vi } from "vitest";
import * as approvals from "../../../lib/api/approvals";
import * as chats from "../../../lib/api/chats";
import { BrowserSendStore } from "../../../lib/browser-send-store";
import { useComposer } from "./use-composer";
import { useOutgoing } from "./use-outgoing";
import { useThreadStore } from "./use-thread-store";

vi.mock("../../skills/skills-api", () => ({ fetchInstalls: async () => [] }));

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

it("holds the first send during its first checkpoint and releases it for a retry if the checkpoint fails", async () => {
  vi.spyOn(BrowserSendStore.prototype, "restore").mockResolvedValue({ drafts: new Map(), commands: new Map() });
  vi.spyOn(BrowserSendStore.prototype, "saveDraft").mockResolvedValue();
  vi.spyOn(BrowserSendStore.prototype, "forgetCommand").mockResolvedValue();
  const createChat = vi.spyOn(chats, "createChat").mockResolvedValue("created-chat");
  const submit = vi.spyOn(chats, "sendChatNoStream").mockResolvedValue();
  const approval = vi.spyOn(approvals, "setChatApproval").mockResolvedValue();
  const pushRoute = vi.fn();
  let rejectCheckpoint!: (error: Error) => void;
  const firstWrite = new Promise<void>((_, reject) => {
    rejectCheckpoint = reject;
  });
  const persistCommand = vi.fn(async () => {}).mockReturnValueOnce(firstWrite);
  const { result } = renderHook(() => {
    const thread = useThreadStore(null);
    const composer = useComposer({
      email: "alice@example.test",
      chatId: null,
      onSignOut: vi.fn(),
      openChatIdRef: thread.openChatIdRef,
    });
    const outgoing = useOutgoing({
      composer: { ...composer, persistCommand },
      thread,
      chatId: null,
      busy: false,
      model: "model",
      outgoingScope: "alice@example.test",
      justCreatedChatRef: useRef(null),
      pushRoute,
      target: { openRow: undefined, currentProject: null, pickedProjectRef: useRef(null), approvalMode: "ask" },
    });
    return { composer, outgoing };
  });
  await waitFor(() => expect(result.current.composer.filesReady).toBe(true));
  act(() => result.current.composer.setPrompt("send once"));

  let delivery!: Promise<void>;
  act(() => {
    delivery = result.current.outgoing.send();
  });
  const commandId = result.current.outgoing.pendingSubmitId;
  expect(commandId).toBeTruthy();
  expect(result.current.composer.outgoingRef.current.size).toBe(1);
  expect(createChat).not.toHaveBeenCalled();
  await act(async () => {
    await result.current.outgoing.send();
  });
  expect(persistCommand).toHaveBeenCalledTimes(1);
  expect(result.current.composer.outgoingRef.current.size).toBe(1);

  await act(async () => {
    rejectCheckpoint(new Error("checkpoint unavailable"));
    await delivery;
  });
  expect(result.current.outgoing.pendingSubmitId).toBeNull();
  expect(result.current.composer.prompt).toBe("send once");
  expect(createChat).not.toHaveBeenCalled();

  await act(async () => {
    await result.current.outgoing.send();
  });
  expect(createChat).toHaveBeenCalledTimes(1);
  expect(approval).toHaveBeenCalledExactlyOnceWith("created-chat", "ask");
  expect(submit).toHaveBeenCalledTimes(1);
  expect(submit.mock.calls[0]?.[5]).toBe(commandId);
  expect(pushRoute).toHaveBeenCalledTimes(1);
  expect(result.current.outgoing.pendingSubmitId).toBeNull();
  expect(result.current.composer.outgoingRef.current.size).toBe(0);
});
