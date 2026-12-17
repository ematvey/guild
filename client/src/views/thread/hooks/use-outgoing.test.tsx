// @vitest-environment happy-dom
import { act, renderHook, waitFor } from "@testing-library/react";
import { useRef } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { sendChatNoStream, uploadAttachment } from "../../../lib/api/chats";
import { BrowserSendStore } from "../../../lib/browser-send-store";
import type { DraftAttachment } from "../../../lib/outgoing-command";
import { useComposer } from "./use-composer";
import { useOutgoing } from "./use-outgoing";
import { useThreadStore } from "./use-thread-store";

vi.mock("../../../lib/api/chats", async (original) => ({
  ...(await original<typeof import("../../../lib/api/chats")>()),
  uploadAttachment: vi.fn(),
  sendChatNoStream: vi.fn(),
}));

afterEach(() => {
  vi.restoreAllMocks();
  vi.resetAllMocks();
  vi.unstubAllGlobals();
});

beforeEach(() => {
  vi.stubGlobal("localStorage", window.localStorage);
  vi.stubGlobal("fetch", vi.fn().mockResolvedValue(new Response("[]", { status: 200 })));
  vi.spyOn(BrowserSendStore.prototype, "restore").mockResolvedValue({ drafts: new Map(), commands: new Map() });
  vi.spyOn(BrowserSendStore.prototype, "saveCommand").mockResolvedValue(undefined);
  vi.spyOn(BrowserSendStore.prototype, "saveDraft").mockResolvedValue(undefined);
  vi.spyOn(BrowserSendStore.prototype, "forgetCommand").mockResolvedValue(undefined);
});

function useHarness() {
  const chatId = "thread";
  const thread = useThreadStore(chatId);
  const composer = useComposer({
    email: "alice@example.com",
    chatId,
    onSignOut: () => {},
    openChatIdRef: thread.openChatIdRef,
  });
  const outgoing = useOutgoing({
    composer,
    thread,
    chatId,
    busy: true,
    outgoingScope: "test",
    target: { openRow: undefined, currentProject: null, pickedProjectRef: useRef(null), approvalMode: "default" },
    justCreatedApprovalRef: useRef(null),
    justCreatedChatRef: useRef(null),
    pushRoute: () => {},
  });
  return { composer, outgoing };
}

it("reuses the pending command and completed uploads when Send is pressed again", async () => {
  const attachment = (id: string): DraftAttachment => ({
    id,
    filename: id,
    size_bytes: 1,
    content_type: "text/plain",
    modality: "text",
    file: new File(["a"], id, { type: "text/plain" }),
  });
  const [first, second] = [attachment("first"), attachment("second")];
  const upload = vi.mocked(uploadAttachment);
  let failUpload!: (error: Error) => void;
  upload
    .mockResolvedValueOnce({ ...first, id: "uploaded-first" })
    .mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          failUpload = reject;
        }),
    )
    .mockResolvedValueOnce({ ...second, id: "uploaded-second" });

  const { result } = renderHook(useHarness);

  await waitFor(() => expect(result.current.composer.filesReady).toBe(true));
  act(() => {
    result.current.composer.setPrompt("update");
    result.current.composer.setPending([first, second]);
  });
  let pending!: Promise<void>;
  act(() => {
    pending = result.current.outgoing.send("queue");
  });
  await waitFor(() => expect(upload).toHaveBeenCalledTimes(2));
  const commands = result.current.composer.outgoingRef.current;
  const [id] = commands.keys();
  expect(result.current.composer.promptRef.current).toBe("update");
  await act(() => result.current.outgoing.send("queue"));
  expect([...commands.keys()]).toEqual([id]);

  await act(async () => {
    failUpload(new Error("upload interrupted"));
    await pending;
  });
  await act(() => result.current.outgoing.send("queue"));
  expect(upload.mock.calls.map(([, file]) => file.name)).toEqual(["first", "second", "second"]);
  const submit = vi.mocked(sendChatNoStream);
  expect(submit).toHaveBeenCalledTimes(1);
  expect(submit.mock.calls[0][1]).toBeUndefined();
  expect(submit.mock.calls[0].slice(3, 6)).toEqual([["uploaded-first", "uploaded-second"], null, id]);
  expect(commands.size).toBe(0);
  expect(result.current.composer.promptRef.current).toBe("");
});

it("reuses the message ID when a Generated UI action is retried after a timeout", async () => {
  const submit = vi.mocked(sendChatNoStream);
  submit.mockRejectedValueOnce(new Error("response timed out"));
  const { result } = renderHook(useHarness);
  await waitFor(() => expect(result.current.composer.filesReady).toBe(true));

  await act(() => result.current.outgoing.send("normal", "Run the action"));
  await act(() => result.current.outgoing.send("normal", "Run the action"));

  expect(submit).toHaveBeenCalledTimes(2);
  expect(submit.mock.calls[0][5]).toBeTruthy();
  expect(submit.mock.calls[1][5]).toBe(submit.mock.calls[0][5]);
});

it("dismisses a failed outgoing command without wiping the composer draft", async () => {
  const submit = vi.mocked(sendChatNoStream);
  submit.mockRejectedValueOnce(new Error("service unavailable"));
  const forgetSpy = vi.spyOn(BrowserSendStore.prototype, "forgetCommand");
  const { result } = renderHook(useHarness);
  await waitFor(() => expect(result.current.composer.filesReady).toBe(true));

  act(() => {
    result.current.composer.setPrompt("check again pls");
  });
  await act(() => result.current.outgoing.send("queue"));
  const commands = result.current.composer.outgoingRef.current;
  expect(commands.size).toBe(1);
  const [command] = commands.values();
  expect(command?.error).toContain("service unavailable");
  expect(result.current.composer.promptRef.current).toBe("check again pls");

  act(() => {
    result.current.outgoing.dismissOutgoing(command!);
  });
  expect(commands.size).toBe(0);
  expect(forgetSpy).toHaveBeenCalledWith(command!.id);
  expect(result.current.composer.promptRef.current).toBe("check again pls");
});
