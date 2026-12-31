"""Harbor custom BaseAgent running a single local DeepSeek (deepseek-v4.1-flash) agent via pi."""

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
    REQUIRED_MODEL,
    REQUIRED_PROVIDER,
    build_container_prompt,
    enforce_local_deepseek,
    find_pi_binary,
    resolve_container_id,
)


class GuildSingleAgent(BaseAgent):
    """Single-agent baseline powered strictly by local deepseek-v4.1-flash via pi."""

    def __init__(
        self,
        logs_dir: Path,
        model_name: str | None = None,
        *args: Any,
        pi_bin: str | None = None,
        provider: str = REQUIRED_PROVIDER,
        thinking: str = "medium",
        timeout_sec: int = 0,
        **kwargs: Any,
    ) -> None:
        super().__init__(logs_dir=logs_dir, model_name=model_name or REQUIRED_MODEL, *args, **kwargs)
        self._model_id = enforce_local_deepseek(model_name or REQUIRED_MODEL)
        self._provider = provider
        self._thinking = thinking
        self._timeout_sec = int(timeout_sec)
        self._pi_bin = pi_bin or find_pi_binary()

    @staticmethod
    def name() -> str:
        return "guild-single-deepseek"

    def version(self) -> str | None:
        return "0.1.0"

    async def setup(self, environment: BaseEnvironment) -> None:
        # Host-side pi agent executes into the container via `docker exec`.
        return None

    async def run(
        self,
        instruction: str,
        environment: BaseEnvironment,
        context: AgentContext,
    ) -> None:
        started = time.monotonic()
        container_id, workdir = await resolve_container_id(environment)
        prompt = build_container_prompt(instruction, container_id, workdir, mode="single")

        self.logs_dir.mkdir(parents=True, exist_ok=True)
        (self.logs_dir / "prompt.txt").write_text(prompt, encoding="utf-8")

        cmd = [
            self._pi_bin,
            "--print",
            "--mode",
            "json",
            "--no-session",
            "--no-extensions",
            "--no-mcp",
            "--no-skills",
            "--no-context-files",
            "--provider",
            self._provider,
            "--model",
            self._model_id,
            "--thinking",
            self._thinking,
            prompt,
        ]

        env = os.environ.copy()
        # Ensure node (nvm) and ~/.pi/agent/bin are on PATH for the pi wrapper script.
        extra_paths = [os.path.expanduser("~/.pi/agent/bin")]
        nvm_dir = Path(os.path.expanduser("~/.nvm/versions/node"))
        if nvm_dir.is_dir():
            for node_ver in sorted(nvm_dir.iterdir(), reverse=True):
                bin_dir = node_ver / "bin"
                if bin_dir.is_dir():
                    extra_paths.append(str(bin_dir))
                    break
        env["PATH"] = ":".join(extra_paths + [env.get("PATH", "")])

        events_path = self.logs_dir / "pi_events.jsonl"
        stderr_path = self.logs_dir / "pi_stderr.log"

        with events_path.open("wb") as out_fh, stderr_path.open("wb") as err_fh:
            proc = await asyncio.create_subprocess_exec(
                *cmd,
                stdin=asyncio.subprocess.DEVNULL,
                stdout=out_fh,
                stderr=err_fh,
                env=env,
            )

            timed_out = False
            if self._timeout_sec > 0:
                try:
                    await asyncio.wait_for(proc.wait(), timeout=self._timeout_sec)
                except asyncio.TimeoutError:
                    timed_out = True
                    proc.kill()
                    await proc.wait()
            else:
                await proc.wait()

        elapsed_sec = round(time.monotonic() - started, 2)
        stdout_text = events_path.read_text(encoding="utf-8", errors="replace")
        if stderr_path.stat().st_size == 0:
            stderr_path.unlink(missing_ok=True)

        stats = _parse_pi_jsonl(stdout_text)
        stats.update(
            {
                "mode": "single",
                "model": self._model_id,
                "provider": self._provider,
                "container_id": container_id,
                "elapsed_sec": elapsed_sec,
                "return_code": proc.returncode,
                "timed_out": timed_out,
            }
        )
        (self.logs_dir / "single_agent_summary.json").write_text(
            json.dumps(stats, indent=2), encoding="utf-8"
        )

        context.n_input_tokens = stats["input_tokens"]
        context.n_cache_tokens = stats["cache_read_tokens"]
        context.n_output_tokens = stats["output_tokens"]
        context.cost_usd = 0.0
        context.metadata = stats


def _parse_pi_jsonl(raw: str) -> dict[str, Any]:
    """Extract turns, tool calls, token counts, and final response from pi --mode json output."""
    turns = 0
    tool_calls = 0
    input_tokens = 0
    output_tokens = 0
    cache_read_tokens = 0
    reasoning_tokens = 0
    final_text = ""

    for line in raw.splitlines():
        line = line.strip()
        if not line.startswith("{"):
            continue
        try:
            ev = json.loads(line)
        except json.JSONDecodeError:
            continue
        ev_type = ev.get("type")
        if ev_type == "turn_start":
            turns += 1
        elif ev_type == "tool_execution_start":
            tool_calls += 1
        elif ev_type == "message_end":
            msg = ev.get("message") or {}
            if msg.get("role") == "assistant":
                usage = msg.get("usage") or {}
                input_tokens += int(usage.get("input") or 0)
                output_tokens += int(usage.get("output") or 0)
                cache_read_tokens += int(usage.get("cacheRead") or 0)
                reasoning_tokens += int(usage.get("reasoning") or 0)
                parts = msg.get("content") or []
                texts = [
                    p.get("text", "")
                    for p in parts
                    if isinstance(p, dict) and p.get("type") == "text"
                ]
                if texts:
                    final_text = "\n".join(texts).strip()

    return {
        "turns": turns,
        "tool_calls": tool_calls,
        "input_tokens": input_tokens,
        "output_tokens": output_tokens,
        "cache_read_tokens": cache_read_tokens,
        "reasoning_tokens": reasoning_tokens,
        "final_text": final_text[:2000],
    }
