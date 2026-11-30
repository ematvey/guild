// The composer's per-chat approval mode and the account default label.
import { useEffect, useReducer, useRef, useState } from "react";
import { toast } from "sonner";
import { getApproval, getChatApproval, setChatApproval, type ChatApprovalMode } from "../../../lib/api/approvals";
import { accountDefaultLabel } from "../approval";

import { changeFirstSendApproval } from "../../../lib/outgoing-command";
import type { ComposerHandle } from "./use-composer";

export function useApprovalMode(
  chatId: string | null,
  composer: Pick<ComposerHandle, "outgoingRef" | "persistCommand">,
) {
  const revision = useRef(0);
  const [, refreshPendingMode] = useReducer((version: number) => version + 1, 0);
  // The sync's policy frame can arrive before its thread_state swaps the
  // displayed Thread. Hold that frame until the composer displays it.
  const incoming = useRef<{ threadId: string; mode: ChatApprovalMode | "default" } | null>(null);
  // Per-chat approval mode (the composer's selector): "default" = the
  // account-level policy from Settings applies. Loaded on chat open,
  // written optimistically on pick.
  const [approvalMode, setApprovalMode] = useState<ChatApprovalMode | "default">("default");
  // The account-level approval default (Settings → Approvals), fetched once:
  // the label an unset chat shows on the selector trigger. The server
  // resolves the same value when the turn runs (unset policy = the AI
  // judge), so the label and the behavior stay in step.
  const [accountDefault, setAccountDefault] = useState<string>("Approve for me");
  useEffect(() => {
    let dead = false;
    void getApproval()
      .then((p) => {
        if (!dead) setAccountDefault(accountDefaultLabel(p));
      })
      .catch(() => {});
    return () => {
      dead = true;
    };
  }, []);
  useEffect(() => {
    const atLoad = ++revision.current;
    const frame = incoming.current;
    incoming.current = null;
    if (frame?.threadId === chatId) {
      setApprovalMode(frame.mode);
      return;
    }
    setApprovalMode("default");
    if (!chatId) return;
    let dead = false;
    void getChatApproval(chatId)
      .then((m) => {
        if (!dead && atLoad === revision.current) setApprovalMode(m ?? "default");
      })
      .catch(() => {});
    return () => {
      dead = true;
    };
  }, [chatId]);
  const applyThreadApproval = (threadId: string, mode: ChatApprovalMode | "default") => {
    incoming.current = { threadId, mode };
    if (threadId !== chatId) return;
    ++revision.current;
    setApprovalMode(mode);
  };
  const pickApprovalMode = (m: ChatApprovalMode | "default") => {
    const pick = ++revision.current;
    const prev = approvalMode;
    setApprovalMode(m); // optimistic
    if (!chatId) return; // new thread: the pick applies when the send creates the chat
    const firstSend = [...composer.outgoingRef.current.values()].find(
      (c) => c.originChatId === null && c.chatId === chatId && !c.accepted,
    );
    const save = firstSend
      ? changeFirstSendApproval(firstSend, m, { setApproval: setChatApproval, checkpoint: composer.persistCommand })
      : setChatApproval(chatId, m);
    if (firstSend) refreshPendingMode();
    void save
      .catch(() => {
        if (revision.current !== pick) return;
        if (!firstSend) setApprovalMode(prev);
        toast.error("Could not save approval mode");
      })
      .finally(() => {
        if (firstSend) refreshPendingMode();
      });
  };

  const pendingMode = [...composer.outgoingRef.current.values()].find(
    (command) => command.originChatId === null && command.chatId === chatId && !command.accepted,
  )?.pendingApprovalMode;
  return {
    approvalMode: pendingMode ?? approvalMode,
    setApprovalMode,
    accountDefault,
    pickApprovalMode,
    applyThreadApproval,
  };
}
