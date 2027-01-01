"""Harbor custom BaseAgent running Guild's own harness (runtime_kind=guild, deepseek-v4.1-flash) end-to-end via #evals channel."""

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
    DEFAULT_CHANNEL_NAME,
    DEFAULT_GUILD_SINGLE_PROFILE,
    REQUIRED_MODEL,
    GuildClient,
    build_container_prompt,
    enforce_local_deepseek,
    format_agent_mention,
    load_token_from_env_or_file,
    resolve_container_id,
)


class GuildHarnessSingleAgent(BaseAgent):
    """Single-agent runner backed by Guild's own hosted harness initiated end-to-end via #evals channel @mention."""

    def __init__(
        self,
        logs_dir: Path,
        model_name: str | None = None,
        *args: Any,
        api_url: str | None = None,
        channel_name: str | None = None,
        profile_slug: str | None = None,
        machine_id: str | None = None,
        poll_interval_sec: float = 5.0,
        timeout_sec: int = 0,
        **kwargs: Any,
    ) -> None:
        super().__init__(logs_dir=logs_dir, model_name=model_name or REQUIRED_MODEL, *args, **kwargs)
        self._model_id = enforce_local_deepseek(model_name or REQUIRED_MODEL)
        self._api_url = (api_url or os.environ.get("GUILD_API_URL", "")).rstrip("/")
        self._channel_name = channel_name or os.environ.get("GUILD_EVAL_CHANNEL", DEFAULT_CHANNEL_NAME)
        self._profile_slug = profile_slug or os.environ.get("GUILD_SINGLE_PROFILE", DEFAULT_GUILD_SINGLE_PROFILE)
        self._machine_id = machine_id or os.environ.get("GUILD_MACHINE_ID", "")
        self._poll_interval_sec = float(poll_interval_sec)
        self._timeout_sec = int(timeout_sec)

    @staticmethod
    def name() -> str:
        return "guild-harness-single-deepseek"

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
        token = load_token_from_env_or_file()
        client = GuildClient(self._api_url, token, retry_poll_reads=self._timeout_sec <= 0)

        started = time.monotonic()
        container_id, workdir = await resolve_container_id(environment)
        prompt = build_container_prompt(
            instruction,
            container_id,
            workdir,
            mode="single",
            harness="guild",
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
        profile = next((p for p in profiles if (p.get("slug") or "") == self._profile_slug), None)
        if not profile:
            raise RuntimeError(f"Profile {self._profile_slug!r} not found; run setup_eval_swarm.py first")
        profile_id = profile["id"]
        profile_label = profile.get("label") or self._profile_slug

        task_label = self.session_id or f"tb-{container_id}"
        mention = format_agent_mention(profile_label, profile_id)
        body = f"{mention} [TB-Eval] {task_label}\n\n{prompt}"

        posted = await asyncio.to_thread(client.post_channel_message, channel_id, body)
        root_msg_id = posted["id"]
        self.logger.info(
            "Posted #%s message %s tagging %s for container %s",
            self._channel_name,
            root_msg_id,
            self._profile_slug,
            container_id,
        )

        replies: list[dict[str, Any]] = []
        agent_reply: dict[str, Any] | None = None
        timed_out = False
        deadline = (started + self._timeout_sec) if self._timeout_sec > 0 else None
        while True:
            await asyncio.sleep(self._poll_interval_sec)
            replies = await asyncio.to_thread(
                client.list_channel_messages,
                channel_id,
                parent_message_id=root_msg_id,
                limit=50,
            )
            for msg in replies:
                if msg.get("author_profile_id") == profile_id or (
                    msg.get("author_profile_id") and msg.get("id") != root_msg_id
                ):
                    agent_reply = msg
                    break
            if agent_reply is not None:
                break
            if deadline is not None and time.monotonic() >= deadline:
                timed_out = True
                break

        elapsed_sec = round(time.monotonic() - started, 2)
        reply_text = str((agent_reply or {}).get("body") or "")
        run_status = "completed" if agent_reply is not None else "timeout"
        if "could not" in reply_text.lower() or "failed:" in reply_text.lower():
            run_status = "failed"

        summary = {
            "mode": "guild-single",
            "model": self._model_id,
            "channel_name": self._channel_name,
            "channel_id": channel_id,
            "root_message_id": root_msg_id,
            "profile_slug": self._profile_slug,
            "task_url": f"{self._api_url}/channels/{channel_id}?thread={root_msg_id}",
            "run_status": run_status,
            "container_id": container_id,
            "elapsed_sec": elapsed_sec,
            "timed_out": timed_out,
            "turns": len(replies),
            "final_text": reply_text[:2000],
        }
        (self.logs_dir / "guild_single_summary.json").write_text(
            json.dumps(summary, indent=2), encoding="utf-8"
        )
        (self.logs_dir / "channel_replies.json").write_text(
            json.dumps(replies, indent=2), encoding="utf-8"
        )

        context.cost_usd = 0.0
        context.metadata = summary
