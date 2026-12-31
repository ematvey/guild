// People & Agents channel header popover: stacked mini-avatars + plain count
// trigger opening a clean Agents & People list that inserts `@` mentions into
// the composer, plus a Manage access footer action.

import { useEffect, useRef, useState } from "react";
import { Robot01Icon, Settings01Icon, UserMultiple02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { Avatar } from "@guild/ui/components/avatar";
import { FadeText } from "@guild/ui/components/fade-text";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { listChannelMembers, type ChannelMember } from "../../lib/api/channels";
import { useWorkProfiles } from "../thread/work-profiles-store";
import { memberMentionHandle } from "./ChannelMentions";

export function ChannelMembersPopover({
  channelId,
  memberCount = 0,
  canManage = false,
  refreshKey = 0,
  onSelectMention,
  onManageAccess,
}: {
  channelId: string;
  memberCount?: number;
  canManage?: boolean;
  refreshKey?: number;
  onSelectMention: (handle: string) => void;
  onManageAccess: () => void;
}) {
  const { profiles } = useWorkProfiles();
  const [members, setMembers] = useState<ChannelMember[]>([]);
  const [loading, setLoading] = useState(true);
  const [open, setOpen] = useState(false);
  const [openRefreshTick, setOpenRefreshTick] = useState(0);
  const prevChannelIdRef = useRef(channelId);

  const handleOpenChange = (nextOpen: boolean) => {
    if (nextOpen && !open) {
      setOpenRefreshTick((n) => n + 1);
    }
    setOpen(nextOpen);
  };

  useEffect(() => {
    let cancelled = false;
    const channelChanged = prevChannelIdRef.current !== channelId;
    prevChannelIdRef.current = channelId;
    if (channelChanged) {
      setMembers([]);
      setLoading(true);
    }
    void listChannelMembers(channelId)
      .then((list) => {
        if (!cancelled) {
          setMembers(list);
          setLoading(false);
        }
      })
      .catch(() => {
        if (!cancelled) {
          if (channelChanged) setMembers([]);
          setLoading(false);
        }
      });
    return () => {
      cancelled = true;
    };
  }, [channelId, memberCount, refreshKey, openRefreshTick]);

  const previewMembers = members.slice(0, 3);
  const displayCount = members.length > 0 ? members.length : memberCount;

  return (
    <DropdownMenu open={open} onOpenChange={handleOpenChange}>
      <DropdownMenuTrigger asChild>
        <button
          type="button"
          aria-label="Channel people and agents"
          title="People & agents"
          className="flex shrink-0 items-center rounded-md px-2 py-1 text-xs text-muted-foreground outline-none transition-colors hover:bg-accent/60 hover:text-foreground focus-visible:outline-none focus-visible:ring-0"
        >
          {previewMembers.length > 0 ? (
            <>
              <span className="hidden items-center -space-x-1.5 sm:flex" aria-hidden="true">
                {previewMembers.map((member) => (
                  <span key={member.id} className="inline-flex rounded-full bg-background ring-2 ring-background">
                    <Avatar
                      src={member.avatar_url}
                      name={member.label}
                      email={member.email}
                      className="size-5 text-3xs"
                    />
                  </span>
                ))}
              </span>
              <Icon icon={UserMultiple02Icon} className="size-3.5 text-muted-foreground sm:hidden" aria-hidden="true" />
            </>
          ) : (
            <Icon icon={UserMultiple02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
          )}
          {displayCount > 0 && (
            <span className={`${previewMembers.length > 0 ? "ml-1.5 sm:ml-2" : "ml-1.5"} tabular-nums`}>
              {displayCount}
            </span>
          )}
        </button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-72 p-1">
        <div data-scrollable className="max-h-80 touch-pan-y overflow-y-auto">
          <div className="px-2 pb-1 pt-1.5 text-2xs font-medium text-muted-foreground">
            Agents
          </div>
          {profiles.length === 0 ? (
            <p className="px-2 py-1.5 text-xs text-muted-foreground">No agents available</p>
          ) : (
            profiles.map((profile) => {
              const handle = profile.slug || profile.label;
              const hint = profile.description.trim() || `@${handle}`;
              return (
                <DropdownMenuItem
                  key={profile.id}
                  onSelect={() => onSelectMention(handle)}
                  className="gap-2.5 py-1.5"
                >
                  <span className="flex size-6 shrink-0 items-center justify-center rounded-md bg-muted text-muted-foreground">
                    <Icon icon={Robot01Icon} className="size-3.5" aria-hidden="true" />
                  </span>
                  <div className="min-w-0 flex-1">
                    <FadeText as="div" className="font-medium text-foreground">
                      {profile.label}
                    </FadeText>
                    <FadeText as="div" className="text-xs text-muted-foreground">
                      {hint}
                    </FadeText>
                  </div>
                </DropdownMenuItem>
              );
            })
          )}

          <DropdownMenuSeparator />

          <div className="px-2 pb-1 pt-1 text-2xs font-medium text-muted-foreground">
            People{members.length > 0 ? ` · ${members.length}` : ""}
          </div>
          {loading && members.length === 0 ? (
            <p className="px-2 py-1.5 text-xs text-muted-foreground">Loading members…</p>
          ) : members.length === 0 ? (
            <p className="px-2 py-1.5 text-xs text-muted-foreground">No members found</p>
          ) : (
            members.map((member) => {
              const display = member.label.trim() || member.email || member.id;
              const handle = memberMentionHandle(member);
              return (
                <DropdownMenuItem
                  key={member.id}
                  onSelect={() => onSelectMention(handle)}
                  className="gap-2.5 py-1.5"
                >
                  <Avatar
                    src={member.avatar_url}
                    name={member.label}
                    email={member.email}
                    className="size-6 shrink-0 text-2xs"
                  />
                  <div className="min-w-0 flex-1">
                    <FadeText as="div" className="font-medium text-foreground">
                      {display}
                    </FadeText>
                  </div>
                  {member.access_level === "owner" && (
                    <span className="shrink-0 text-xs text-muted-foreground">Owner</span>
                  )}
                </DropdownMenuItem>
              );
            })
          )}
        </div>

        {canManage && (
          <>
            <DropdownMenuSeparator />
            <DropdownMenuItem onSelect={onManageAccess}>
              <Icon icon={Settings01Icon} className="size-4" aria-hidden="true" />
              Manage access
            </DropdownMenuItem>
          </>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
