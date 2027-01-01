import { useMemberProfile } from "../../../lib/profile-store";
import { useState, type FormEvent } from "react";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { request } from "../../../lib/api/request";
import { useAdminIdentity } from "./identity-store";
import { toast } from "sonner";

import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@guild/ui/components/select";
import {
  AlertDialog,
  AlertDialogContent,
  AlertDialogHeader,
  AlertDialogFooter,
  AlertDialogTitle,
  AlertDialogDescription,
  AlertDialogCancel,
  AlertDialogAction,
} from "@guild/ui/components/alert-dialog";
import { UserGroupIcon, Add01Icon } from "@hugeicons/core-free-icons";
import { Icon } from "@guild/ui/components/icon";
import type { NativeDirectory } from "@guild/wire/types";

function useDirectoryWrite() {
  const [busy, setBusy] = useState(false);
  async function save(method: string, path: string, body?: unknown) {
    if (busy) return false;
    setBusy(true);
    try {
      await request(method, `/api/v1/admin/${path}`, body);
      toast.success("Directory updated");
      return true;
    } catch (err) {
      toast.error(err instanceof Error ? err.message : "Could not update directory");
      return false;
    } finally {
      setBusy(false);
    }
  }
  return { busy, save };
}

const field =
  "grid grid-cols-[6rem_minmax(0,1fr)] items-center gap-2 border-b border-border/40 py-2 text-sm text-muted-foreground";
const control = "border-0 bg-transparent px-1 text-foreground shadow-none";
type Account = Pick<
  NativeDirectory["users"][number],
  "id" | "display_name" | "role" | "identity_type" | "scim_managed"
> & { active?: boolean };

function Choice({
  label,
  name,
  value,
  options,
}: {
  label: string;
  name: string;
  value: string;
  options: Record<string, string>;
}) {
  return (
    <div className={field}>
      <span>{label}</span>
      <Select name={name} defaultValue={value}>
        <SelectTrigger aria-label={label} className={control}>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {Object.entries(options).map(([v, text]) => (
            <SelectItem key={v} value={v}>
              {text}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}

export function UserEditor({ user, onBack }: { user?: Account; onBack?: () => void }) {
  const { busy, save } = useDirectoryWrite();
  const me = useMemberProfile();
  const self = !!user && user.id === me?.id;
  const [password, setPassword] = useState(!user);
  const [dirty, setDirty] = useState(false);
  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const form = e.currentTarget;
    const values = new FormData(form);
    const secret = String(values.get("password") ?? "");
    if (secret && (Array.from(secret).length < 15 || new TextEncoder().encode(secret).length > 72)) {
      toast.error("Use at least 15 characters and at most 72 bytes for the password.");
      return;
    }
    if (
      await save(user ? "PUT" : "POST", user ? `users/${user.id}` : "users", {
        email: values.get("email"),
        name: values.get("name"),
        role: self ? user.role : values.get("role"),
        password: secret,
        active: values.get("active") !== "disabled",
      })
    ) {
      if (!user) onBack?.();
      else {
        setPassword(false);
        setDirty(false);
      }
    }
  }
  return (
    <form onSubmit={submit} onChange={() => setDirty(true)}>
      <fieldset disabled={busy}>
        <label className={field}>
          Name
          <Input
            className={control}
            name="name"
            placeholder="Full name"
            autoComplete="off"
            defaultValue={user?.display_name ?? ""}
          />
        </label>
        {!user && (
          <label className={field}>
            Email
            <Input
              className={control}
              name="email"
              placeholder="name@example.com"
              type="email"
              autoComplete="off"
              required
            />
          </label>
        )}
        {self ? (
          <div className={field}>
            <span>Access</span>
            <span className="px-1 text-foreground">Admin · Your account</span>
          </div>
        ) : (
          <>
            {" "}
            <Choice
              label="Role"
              name="role"
              value={user?.role ?? "member"}
              options={{ member: "Member", admin: "Admin" }}
            />
            {user && (
              <Choice
                label="Status"
                name="active"
                value={user.active === false ? "disabled" : "active"}
                options={{ active: "Active", disabled: "Deactivated" }}
              />
            )}
          </>
        )}{" "}
        <div className={field}>
          <label htmlFor="directory-password">Password</label>
          {password ? (
            <div className="flex items-center">
              <Input
                id="directory-password"
                className={control}
                name="password"
                type="password"
                autoComplete="new-password"
                minLength={15}
                required
                placeholder="At least 15 characters"
              />
              {user && (
                <Button type="button" size="sm" variant="ghost" onClick={() => setPassword(false)}>
                  Cancel
                </Button>
              )}
            </div>
          ) : (
            <Button
              type="button"
              className="w-fit px-1 text-foreground"
              size="sm"
              variant="ghost"
              onClick={() => setPassword(true)}
            >
              Change password
            </Button>
          )}
        </div>
        {(!user || dirty || password) && (
          <div className="flex justify-end gap-2 pt-4">
            {!user && (
              <Button type="button" variant="ghost" size="sm" onClick={onBack}>
                Cancel
              </Button>
            )}
            <Button size="sm" type="submit">
              {busy ? "Saving…" : user ? "Save changes" : "Create user"}
            </Button>
          </div>
        )}
      </fieldset>
    </form>
  );
}

function AddMembership({
  teamId,
  userId,
  options,
}: {
  teamId?: string;
  userId?: string;
  options: { id: string; label: string }[];
}) {
  const { busy, save } = useDirectoryWrite();
  const action = teamId ? "Add member" : "Add to team";
  if (!options.length) return null;
  return (
    <Select
      value=""
      disabled={busy}
      onValueChange={(value) => void save("POST", `teams/${teamId ?? value}/members`, { user_id: userId ?? value })}
    >
      <SelectTrigger aria-label={action} className="h-8 w-auto border-0 px-2 shadow-none hover:bg-muted">
        <Icon icon={Add01Icon} className="size-4" />
        {action}
      </SelectTrigger>
      <SelectContent>
        {options.map((o) => (
          <SelectItem key={o.id} value={o.id}>
            {o.label}
          </SelectItem>
        ))}
      </SelectContent>
    </Select>
  );
}
export function UserTeams({ user, names }: { user: Account; names: string[] }) {
  const { directory } = useAdminIdentity();
  const managed = directory && user.identity_type === "managed" && !user.scim_managed;
  const teams = managed ? directory.teams.filter((t) => !t.scim_managed) : [];
  return (
    <section className="text-sm">
      <div className="flex items-center justify-between gap-2">
        <h2 className="font-medium">Teams</h2>
        {user.active !== false && (
          <AddMembership
            userId={user.id}
            options={teams.filter((t) => !names.includes(t.name)).map((t) => ({ id: t.id, label: t.name }))}
          />
        )}
      </div>
      {!names.length && <p className="py-2 text-muted-foreground">No team memberships.</p>}
      <ul className="divide-y divide-border/40">
        {names.map((name) => {
          const team = teams.find((t) => t.name === name);
          return (
            <li key={name} className="flex items-center gap-2 py-2">
              <Icon icon={UserGroupIcon} className="size-4 shrink-0 text-muted-foreground" />
              <span className="min-w-0 flex-1 break-words">{name}</span>
              {team && <RemoveMember teamId={team.id} userId={user.id} label={name} />}
            </li>
          );
        })}
      </ul>
    </section>
  );
}
export function TeamEditor({ team, onBack }: { team?: { id: string; name: string }; onBack: () => void }) {
  const { busy, save } = useDirectoryWrite();
  const [name, setName] = useState(team?.name ?? "");
  return (
    <form
      onSubmit={async (e) => {
        e.preventDefault();
        if ((await save(team ? "PUT" : "POST", team ? `teams/${team.id}` : "teams", { name: name.trim() })) && !team)
          onBack();
      }}
    >
      <label className={field}>
        Team name
        <Input
          className={control}
          placeholder="Team name"
          name="name"
          value={name}
          disabled={busy}
          onChange={(e) => setName(e.target.value)}
          required
        />
      </label>
      {name !== team?.name && (
        <div className="flex justify-end gap-2 pt-4">
          <Button type="button" size="sm" variant="ghost" onClick={() => (team ? setName(team.name) : onBack())}>
            Cancel
          </Button>
          <Button size="sm" type="submit" disabled={busy || !name.trim()}>
            {team ? "Save changes" : "Create team"}
          </Button>
        </div>
      )}
    </form>
  );
}
export function AddTeamMember({ team }: { team: { id: string; name: string } }) {
  const { directory } = useAdminIdentity();
  return (
    <AddMembership
      teamId={team.id}
      options={(directory?.users ?? [])
        .filter((u) => u.active && u.identity_type === "managed" && !u.scim_managed && !u.teams.includes(team.name))
        .map((u) => ({ id: u.id, label: u.display_name ? `${u.display_name} · ${u.email}` : u.email }))}
    />
  );
}
export function DeleteTeam({ team, onBack }: { team: { id: string; name: string }; onBack: () => void }) {
  const [open, setOpen] = useState(false);
  const { save, busy } = useDirectoryWrite();
  return (
    <>
      <Button size="sm" variant="ghost" className="text-destructive" onClick={() => setOpen(true)}>
        Delete team
      </Button>
      <AlertDialog open={open} onOpenChange={setOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>Delete {team.name}?</AlertDialogTitle>
            <AlertDialogDescription>
              Members will lose access granted through this team. Their accounts will stay active.
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              disabled={busy}
              onClick={async () => {
                if (await save("DELETE", `teams/${team.id}`)) onBack();
              }}
            >
              Delete team
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </>
  );
}
export function RemoveMember({ teamId, userId, label }: { teamId: string; userId: string; label: string }) {
  const { save, busy } = useDirectoryWrite();
  return (
    <Button
      size="sm"
      variant="ghost"
      className="text-muted-foreground hover:text-destructive"
      aria-label={`Remove ${label}`}
      disabled={busy}
      onClick={() => void save("DELETE", `teams/${teamId}/members/${userId}`)}
    >
      Remove
    </Button>
  );
}
