# Telemetry and Wire Capture

Read a run's evidence with `ai logs` and `ai capture`. [Running Agents with `ai`](ai.md) covers starting a run and the local Phoenix view.

## What is stored

Every path is under `${XDG_DATA_HOME:-~/.local/share}/ai-crew/evidence`, and every file is owner-only.

| Path | Contents | Pruned |
|------|----------|--------|
| `runs/<run>/otel.jsonl` | Everything the native CLIs emit over OpenTelemetry, with host-stamped `ai.*` context | Yes |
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

```text
ai capture status
ai capture on
ai capture off
ai capture export [run-id]
```

Wire capture stores each model request and response exactly as the container sent and received them. Native telemetry alone cannot do this: Claude Code cuts its inline bodies at about 60 KB and loses the system prompt, the tools, the cache markers, and the latest messages, and Codex exports no bodies at all.

Capture is **on by default**. `ai capture off` stops it for runs started afterwards; a running run keeps the state it started with. While off, nothing is written to `wire/`, and the run records that capture was off.

`ai capture export` prints one JSON line per exchange. Text bodies appear under `text`, and any other bytes under `base64`. Each exchange also keeps its status, timings, the request and correlation headers, and any rate-limit headers the provider sent. Claude's response `Request-Id` matches native record attribute `request_id`; Codex's request `traceparent` matches the native record's exact trace ID and span ID. Session IDs or trace IDs alone do not identify an exchange. Missing correlation is reported as an incomplete proof rather than inferred. Export stops at damaged chunks rather than returning them. It prints every readable exchange but exits with an error when any record was unreadable, and it says how many were omitted.

Captured traffic contains whatever passed between the agent and the model, including file contents, command output, and any secrets in them. It stays on your disk. Filter it yourself before sending it anywhere.

Authentication headers, cookies, and URL query strings are never stored. Capture wraps the model proxy from the outside, so it only ever sees the run placeholder and responses that have already had the host credential removed.

## Limits and failures

Telemetry and capture never slow or stop the agent. When storage is slow, busy, full or over budget, the data is dropped and counted, and `ai logs` shows the count. A very large or aborted body is kept in part and marked incomplete.

- **Evidence budget, 50 GiB.** Before each run, `ai up` prunes the oldest finished runs' `otel.jsonl` and `wire/` and records each deletion. It refuses to start when active runs alone exceed the budget.
- **Free space, 1 GiB.** Below it, telemetry and capture stop and are counted as failed; the agent keeps working.

Audit and lifecycle evidence fail closed instead: a credential or host action is withheld if its audit cannot be stored, and a failure to record a usage-limit or request-budget decision stops further model forwarding or automatic resume. Phoenix is only a view; when it fails, work continues and the stored evidence stays readable.
