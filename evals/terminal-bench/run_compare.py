#!/usr/bin/env python3
"""Run a Terminal-Bench 4-way comparison: Pi Single, Pi Swarm, Guild Single, Guild Swarm (local DeepSeek only)."""

from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

from common import (
    DEFAULT_BOARD_KEY,
    DEFAULT_GUILD_SINGLE_PROFILE,
    DEFAULT_GUILD_SWARM_SLUG,
    DEFAULT_SWARM_SLUG,
    REQUIRED_MODEL,
)

DEFAULT_DATASET = "terminal-bench/terminal-bench@latest"

SUITES: dict[str, list[str]] = {
    "smoke": [
        "photonic-waveguide-routing",
        "pretrain-shard-corruption",
        "session-window-debug",
    ],
    "extended": [
        "photonic-waveguide-routing",
        "payments-pipeline-fix",
        "pretrain-shard-corruption",
        "kv-live-surgery",
        "sound-change-cascade",
        "production-planning",
        "mp-checkpoint-consolidation",
        "session-window-debug",
        "fin-saccr-rwa",
        "telecom-entity-resolution",
    ],
    # All 44 Terminal-Bench 4.1.1 tasks that run cleanly in Harbor on non-root Linux
    # (excluding the 22 tasks that invoke rewardkit Worker() without chmod go-w /logs).
    "full": [
        "atrx-vep-crispr",
        "batched-eval-parity",
        "cad-model",
        "ctr-optimization",
        "cumulative-layout-shift",
        "data-anonymization",
        "fin-saccr-rwa",
        "foodstuff-beta-activity",
        "fp8-rmsnorm-gemm",
        "freight-dispatch-shift",
        "glycan-ms2-elucidation",
        "gsea-proteomics",
        "heat-pump-warranty",
        "hof-topology-interpenetration",
        "interleaved-vigenere",
        "intrastat-meldung",
        "jax-speedrun-gpu",
        "kv-live-surgery",
        "lake-temp-glm",
        "layout-config-recreation",
        "layout-config-recreation2",
        "legacy-utility-triage",
        "live-database-cutover",
        "math-eval-grader",
        "mp-checkpoint-consolidation",
        "music-harmony",
        "payments-pipeline-fix",
        "photonic-waveguide-routing",
        "pretrain-shard-corruption",
        "production-planning",
        "protein-autointerp-disulfide",
        "react-lead-form",
        "roy-polymorph-cn",
        "satb-audio-transcription",
        "session-window-debug",
        "sglang-qwen-burst",
        "shadow-relay",
        "sound-change-cascade",
        "telecom-entity-resolution",
        "uefi-bootkit",
        "vba-userform-port",
        "vf2-speedup-networkx",
        "vllm-deepseek-streaming",
        "wdm-design",
    ],
}

MODE_ALIASES = {
    "single": "pi-single",
    "swarm": "pi-swarm",
}
ALL_MODES = ("pi-single", "pi-swarm", "guild-single", "guild-swarm")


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
    pi_swarm_slug: str,
    guild_swarm_slug: str,
    guild_single_profile: str,
    machine_id: str,
    thinking: str,
) -> Path:
    eval_dir = Path(__file__).resolve().parent
    harbor_bin = _find_harbor_bin()

    if mode == "pi-single":
        agent_path = "guild_single_agent:GuildSingleAgent"
        agent_kwargs = [
            f"timeout_sec={timeout_sec}",
            f"thinking={thinking}",
        ]
    elif mode == "pi-swarm":
        agent_path = "guild_swarm_agent:GuildSwarmAgent"
        agent_kwargs = [
            f"timeout_sec={timeout_sec}",
            f"api_url={api_url}",
            f"board_key={board_key}",
            f"swarm_slug={pi_swarm_slug}",
            "harness=pi",
            f"machine_id={machine_id}",
        ]
    elif mode == "guild-single":
        agent_path = "guild_harness_single_agent:GuildHarnessSingleAgent"
        agent_kwargs = [
            f"timeout_sec={timeout_sec}",
            f"api_url={api_url}",
            f"profile_slug={guild_single_profile}",
            f"machine_id={machine_id}",
        ]
    elif mode == "guild-swarm":
        agent_path = "guild_swarm_agent:GuildSwarmAgent"
        agent_kwargs = [
            f"timeout_sec={timeout_sec}",
            f"api_url={api_url}",
            f"board_key={board_key}",
            f"swarm_slug={guild_swarm_slug}",
            "harness=guild",
            f"machine_id={machine_id}",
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

        for fname in ("single_agent_summary.json", "swarm_summary.json", "guild_single_summary.json"):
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
            "task_status": meta.get("task_status") or meta.get("run_status"),
            "task_url": meta.get("task_url"),
            "members": meta.get("members") or [],
            "timed_out": bool(meta.get("timed_out")),
            "error": (exc_info or {}).get("exception_message") if isinstance(exc_info, dict) else meta.get("error"),
        }
        prev = records.get(task_name)
        if prev is None or (prev.get("reward") is None and rec.get("reward") is not None):
            records[task_name] = rec
    return records


def _fmt_cell(rec: dict[str, Any] | None) -> str:
    if not rec:
        return "-"
    if rec.get("reward") is None:
        status = "ERR" if rec.get("error") else "N/A"
    else:
        status = f"**PASS**" if rec["passed"] else "FAIL"
    dur = f"{rec['elapsed_sec']:.0f}s" if rec.get("elapsed_sec") is not None else "?"
    turns = f"{rec['turns']}t" if rec.get("turns") is not None else ""
    extra = f" ({dur}" + (f", {turns}" if turns else "") + ")"
    if rec.get("task_key") and rec.get("task_url"):
        return f"{status}{extra} [{rec['task_key']}]({rec['task_url']})"
    return f"{status}{extra}"


def render_markdown_report(
    *,
    dataset: str,
    tasks: list[str],
    results_by_mode: dict[str, dict[str, dict[str, Any]]],
    modes: list[str],
) -> str:
    header_cols = ["Task"] + [f"`{m}`" for m in modes]
    lines = [
        "# Terminal-Bench Evaluation Matrix (Local DeepSeek Only)",
        "",
        f"- **Dataset**: `{dataset}`",
        f"- **Model**: `{REQUIRED_MODEL}` (all modes & all Swarm members)",
        f"- **Tasks ({len(tasks)})**: {', '.join(f'`{t}`' for t in tasks)}",
        "",
        "| " + " | ".join(header_cols) + " |",
        "| " + " | ".join(["---"] * len(header_cols)) + " |",
    ]

    for t in tasks:
        row = [f"`{t}`"] + [_fmt_cell(results_by_mode.get(m, {}).get(t)) for m in modes]
        lines.append("| " + " | ".join(row) + " |")

    lines.append("")
    lines.append("## Summary")
    for m in modes:
        recs = results_by_mode.get(m, {})
        graded = [recs[t] for t in tasks if t in recs and recs[t].get("reward") is not None]
        passed = sum(1 for r in graded if r["passed"])
        total_t = sum(float(r["elapsed_sec"]) for r in graded if r.get("elapsed_sec") is not None)
        pct = (100.0 * passed / len(graded)) if graded else 0.0
        lines.append(f"- **`{m}`**: {passed}/{len(graded)} passed ({pct:.1f}%), total {total_t:.1f}s")
    return "\n".join(lines) + "\n"


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dataset", default=DEFAULT_DATASET)
    parser.add_argument("--suite", choices=sorted(SUITES.keys()), default="smoke")
    parser.add_argument("--tasks", default="", help="Optional comma-separated override of --suite")
    parser.add_argument(
        "--modes",
        default=",".join(ALL_MODES),
        help="Comma-separated modes: pi-single, pi-swarm, guild-single, guild-swarm",
    )
    parser.add_argument("--jobs-dir", default="jobs/terminal-bench-compare")
    parser.add_argument("--run-id", default=datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S"))
    parser.add_argument("--concurrency", type=int, default=1)
    parser.add_argument("--timeout-sec", type=int, default=0, help="0 = unbounded (inspect logs to detect stuck models)")
    parser.add_argument("--thinking", default="medium")
    parser.add_argument("--api-url", default=os.environ.get("GUILD_API_URL", ""))
    parser.add_argument("--board-key", default=os.environ.get("GUILD_EVAL_BOARD", DEFAULT_BOARD_KEY))
    parser.add_argument("--swarm-slug", default=os.environ.get("GUILD_EVAL_SWARM", DEFAULT_SWARM_SLUG))
    parser.add_argument("--guild-swarm-slug", default=os.environ.get("GUILD_EVAL_GUILD_SWARM", DEFAULT_GUILD_SWARM_SLUG))
    parser.add_argument("--guild-single-profile", default=os.environ.get("GUILD_SINGLE_PROFILE", DEFAULT_GUILD_SINGLE_PROFILE))
    parser.add_argument("--machine-id", default=os.environ.get("GUILD_MACHINE_ID", ""))
    parser.add_argument("--report-only", action="store_true")
    args = parser.parse_args()

    tasks = [t.strip() for t in args.tasks.split(",") if t.strip()] if args.tasks else list(SUITES[args.suite])
    modes = [MODE_ALIASES.get(m.strip(), m.strip()) for m in args.modes.split(",") if m.strip()]
    jobs_dir = Path(args.jobs_dir).resolve()
    jobs_dir.mkdir(parents=True, exist_ok=True)

    results_by_mode: dict[str, dict[str, dict[str, Any]]] = {}
    for m in modes:
        job_dir = jobs_dir / f"{args.run_id}-{m}"
        if not args.report_only:
            _run_harbor_mode(
                mode=m,
                dataset=args.dataset,
                tasks=tasks,
                jobs_dir=jobs_dir,
                job_name=job_dir.name,
                concurrency=args.concurrency,
                timeout_sec=args.timeout_sec,
                api_url=args.api_url,
                board_key=args.board_key,
                pi_swarm_slug=args.swarm_slug,
                guild_swarm_slug=args.guild_swarm_slug,
                guild_single_profile=args.guild_single_profile,
                machine_id=args.machine_id,
                thinking=args.thinking,
            )
        results_by_mode[m] = _parse_job_results(job_dir)

    report_md = render_markdown_report(
        dataset=args.dataset,
        tasks=tasks,
        results_by_mode=results_by_mode,
        modes=modes,
    )
    report_json = {
        "run_id": args.run_id,
        "dataset": args.dataset,
        "model": REQUIRED_MODEL,
        "tasks": tasks,
        "modes": modes,
        "results": results_by_mode,
    }
    (jobs_dir / f"{args.run_id}-report.json").write_text(json.dumps(report_json, indent=2), encoding="utf-8")
    (jobs_dir / f"{args.run_id}-report.md").write_text(report_md, encoding="utf-8")
    print("\n" + report_md)
    return 0


if __name__ == "__main__":
    sys.exit(main())
