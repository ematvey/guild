import { Fragment, useState } from "react";
import { Tick02Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import { FadeText } from "@guild/ui/components/fade-text";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@guild/ui/components/dropdown-menu";
import { toast } from "sonner";
import { updateTask, type ChannelTask } from "../../lib/api/channel-tasks";
import type { ChannelMember } from "../../lib/api/channels";
import { useMemberProfile } from "../../lib/profile-store";

export function TaskResponsibility({
  task,
  members,
  orgChannel,
}: {
  task: ChannelTask;
  members: ChannelMember[];
  orgChannel: boolean;
}) {
  const me = useMemberProfile();
  const [saving, setSaving] = useState(false);
  const canManage = me && (me.role === "admin" || me.id === task.created_by_user_id || me.id === task.owner_user_id);
  const choices = members.filter((member) => {
    if (task.channel_id) return orgChannel || member.access_level !== "read";
    if (task.project_id || task.board_id) return true;
    return member.id === task.created_by_user_id || (task.assignee_type === "member" && task.assignee_id === member.id);
  });

  async function assign(field: "owner_user_id" | "reviewer_user_id", id: string | null) {
    if (saving || (task[field] ?? null) === id) return;
    setSaving(true);
    try {
      await updateTask(task.id, { [field]: id, expected_claim_version: task.claim_version });
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update responsibility.");
    } finally {
      setSaving(false);
    }
  }

  return (
    <>
      {(["owner", "reviewer"] as const).map((role) => {
        const field = `${role}_user_id` as const;
        const title = role === "owner" ? "Owner" : "Reviewer";
        const name = (task[`${role}_label`] || "Unassigned") + (task[`${role}_unavailable`] ? " · unavailable" : "");
        return (
          <Fragment key={role}>
            <span className="text-xs text-muted-foreground">{title}</span>
            <div className="min-w-0">
              <DropdownMenu>
                <DropdownMenuTrigger asChild>
                  <button
                    type="button"
                    aria-label={`${title}: ${name}`}
                    title={`${name} · ${role === "owner" ? "Receives questions and blocked tasks" : "Reviews results and signs off"}`}
                    disabled={!canManage || saving}
                    className="-ml-2 inline-flex h-7 max-w-full items-center rounded-md px-2 text-sm enabled:hover:bg-accent/50"
                  >
                    <FadeText className={task[field] ? "min-w-0" : "min-w-0 text-muted-foreground"}>{name}</FadeText>
                  </button>
                </DropdownMenuTrigger>
                <DropdownMenuContent align="start" className="max-h-64 w-56 overflow-y-auto">
                  <DropdownMenuItem onSelect={() => void assign(field, null)}>
                    <span className="flex-1">Unassigned</span>
                    {!task[field] && (
                      <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" aria-hidden="true" />
                    )}
                  </DropdownMenuItem>
                  {choices.length > 0 && <DropdownMenuSeparator />}
                  {choices.map((member) => (
                    <DropdownMenuItem key={member.id} onSelect={() => void assign(field, member.id)}>
                      <FadeText className="min-w-0 flex-1" title={member.label || member.email}>
                        {member.label || member.email}
                      </FadeText>
                      {member.id === task[field] && (
                        <Icon icon={Tick02Icon} className="size-3.5 text-muted-foreground" />
                      )}
                    </DropdownMenuItem>
                  ))}
                </DropdownMenuContent>
              </DropdownMenu>
            </div>
          </Fragment>
        );
      })}
    </>
  );
}
