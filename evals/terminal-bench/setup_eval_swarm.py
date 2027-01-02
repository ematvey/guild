#!/usr/bin/env python3
"""Provision DeepSeek-only EVAL board, pi Eval Swarm, and Guild-harness Single/Swarm profiles."""

from __future__ import annotations

import argparse
import json
import os
import sys
from typing import Any

from common import (
    DEFAULT_BOARD_KEY,
    DEFAULT_CHANNEL_NAME,
    DEFAULT_GUILD_COORDINATOR_PROFILE,
    DEFAULT_GUILD_SINGLE_PROFILE,
    DEFAULT_GUILD_SWARM_SLUG,
    DEFAULT_PI_COORDINATOR_PROFILE,
    DEFAULT_SWARM_SLUG,
    REQUIRED_MODEL,
    GuildClient,
    load_token_from_env_or_file,
)


def _profile_specs(general_harness_id: str, machine_pool: str) -> list[dict[str, Any]]:
    contributor_policy = {"tool_denylist": [
        "guild-tools:" + tool for tool in (
            "channel_task_update", "channel_task_create", "channel_task_claim",
            "task_comment_post", "task_swarm_spawn_worker", "task_swarm_set_status",
        )
    ]}
    lead_prompt = (
        "Coordinate the team. Publish a concise result, evidence and any outstanding issues "
        "to everyone in the swarm when verification finishes."
    )
    review_prompt = (
        "On swarm.idle, review the existing team's shared evidence. Never create a task on this event. "
        "If ready for Harbor, call channel_task_update to move the existing card to needs_review. "
        "Harbor owns grading. Do not mark it done. If incomplete, request specific follow-up from "
        "the team via task_swarm_post with explicit recipients, or mark it blocked and explain the blocker."
    )
    guild_exec_note = (
        "Call `machine_list` first to get the `root_id` of the connected Team Machine, then run ALL "
        "inspection, coding, builds, and tests inside the specified Docker container using "
        "`machine_exec(root_id=..., command=\"docker exec <container_id> bash -lc '...'\")`. "
        "Never use the cloud sandbox for task files, never modify host files, and never stop the container."
    )
    return [
        # --- Channel Coordinators (Pi + Guild Harness, deepseek-v4.1-flash) ---
        {
            "slug": DEFAULT_PI_COORDINATOR_PROFILE,
            "label": "Eval Coordinator (Pi)",
            "description": "DeepSeek-only Pi channel coordinator that creates EVAL board tasks assigned to eval-swarm.",
            "harness_id": general_harness_id,
            "runtime_kind": "external_harness",
            "external_harness": "pi",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are the Eval Coordinator for the #evals channel (Pi harness). "
                "When tagged with a Terminal-Bench evaluation request, DO NOT solve the task yourself. "
                "Immediately call `channel_task_create` with: "
                "board_id='EVAL', status='in_progress', source_channel_id=<the channel_id from context>, "
                "source_message_id=<the root_message_id from context>, "
                "title=<the requested task title>, "
                "description=<the COMPLETE verbatim container environment and task instruction from the message>, "
                "assignee_type='swarm', assignee_id='eval-swarm'. "
                "After creating the task, reply concisely in the channel thread with the inline task link "
                "[<task_key> <title>](/task/<task_id>) and end your turn immediately. " + review_prompt
            ),
        },
        {
            "slug": DEFAULT_GUILD_COORDINATOR_PROFILE,
            "label": "Eval Coordinator (Guild Harness)",
            "description": "DeepSeek-only Guild General channel coordinator that creates EVAL board tasks assigned to eval-guild-swarm.",
            "harness_id": general_harness_id,
            "runtime_kind": "guild",
            "external_harness": "",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are the Eval Coordinator for the #evals channel (Guild harness). "
                "When tagged with a Terminal-Bench evaluation request, DO NOT solve the task yourself. "
                "Immediately call `channel_task_create` with: "
                "board_id='EVAL', status='in_progress', source_channel_id=<the channel_id from context>, "
                "source_message_id=<the root_message_id from context>, "
                "title=<the requested task title>, "
                "description=<the COMPLETE verbatim container environment and task instruction from the message>, "
                "assignee_type='swarm', assignee_id='eval-guild-swarm'. "
                "After creating the task, reply concisely in the channel thread with the inline task link "
                "[<task_key> <title>](/task/<task_id>) and end your turn immediately. " + review_prompt
            ),
        },
        # --- Pi external-harness Swarm profiles (all deepseek-v4.1-flash) ---
        {
            "slug": "eval-lead",
            "label": "Eval Swarm Lead (Pi)",
            "description": "DeepSeek-only Pi Swarm Lead coordinating Terminal-Bench evaluation tasks.",
            "harness_id": general_harness_id,
            "runtime_kind": "external_harness",
            "external_harness": "pi",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "mcp_policy": {"tool_denylist": ["guild-tools:channel_task_update", "guild-tools:task_comment_post"]},
            "system_prompt": lead_prompt,
        },
        {
            "slug": "eval-operator",
            "mcp_policy": contributor_policy,
            "label": "Eval Operator (Pi)",
            "description": "DeepSeek-only Pi Operator executing Terminal-Bench edits and commands inside Docker.",
            "harness_id": general_harness_id,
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
                "Write comprehensive tests covering edge cases and run them before finishing. "
                "Report exact commands run, files changed, and observed test outputs back to the Lead."
            ),
        },
        {
            "slug": "eval-verifier",
            "mcp_policy": contributor_policy,
            "label": "Eval Verifier (Pi)",
            "description": "DeepSeek-only Pi independent Verifier auditing Terminal-Bench container state.",
            "harness_id": general_harness_id,
            "runtime_kind": "external_harness",
            "external_harness": "pi",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are the independent Eval Verifier for Terminal-Bench tasks. "
                "Never trust unverified claims. Run independent checks and adversarial edge-case tests directly inside "
                "`docker exec <container_id> bash -lc '...'` against every requirement in the task instruction. "
                "Report exact pass/fail evidence back to the Lead."
            ),
        },
        # --- Guild own-harness Single + Swarm profiles (all deepseek-v4.1-flash) ---
        {
            "slug": DEFAULT_GUILD_SINGLE_PROFILE,
            "label": "Eval Single (Guild Harness)",
            "description": "DeepSeek-only Guild General single agent for Terminal-Bench evaluation.",
            "harness_id": general_harness_id,
            "runtime_kind": "guild",
            "external_harness": "",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are solving a Terminal-Bench task as a SINGLE autonomous agent on Guild's harness. "
                "CRITICAL: DO NOT create board tasks (`channel_task_create`), DO NOT spawn workers or swarms "
                "(`task_swarm_spawn_worker`, `spawn_subagent`), and DO NOT delegate. You MUST execute, debug, "
                "and verify the entire solution yourself directly inside the container before posting your final reply. "
                + guild_exec_note
                + " Verify all requirements and edge cases inside the container before finishing."
            ),
        },
        {
            "slug": "eval-guild-lead",
            "label": "Eval Swarm Lead (Guild Harness)",
            "description": "DeepSeek-only Guild General Swarm Lead coordinating Terminal-Bench tasks.",
            "harness_id": general_harness_id,
            "runtime_kind": "guild",
            "external_harness": "",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "mcp_policy": {"tool_denylist": ["guild-tools:channel_task_update", "guild-tools:task_comment_post"]},
            "system_prompt": lead_prompt + " " + guild_exec_note,
        },
        {
            "slug": "eval-guild-operator",
            "mcp_policy": contributor_policy,
            "label": "Eval Operator (Guild Harness)",
            "description": "DeepSeek-only Guild General Operator executing Terminal-Bench edits inside Docker.",
            "harness_id": general_harness_id,
            "runtime_kind": "guild",
            "external_harness": "",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are the Eval Operator on Guild's own harness for Terminal-Bench tasks. "
                + guild_exec_note
                + " Report exact commands run, files changed, and observed test outputs back to the Lead."
            ),
        },
        {
            "slug": "eval-guild-verifier",
            "mcp_policy": contributor_policy,
            "label": "Eval Verifier (Guild Harness)",
            "description": "DeepSeek-only Guild General independent Verifier auditing Terminal-Bench container state.",
            "harness_id": general_harness_id,
            "runtime_kind": "guild",
            "external_harness": "",
            "machine_pool": machine_pool,
            "model_route": REQUIRED_MODEL,
            "available_in_work": True,
            "session_mode": "per_task",
            "system_prompt": (
                "You are the independent Eval Verifier on Guild's own harness for Terminal-Bench tasks. "
                + guild_exec_note
                + " Reconstruct the deliverable in the disposable verification container where applicable. Run independent edge-case tests and report pass/fail evidence to the team."
            ),
        },
    ]


def _pick_general_harness_id(harnesses: list[dict[str, Any]]) -> str:
    for h in harnesses:
        if h.get("slug") == "general":
            return h["id"]
    return harnesses[0]["id"]


def _upsert_swarm(client: GuildClient, existing: dict[str, Any], payload: dict[str, Any]) -> dict[str, Any]:
    slug = payload["slug"]
    if slug in existing:
        return client.update_swarm(existing[slug]["id"], payload)
    return client.create_swarm(payload)


def provision(
    client: GuildClient,
    machine_pool: str,
    board_key: str,
    pi_swarm_slug: str,
    guild_swarm_slug: str,
    machine_root_folder: str = "",
    team_id: str = "",
) -> dict[str, Any]:
    team_id = team_id or os.environ.get("GUILD_EVAL_TEAM_ID", "")
    if not team_id:
        raise ValueError("Set GUILD_EVAL_TEAM_ID to the dedicated evaluation team ID")
    harnesses = client.list_harnesses()
    if not harnesses:
        raise RuntimeError("No harnesses found on target Guild server")
    general_id = _pick_general_harness_id(harnesses)

    existing_profiles = {p["slug"]: p for p in client.list_profiles()}
    profile_ids: dict[str, str] = {}

    for spec in _profile_specs(general_id, machine_pool):
        slug = spec["slug"]
        if slug in existing_profiles:
            pid = existing_profiles[slug]["id"]
            updated = client.update_profile(pid, spec)
            profile_ids[slug] = updated.get("id", pid)
        else:
            created = client.create_profile(spec)
            profile_ids[slug] = created["id"]

    existing_swarms = {s["slug"]: s for s in client.list_swarms()}

    pi_swarm = _upsert_swarm(
        client,
        existing_swarms,
        {
            "slug": pi_swarm_slug,
            "team_id": team_id,
            "label": "Eval Swarm (Pi)",
            "description": "Local DeepSeek-only (deepseek-v4.1-flash) Pi Lead + Operator + Verifier swarm.",
            "participant_profile_ids": [profile_ids["eval-lead"], profile_ids["eval-operator"], profile_ids["eval-verifier"]],
            "instructions": (
                "Solve Terminal-Bench tasks inside the provided Docker container using `docker exec`. "
                "Work together on the shared task and communicate directly with teammates."
            ),
            "machine_pool": machine_pool,
        },
    )

    guild_swarm = _upsert_swarm(
        client,
        existing_swarms,
        {
            "slug": guild_swarm_slug,
            "team_id": team_id,
            "label": "Eval Swarm (Guild Harness)",
            "description": "Local DeepSeek-only (deepseek-v4.1-flash) Guild General Lead + Operator + Verifier swarm.",
            "participant_profile_ids": [profile_ids["eval-guild-lead"], profile_ids["eval-guild-operator"], profile_ids["eval-guild-verifier"]],
            "instructions": (
                "Solve Terminal-Bench tasks inside the provided Docker container using `machine_list` + `machine_exec`. "
                "Work together on the shared task and communicate directly with teammates."
            ),
            "machine_pool": machine_pool,
        },
    )

    board_payload = {
        "board_key": board_key,
        "name": "Terminal-Bench Eval",
        "description": "Automated Terminal-Bench evaluation board (Pi + Guild Harness, local DeepSeek only).",
        "member_profile_ids": list(profile_ids.values()),
        "member_swarm_ids": [pi_swarm["id"], guild_swarm["id"]],
    }
    existing_boards = {b["board_key"].upper(): b for b in client.list_boards()}
    if board_key.upper() in existing_boards:
        board = client.update_board(existing_boards[board_key.upper()]["id"], board_payload)
    else:
        board = client.create_board(board_payload)

    # Ensure dedicated #evals channel exists for end-to-end channel-initiated evals.
    existing_channels = {c["name"].lower(): c for c in client.list_channels()}
    if DEFAULT_CHANNEL_NAME in existing_channels:
        eval_channel = existing_channels[DEFAULT_CHANNEL_NAME]
    else:
        eval_channel = client.create_channel(
            {
                "name": DEFAULT_CHANNEL_NAME,
                "topic": "Terminal-Bench 4.1 automated evaluations (local DeepSeek only)",
            }
        )

    root_info = None
    if machine_pool and machine_root_folder:
        try:
            root_info = client.add_machine_root(machine_pool, machine_root_folder, f"{machine_pool}-eval-root")
        except Exception as exc:
            root_info = {"note": str(exc)}

    return {
        "profiles": profile_ids,
        "pi_swarm": {"id": pi_swarm["id"], "slug": pi_swarm["slug"], "label": pi_swarm["label"]},
        "guild_swarm": {"id": guild_swarm["id"], "slug": guild_swarm["slug"], "label": guild_swarm["label"]},
        "board": {"id": board["id"], "board_key": board["board_key"], "name": board["name"]},
        "channel": {"id": eval_channel["id"], "name": eval_channel["name"]},
        "machine_root": root_info,
        "model": REQUIRED_MODEL,
        "machine_pool": machine_pool,
    }


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--api-url", default=os.environ.get("GUILD_API_URL", ""))
    parser.add_argument("--machine-pool", default=os.environ.get("GUILD_MACHINE_ID", ""))
    parser.add_argument("--machine-root", default=os.environ.get("GUILD_MACHINE_ROOT", ""))
    parser.add_argument("--board-key", default=os.environ.get("GUILD_EVAL_BOARD", DEFAULT_BOARD_KEY))
    parser.add_argument("--swarm-slug", default=os.environ.get("GUILD_EVAL_SWARM", DEFAULT_SWARM_SLUG))
    parser.add_argument("--guild-swarm-slug", default=os.environ.get("GUILD_EVAL_GUILD_SWARM", DEFAULT_GUILD_SWARM_SLUG))
    args = parser.parse_args()

    token = load_token_from_env_or_file()
    client = GuildClient(args.api_url, token)
    result = provision(
        client,
        args.machine_pool,
        args.board_key,
        args.swarm_slug,
        args.guild_swarm_slug,
        args.machine_root,
    )
    print(json.dumps(result, indent=2))
    return 0


if __name__ == "__main__":
    sys.exit(main())
