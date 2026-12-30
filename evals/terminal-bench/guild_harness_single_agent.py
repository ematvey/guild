"""Harbor custom BaseAgent running Guild's own harness (runtime_kind=guild, deepseek-v4.1-flash) in single-agent mode."""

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
    DEFAULT_GUILD_SINGLE_PROFILE,
    REQUIRED_MODEL,
    GuildClient,
    build_container_prompt,
    enforce_local_deepseek,
    load_token_from_env_or_file,
    resolve_container_id,
)

TERMINAL_RUN_STATUSES = {"succeeded", "completed", "failed", "cancelled", "stopped", "error"}


class GuildHarnessSingleAgent(BaseAgent):
    """Single-agent runner backed by Guild's own hosted harness (Guild General) + local DeepSeek."""

    def __init__(
        self,
        logs_dir: Path,
        model_name: str | None = None,
        *args: Any,
        api_url: str | None = None,
        profile_slug: str | None = None,
        machine_id: str | None = None,
        poll_interval_sec: float = 5.0,
        timeout_sec: int = 900,
        **kwargs: Any,
    ) -> None:
        super().__init__(logs_dir=logs_dir, model_name=model_name or REQUIRED_MODEL, *args, **kwargs)
        self._model_id = enforce_local_deepseek(model_name or REQUIRED_MODEL)
        self._api_url = (api_url or os.environ.get("GUILD_API_URL", "")).rstrip("/")
        self._profile_slug = profile_slug or os.environ.get("GUILD_SINGLE_PROFILE", DEFAULT_GUILD_SINGLE_PROFILE)
        self._machine_id = machine_id or os.environ.get("GUILD_MACHINE_ID", "")
        self._poll_interval_sec = float(poll_interval_sec)
        self._timeout_sec = int(timeout_sec)

    @staticmethod
    def name() -> str:
        return "guild-harness-single-deepseek"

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
            mode="single",
            harness="guild",
            machine_id=self._machine_id,
        )

        self.logs_dir.mkdir(parents=True, exist_ok=True)
        (self.logs_dir / "prompt.txt").write_text(prompt, encoding="utf-8")

        created = await asyncio.to_thread(
            client.create_run,
            {
                "profile": self._profile_slug,
                "text": prompt,
                "unattended": True,
            },
        )
        run_id = created.get("run_id") or created.get("id") or ""
        chat_id = created.get("thread_id") or created.get("chat_id") or ""
        actual_profile = created.get("profile") or ""
        if actual_profile and actual_profile != self._profile_slug:
            raise RuntimeError(
                f"Refusing mismatched profile: requested {self._profile_slug!r}, server resolved {actual_profile!r}"
            )
        if not run_id:
            raise RuntimeError(f"POST /api/v1/runs did not return a run id: {created}")
        self.logger.info("Started Guild harness run %s (chat=%s) for container %s", run_id, chat_id, container_id)

        final_run = created
        timed_out = False
        deadline = started + self._timeout_sec
        while True:
            await asyncio.sleep(self._poll_interval_sec)
            final_run = await asyncio.to_thread(client.get_run, run_id)
            status = str(final_run.get("status") or "").lower()
            if status in TERMINAL_RUN_STATUSES:
                break
            if time.monotonic() >= deadline:
                timed_out = True
                break

        elapsed_sec = round(time.monotonic() - started, 2)
        chat_id = final_run.get("chat_id") or final_run.get("thread_id") or chat_id
        usage = final_run.get("usage") or {}
        in_tok = int(usage.get("input_tokens") or 0)
        out_tok = int(usage.get("output_tokens") or 0)
        cache_tok = int(usage.get("cache_read_tokens") or 0)

        summary = {
            "mode": "guild-single",
            "model": self._model_id,
            "profile_slug": self._profile_slug,
            "run_id": run_id,
            "chat_id": chat_id,
            "task_url": f"{self._api_url}/c/{chat_id}" if chat_id else None,
            "run_status": final_run.get("status"),
            "error": final_run.get("error_message") or final_run.get("error"),
            "container_id": container_id,
            "elapsed_sec": elapsed_sec,
            "timed_out": timed_out,
            "turns": final_run.get("steps") or final_run.get("turns") or 1,
            "input_tokens": in_tok,
            "output_tokens": out_tok,
            "cache_read_tokens": cache_tok,
            "final_text": str(final_run.get("final_text") or final_run.get("output") or "")[:2000],
        }
        (self.logs_dir / "guild_single_summary.json").write_text(
            json.dumps(summary, indent=2), encoding="utf-8"
        )

        context.n_input_tokens = in_tok or None
        context.n_cache_tokens = cache_tok or None
        context.n_output_tokens = out_tok or None
        context.cost_usd = 0.0
        context.metadata = summary
