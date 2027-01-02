# Terminal-Bench Evaluation Harness (Single Agent vs Guild Swarm)

Harbor-based evaluation harness comparing **Single Agent** baselines (`pi-single`, `guild-single`) against **Guild Swarms** (`pi-swarm`, `guild-swarm`) on **Terminal-Bench 4.1** (`terminal-bench/terminal-bench@latest`), strictly constrained to local DeepSeek (`deepseek-v4.1-flash`).

The swarm exports public conversation history in `swarm_comments.json` and card activity in `task_comments.json`. The coordinator reviews evidence on `swarm.idle` and moves the card to `needs_review` to release the original container to Harbor. The harness checks the channel root, controller identity, completed controller turn, current instance and matching status event. The summary records the coordinator, event IDs, peer turn count and private message count. Private message bodies are excluded. Task status alone never submits a trial.

Every swarm trial gets a disposable verification container from the immutable trial image. It starts without the primary container’s writable layer, host mounts or network access. The verifier can reconstruct deliverables there. Harbor grades only the primary container. The harness records member-thread usage separately from the channel coordinator. Unknown local pricing remains unset.

## Rules & Invariants

- **Dedicated Team + isolated VM executor (32 GiB RAM cap)**: Provision a separate Guild Team linked to a dedicated, isolated VM executor (capped at **32 GiB RAM**, with `pi` and `guild-runner` installed inside the VM) for running evaluations, and explicitly instruct all eval workers about the 32 GiB VM RAM ceiling. Never run untrusted benchmark tasks directly on a shared workstation host.
- **No wall-clock eval timeouts**: Default `timeout_sec = 0` (unbounded). Do not cut off active agents with arbitrary wall-clock timeouts; judge whether a model is stuck by inspecting live logs.
- **End-to-end channel initiation**: Guild-backed evals (`guild-single`, `pi-swarm`, `guild-swarm`) MUST initiate tasks end-to-end by posting in a dedicated `#evals` channel tagging the coordinator or target agent (`[@Eval Coordinator](/mention/agent/<id>)` / `[@Eval Guild Single](/mention/agent/<id>)`), NEVER by calling `POST /api/v1/runs` directly or creating artificial personal Chats.
- **Clean slate before reruns**: Before starting a fresh eval run after harness/topology changes, wipe prior eval tasks, eval channels, eval threads, eval swarms, and eval profiles on `guild-dev` and re-provision cleanly.
- **Local DeepSeek only**: Every mode and every swarm member (Coordinator, Lead, Operator, Verifier) MUST run `deepseek-v4.1-flash`.
- **Zero artificial limiters**: Follow `SRS-46a` (no default step caps, turn caps, cost caps, command-length caps, or `stuck_loop` aborts).

## Components

- `common.py` — Local DeepSeek enforcement (`deepseek-v4.1-flash`), live Harbor Docker container ID resolution, shared container prompt builder, and Guild HTTP client (with Cloudflare WAF headers `User-Agent: guild-cli/1.0` and `Origin`).
- `guild_single_agent.py` — Harbor `BaseAgent` running a single headless `pi` agent (`--provider llm.gateway --model deepseek-v4.1-flash`) against the live Harbor Docker container via `docker exec`.
- `guild_swarm_agent.py` — Harbor `BaseAgent` creating a task on the Guild `EVAL` board assigned to `Eval Swarm` (`eval-lead` + `eval-operator` + `eval-verifier`, all `deepseek-v4.1-flash`), waiting for a roster member to post `SUBMIT <container_id>` on the card and all pending and running turns to drain, and letting Harbor run the official Terminal-Bench verifier.
- `setup_eval_swarm.py` — Idempotently provisions the `eval-lead`, `eval-operator`, `eval-verifier` profiles, `Eval Swarm`, and `EVAL` board on a Guild dev instance.
- `run_compare.py` — Orchestrates identical Terminal-Bench task slices across `single` and `swarm` modes and prints a side-by-side Markdown comparison report.

## Usage

1. Provision the DeepSeek-only `EVAL` board and `Eval Swarm` on your Guild dev server:

```bash
export GUILD_API_URL="https://guild.example.com"
export GUILD_API_TOKEN="<dev-api-key>"
export GUILD_MACHINE_ID="WORKSTATION-A"

python3 evals/terminal-bench/setup_eval_swarm.py
```

2. Run a side-by-side comparison on a 3-task Terminal-Bench 4.1 smoke slice:

```bash
python3 evals/terminal-bench/run_compare.py \
  --dataset terminal-bench/terminal-bench@latest \
  --tasks html-js-filter,session-window-debug,data-anonymization \
  --modes single,swarm \
  --concurrency 1
```

Results and reports (`<run-id>-report.md` and `<run-id>-report.json`) are written under `--jobs-dir` (default `jobs/terminal-bench-compare`).

### Restricting Docker access in swarm trials

On a dedicated VM running **one swarm trial at a time**, build the Docker proxy with
`(cd server && go build -o /tmp/guild-eval-docker ./cmd/guild-eval-docker)`.
Run it as the executor account with `-socket` pointing at a private Unix socket.
Start the runner in its own mount namespace with that socket bound over
`/run/docker.sock` (systemd `BindReadOnlyPaths`) and `NoNewPrivileges=yes`.
Keep Harbor and the proxy on the original Docker socket.

The proxy permits container inspection, exec and file copy by ID only for the
running verification container and the primary named by its `guild.verifies`
label. It denies container operations when zero or multiple pairs are running.
The Docker CLI can report access errors to the model. Harbor manages the
containers and runs the official verifier separately. This restricts the runner's
Docker API access. The isolated VM remains the security boundary for shell
commands. Restore the normal runner after evaluation.
