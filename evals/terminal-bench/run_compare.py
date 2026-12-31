#!/usr/bin/env python3
"""Run a Terminal-Bench side-by-side comparison of Single Agent vs Guild Swarm (local DeepSeek only)."""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from common import DEFAULT_BOARD_KEY, DEFAULT_SWARM_SLUG, REQUIRED_MODEL

DEFAULT_DATASET = "terminal-bench/terminal-bench@latest"
DEFAULT_SMOKE_TASKS = [
    "html-js-filter",
    "session-window-debug",
    "data-anonymization",
]


def _find_harbor_bin() -> str:
    env_bin = os.environ.get("HARBOR_BIN", "").strip()
    if env_bin:
        return env_bin
    candidate = os.path.expanduser("~/.local/bin/harbor")
    if os.path.isfile(candidate) and os.access(candidate, os.X_OK):
        return candidate
    return "harbor"


def _run_harbor_mode(
    *,
    mode: str,
    dataset: str,
    tasks: list[str],
    jobs_dir: Path,
    job_name: str,
    concurrency: int,
    timeout_sec: int,
    api_url: str,
    board_key: str,
    swarm_slug: str,
    thinking: str,
) -> Path:
    eval_dir = Path(__file__).resolve().parent
    harbor_bin = _find_harbor_bin()

    if mode == "single":
        agent_path = "guild_single_agent:GuildSingleAgent"
        agent_kwargs = [
            f"timeout_sec={timeout_sec}",
            f"thinking={thinking}",
        ]
    elif mode == "swarm":
        agent_path = "guild_swarm_agent:GuildSwarmAgent"
        agent_kwargs = [
            f"timeout_sec={timeout_sec}",
            f"api_url={api_url}",
            f"board_key={board_key}",
            f"swarm_slug={swarm_slug}",
        ]
    else:
        raise ValueError(f"Unsupported mode: {mode}")

    cmd = [
        harbor_bin,
        "run",
        "--dataset",
        dataset,
        "--agent",
        agent_path,
        "--model",
        REQUIRED_MODEL,
        "--jobs-dir",
        str(jobs_dir),
        "--job-name",
        job_name,
        "--n-concurrent",
        str(concurrency),
        "--yes",
    ]
    dataset_org = dataset.split("/", 1)[0] if "/" in dataset else ""
    for task_name in tasks:
        qualified = task_name if ("/" in task_name or not dataset_org) else f"{dataset_org}/{task_name}"
        cmd.extend(["--include-task-name", qualified])
    for kw in agent_kwargs:
        cmd.extend(["--agent-kwarg", kw])

    env = os.environ.copy()
    existing_pp = env.get("PYTHONPATH", "")
    env["PYTHONPATH"] = f"{eval_dir}:{existing_pp}" if existing_pp else str(eval_dir)

    print(f"\n>>> Running mode={mode} job={job_name} tasks={tasks}")
    print(f"    cmd: {' '.join(cmd)}")
    proc = subprocess.run(cmd, env=env)
    if proc.returncode != 0:
        print(f"Warning: harbor run exited with code {proc.returncode} for mode={mode}", file=sys.stderr)
    return jobs_dir / job_name


def _extract_reward(trial_data: dict[str, Any]) -> float | None:
    vr = trial_data.get("verifier_result") or {}
    rewards = vr.get("rewards")
    if isinstance(rewards, dict) and rewards:
        val = rewards.get("reward")
        if val is None:
            val = next(iter(rewards.values()))
        try:
            return float(val)
        except (TypeError, ValueError):
            return None
    return None


def _parse_job_results(job_dir: Path) -> dict[str, dict[str, Any]]:
    """Parse Harbor trial result.json files and agent summary JSONs from a job directory."""
    records: dict[str, dict[str, Any]] = {}
    if not job_dir.is_dir():
        return records

    for trial_dir in sorted(job_dir.iterdir()):
        if not trial_dir.is_dir():
            continue
        res_file = trial_dir / "result.json"
        if not res_file.is_file():
            continue
        try:
            data = json.loads(res_file.read_text(encoding="utf-8"))
        except json.JSONDecodeError:
            continue

        raw_task_name = data.get("task_name") or trial_dir.name
        task_name = raw_task_name.split("/", 1)[1] if "/" in raw_task_name else raw_task_name
        reward = _extract_reward(data)
        agent_res = data.get("agent_result") or {}
        meta = agent_res.get("metadata") or {}

        # Also check on-disk agent summary files in case Harbor omitted metadata on timeout/error.
        for fname in ("single_agent_summary.json", "swarm_summary.json"):
            summary_path = trial_dir / "agent" / fname
            if summary_path.is_file():
                try:
                    file_meta = json.loads(summary_path.read_text(encoding="utf-8"))
                    meta = {**file_meta, **meta}
                except json.JSONDecodeError:
                    pass

        elapsed = meta.get("elapsed_sec")
        if elapsed is None:
            ae = data.get("agent_execution") or {}
            if ae.get("started_at") and ae.get("finished_at"):
                try:
                    t0 = datetime.fromisoformat(ae["started_at"].replace("Z", "+00:00"))
                    t1 = datetime.fromisoformat(ae["finished_at"].replace("Z", "+00:00"))
                    elapsed = round((t1 - t0).total_seconds(), 2)
                except ValueError:
                    elapsed = None

        exc_info = data.get("exception_info")
        rec = {
            "task_name": task_name,
            "trial_name": data.get("trial_name") or trial_dir.name,
            "reward": reward,
            "passed": reward is not None and reward >= 1.0,
            "elapsed_sec": elapsed,
            "turns": meta.get("turns"),
            "tool_calls": meta.get("tool_calls"),
            "input_tokens": agent_res.get("n_input_tokens") or meta.get("input_tokens"),
            "output_tokens": agent_res.get("n_output_tokens") or meta.get("output_tokens"),
            "task_key": meta.get("task_key"),
            "task_status": meta.get("task_status"),
            "task_url": meta.get("task_url"),
            "members": meta.get("members") or [],
            "thread_links": meta.get("thread_links") or [],
            "langfuse_url": meta.get("langfuse_url"),
            "timed_out": bool(meta.get("timed_out")),
            "error": (exc_info or {}).get("exception_message") if isinstance(exc_info, dict) else None,
        }
        prev = records.get(task_name)
        if prev is None or (prev.get("reward") is None and rec.get("reward") is not None):
            records[task_name] = rec
    return records


def _fmt_members(members: list[dict[str, Any]]) -> str:
    if not members:
        return "-"
    parts = []
    for m in members:
        handle = m.get("handle") or m.get("profile_slug") or "?"
        turns = m.get("turns")
        status = m.get("status") or ""
        parts.append(f"@{handle}({turns if turns is not None else '?'}t,{status})")
    return ", ".join(parts)


def _fmt_result(rec: dict[str, Any] | None) -> str:
    if not rec:
        return "-"
    if rec.get("reward") is None:
        return "ERR" if rec.get("error") else "N/A"
    return f"PASS ({rec['reward']:.1f})" if rec["passed"] else f"FAIL ({rec['reward']:.1f})"


def render_markdown_report(
    *,
    dataset: str,
    tasks: list[str],
    single: dict[str, dict[str, Any]],
    swarm: dict[str, dict[str, Any]],
) -> str:
    lines = [
        "# Terminal-Bench Comparison: Single Agent vs Guild Swarm (Local DeepSeek Only)",
        "",
        f"- **Dataset**: `{dataset}`",
        f"- **Model**: `{REQUIRED_MODEL}` (Single Agent & all Swarm members)",
        f"- **Tasks**: {', '.join(f'`{t}`' for t in tasks)}",
        "",
        "| Task | Single Result | Single Time | Single Turns | Swarm Result | Swarm Time | Swarm Turns | Swarm Members | Links |",
        "| --- | --- | ---: | ---: | --- | ---: | ---: | --- | --- |",
    ]

    s_pass = 0
    w_pass = 0
    s_time_total = 0.0
    w_time_total = 0.0
    s_count = 0
    w_count = 0

    for t in tasks:
        sr = single.get(t)
        wr = swarm.get(t)
        if sr:
            s_count += 1
            if sr["passed"]:
                s_pass += 1
            if sr.get("elapsed_sec") is not None:
                s_time_total += float(sr["elapsed_sec"])
        if wr:
            w_count += 1
            if wr["passed"]:
                w_pass += 1
            if wr.get("elapsed_sec") is not None:
                w_time_total += float(wr["elapsed_sec"])

        s_dur = f"{sr['elapsed_sec']:.1f}s" if sr and sr.get("elapsed_sec") is not None else "-"
        w_dur = f"{wr['elapsed_sec']:.1f}s" if wr and wr.get("elapsed_sec") is not None else "-"
        s_turns = str(sr["turns"]) if sr and sr.get("turns") is not None else "-"
        w_turns = str(wr["turns"]) if wr and wr.get("turns") is not None else "-"
        members_str = _fmt_members(wr.get("members") or []) if wr else "-"

        links = []
        if wr and wr.get("task_url"):
            links.append(f"[{wr.get('task_key') or 'Task'}]({wr['task_url']})")
        if wr and wr.get("langfuse_url"):
            links.append(f"[Langfuse]({wr['langfuse_url']})")
        links_str = " · ".join(links) if links else "-"

        lines.append(
            f"| `{t}` | {_fmt_result(sr)} | {s_dur} | {s_turns} | "
            f"{_fmt_result(wr)} | {w_dur} | {w_turns} | {members_str} | {links_str} |"
        )

    lines.append("")
    lines.append("## Summary")
    if s_count:
        lines.append(
            f"- **Single Agent (`{REQUIRED_MODEL}`)**: {s_pass}/{s_count} passed "
            f"({100.0 * s_pass / s_count:.1f}%), total {s_time_total:.1f}s"
        )
    if w_count:
        lines.append(
            f"- **Guild Swarm (`{REQUIRED_MODEL}`)**: {w_pass}/{w_count} passed "
            f"({100.0 * w_pass / w_count:.1f}%), total {w_time_total:.1f}s"
        )
    return "\n".join(lines) + "\n"


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dataset", default=DEFAULT_DATASET)
    parser.add_argument(
        "--tasks",
        default=",".join(DEFAULT_SMOKE_TASKS),
        help="Comma-separated Terminal-Bench task names",
    )
    parser.add_argument(
        "--modes",
        default="single,swarm",
        help="Comma-separated modes to run: single, swarm",
    )
    parser.add_argument("--jobs-dir", default="jobs/terminal-bench-compare")
    parser.add_argument("--run-id", default=datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S"))
    parser.add_argument("--concurrency", type=int, default=1)
    parser.add_argument("--timeout-sec", type=int, default=900)
    parser.add_argument("--thinking", default="medium")
    parser.add_argument("--api-url", default=os.environ.get("GUILD_API_URL", ""))
    parser.add_argument("--board-key", default=os.environ.get("GUILD_EVAL_BOARD", DEFAULT_BOARD_KEY))
    parser.add_argument("--swarm-slug", default=os.environ.get("GUILD_EVAL_SWARM", DEFAULT_SWARM_SLUG))
    parser.add_argument("--report-only", action="store_true", help="Skip harbor runs and render from existing jobs-dir")
    args = parser.parse_args()

    tasks = [t.strip() for t in args.tasks.split(",") if t.strip()]
    modes = [m.strip() for m in args.modes.split(",") if m.strip()]
    jobs_dir = Path(args.jobs_dir).resolve()
    jobs_dir.mkdir(parents=True, exist_ok=True)

    single_job_dir = jobs_dir / f"{args.run_id}-single"
    swarm_job_dir = jobs_dir / f"{args.run_id}-swarm"

    if not args.report_only:
        if "single" in modes:
            _run_harbor_mode(
                mode="single",
                dataset=args.dataset,
                tasks=tasks,
                jobs_dir=jobs_dir,
                job_name=single_job_dir.name,
                concurrency=args.concurrency,
                timeout_sec=args.timeout_sec,
                api_url=args.api_url,
                board_key=args.board_key,
                swarm_slug=args.swarm_slug,
                thinking=args.thinking,
            )
        if "swarm" in modes:
            _run_harbor_mode(
                mode="swarm",
                dataset=args.dataset,
                tasks=tasks,
                jobs_dir=jobs_dir,
                job_name=swarm_job_dir.name,
                concurrency=args.concurrency,
                timeout_sec=args.timeout_sec,
                api_url=args.api_url,
                board_key=args.board_key,
                swarm_slug=args.swarm_slug,
                thinking=args.thinking,
            )

    single_results = _parse_job_results(single_job_dir)
    swarm_results = _parse_job_results(swarm_job_dir)

    report_md = render_markdown_report(
        dataset=args.dataset,
        tasks=tasks,
        single=single_results,
        swarm=swarm_results,
    )
    report_json = {
        "run_id": args.run_id,
        "dataset": args.dataset,
        "model": REQUIRED_MODEL,
        "tasks": tasks,
        "single": single_results,
        "swarm": swarm_results,
    }

    (jobs_dir / f"{args.run_id}-report.json").write_text(json.dumps(report_json, indent=2), encoding="utf-8")
    (jobs_dir / f"{args.run_id}-report.md").write_text(report_md, encoding="utf-8")
    print("\n" + report_md)
    return 0


if __name__ == "__main__":
    sys.exit(main())
