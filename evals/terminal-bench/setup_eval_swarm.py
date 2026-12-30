#!/usr/bin/env python3
"""Provision the DeepSeek-only EVAL board and Eval Swarm on a Guild dev installation."""

from __future__ import annotations

import argparse
import json
import os
import sys
from typing import Any

from common import (
    DEFAULT_BOARD_KEY,
    DEFAULT_SWARM_SLUG,
    REQUIRED_MODEL,
    GuildClient,
    load_token_from_env_or_file,
)


def _profile_specs(harness_id: str, machine_pool: str) -> list[dict[str, Any]]:
    return [
        {
            "slug": "eval-lead",
            "label": "Eval Swarm Lead",
            "description": "DeepSeek-only Swarm Lead coordinating Terminal-Bench evaluation tasks.",
            "harness_id": harness_id,
            "runtime_kind": "external_harness",
            "external_harness": "pi",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are the Eval Swarm Lead for Terminal-Bench tasks. "
                "Read the task instruction and container ID carefully. "
                "Delegate implementation and debugging inside `docker exec <container_id>` to `eval-operator` "
                "via `task_swarm_spawn_worker`, and IMMEDIATELY end your turn (do NOT sleep or poll — Guild will "
                "wake you automatically when the Operator reports back). "
                "Once the Operator reports completion, spawn `eval-verifier` via `task_swarm_spawn_worker` to "
                "independently test every requirement inside the container, and end your turn until the Verifier reports back. "
                "If the Verifier finds issues, delegate fixes back to the Operator and re-verify. "
                "Once verified passing (or definitively blocked), transition the task status using "
                "`channel_task_update(task_id=..., status='done')` (or `'blocked'`) and post a concise final summary."
            ),
        },
        {
            "slug": "eval-operator",
            "label": "Eval Operator",
            "description": "DeepSeek-only Operator executing Terminal-Bench edits and commands inside Docker.",
            "harness_id": harness_id,
            "runtime_kind": "external_harness",
            "external_harness": "pi",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are the Eval Operator for Terminal-Bench tasks. "
                "Execute ALL inspection, coding, builds, and tests inside the specified Docker container using "
                "`docker exec <container_id> bash -lc '...'`. Never modify host files or stop the container. "
                "Report exact commands run, files changed, and observed test outputs back to the Lead."
            ),
        },
        {
            "slug": "eval-verifier",
            "label": "Eval Verifier",
            "description": "DeepSeek-only independent Verifier auditing Terminal-Bench container state.",
            "harness_id": harness_id,
            "runtime_kind": "external_harness",
            "external_harness": "pi",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are the independent Eval Verifier for Terminal-Bench tasks. "
                "Never trust unverified claims. Run independent checks and edge-case tests directly inside "
                "`docker exec <container_id> bash -lc '...'` against every requirement in the task instruction. "
                "Report exact pass/fail evidence back to the Lead."
            ),
        },
    ]


def provision(client: GuildClient, machine_pool: str, board_key: str, swarm_slug: str) -> dict[str, Any]:
    harnesses = client.list_harnesses()
    if not harnesses:
        raise RuntimeError("No harnesses found on target Guild server")
    harness_id = harnesses[0]["id"]

    existing_profiles = {p["slug"]: p for p in client.list_profiles()}
    profile_ids: dict[str, str] = {}

    for spec in _profile_specs(harness_id, machine_pool):
        slug = spec["slug"]
        if slug in existing_profiles:
            pid = existing_profiles[slug]["id"]
            updated = client.update_profile(pid, spec)
            profile_ids[slug] = updated.get("id", pid)
        else:
            created = client.create_profile(spec)
            profile_ids[slug] = created["id"]

    lead_id = profile_ids["eval-lead"]
    participant_ids = [profile_ids["eval-operator"], profile_ids["eval-verifier"]]

    swarm_payload = {
        "slug": swarm_slug,
        "label": "Eval Swarm",
        "description": "Local DeepSeek-only (deepseek-v4.1-flash) Lead + Operator + Verifier swarm for Terminal-Bench.",
        "lead_profile_id": lead_id,
        "participant_profile_ids": participant_ids,
        "instructions": (
            "Solve Terminal-Bench tasks inside the provided Docker container using `docker exec`. "
            "Lead plans and delegates implementation to `eval-operator`, then has `eval-verifier` "
            "independently verify every requirement before transitioning the task to `done`."
        ),
        "max_turns": 25,
        "machine_pool": machine_pool,
    }
    existing_swarms = {s["slug"]: s for s in client.list_swarms()}
    if swarm_slug in existing_swarms:
        swarm = client.update_swarm(existing_swarms[swarm_slug]["id"], swarm_payload)
    else:
        swarm = client.create_swarm(swarm_payload)

    board_payload = {
        "board_key": board_key,
        "name": "Terminal-Bench Eval",
        "description": "Automated Terminal-Bench evaluation board powered by local DeepSeek Eval Swarm.",
        "member_profile_ids": [lead_id] + participant_ids,
        "member_swarm_ids": [swarm["id"]],
    }
    existing_boards = {b["board_key"].upper(): b for b in client.list_boards()}
    if board_key.upper() in existing_boards:
        board = client.update_board(existing_boards[board_key.upper()]["id"], board_payload)
    else:
        board = client.create_board(board_payload)

    return {
        "profiles": profile_ids,
        "swarm": {"id": swarm["id"], "slug": swarm["slug"], "label": swarm["label"]},
        "board": {"id": board["id"], "board_key": board["board_key"], "name": board["name"]},
        "model": REQUIRED_MODEL,
        "machine_pool": machine_pool,
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--api-url", default=os.environ.get("GUILD_API_URL", ""))
    parser.add_argument("--machine-pool", default=os.environ.get("GUILD_MACHINE_ID", ""))
    parser.add_argument("--board-key", default=os.environ.get("GUILD_EVAL_BOARD", DEFAULT_BOARD_KEY))
    parser.add_argument("--swarm-slug", default=os.environ.get("GUILD_EVAL_SWARM", DEFAULT_SWARM_SLUG))
    args = parser.parse_args()

    token = load_token_from_env_or_file()
    client = GuildClient(args.api_url, token)
    result = provision(client, args.machine_pool, args.board_key, args.swarm_slug)
    print(json.dumps(result, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
