import { useState, type FormEvent } from "react";
import { Button } from "@guild/ui/components/button";
import { Input } from "@guild/ui/components/input";
import { request } from "../../../lib/api/request";
import { useAdminIdentity } from "./identity-store";
import { toast } from "sonner";

function useDirectoryWrite() {
  const [busy, setBusy] = useState(false);
  async function save(method: string, path: string, body?: unknown) {
    if (busy) return false;
    setBusy(true);
    try {
      await request(method, "/api/v1/admin/" + path, body);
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
const field = "grid gap-1 text-sm";
const select = "h-9 rounded-md border bg-background px-2 text-sm";
const layout = "flex flex-wrap items-end gap-3 rounded-lg border p-4";

export function UserEditor({
  user,
}: {
  user?: {
    id: string;
    display_name?: string | null;
    role: string;
    active?: boolean;
    identity_type: string;
    scim_managed?: boolean;
  };
}) {
  const { busy, save } = useDirectoryWrite();
  if (user && (user.identity_type !== "managed" || user.scim_managed))
    return <p className="text-sm text-muted-foreground">This account belongs to the external directory.</p>;
  async function submit(e: FormEvent<HTMLFormElement>) {
    e.preventDefault();
    const form = e.currentTarget;
    const values = new FormData(form);
    const ok = await save(user ? "PUT" : "POST", user ? "users/" + user.id : "users", {
      email: values.get("email"),
      name: values.get("name"),
      role: values.get("role"),
      password: values.get("password"),
      active: values.get("active") !== "disabled",
    });
    if (ok) {
      if (!user) form.reset();
      else (form.elements.namedItem("password") as HTMLInputElement).value = "";
    }
  }
  return (
    <form className={layout} onSubmit={submit}>
      <label className={field}>
        Name
        <Input name="name" autoComplete="off" defaultValue={user?.display_name ?? ""} />
      </label>
      {!user && (
        <label className={field}>
          Email
          <Input name="email" type="email" autoComplete="off" required />
        </label>
      )}
      <label className={field}>
        {user ? "New password (optional)" : "Password"}
        <Input
          name="password"
          type="password"
          placeholder="At least 15 characters"
          autoComplete="new-password"
          minLength={15}
          required={!user}
        />
      </label>
      <label className={field}>
        Role
        <select name="role" className={select} defaultValue={user?.role ?? "member"}>
          <option value="member">Member</option>
          <option value="admin">Admin</option>
        </select>
      </label>
      {user && (
        <label className={field}>
          Status
          <select name="active" className={select} defaultValue={user.active === false ? "disabled" : "active"}>
            <option value="active">Active</option>
            <option value="disabled">Disabled</option>
          </select>
        </label>
      )}
      <Button type="submit" disabled={busy}>
        {user ? "Save changes" : "Create user"}
      </Button>
    </form>
  );
}

export function TeamEditor({
  team,
  onBack,
}: {
  team?: { id: string; name: string; scim_managed?: boolean };
  onBack?: () => void;
}) {
  const { directory } = useAdminIdentity();
  const { busy, save } = useDirectoryWrite();
  if (team?.scim_managed) return <p className="text-sm text-muted-foreground">SCIM owns this team.</p>;
  const path = team ? "teams/" + team.id : "teams";
  const users = directory?.users ?? [];
  return (
    <div className="grid gap-3">
      <form
        className={layout}
        onSubmit={async (e) => {
          e.preventDefault();
          const form = e.currentTarget;
          if ((await save(team ? "PUT" : "POST", path, { name: new FormData(form).get("name") })) && !team)
            form.reset();
        }}
      >
        <label className={field}>
          Team name
          <Input name="name" required defaultValue={team?.name ?? ""} />
        </label>
        <Button type="submit" disabled={busy}>
          {team ? "Rename team" : "Create team"}
        </Button>
        {team && (
          <Button
            type="button"
            variant="ghost"
            disabled={busy}
            onClick={async () => {
              if (window.confirm("Delete " + team.name + " and its memberships?") && (await save("DELETE", path)))
                onBack?.();
            }}
          >
            Delete team
          </Button>
        )}
      </form>
      {team && (
        <form
          className={layout}
          onSubmit={async (e) => {
            e.preventDefault();
            await save("POST", path + "/members", { user_id: new FormData(e.currentTarget).get("user") });
          }}
        >
          <label className={field}>
            Member
            <select name="user" required className={select} defaultValue="">
              <option value="">Choose a user</option>
              {users
                .filter(
                  (u) => u.active && u.identity_type === "managed" && !u.scim_managed && !u.teams.includes(team.name),
                )
                .map((u) => (
                  <option key={u.id} value={u.id}>
                    {u.email}
                  </option>
                ))}
            </select>
          </label>
          <Button type="submit" disabled={busy}>
            Add member
          </Button>
        </form>
      )}
    </div>
  );
}
export function RemoveMember({ teamId, userId }: { teamId: string; userId: string }) {
  const { save, busy } = useDirectoryWrite();
  return (
    <Button variant="ghost" disabled={busy} onClick={() => save("DELETE", "teams/" + teamId + "/members/" + userId)}>
      Remove
    </Button>
  );
}
