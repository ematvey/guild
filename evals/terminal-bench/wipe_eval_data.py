#!/usr/bin/env python3
"""Wipe all eval tasks, EVAL board, #evals channel, eval swarms, eval profiles, and eval threads on guild-dev."""

from __future__ import annotations

import os
import sys
from concurrent.futures import ThreadPoolExecutor

from common import GuildClient, load_token_from_env_or_file


def main() -> int:
    api_url = os.environ.get("GUILD_API_URL", "").strip()
    token = load_token_from_env_or_file()
    client = GuildClient(api_url, token)

    # 1. Delete any eval-* personal threads
    try:
        res = client.request("GET", "/api/v1/threads", params={"limit": "200"})
        chats = res.get("chats", []) if isinstance(res, dict) else []
        for c in chats:
            title = (c.get("title") or "").lower()
            if title.startswith("eval-") or "[tb-eval]" in title:
                try:
                    client.request("DELETE", f"/api/v1/threads/{c['id']}")
                except Exception:
                    pass
    except Exception:
        pass

    # 2. Delete EVAL board tasks and EVAL board
    for b in client.list_boards():
        if (b.get("board_key") or "").upper() == "EVAL":
            bid = b["id"]
            tasks = client.list_board_tasks(bid)
            print(f"Deleting {len(tasks)} EVAL tasks...")

            def _del_task(t: dict) -> None:
                try:
                    client.request("DELETE", f"/api/v1/tasks/{t['id']}")
                except Exception:
                    pass

            with ThreadPoolExecutor(max_workers=10) as ex:
                list(ex.map(_del_task, tasks))
            try:
                client.request("DELETE", f"/api/v1/boards/{bid}")
            except Exception:
                pass
            print("Wiped EVAL board & tasks")

    # 3. Delete #evals channel
    for c in client.list_channels():
        if (c.get("name") or "").lower() == "evals":
            try:
                client.request("DELETE", f"/api/v1/channels/{c['id']}")
                print("Wiped #evals channel")
            except Exception:
                pass

    # 4. End active direct eval-* swarm instances, then delete eval-* swarms
    for s in client.list_swarms():
        if (s.get("slug") or "").lower().startswith("eval"):
            for inst in s.get("instances") or []:
                try:
                    client.request("POST", f"/api/v1/swarm-instances/{inst['id']}/end")
                except Exception:
                    pass
            try:
                client.request("DELETE", f"/api/v1/swarms/{s['id']}")
                print(f"Wiped swarm {s.get('slug')}")
            except Exception:
                pass

    # 5. Delete eval-* profiles
    for p in client.list_profiles():
        if (p.get("slug") or "").lower().startswith("eval"):
            try:
                client.request("DELETE", f"/api/v1/org/profiles/{p['id']}")
            except Exception:
                pass
    print("Wiped eval profiles")
    return 0


if __name__ == "__main__":
    sys.exit(main())
