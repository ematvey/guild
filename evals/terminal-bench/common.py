"""Shared utilities for Terminal-Bench Harbor custom agents and Guild API client."""

from __future__ import annotations

import asyncio
import http.client
import json
import logging
import os
import subprocess
import urllib.error
import urllib.parse
import urllib.request
import uuid
from typing import Any

REQUIRED_MODEL = "deepseek-v4.1-flash"
REQUIRED_PROVIDER = "llm.gateway"
DEFAULT_BOARD_KEY = "EVAL"
DEFAULT_CHANNEL_NAME = "evals"
DEFAULT_SWARM_SLUG = "eval-swarm"
DEFAULT_GUILD_SWARM_SLUG = "eval-guild-swarm"
DEFAULT_GUILD_SINGLE_PROFILE = "eval-guild-single"
DEFAULT_PI_COORDINATOR_PROFILE = "eval-pi-coordinator"
DEFAULT_GUILD_COORDINATOR_PROFILE = "eval-guild-coordinator"


def format_agent_mention(label: str, profile_id: str) -> str:
    """Format a structured Guild channel @mention for an agent profile."""
    return f"[@{label}](/mention/agent/{profile_id})"


def enforce_local_deepseek(model_name: str | None) -> str:
    """Ensure only local DeepSeek (deepseek-v4.1-flash) is ever used."""
    if not model_name:
        return REQUIRED_MODEL
    cleaned = model_name.strip()
    if "/" in cleaned:
        cleaned = cleaned.split("/", 1)[1]
    if ":" in cleaned:
        cleaned = cleaned.split(":", 1)[0]
    if cleaned != REQUIRED_MODEL:
        raise ValueError(
            f"Only local DeepSeek ({REQUIRED_MODEL}) is permitted for this evaluation; got {model_name!r}"
        )
    return REQUIRED_MODEL


async def resolve_container_id(environment: Any) -> tuple[str, str]:
    """Return (container_id, workdir) for the running Harbor Docker environment."""
    res = await environment.exec("cat /etc/hostname && echo '---WORKDIR---' && pwd")
    stdout = (res.stdout or "").strip()
    parts = stdout.split("---WORKDIR---")
    raw_host = parts[0].strip().splitlines()[-1].strip() if parts and parts[0].strip() else ""
    workdir = parts[1].strip().splitlines()[-1].strip() if len(parts) > 1 and parts[1].strip() else "/app"

    if not raw_host:
        raise RuntimeError(f"Failed to determine Harbor container hostname: rc={res.return_code} stderr={res.stderr!r}")

    # Verify container is reachable via docker inspect on the host.
    proc = await asyncio.create_subprocess_exec(
        "docker",
        "inspect",
        "--format",
        "{{.Id}} {{.Name}}",
        raw_host,
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE,
    )
    out, err = await proc.communicate()
    if proc.returncode == 0 and out.decode().strip():
        tokens = out.decode().strip().split()
        cid = tokens[0][:12]
        return cid, workdir

    return raw_host, workdir


def submission_marker(container_id: str) -> str:
    return f"SUBMIT {container_id}"


def accepted_submission(task_id: str, container_id: str, swarm: dict, comments: list) -> dict | None:
    """Accept only a roster member's explicit handoff for this trial after the swarm drains."""
    peers = swarm.get("peers") or swarm.get("members") or []
    if swarm.get("task_id") != task_id or not peers or any(
        p.get("working")
        or p.get("status") not in {"idle", "done", "paused", "failed"}
        or p.get("pending_wakeup")
        for p in peers
    ):
        return None
    peer_ids = {p["id"] for p in peers if p.get("id")}
    peer_profiles = {p["profile_id"] for p in peers if p.get("profile_id")}
    peer_chats = {p["chat_id"] for p in peers if p.get("chat_id")}

    def _from_roster(c: dict) -> bool:
        if c.get("sender_member_id") and c.get("sender_member_id") in peer_ids:
            return True
        if c.get("author_profile_id") and c.get("author_profile_id") in peer_profiles:
            return True
        meta = c.get("metadata") or {}
        if isinstance(meta, dict) and meta.get("origin_chat_id") in peer_chats:
            return True
        return False

    marker = submission_marker(container_id)
    return next(
        (
            c
            for c in comments
            if c.get("task_id") == task_id
            and _from_roster(c)
            and (c.get("body") or "").strip() == marker
        ),
        None,
    )


def build_container_prompt(
    instruction: str,
    container_id: str,
    workdir: str,
    *,
    mode: str,
    verification_id: str = "",
    harness: str = "pi",
    machine_id: str = "",
) -> str:
    """Construct the task prompt directing execution into the live Harbor Docker container."""
    role_note = (
        "You are solving a Terminal-Bench task as a single autonomous agent."
        if mode == "single"
        else "You are solving a Terminal-Bench task as a Guild Swarm. Follow your configured swarm role."
    )
    submission = (
        f"- Once the team has finished all changes and verification, a member with card posting rights must call "
        f"`task_comment_post` on this task with the exact body `{submission_marker(container_id)}`. "
        "This submits the container to Harbor. Board status does not submit. Stop editing after submission.\n"
        if mode == "swarm" else ""
    )
    if harness == "guild":
        target_machine = f" on machine `{machine_id}`" if machine_id else ""
        exec_guidance = (
            f"- The task runs inside a live Docker container{target_machine}.\n"
            f"- Container ID: `{container_id}`\n"
            f"- Default working directory inside the container: `{workdir}`\n"
            "- First call `machine_list` to get the `root_id` of the connected Team Machine, then run ALL "
            "inspection, file edits, builds, and tests inside the container via `machine_exec` with:\n"
            f"  `docker exec {container_id} bash -lc '<command>'`\n"
            "- Do NOT use the cloud sandbox (`/data/workspace`) for task files — the verifier grades the live "
            f"Docker container `{container_id}` on the Team Machine.\n"
        )
    else:
        exec_guidance = (
            "- The task runs inside a live Docker container on this host.\n"
            f"- Container ID: `{container_id}`\n"
            f"- Default working directory inside the container: `{workdir}`\n"
            "- ALL inspection, file edits, builds, and tests MUST be executed inside the container via:\n"
            f"  `docker exec {container_id} bash -lc '<command>'`\n"
        )
    if verification_id:
        exec_guidance += (
            f"- Independent verification workspace: Docker container `{verification_id}` on the same VM, "
            "created from the pristine trial image without runtime state or network access. Use this container "
            "to reconstruct and test the submitted files with declared dependencies. Transfer only deliverables "
            "directly between these two containers using docker exec pipes, never host files. "
            "For changed dependencies, check portability before signing off. Use the primary container to "
            "resolve binary distributions for the current and next minor runtime, unless the project fixes "
            "the runtime. For Python, use pip download --only-binary=:all: --python-version for each target "
            "in separate empty directories. Do not assume a compiler or the live package cache on deployment. "
            "Report unsupported targets and missing artifacts to the team. "
            f"Only the original container `{container_id}` is graded. Keep the second one disposable.\n"
        )
    return (
        f"{role_note}\n\n"
        "## Execution Environment (CRITICAL)\n"
        f"{exec_guidance}"
        f"- To write files cleanly into the container, use `docker exec -i {container_id} tee /path/to/file <<'EOF'` "
        f"or `docker cp`.\n"
        "- Do NOT modify files on the host machine and do NOT stop, remove, or restart the container.\n"
        "- **Memory limit (CRITICAL)**: The eval VM executor is capped at **32 GiB total RAM** (shared across concurrent tasks). "
        "Keep memory usage bounded (avoid unbounded in-memory datasets, massive parallel compile jobs, or high-worker pools that could OOM the VM).\n"
        "- When finished, ensure all required files and services inside the container are left in the exact final state "
        "expected by the task verifier, then summarize your verified result.\n\n"
        f"{submission}"
        "## Task Instruction\n\n"
        f"{instruction.strip()}\n"
    )


class GuildAPIError(RuntimeError):
    """HTTP error raised by GuildClient."""

    def __init__(self, status: int, body: str, url: str) -> None:
        super().__init__(f"Guild API HTTP {status} for {url}: {body[:500]}")
        self.status = status
        self.body = body
        self.url = url


class GuildClient:
    """Minimal stdlib HTTP client for a Guild development server."""

    def __init__(
        self, base_url: str, token: str, timeout: float = 30.0, *, retry_poll_reads: bool = False
    ) -> None:
        self.retry_poll_reads = retry_poll_reads
        self.base_url = base_url.rstrip("/")
        if not self.base_url:
            raise ValueError("GUILD_API_URL is required")
        if not token:
            raise ValueError("GUILD_API_TOKEN is required")
        self.token = token.strip()
        self.timeout = timeout

    def _headers(self, *, json_body: bool = False) -> dict[str, str]:
        headers = {
            "Authorization": f"Bearer {self.token}",
            "User-Agent": "guild-cli/1.0",
            "Origin": self.base_url,
            "Accept": "application/json",
        }
        if json_body:
            headers["Content-Type"] = "application/json"
        return headers

    def request(
        self,
        method: str,
        path: str,
        *,
        body: dict[str, Any] | None = None,
        params: dict[str, str] | None = None,
        retry: bool | None = None,
    ) -> Any:
        import time as _time

        url = f"{self.base_url}{path}"
        if params:
            url = f"{url}?{urllib.parse.urlencode(params)}"
        data = json.dumps(body).encode("utf-8") if body is not None else None
        verb = method.upper()
        is_read = verb in ("GET", "HEAD", "OPTIONS")
        can_retry = retry if retry is not None else (is_read or verb in ("PUT", "DELETE"))
        max_attempts = 5 if is_read else (3 if can_retry else 1)
        polling = is_read and self.retry_poll_reads
        backoff = 1.0
        attempt = 0
        while True:
            attempt += 1
            req = urllib.request.Request(
                url,
                data=data,
                headers=self._headers(json_body=body is not None),
                method=verb,
            )
            try:
                with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                    raw = resp.read().decode("utf-8")
                    if not raw:
                        return None
                    return json.loads(raw)
            except urllib.error.HTTPError as exc:
                if not can_retry or exc.code not in (502, 503, 504) or (attempt >= max_attempts and not polling):
                    raise GuildAPIError(exc.code, exc.read().decode("utf-8", errors="replace"), url) from exc
                exc.close()
                reason = f"HTTP {exc.code}"
            except (TimeoutError, ConnectionError, http.client.IncompleteRead, urllib.error.URLError) as exc:
                # A response can time out after urlopen succeeds. Never replay
                # a write when we don't know whether Guild accepted it.
                cause = exc.reason if isinstance(exc, urllib.error.URLError) else exc
                transient = isinstance(cause, (TimeoutError, ConnectionError, http.client.IncompleteRead))
                if not can_retry or (attempt >= max_attempts and not (polling and transient)):
                    raise
                reason = type(exc).__name__
            logging.getLogger(__name__).warning(
                "Guild %s failed (%s), retrying in %ss (attempt %s)", method, reason, backoff, attempt
            )
            _time.sleep(backoff)
            backoff = min(backoff * 2.0, 10.0)

    # --- Harnesses & Profiles ---
    def list_harnesses(self) -> list[dict[str, Any]]:
        res = self.request("GET", "/api/v1/org/harnesses")
        return res.get("harnesses", res) if isinstance(res, dict) else (res or [])

    def list_work_profiles(self) -> list[dict[str, Any]]:
        """Resolve channel mentions with the submitting member's permissions."""
        return self.request("GET", "/api/v1/profiles")["profiles"]

    def list_profiles(self) -> list[dict[str, Any]]:
        res = self.request("GET", "/api/v1/org/profiles")
        return res.get("profiles", res) if isinstance(res, dict) else (res or [])

    def create_profile(self, payload: dict[str, Any]) -> dict[str, Any]:
        return self.request("POST", "/api/v1/org/profiles", body=payload)

    def update_profile(self, profile_id: str, payload: dict[str, Any]) -> dict[str, Any]:
        return self.request("PUT", f"/api/v1/org/profiles/{profile_id}", body=payload)

    # --- Swarms ---
    def list_swarms(self) -> list[dict[str, Any]]:
        res = self.request("GET", "/api/v1/swarms")
        return res.get("swarms", []) if isinstance(res, dict) else []

    def create_swarm(self, payload: dict[str, Any]) -> dict[str, Any]:
        res = self.request("POST", "/api/v1/swarms", body=payload)
        return res.get("swarm", res)

    def update_swarm(self, swarm_id: str, payload: dict[str, Any]) -> dict[str, Any]:
        res = self.request("PATCH", f"/api/v1/swarms/{swarm_id}", body=payload)
        return res.get("swarm", res)

    # --- Channels ---
    def list_channels(self) -> list[dict[str, Any]]:
        res = self.request("GET", "/api/v1/channels")
        return res.get("channels", []) if isinstance(res, dict) else []

    def create_channel(self, payload: dict[str, Any]) -> dict[str, Any]:
        res = self.request("POST", "/api/v1/channels", body=payload)
        return res.get("channel", res)

    def post_channel_message(
        self,
        channel_id: str,
        body: str,
        *,
        parent_message_id: str | None = None,
        client_msg_id: str | None = None,
    ) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "body": body,
            "client_msg_id": client_msg_id or str(uuid.uuid4()),
        }
        if parent_message_id:
            payload["parent_message_id"] = parent_message_id
        res = self.request(
            "POST",
            f"/api/v1/channels/{channel_id}/messages",
            body=payload,
            retry=True,
        )
        return res.get("message", res)

    def list_channel_messages(
        self,
        channel_id: str,
        *,
        parent_message_id: str | None = None,
        limit: int = 50,
    ) -> list[dict[str, Any]]:
        params: dict[str, str] = {"limit": str(limit)}
        if parent_message_id:
            params["parent_message_id"] = parent_message_id
        res = self.request("GET", f"/api/v1/channels/{channel_id}/messages", params=params)
        return res.get("messages", []) if isinstance(res, dict) else []

    # --- Boards & Tasks ---
    def list_boards(self) -> list[dict[str, Any]]:
        res = self.request("GET", "/api/v1/boards")
        return res.get("boards", []) if isinstance(res, dict) else []

    def list_board_tasks(self, board_id_or_key: str) -> list[dict[str, Any]]:
        res = self.request("GET", f"/api/v1/boards/{board_id_or_key}/tasks")
        return res.get("tasks", []) if isinstance(res, dict) else []

    def create_board(self, payload: dict[str, Any]) -> dict[str, Any]:
        res = self.request("POST", "/api/v1/boards", body=payload)
        return res.get("board", res)

    def update_board(self, board_id: str, payload: dict[str, Any]) -> dict[str, Any]:
        res = self.request("PATCH", f"/api/v1/boards/{board_id}", body=payload)
        return res.get("board", res)

    def create_board_task(self, board_id_or_key: str, payload: dict[str, Any]) -> dict[str, Any]:
        res = self.request("POST", f"/api/v1/boards/{board_id_or_key}/tasks", body=payload)
        return res.get("task", res)

    def get_task(self, task_id: str) -> dict[str, Any]:
        return self.request("GET", f"/api/v1/tasks/{task_id}")

    def update_task(self, task_id: str, payload: dict[str, Any]) -> dict[str, Any]:
        return self.request("PATCH", f"/api/v1/tasks/{task_id}", body=payload)

    def get_task_swarm(self, task_id: str) -> dict[str, Any]:
        return self.request("GET", f"/api/v1/tasks/{task_id}/swarm")

    def get_task_comments(self, task_id: str) -> list[dict[str, Any]]:
        res = self.request("GET", f"/api/v1/tasks/{task_id}/comments")
        return res.get("comments", res) if isinstance(res, dict) else (res or [])

    # --- Headless Runs & Machines ---
    def create_run(self, payload: dict[str, Any]) -> dict[str, Any]:
        return self.request("POST", "/api/v1/runs", body=payload)

    def get_run(self, run_id: str) -> dict[str, Any]:
        return self.request("GET", f"/api/v1/runs/{run_id}")

    def list_machines(self) -> list[dict[str, Any]]:
        res = self.request("GET", "/api/v1/machines")
        return res.get("machines", []) if isinstance(res, dict) else []

    def add_machine_root(self, machine_id: str, folder: str, label: str) -> dict[str, Any]:
        return self.request(
            "POST",
            f"/api/v1/machines/{machine_id}/roots",
            body={"folder": folder, "label": label},
        )


def load_token_from_env_or_file(
    env_var: str = "GUILD_API_TOKEN",
    file_env_var: str = "GUILD_API_TOKEN_FILE",
) -> str:
    """Read an API token from an env var or a file path env var."""
    token = os.environ.get(env_var, "").strip()
    if token:
        return token
    path = os.environ.get(file_env_var, "").strip()
    if path and os.path.exists(path):
        with open(path, encoding="utf-8") as fh:
            return fh.read().strip()
    return ""


def find_pi_binary() -> str:
    """Locate the pi CLI binary via PI_BIN or common user install locations."""
    env_bin = os.environ.get("PI_BIN", "").strip()
    if env_bin:
        return env_bin
    candidate = os.path.expanduser("~/.pi/agent/bin/pi")
    if os.path.isfile(candidate) and os.access(candidate, os.X_OK):
        return candidate
    found = subprocess.run(["which", "pi"], capture_output=True, text=True)
    if found.returncode == 0 and found.stdout.strip():
        return found.stdout.strip()
    return "pi"
