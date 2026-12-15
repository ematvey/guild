#!/usr/bin/env python3
"""Restore Routine run Thread provenance from an older Guild database dump.

The agent-runtime schema stored each Routine run in an `agent_threads` row
linked to its Routine, feed Thread and output Threads. A later migration
dropped those rows and left the run chats visible as ordinary member chats.
This tool reads the old `agent_threads` and `agent_runs` rows from a pg_dump
custom archive and applies the missing links to the current database:

  * run chats become internal `chats.type = 'routine'` child chats;
  * the parent is the Routine feed chat, or the output chat for `new_chat`
    Routines without a feed;
  * the feed chat becomes `agent_routines.delivery_chat_id` when the Routine
    has no active delivery chat;
  * feed and output chats stay ordinary `chats.type = 'user'` chats.

Usage:
  scripts/restore-routine-thread-provenance.py \
      --dump /path/to/guild_prod.dump \
      --database-url postgres://user:pass@host:5432/db
"""

from __future__ import annotations

import argparse
import os
import re
import subprocess
import sys
import tempfile
from collections import defaultdict
from pathlib import Path

UUID_RE = re.compile(
    r"^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$"
)

TABLES = ("agent_threads", "agent_runs", "agent_routines")


def read_copy_rows(dump: Path, table: str) -> list[dict[str, str]]:
    proc = subprocess.run(
        ["pg_restore", "-t", table, "-f", "-", str(dump)],
        check=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.DEVNULL,
        text=True,
        errors="replace",
        timeout=180,
    )
    lines = proc.stdout.splitlines()
    prefix = f"COPY public.{table} "
    for i, line in enumerate(lines):
        if not line.startswith(prefix):
            continue
        columns = line[line.index("(") + 1 : line.index(")")].split(", ")
        rows: list[dict[str, str]] = []
        j = i + 1
        while j < len(lines) and lines[j] != "\\.":
            values = lines[j].split("\t")
            row = {}
            for col, value in zip(columns, values):
                row[col] = "" if value == "\\N" else value
            rows.append(row)
            j += 1
        return rows
    return []


def sql_uuid(value: str) -> str | None:
    value = (value or "").strip()
    return value if UUID_RE.match(value) else None


def quote(value: str) -> str:
    return "'" + value.replace("'", "''") + "'"


def build_sql(dump: Path) -> tuple[str, dict[str, int]]:
    threads = read_copy_rows(dump, "agent_threads")
    runs = read_copy_rows(dump, "agent_runs")
    routines = read_copy_rows(dump, "agent_routines")

    routine_ids = {
        row["id"] for row in routines if sql_uuid(row.get("id", "")) is not None
    }

    run_routine: dict[str, str] = {}
    for run in runs:
        thread_id = sql_uuid(run.get("thread_id", ""))
        routine_id = sql_uuid(run.get("routine_id", ""))
        if thread_id and routine_id:
            run_routine.setdefault(thread_id, routine_id)

    feed_by_routine: dict[str, str] = {}
    for thread in threads:
        routine_id = sql_uuid(thread.get("routine_id", ""))
        chat_id = sql_uuid(thread.get("chat_id", ""))
        if routine_id and chat_id and thread.get("routine_feed") == "t":
            feed_by_routine.setdefault(routine_id, chat_id)

    outputs_by_run: dict[str, list[str]] = defaultdict(list)
    for thread in threads:
        origin = sql_uuid(thread.get("origin_thread_id", ""))
        chat_id = sql_uuid(thread.get("chat_id", ""))
        if origin and chat_id and thread.get("type") == "user":
            outputs_by_run[origin].append(chat_id)

    feed_chats = set(feed_by_routine.values())
    run_chats = [t for t in threads if t.get("type") == "routine"]

    statements: list[str] = [
        "BEGIN;",
    ]
    stats = {
        "routine_threads": len(run_chats),
        "run_chats_linked": 0,
        "routines_adopted": 0,
        "feed_chats": len(feed_chats),
        "output_chats": 0,
    }

    # Keep old feed and output chats visible ordinary member chats.
    for feed_chat in sorted(feed_chats):
        statements.append(
            f"UPDATE chats SET type = 'user', internal = false WHERE id = {quote(feed_chat)}::uuid;"
        )

    output_chats: set[str] = set()
    for thread in threads:
        if thread.get("type") != "user":
            continue
        chat_id = sql_uuid(thread.get("chat_id", ""))
        origin = sql_uuid(thread.get("origin_thread_id", ""))
        if chat_id and origin:
            output_chats.add(chat_id)
    for output_chat in sorted(output_chats):
        statements.append(
            f"UPDATE chats SET type = 'user', internal = false WHERE id = {quote(output_chat)}::uuid;"
        )
    stats["output_chats"] = len(output_chats)

    adopted_routines: set[str] = set()
    for thread in run_chats:
        thread_id = sql_uuid(thread.get("id", ""))
        run_chat = sql_uuid(thread.get("chat_id", ""))
        if not thread_id or not run_chat:
            continue
        routine_id = run_routine.get(thread_id) or sql_uuid(
            thread.get("routine_id", "")
        )
        if not routine_id:
            continue
        feed_chat = feed_by_routine.get(routine_id)
        parent = feed_chat
        if not parent:
            outputs = [
                chat
                for chat in outputs_by_run.get(thread_id, [])
                if chat != run_chat and chat not in feed_chats
            ]
            if outputs:
                parent = outputs[-1]
        if parent == run_chat:
            parent = None

        stats["run_chats_linked"] += 1
        if feed_chat and routine_id not in adopted_routines:
            adopted_routines.add(routine_id)
            stats["routines_adopted"] += 1
            statements.append(
                f"""UPDATE agent_routines r
SET delivery_chat_id = {quote(feed_chat)}::uuid,
    updated_at = now()
WHERE r.id = {quote(routine_id)}::uuid
  AND (
    r.delivery_chat_id IS NULL
    OR NOT EXISTS (
      SELECT 1 FROM chats dc
      WHERE dc.id = r.delivery_chat_id
        AND dc.deleted_at IS NULL
        AND dc.archived_at IS NULL
        AND dc.type <> 'routine'
    )
  );"""
            )

        if parent:
            statements.append(
                f"""UPDATE chats c
SET type = 'routine',
    internal = true,
    parent_chat_id = {quote(parent)}::uuid
WHERE c.id = {quote(run_chat)}::uuid
  AND c.deleted_at IS NULL;"""
            )
        else:
            statements.append(
                f"""UPDATE chats c
SET type = 'routine',
    internal = true
WHERE c.id = {quote(run_chat)}::uuid
  AND c.deleted_at IS NULL;"""
            )

    statements.append("COMMIT;")
    return "\n".join(statements) + "\n", stats


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--dump", required=True, type=Path, help="pg_dump custom archive")
    parser.add_argument(
        "--database-url",
        default=os.environ.get("GUILD_DATABASE_URL") or os.environ.get("DATABASE_URL"),
        help="target PostgreSQL URL (default: GUILD_DATABASE_URL or DATABASE_URL)",
    )
    parser.add_argument(
        "--print-sql",
        action="store_true",
        help="print the generated SQL instead of applying it",
    )
    args = parser.parse_args()

    if not args.dump.exists():
        parser.error(f"dump not found: {args.dump}")
    if not args.print_sql and not args.database_url:
        parser.error("--database-url or GUILD_DATABASE_URL is required")

    sql, stats = build_sql(args.dump)
    for key, value in stats.items():
        print(f"{key}: {value}", file=sys.stderr)

    if args.print_sql:
        sys.stdout.write(sql)
        return 0

    with tempfile.NamedTemporaryFile("w", suffix=".sql", delete=False) as handle:
        handle.write(sql)
        path = handle.name
    try:
        env = os.environ.copy()
        env["PGOPTIONS"] = env.get("PGOPTIONS", "") + " -c statement_timeout=120000"
        proc = subprocess.run(
            ["psql", args.database_url, "-v", "ON_ERROR_STOP=1", "-f", path],
            env=env,
        )
        return proc.returncode
    finally:
        Path(path).unlink(missing_ok=True)


if __name__ == "__main__":
    raise SystemExit(main())
