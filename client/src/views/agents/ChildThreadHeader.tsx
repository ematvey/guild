// The child thread header: the way back to the parent chat, the child's
// session name and its agent. A plain chat renders none of this.

import { ArrowLeft02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { stripMarkdown } from "@guild/ui/lib/strip-markdown";
import type { ChatTree } from "../../lib/api/chats";
import { FadeText } from "@guild/ui/components/fade-text";

export function ChildThreadHeader({ tree, onBack }: { tree: ChatTree | null; onBack: (chatId: string) => void }) {
  const parent = tree?.parent ?? null;
  if (!tree || !parent) return null;
  const parentTitle = stripMarkdown(parent.title);
  const title = stripMarkdown(tree.title);
  return (
    <div className="flex min-w-0 flex-1 items-center gap-2">
      <button
        type="button"
        onClick={() => onBack(parent.chat_id)}
        aria-label={`Back to ${parentTitle}`}
        title={`Back to ${parentTitle}`}
        className="flex min-w-0 shrink-0 items-center gap-1 rounded px-1 py-0.5 text-sm text-muted-foreground hover:bg-muted hover:text-foreground"
      >
        <Icon icon={ArrowLeft02Icon} className="size-3.5 shrink-0" />
        <FadeText className="max-w-40 ">{parentTitle}</FadeText>
      </button>
      <FadeText className="min-w-0 font-medium">{title}</FadeText>
      {tree.agent_name && (
        <FadeText className="max-w-40 shrink-0 text-sm text-muted-foreground">{tree.agent_name}</FadeText>
      )}
    </div>
  );
}
