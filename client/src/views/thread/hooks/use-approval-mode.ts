// The composer's per-chat approval mode (sourced from thread_state on the
// member WebSocket) and the account default label.
import { useEffect, useRef, useState } from "react";
import { toast } from "sonner";
import { getApproval, setChatApproval, type ChatApprovalMode } from "../../../lib/api/approvals";
import type { ThreadApprovalMode } from "../../../lib/thread-events";
import { accountDefaultLabel } from "../approval";
import type { ThreadViewStore } from "../thread-view-store";

export function useApprovalMode({
  chatId,
  threadApprovalMode = "default",
  store,
}: {
  chatId: string | null;
  threadApprovalMode?: ThreadApprovalMode;
  store?: ThreadViewStore;
}) {
  // Pre-send approval mode for a new unsent thread (chatId === null). Existing
  // threads read their mode directly from thread_state in the thread store.
  const [scratchMode, setScratchMode] = useState<ThreadApprovalMode>("default");
  // The account-level approval default (Settings → Approvals), fetched once:
  // the label an unset chat shows on the selector trigger. The server
  // resolves the same value when the turn runs (unset policy = the AI
  // judge), so the label and the behavior stay in step.
  const [accountDefault, setAccountDefault] = useState<string>("Approve for me");
  const pickSeqRef = useRef(0);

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
    if (chatId === null) setScratchMode("default");
  }, [chatId]);

  const approvalMode: ChatApprovalMode | "default" = chatId === null ? scratchMode : threadApprovalMode;

  const pickApprovalMode = (m: ChatApprovalMode | "default") => {
    if (!chatId) {
      setScratchMode(m); // new thread: the pick applies when the send creates the chat
      return;
    }
    const targetChatId = chatId;
    const prev = threadApprovalMode;
    const seq = ++pickSeqRef.current;
    store?.mutate((r) => r.setApprovalMode(targetChatId, m)); // optimistic
    void setChatApproval(targetChatId, m).catch(() => {
      if (pickSeqRef.current === seq) {
        store?.mutate((r) => r.setApprovalMode(targetChatId, prev));
      }
      toast.error("Could not save approval mode");
    });
  };

  return { approvalMode, accountDefault, pickApprovalMode };
}
