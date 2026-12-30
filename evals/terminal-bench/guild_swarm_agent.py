"""Harbor custom BaseAgent delegating Terminal-Bench tasks to a Guild Swarm on guild-dev."""

from __future__ import annotations

import asyncio
import json
import os
import time
from pathlib import Path
from typing import Any

from harbor.agents.base import BaseAgent
from harbor.environments.base import BaseEnvironment
from harbor.models.agent.context import AgentContext

from common import (
    DEFAULT_BOARD_KEY,
    DEFAULT_SWARM_SLUG,
    REQUIRED_MODEL,
    GuildClient,
    build_container_prompt,
    enforce_local_deepseek,
    load_token_from_env_or_file,
    resolve_container_id,
)

TERMINAL_TASK_STATUSES = {"done", "blocked", "cancelled"}


class GuildSwarmAgent(BaseAgent):
    """Creates a task on the Guild EVAL board assigned to Eval Swarm and waits for completion."""

    def __init__(
        self,
        logs_dir: Path,
        model_name: str | None = None,
        *args: Any,
        api_url: str | None = None,
        board_key: str | None = None,
        swarm_slug: str | None = None,
        harness: str = "pi",
        machine_id: str | None = None,
        poll_interval_sec: float = 5.0,
        timeout_sec: int = 900,
        **kwargs: Any,
    ) -> None:
        super().__init__(logs_dir=logs_dir, model_name=model_name or REQUIRED_MODEL, *args, **kwargs)
        self._model_id = enforce_local_deepseek(model_name or REQUIRED_MODEL)
        self._api_url = (api_url or os.environ.get("GUILD_API_URL", "")).rstrip("/")
        self._board_key = board_key or os.environ.get("GUILD_EVAL_BOARD", DEFAULT_BOARD_KEY)
        self._swarm_slug = swarm_slug or os.environ.get("GUILD_EVAL_SWARM", DEFAULT_SWARM_SLUG)
        self._harness = harness
        self._machine_id = machine_id or os.environ.get("GUILD_MACHINE_ID", "")
        self._poll_interval_sec = float(poll_interval_sec)
        self._timeout_sec = int(timeout_sec)
        self._langfuse_url = os.environ.get("LANGFUSE_BASE_URL", "").rstrip("/")

    @staticmethod
    def name() -> str:
        return "guild-swarm-deepseek"

    def version(self) -> str | None:
        return "0.1.0"

    async def setup(self, environment: BaseEnvironment) -> None:
        return None

    async def run(
        self,
        instruction: str,
        environment: BaseEnvironment,
        context: AgentContext,
    ) -> None:
        token = load_token_from_env_or_file()
        client = GuildClient(self._api_url, token)

        started = time.monotonic()
        container_id, workdir = await resolve_container_id(environment)
        prompt = build_container_prompt(
            instruction,
            container_id,
            workdir,
            mode="swarm",
            harness=self._harness,
            machine_id=self._machine_id,
        )

        self.logs_dir.mkdir(parents=True, exist_ok=True)
        (self.logs_dir / "prompt.txt").write_text(prompt, encoding="utf-8")

        task_label = self.session_id or f"tb-{container_id}"
        title = f"[TB-Eval] {task_label}"[:180]

        created = await asyncio.to_thread(
            client.create_board_task,
            self._board_key,
            {
                "title": title,
                "description": prompt,
                "assignee_type": "swarm",
                "assignee_id": self._swarm_slug,
            },
        )
        task_id = created["id"]
        task_key = created.get("task_key") or task_id[:8]
        self.logger.info("Created Guild task %s (%s) for container %s", task_key, task_id, container_id)

        final_task = created
        final_swarm: dict[str, Any] = {}
        timed_out = False
        needs_review_idle_ticks = 0

        deadline = started + self._timeout_sec
        while True:
            await asyncio.sleep(self._poll_interval_sec)
            final_task = await asyncio.to_thread(client.get_task, task_id)
            try:
                final_swarm = await asyncio.to_thread(client.get_task_swarm, task_id)
            except Exception:
                final_swarm = {}

            status = (final_task.get("status") or "").lower()
            members = final_swarm.get("members") or []
            working = sum(1 for m in members if (m.get("status") or "").lower() == "working")

            if status in TERMINAL_TASK_STATUSES and working == 0:
                break
            if status == "needs_review" and working == 0:
                needs_review_idle_ticks += 1
                if needs_review_idle_ticks >= 2:
                    break
            else:
                needs_review_idle_ticks = 0

            if time.monotonic() >= deadline:
                timed_out = True
                break

        elapsed_sec = round(time.monotonic() - started, 2)
        try:
            comments = await asyncio.to_thread(client.get_task_comments, task_id)
        except Exception:
            comments = []

        members = final_swarm.get("members") or []
        member_breakdown = []
        thread_links = []
        total_turns = 0
        for m in members:
            turns = int(m.get("turn_count") or m.get("turns") or 0)
            total_turns += turns
            chat_id = m.get("chat_id")
            chat_url = f"{self._api_url}/c/{chat_id}" if chat_id else None
            if chat_url:
                thread_links.append(chat_url)
            member_breakdown.append(
                {
                    "handle": m.get("handle"),
                    "role": m.get("role"),
                    "profile_slug": m.get("profile_slug") or m.get("profile_label"),
                    "status": m.get("status"),
                    "turns": turns,
                    "chat_id": chat_id,
                    "chat_url": chat_url,
                }
            )

        if total_turns == 0:
            # Fallback to task comments count if turn_count is not tracked per member.
            total_turns = int(final_swarm.get("turn_count") or len(comments))

        task_url = f"{self._api_url}/boards/{self._board_key}?task={task_id}"
        langfuse_link = (
            f"{self._langfuse_url}/traces?search={task_id}" if self._langfuse_url else None
        )

        summary = {
            "mode": "swarm",
            "model": self._model_id,
            "board_key": self._board_key,
            "swarm_slug": self._swarm_slug,
            "swarm_instance_slug": final_task.get("swarm_instance_slug"),
            "task_id": task_id,
            "task_key": task_key,
            "task_url": task_url,
            "task_status": final_task.get("status"),
            "container_id": container_id,
            "elapsed_sec": elapsed_sec,
            "timed_out": timed_out,
            "turns": total_turns,
            "comment_count": len(comments),
            "members": member_breakdown,
            "thread_links": thread_links,
            "langfuse_url": langfuse_link,
        }

        (self.logs_dir / "swarm_summary.json").write_text(
            json.dumps(summary, indent=2), encoding="utf-8"
        )
        (self.logs_dir / "swarm_comments.json").write_text(
            json.dumps(comments, indent=2), encoding="utf-8"
        )

        context.cost_usd = 0.0
        context.metadata = summary
