// Sending: the outgoing command queue, its delivery round trip, recovery of
// failed sends, and the queued-chip actions.
import { useCallback, useState, type RefObject } from "react";
import type { SpaceRef } from "@guild/wire/rest";
import { toast } from "sonner";
import {
  createChat,
  sendChatNoStream,
  stopAndSendQueued,
  stopChat,
  uploadAttachment,
  withdrawQueued,
  compactChat,
} from "../../../lib/api/chats";
import { prepareTurn } from "../../../lib/api/skills";
import { setChatApproval, type ChatApprovalMode } from "../../../lib/api/approvals";
import { readDraft, writeDraft } from "../../../lib/drafts";
import {
  captureCommand,
  detachCommandDraft,
  forgetCommand,
  matchesCommandDraft,
  recoveryDraft,
  rememberCommand,
  submitCommand,
  type DraftAttachment,
  type OutgoingCommand,
} from "../../../lib/outgoing-command";
import type { RenderBlock } from "../../../lib/thread-reducer";
import {
  attachCreatedChatToPendingFolder,
  getWorkingFoldersState,
  recordWorkingFolderUse,
  updateFolderLastWorkingFolder,
} from "../../../lib/working-folders";
import { outgoingProjectId, type PickedProject } from "../../projects/projects";
import type { ComposerHandle } from "./use-composer";
import type { ThreadStoreHandle } from "./use-thread-store";
import type { RoutePatch } from "../route";
import { HAS_ENGINE } from "../../../lib/session";
import { withTimeout } from "../../../lib/timeout";

export interface OutgoingDeps {
  /** The composer's draft, attachments and stored queue (useComposer). */
  composer: ComposerHandle;
  /** The open view's thread store (useThreadStore). */
  thread: ThreadStoreHandle;
  chatId: string | null;
  busy: boolean;
  /** Where this session's outgoing commands are stored. */
  outgoingScope: string;
  /** What a send binds, as the composer shows it. */
  target: {
    openRow: { machine_id?: string | null } | undefined;
    currentProject: PickedProject | null;
    pickedProjectRef: RefObject<PickedProject | null>;
    approvalMode: ChatApprovalMode | "default";
  };
  /** The chat this client just created (holds the unknown-thread guard
   *  until its sidebar row lands). */
  justCreatedChatRef: RefObject<string | null>;
  pushRoute: (next: RoutePatch) => void;
}

export function useOutgoing(deps: OutgoingDeps) {
  const { composer, thread, chatId, busy, outgoingScope, target, justCreatedChatRef, pushRoute } = deps;
  const {
    filesReady,
    promptRef,
    setPrompt,
    pendingRef,
    setPending,
    getSpaceRefs,
    autoGrow,
    outgoingRef,
    pendingDraftsRef,
    draftStorage,
    fileStore,
    storageFailure,
    persistCommand,
    persistFiles,
    mountedRef,
    deliveringRef,
    restoredCommandRef,
    refreshOutgoing,
  } = composer;
  const { store, setSendPending, openChatIdRef, loadSeq, stopping, setStopping } = thread;
  const { compacting, compactionAvailable } = thread.view;
  const { pickedProjectRef, approvalMode } = target;
  const [pendingSubmitId, setPendingSubmitId] = useState<string | null>(null);
  const [stoppingAndSendingMessage, setStoppingAndSendingMessage] = useState<string | null>(null);

  const settleOutgoing = (command: OutgoingCommand) => {
    if (!mountedRef.current) return;
    command.accepted = true;
    outgoingRef.current.delete(command.id);
    forgetCommand(localStorage, outgoingScope, command.id);
    void fileStore.forgetCommand(command.id).catch(storageFailure);
    const target = command.chatId ?? command.originChatId;
    if (restoredCommandRef.current.get(target) === command.id) {
      const active = openChatIdRef.current === target;
      const draft = active ? promptRef.current : readDraft(draftStorage, target);
      const files = pendingDraftsRef.current.get(target) ?? [];
      if (matchesCommandDraft(command, draft, files)) {
        writeDraft(draftStorage, target, "");
        pendingDraftsRef.current.set(target, []);
        persistFiles(target, []);
        if (active) {
          promptRef.current = "";
          setPrompt("");
          setPending([]);
          requestAnimationFrame(autoGrow);
        }
      }
      restoredCommandRef.current.delete(target);
    }
    for (const a of command.attachments) {
      if (
        a.previewUrl &&
        ![...pendingDraftsRef.current.values()].some((files) => files.some((f) => f.previewUrl === a.previewUrl))
      ) {
        URL.revokeObjectURL(a.previewUrl);
      }
    }
    refreshOutgoing((n) => n + 1);
  };

  /** Discards a failed outgoing command without disturbing the composer's
   *  current draft. Refuses to drop a command currently in flight. */
  const dismissOutgoing = (command: OutgoingCommand) => {
    if (!mountedRef.current) return;
    if (command.running || deliveringRef.current.has(command.id)) return;
    outgoingRef.current.delete(command.id);
    forgetCommand(localStorage, outgoingScope, command.id);
    void fileStore.forgetCommand(command.id).catch(storageFailure);
    const target = command.chatId ?? command.originChatId;
    if (restoredCommandRef.current.get(target) === command.id) {
      restoredCommandRef.current.delete(target);
    }
    for (const a of command.attachments) {
      if (
        a.previewUrl &&
        ![...pendingDraftsRef.current.values()].some((files) => files.some((f) => f.previewUrl === a.previewUrl))
      ) {
        URL.revokeObjectURL(a.previewUrl);
      }
    }
    refreshOutgoing((n) => n + 1);
  };

  const recoverOutgoing = (command: OutgoingCommand) => {
    const target = command.chatId ?? command.originChatId;
    const active = openChatIdRef.current === target;
    const newerText = active ? promptRef.current : readDraft(draftStorage, target);
    const newerFiles = pendingDraftsRef.current.get(target) ?? [];
    // A newer draft wins. The failed command stays available separately.
    const recovered = recoveryDraft(command, newerText, newerFiles);
    if (recovered.restored) {
      writeDraft(draftStorage, target, recovered.text);
      pendingDraftsRef.current.set(target, recovered.files);
      persistFiles(target, recovered.files);
      restoredCommandRef.current.set(target, command.id);
      if (active) {
        promptRef.current = recovered.text;
        setPrompt(recovered.text);
        setPending(recovered.files);
        requestAnimationFrame(autoGrow);
      }
    }
    refreshOutgoing((n) => n + 1);
  };

  const deliverOutgoing = async (command: OutgoingCommand, approvalOverride?: ChatApprovalMode | "default") => {
    if (!mountedRef.current) return;
    if (command.running || command.accepted || deliveringRef.current.has(command.id)) return;
    deliveringRef.current.add(command.id);
    try {
      await persistCommand(command);
    } catch {
      deliveringRef.current.delete(command.id);
      return;
    }
    if (!mountedRef.current) {
      deliveringRef.current.delete(command.id);
      return;
    }
    const target = command.chatId ?? command.originChatId;
    const detachDraft = () =>
      detachCommandDraft(command, {
        read: (target) => ({
          text: openChatIdRef.current === target ? promptRef.current : readDraft(draftStorage, target),
          files: pendingDraftsRef.current.get(target) ?? [],
        }),
        clear: (target) => {
          writeDraft(draftStorage, target, "");
          pendingDraftsRef.current.set(target, []);
          persistFiles(target, []);
          // A first send holds the scratch composer as-is (text visible,
          // input blocked) until the create responds and the route moves —
          // clearing here would flash an emptied new-chat screen. The
          // created() handover below empties the composer at navigation.
          if (target !== null && openChatIdRef.current === target) {
            promptRef.current = "";
            setPrompt("");
            setPending([]);
            requestAnimationFrame(autoGrow);
          }
        },
      });
    const keepDraftDuringUpload = target !== null && command.attachments.length > 0;
    if (!keepDraftDuringUpload && !command.preserveOriginDraft) detachDraft();
    if (command.accepted) {
      deliveringRef.current.delete(command.id);
      return;
    }
    const mySeq = loadSeq.current;
    // A first send moves the route only once the server holds the send: the
    // scratch composer stays frozen (text visible, spinner) through create,
    // uploads and submit, and the thread then opens on its working state.
    // A failed submit opens the created chat too, where the failure shows.
    const openCreated = (accepted: boolean) => {
      const cid = command.chatId;
      if (target !== null || !cid || !mountedRef.current) return;
      if (loadSeq.current !== mySeq || openChatIdRef.current !== command.originChatId) return;
      // No follow-up typing exists on the frozen composer: the sent content
      // travels as the optimistic send, and the thread opens empty-handed.
      // Sends originating from Project Home leave the `/chats/new` scratch draft intact.
      writeDraft(draftStorage, cid, "");
      pendingDraftsRef.current.set(cid, []);
      persistFiles(cid, []);
      if (!command.preserveOriginDraft) {
        writeDraft(draftStorage, command.originChatId, "");
        pendingDraftsRef.current.set(command.originChatId, []);
        persistFiles(command.originChatId, []);
        promptRef.current = "";
        setPrompt("");
        setPending([]);
        requestAnimationFrame(autoGrow);
      }
      // Seed the created chat's view with the sent message so the route
      // push lands straight on the thread — no skeleton in between.
      store.mutate((r) =>
        r.optimisticSend({
          chatId: cid,
          text: command.text,
          key: command.id,
          sentAt: command.sentAt,
          attachments: command.attachments.map((a) => ({
            ...a,
            file: undefined,
            id: command.uploaded.get(a.id)?.id ?? `pending-${a.id}`,
          })),
        }),
      );
      store.seed(cid);
      attachCreatedChatToPendingFolder(cid);
      justCreatedChatRef.current = cid;
      // The turn is live server-side; until the chat's state echoing this
      // message arrives, the pending send holds `busy`.
      if (accepted) setSendPending(cid, "created", command.id);
      pushRoute({ chatId: cid, projectId: command.projectId, overlay: null });
    };
    if (target === null) {
      // First send: the chat does not exist yet, so nothing renders
      // optimistically — the composer's pending-submit spinner carries the
      // state until the server accepts the send and the route moves.
      setPendingSubmitId(command.id);
    } else if (openChatIdRef.current === target) {
      setSendPending(target, "optimistic_send", command.id);
      store.mutate((r) =>
        r.optimisticSend({
          chatId: target,
          text: command.text,
          key: command.id,
          sentAt: command.sentAt,
          ...(command.sendMode ? { queued: true, queuedMode: command.sendMode } : {}),
          attachments: command.attachments.map((a) => ({
            ...a,
            file: undefined,
            id: command.uploaded.get(a.id)?.id ?? `pending-${a.id}`,
          })),
        }),
      );
    }
    try {
      await submitCommand(command, {
        checkpoint: persistCommand,
        create: async (_text, project) => {
          if (!mountedRef.current) throw new Error("Chat session closed");
          const cid = await createChat("", project);
          if (!cid) throw new Error("Chat create failed");
          const modeToSave = approvalOverride ?? approvalMode;
          if (modeToSave !== "default" && openChatIdRef.current === command.originChatId) {
            store.mutate((r) => r.setApprovalMode(cid, modeToSave));
            await setChatApproval(cid, modeToSave).catch(() => {
              store.mutate((r) => r.setApprovalMode(cid, "default"));
              toast.error("Could not save approval mode");
            });
          }
          return cid;
        },
        created: () => {},
        upload: (cid, attachment) => {
          if (!mountedRef.current) throw new Error("Chat session closed");
          return uploadAttachment(cid, attachment.file!);
        },
        uploaded: (attachment, meta) => {
          if (!mountedRef.current) return;
          // The stamp persists with the attachment (localStorage and the
          // file store): a restored draft re-sends the server id instead of
          // its local identity.
          attachment.uploadedAs = meta;
          store.mutate((r) => r.settleAttachment(command.id, `pending-${attachment.id}`, meta.id));
        },
        prepare: async (text, folder) => {
          if (!mountedRef.current) throw new Error("Chat session closed");
          return withTimeout(prepareTurn(text, folder), 10_000, () => null);
        },
        submit: async (cid, id, body) => {
          if (!mountedRef.current) throw new Error("Chat session closed");
          if (keepDraftDuringUpload && !command.preserveOriginDraft) detachDraft();
          rememberCommand(localStorage, outgoingScope, command);
          await sendChatNoStream(
            cid,
            body.model,
            body.prompt,
            body.attachmentIds,
            body.projectId,
            id,
            body.sendMode,
            body.skillsIndex,
            body.instructions,
            body.spaceRefs,
          );
        },
      });
      openCreated(true);
      settleOutgoing(command);
    } catch (e) {
      if (!mountedRef.current) return;
      openCreated(false);
      const cid = command.chatId ?? command.originChatId;
      store.mutate((r) => r.failSend(cid, command.id, e instanceof Error ? e.message : String(e)));
      if (openChatIdRef.current === cid) setSendPending(null, "send_failed");
      recoverOutgoing(command);
    } finally {
      deliveringRef.current.delete(command.id);
      if (mountedRef.current) {
        setPendingSubmitId((cur) => (cur === command.id ? null : cur));
        if (command.error && openChatIdRef.current === (command.chatId ?? command.originChatId))
          setSendPending(null, "command_error");
        refreshOutgoing((n) => n + 1);
      }
    }
  };

  /** Sends the composer's draft, or `message` in its place: a message
   *  that comes from the transcript (a Generated UI button) leaves the
   *  draft and its files alone, and queues while a turn runs. */
  const send = async (
    mode: "normal" | "queue" | "stop_and_send" = "normal",
    message?: string,
    override?: {
      attachments?: DraftAttachment[];
      spaceRefs?: SpaceRef[];
      approvalMode?: ChatApprovalMode | "default";
      preserveOriginDraft?: boolean;
    },
  ) => {
    if (!mountedRef.current || !filesReady) return;
    const fromComposer = message === undefined;
    const text = fromComposer ? promptRef.current.trim() : message.trim();
    const attachments = fromComposer ? pendingRef.current : (override?.attachments ?? []);
    const spaceRefs = fromComposer ? getSpaceRefs() : (override?.spaceRefs ?? []);
    if (!text && attachments.length === 0) return;
    if (!fromComposer && busy && mode === "normal") mode = "queue";
    if (fromComposer && text.toLowerCase() === "/compact") {
      if (!chatId) {
        toast.error("Compact needs an existing chat — send a message first");
        return;
      }
      if (!compactionAvailable) {
        toast.error("Manual compaction is not available for this thread");
        return;
      }
      if (compacting) {
        toast.info("Compaction is already running");
        return;
      }
      promptRef.current = "";
      setPrompt("");
      requestAnimationFrame(autoGrow);
      // The line stays up until the server reports the compaction over
      // (the reducer settles it from the thread state's `compacting` flag
      // or the durable summary); a request that started no task, or failed,
      // lowers it here.
      store.mutate((r) => r.setCompacting(chatId));
      try {
        const outcome = await compactChat(chatId);
        if (outcome.started) {
          if (outcome.compacted) store.mutate((r) => r.finishCompacting(chatId));
          else store.mutate((r) => r.compactStarted(chatId, outcome.seq));
        } else {
          if (outcome.confirmedNotNeeded) toast.info(outcome.reason || "No compaction was needed");
          store.mutate((r) => r.finishCompacting(chatId));
        }
      } catch (e) {
        toast.error(e instanceof Error ? e.message : String(e));
        store.mutate((r) => r.finishCompacting(chatId));
      }
      return;
    }
    const retry = [...outgoingRef.current.values()].find(
      (c) =>
        (c.error || (fromComposer && deliveringRef.current.has(c.id))) &&
        (c.chatId ?? c.originChatId) === chatId &&
        matchesCommandDraft(c, text, attachments),
    );
    if (retry) {
      await deliverOutgoing(retry);
      return;
    }
    if (mode === "normal" && busy) return;
    if (
      [...outgoingRef.current.values()].some(
        (c) => deliveringRef.current.has(c.id) && !c.running && (c.chatId ?? c.originChatId) === chatId,
      )
    )
      return;
    if (!chatId && [...outgoingRef.current.values()].some((c) => c.running && c.originChatId === null)) return;
    const activeFolder = getWorkingFoldersState().active;
    if (activeFolder && text.trim()) {
      const stamped = recordWorkingFolderUse({
        machineId: activeFolder.machineId,
        machineName: activeFolder.machineName,
        folder: activeFolder.folder,
      });
      if (chatId) {
        updateFolderLastWorkingFolder(chatId, stamped);
      }
    }
    const command = captureCommand({
      id: crypto.randomUUID(),
      originChatId: chatId,
      chatId,
      text,
      createProjectId: pickedProjectRef.current?.id ?? null,
      projectId: outgoingProjectId(pickedProjectRef.current),
      ...(activeFolder
        ? {
            workingFolder: {
              machineId: activeFolder.machineId,
              machineName: activeFolder.machineName,
              folder: activeFolder.folder,
            },
          }
        : {}),
      prepareLocally: HAS_ENGINE,
      sendMode: busy ? (mode === "stop_and_send" ? "stop_and_send" : "queue") : undefined,
      ...(override?.preserveOriginDraft ? { preserveOriginDraft: true } : {}),
      ...(spaceRefs.length > 0 ? { spaceRefs } : {}),
      attachments,
    });
    outgoingRef.current.set(command.id, command);
    // Persist the immutable file snapshot before detaching the composer.
    await deliverOutgoing(command, override?.approvalMode);
  };

  const stopAndSendChip = useCallback(
    async (block: RenderBlock) => {
      if (!chatId || !block.eventId) return;
      setStoppingAndSendingMessage(block.eventId);
      try {
        const outcome = await stopAndSendQueued(chatId, block.eventId);
        if (outcome === "pending") toast.info("Message is still being queued. Try again in a moment.");
        else if (outcome === "placed") toast.info("Message was just delivered to the agent");
      } catch (error) {
        toast.error(error instanceof Error ? error.message : String(error));
      } finally {
        setStoppingAndSendingMessage(null);
      }
    },
    [chatId],
  );

  /** Trash on a queued chip: withdraws the not-yet-placed send server-side.
   *  The chip drops on success; 409 means the input was just placed — the
   *  delivery flow converts it to a transcript bubble (refresh incoming). */
  const withdrawChip = useCallback(
    async (block: RenderBlock) => {
      const cid = chatId;
      if (!cid || !block.eventId) return;
      try {
        const ok = await withdrawQueued(cid, block.eventId);
        if (!ok) {
          toast.info("Message was just delivered to the agent");
          return;
        }
        store.mutate((r) => r.dropQueued(cid, block.eventId!));
      } catch (e) {
        toast.error(e instanceof Error ? e.message : String(e));
      }
    },
    [chatId],
  );

  /** Stops the chat's in-flight turn. 409 (nothing generating) resolves
   *  silently — the turn already ended between the render and the click. */
  const requestStop = async () => {
    const cid = chatId;
    if (!cid || stopping[cid]) return;
    setStopping((prev) => (prev[cid] ? prev : { ...prev, [cid]: true }));
    let failure: string | undefined;
    try {
      if (await stopChat(cid)) return;
    } catch (cause) {
      failure = cause instanceof Error ? cause.message : "Could not stop the agent";
    }
    setStopping((prev) => {
      if (!prev[cid]) return prev;
      const next = { ...prev };
      delete next[cid];
      return next;
    });
    return failure;
  };

  const canSendMessage = (message: string, attachments: DraftAttachment[] = []): boolean => {
    if (!mountedRef.current || !filesReady) return false;
    if (!message.trim() && attachments.length === 0) return false;
    if (
      [...outgoingRef.current.values()].some(
        (c) => deliveringRef.current.has(c.id) && !c.running && (c.chatId ?? c.originChatId) === chatId,
      )
    ) {
      return false;
    }
    if (!chatId && [...outgoingRef.current.values()].some((c) => c.running && c.originChatId === null)) {
      return false;
    }
    return true;
  };

  return {
    pendingSubmitId,
    stoppingAndSendingMessage,
    settleOutgoing,
    dismissOutgoing,
    recoverOutgoing,
    deliverOutgoing,
    send,
    canSendMessage,
    stopAndSendChip,
    withdrawChip,
    requestStop,
  };
}
