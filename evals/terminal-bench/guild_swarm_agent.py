"""Harbor custom BaseAgent delegating Terminal-Bench tasks end-to-end via #evals channel Coordinator -> Swarm."""

from __future__ import annotations

import asyncio
import json
import os
import re
import time
from pathlib import Path
from typing import Any

from harbor.agents.base import BaseAgent
from harbor.environments.base import BaseEnvironment
from harbor.models.agent.context import AgentContext

from verification import verification_workspace
from common import (
    DEFAULT_BOARD_KEY,
    DEFAULT_CHANNEL_NAME,
    DEFAULT_GUILD_COORDINATOR_PROFILE,
    DEFAULT_PI_COORDINATOR_PROFILE,
    DEFAULT_SWARM_SLUG,
    REQUIRED_MODEL,
    GuildClient,
    accepted_submission,
    build_container_prompt,
    enforce_local_deepseek,
    format_agent_mention,
    load_token_from_env_or_file,
    resolve_container_id,
)

TASK_LINK_RE = re.compile(r"/task/([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})")


class GuildSwarmAgent(BaseAgent):
    """Tags the Eval Coordinator in #evals so it creates an EVAL board task assigned to the Swarm, then waits for completion."""

    def __init__(
        self,
        logs_dir: Path,
        model_name: str | None = None,
        *args: Any,
        api_url: str | None = None,
        channel_name: str | None = None,
        board_key: str | None = None,
        swarm_slug: str | None = None,
        coordinator_slug: str | None = None,
        harness: str = "pi",
        machine_id: str | None = None,
        poll_interval_sec: float = 5.0,
        timeout_sec: int = 0,
        **kwargs: Any,
    ) -> None:
        super().__init__(logs_dir=logs_dir, model_name=model_name or REQUIRED_MODEL, *args, **kwargs)
        self._model_id = enforce_local_deepseek(model_name or REQUIRED_MODEL)
        self._api_url = (api_url or os.environ.get("GUILD_API_URL", "")).rstrip("/")
        self._channel_name = channel_name or os.environ.get("GUILD_EVAL_CHANNEL", DEFAULT_CHANNEL_NAME)
        self._board_key = board_key or os.environ.get("GUILD_EVAL_BOARD", DEFAULT_BOARD_KEY)
        self._swarm_slug = swarm_slug or os.environ.get("GUILD_EVAL_SWARM", DEFAULT_SWARM_SLUG)
        self._harness = harness
        default_coord = (
            DEFAULT_GUILD_COORDINATOR_PROFILE if harness == "guild" else DEFAULT_PI_COORDINATOR_PROFILE
        )
        self._coordinator_slug = coordinator_slug or default_coord
        self._machine_id = machine_id or os.environ.get("GUILD_MACHINE_ID", "")
        self._poll_interval_sec = float(poll_interval_sec)
        self._timeout_sec = int(timeout_sec)
        self._langfuse_url = os.environ.get("LANGFUSE_BASE_URL", "").rstrip("/")

    @staticmethod
    def name() -> str:
        return "guild-swarm-deepseek"

    def version(self) -> str | None:
        return "0.2.0"

    async def setup(self, environment: BaseEnvironment) -> None:
        return None

    async def run(
        self,
        instruction: str,
        environment: BaseEnvironment,
        context: AgentContext,
    ) -> None:
        container_id, workdir = await resolve_container_id(environment)
        async with verification_workspace(container_id) as clean_id:
            await self._run_trial(context, instruction, container_id, workdir, clean_id)

    async def _run_trial(self, context, instruction, container_id, workdir, clean_id):
        token = load_token_from_env_or_file()
        client = GuildClient(self._api_url, token, retry_poll_reads=self._timeout_sec <= 0)

        started = time.monotonic()
        prompt = build_container_prompt(
            instruction,
            container_id,
            workdir,
            mode="swarm",
            verification_id=clean_id,
            harness=self._harness,
            machine_id=self._machine_id,
        )

        self.logs_dir.mkdir(parents=True, exist_ok=True)
        (self.logs_dir / "prompt.txt").write_text(prompt, encoding="utf-8")

        channels = await asyncio.to_thread(client.list_channels)
        channel = next((c for c in channels if (c.get("name") or "").lower() == self._channel_name.lower()), None)
        if not channel:
            raise RuntimeError(f"Channel #{self._channel_name} not found; run setup_eval_swarm.py first")
        channel_id = channel["id"]

        profiles = await asyncio.to_thread(client.list_work_profiles)
        coord = next((p for p in profiles if (p.get("slug") or "") == self._coordinator_slug), None)
        if not coord:
            raise RuntimeError(f"Coordinator profile {self._coordinator_slug!r} not found; run setup_eval_swarm.py first")
        coord_id = coord["id"]
        coord_label = coord.get("label") or self._coordinator_slug

        boards = await asyncio.to_thread(client.list_boards)
        board = next((b for b in boards if (b.get("board_key") or "").upper() == self._board_key.upper()), None)
        if not board:
            raise RuntimeError(f"Board {self._board_key!r} not found; run setup_eval_swarm.py first")
        board_id = board["id"]

        task_label = self.session_id or f"tb-{container_id}"
        title = f"[TB-Eval] {task_label}"[:180]
        mention = format_agent_mention(coord_label, coord_id)
        channel_body = (
            f"{mention} Create a task on board `{self._board_key}` assigned to swarm `{self._swarm_slug}` "
            f"with title `{title}` and copy the FULL instructions below verbatim into the task description:\n\n"
            f"{prompt}"
        )

        posted = await asyncio.to_thread(client.post_channel_message, channel_id, channel_body)
        root_msg_id = posted["id"]
        self.logger.info(
            "Posted #%s message %s tagging coordinator %s for %s (container %s)",
            self._channel_name,
            root_msg_id,
            self._coordinator_slug,
            title,
            container_id,
        )

        deadline = (started + self._timeout_sec) if self._timeout_sec > 0 else None
        timed_out = False
        task_id: str | None = None
        channel_replies: list[dict[str, Any]] = []

        # Phase 1: Wait for Coordinator to create the board task linked to this channel thread.
        while task_id is None:
            await asyncio.sleep(self._poll_interval_sec)
            channel_replies = await asyncio.to_thread(
                client.list_channel_messages,
                channel_id,
                parent_message_id=root_msg_id,
                limit=50,
            )
            for msg in channel_replies:
                m = TASK_LINK_RE.search(str(msg.get("body") or ""))
                if m:
                    task_id = m.group(1)
                    break
            if task_id is None:
                tasks = await asyncio.to_thread(client.list_board_tasks, board_id)
                for t in tasks:
                    if t.get("source_message_id") == root_msg_id or container_id in (t.get("description") or "") or task_label in (t.get("title") or ""):
                        task_id = t["id"]
                        break
            if task_id is not None:
                break
            if deadline is not None and time.monotonic() >= deadline:
                timed_out = True
                break

        final_task: dict[str, Any] = {}
        final_swarm: dict[str, Any] = {}
        comments: list[dict[str, Any]] = []

        submission = None
        if task_id is not None:
            self.logger.info("Coordinator created task %s for container %s", task_id, container_id)
            while True:
                final_task = await asyncio.to_thread(client.get_task, task_id)
                comments = await asyncio.to_thread(client.get_task_comments, task_id)
                final_swarm = await asyncio.to_thread(client.get_task_swarm, task_id)
                instance_id = (final_swarm.get("workspace") or {}).get("id")
                idle = await asyncio.to_thread(
                    client.request, "GET", f"/api/v1/swarm-instances/{instance_id}/idle"
                ) if instance_id else {}
                submission = accepted_submission(
                    task_id, root_msg_id, coord_id, final_task, final_swarm, idle, comments
                )
                if submission:
                    break

                if deadline is not None and time.monotonic() >= deadline:
                    timed_out = True
                    # Cancel the task on Guild so active swarm member turns are stopped
                    # immediately before Harbor tears down the Docker container.
                    try:
                        await asyncio.to_thread(client.update_task, task_id, {"status": "cancelled"})
                    except Exception:
                        pass
                    break
                await asyncio.sleep(self._poll_interval_sec)

        usage = {}
        if submission:
            metrics = await asyncio.to_thread(client.request, "GET", f"/api/v1/tasks/{task_id}/swarm?usage=1")
            usage = metrics.get("usage") or {}
        messages = final_swarm.get("messages") or []
        elapsed_sec = round(time.monotonic() - started, 2)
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

        total_turns = int(final_swarm.get("total_turns", total_turns))

        task_key = final_task.get("task_key") or (task_id[:8] if task_id else "no-task")
        task_url = (
            f"{self._api_url}/boards/{self._board_key}?task={task_id}"
            if task_id
            else f"{self._api_url}/channels/{channel_id}?thread={root_msg_id}"
        )
        langfuse_link = (
            f"{self._langfuse_url}/traces?search={task_id}" if (self._langfuse_url and task_id) else None
        )

        summary = {
            **usage,
            "mode": "swarm",
            "model": self._model_id,
            "channel_name": self._channel_name,
            "channel_id": channel_id,
            "root_message_id": root_msg_id,
            "coordinator_slug": self._coordinator_slug,
            "board_key": self._board_key,
            "swarm_slug": self._swarm_slug,
            "swarm_instance_slug": final_task.get("swarm_instance_slug"),
            "task_id": task_id,
            "task_key": task_key,
            "task_url": task_url,
            "task_status": final_task.get("status") or ("coordinator_timeout" if timed_out else "no_task"),
            "container_id": container_id,
            "verification_container_id": clean_id,
            "elapsed_sec": elapsed_sec,
            "timed_out": timed_out,
            "turns": total_turns,
            "comment_count": len(comments),
            "shared_message_count": len(messages),
            "dm_count": final_swarm.get("dm_count"),
            "idle_event_id": idle["id"] if submission else None,
            "submission_comment_id": submission.get("id") if submission else None,
            "submitted_by": submission.get("author_profile_id") if submission else None,
            "members": member_breakdown,
            "thread_links": thread_links,
            "langfuse_url": langfuse_link,
        }

        (self.logs_dir / "swarm_summary.json").write_text(
            json.dumps(summary, indent=2), encoding="utf-8"
        )
        (self.logs_dir / "swarm_comments.json").write_text(
            json.dumps(messages, indent=2), encoding="utf-8"
        )
        (self.logs_dir / "task_comments.json").write_text(
            json.dumps(comments, indent=2), encoding="utf-8"
        )
        (self.logs_dir / "channel_replies.json").write_text(
            json.dumps(channel_replies, indent=2), encoding="utf-8"
        )

        if usage.get("cost_usd") is not None:
            context.cost_usd = usage["cost_usd"]
        if usage.get("input_tokens") is not None:
            context.n_input_tokens = usage["input_tokens"]
            context.n_output_tokens = usage["output_tokens"]
            context.n_cache_tokens = usage.get("cached_tokens")
        context.metadata = summary
