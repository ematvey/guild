// The composer's per-chat approval mode and the account default label.
import { useEffect, useRef, useState } from "react";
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
    if (!chatId) {
      setApprovalMode("default");
      return;
    }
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
    void save.catch(() => {
      if (revision.current !== pick) return;
      if (!firstSend) setApprovalMode(prev);
      toast.error("Could not save approval mode");
    });
  };

  return { approvalMode, setApprovalMode, accountDefault, pickApprovalMode };
}
