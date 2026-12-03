# Telemetry and Wire Capture

Read a run's evidence with `ai logs` and `ai capture`. Traces also appear in a local Phoenix at <http://127.0.0.1:6006>, which the broker starts the first time a run registers. Phoenix is only a view: when it is down, work continues, `ai logs` still reads the run, and unsent traces follow once it is back.

## What is stored

Every path is under `${XDG_DATA_HOME:-~/.local/share}/ai-crew/evidence`, and every file is owner-only.

| Path | Contents | Pruned |
|------|----------|--------|
| `runs/<run>/otel.jsonl` | Everything the native CLIs emit over OpenTelemetry, and their hook payloads, with host-stamped `ai.*` context | Yes |
| `runs/<run>/wire/` | Exact model requests and responses, when wire capture is on | Yes |
| `runs/<run>/audit.jsonl` | Credential releases and host action decisions | No |
| `runs/<run>/run.jsonl` | Lifecycle, egress mode, usage-limit decisions, telemetry and capture counters | No |
| `pruning.jsonl` | One record for each deletion, written after the data is set aside and before it is removed; an interrupted prune is finished and recorded by the next one | No |

## `ai logs`

```text
ai logs [run-id]
```

Shows the latest run or the one you name:

- Stored records and anything lost, for telemetry and for capture.
- Usage per agent, session and model: tokens, cache reads and writes, cache hit share and, for Claude Code, estimated cost. A value a CLI did not report shows as `-`, never zero.
- Model requests the broker forwarded against the requests the agents' telemetry reports, and against the run's request budget. A gap points at lost or disabled agent telemetry.
- Human input per agent (prompts and permission decisions a person made) and the idle time the run spent waiting for it. These come from the agents' own telemetry, so they are only as complete as it is; prompts sent with `claude -p` count as human input.

## Model request budget

A per-run budget on model generation requests (Claude `/messages`, Codex `/responses`) is off unless you set one. Write a private (0600) `budget.json` in the AI Crew configuration directory with `{"model_requests_per_run": N}`; `0` turns it off. The budget covers every agent and sub-agent in the run's container, and the count comes from the run's audit, so it survives broker restarts.

At 80% of the budget the audit records a warning. At the budget, further generation is refused with a non-retryable `429`; telemetry, capture, `ai logs` and GitHub access keep working. The broker reads `budget.json` when it opens or rebinds a run and refuses the run if the file is invalid, so a changed budget reaches a running task after the broker restarts.

## `ai capture`

Wire capture stores each model request and response exactly as sent and received. Native telemetry cannot: Claude Code cuts its bodies at about 60 KB, and Codex exports none.

| Command | What it does |
|---|---|
| `ai capture status` | Shows whether capture is on |
| `ai capture on` / `off` | Turns it on or off for runs started afterwards; capture is **on by default** |
| `ai capture export [run-id]` | Prints one JSON line per exchange: bodies, status, timings, and request, correlation and rate-limit headers |

- **It holds secrets.** Captured traffic includes file contents, command output and any secrets in them. It stays on your disk; filter it before sending it anywhere.
- **It never holds credentials.** Capture sits outside the model proxy, so it sees only the placeholder; authentication headers, cookies and query strings are never stored.
- **Joining with telemetry.** Claude's `Request-Id` matches the telemetry attribute `request_id`; Codex's `traceparent` matches the telemetry trace and span IDs. Session IDs alone do not identify an exchange.
- **Damaged records.** Export prints every readable exchange, then exits with an error saying how many it omitted.

## Limits and failures

Telemetry and capture never slow or stop the agent. When storage is slow, busy, full or over budget, the data is dropped and counted, and `ai logs` shows the count. A very large or aborted body is kept in part and marked incomplete.

- **Evidence budget, 50 GiB.** Before each run, `ai up` prunes the oldest finished runs' `otel.jsonl` and `wire/` and records each deletion. It refuses to start when active runs alone exceed the budget.
- **Free space, 1 GiB.** Below it, telemetry and capture stop and are counted as failed; the agent keeps working.

Audit and lifecycle evidence fail closed instead: a credential or host action is withheld if its audit cannot be stored, and a failure to record a usage-limit or request-budget decision stops further model forwarding or automatic resume. Phoenix is only a view; when it fails, work continues and the stored evidence stays readable.
