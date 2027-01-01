import { FadeText } from "@guild/ui/components/fade-text";
import type { ChannelMember, ChannelMessage } from "../../lib/api/channels";
import { ChannelAuthorTrigger } from "./ChannelMentions";

export function isSystemAuthor(msg: ChannelMessage): boolean {
  return msg.author_user_id === null && (msg.author_profile_id ?? null) === null;
}

export function formatMessageTime(iso: string): string {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return "";
  const now = new Date();
  const sameDay =
    date.getFullYear() === now.getFullYear() && date.getMonth() === now.getMonth() && date.getDate() === now.getDate();
  if (sameDay) {
    return date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" });
  }
  return (
    date.toLocaleDateString([], { month: "short", day: "numeric" }) +
    " " +
    date.toLocaleTimeString([], { hour: "numeric", minute: "2-digit" })
  );
}

export function ChannelMessageHeader({
  message,
  members,
  onMention,
}: {
  message: ChannelMessage;
  members: ChannelMember[];
  onMention: (handle: string) => void;
}) {
  const system = isSystemAuthor(message);
  return (
    <div className="flex flex-wrap items-baseline gap-x-2">
      <FadeText title={message.author_label} className="max-w-full text-left text-sm">
        {system ? (
          <span className="font-medium text-muted-foreground">{message.author_label}</span>
        ) : (
          <ChannelAuthorTrigger
            authorLabel={message.author_label}
            className="whitespace-nowrap text-left text-sm font-semibold"
            authorUserId={message.author_user_id}
            authorProfileId={message.author_profile_id}
            authorAvatarUrl={message.author_avatar_url}
            members={members}
            onMention={onMention}
          />
        )}
      </FadeText>
      <span className="shrink-0 whitespace-nowrap text-xs text-muted-foreground">
        {system ? "System · " : message.author_profile_id ? "Agent · " : null}
        <time dateTime={message.created_at}>{formatMessageTime(message.created_at)}</time>
      </span>
    </div>
  );
}
