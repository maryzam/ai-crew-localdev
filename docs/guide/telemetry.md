# Telemetry and Wire Capture

Read a run's evidence with `ai logs` and `ai capture`. [Running Agents with `ai`](ai.md) covers starting a run and the local Phoenix view.

## What is stored

Every path is under `${XDG_DATA_HOME:-~/.local/share}/ai-crew/evidence`, and every file is owner-only.

| Path | Contents | Pruned |
|------|----------|--------|
| `runs/<run>/otel.jsonl` | Everything the native CLIs emit over OpenTelemetry, with host-stamped `ai.*` context | Yes |
| `runs/<run>/wire/` | Exact model requests and responses, when wire capture is on | Yes |
| `runs/<run>/audit.jsonl` | Credential releases, host action decisions, and each model request with the token usage the broker read from the provider's response | No |
| `runs/<run>/run.jsonl` | Lifecycle, egress mode, usage-limit decisions, telemetry and capture counters | No |
| `pruning.jsonl` | One record for each deletion, written after the data is set aside and before it is removed; an interrupted prune is finished and recorded by the next one | No |

## `ai logs`

```text
ai logs [run-id]
```

Shows the latest run or the one you name: stored records, receiver losses, capture counts and losses, and one usage row per agent, session, and model with tokens, cache reads and writes, cache hit share, and estimated cost. A value a CLI did not report shows as `-` rather than zero. Claude Code reports an estimated cost; Codex reports none.

It also compares the model requests the broker forwarded, per agent and against the run's request budget, with the request count the agents' telemetry reports, and totals cached against uncached prompt tokens. A gap between the two request counts points at lost or disabled agent telemetry.

Usage rows come from two sources. `agent` rows are what each CLI reported in its own telemetry. `broker` rows come from the run's audit: the model proxy reads usage from each generation response as it streams through, Claude Messages `message_start` and `message_delta` usage and Codex Responses `response.completed` or `response.incomplete` usage, and adds it to that request's `completed` record. Broker rows are per agent and session, and keep each provider's meaning of input tokens: Claude input excludes cache reads, Codex input includes them. Cache writes appear only for Claude and reasoning only for Codex, because only those providers report them. The broker records nothing it did not see: a response cut off before any usage, or a usage object larger than 4 KiB, adds no tokens, and a Claude stream cut after `message_start` keeps the output count it reported there.

It also counts human input per agent from the agents' native telemetry: user prompts (`user_prompt`) and permission decisions a person made (`tool_decision` with a `user` source). Idle time is the sum, per session, of the gaps between the agent's last recorded activity and each human input, so it measures time the run spent waiting for a person. Prompts from non-interactive Codex sessions (`codex exec`, including reviews one agent starts through another) are not counted. When the run records a usage-limit wait and its automatic resume, the report excludes the portion of each same-agent session gap that overlaps that wait. Input without a session ID contributes to the counts only. Claude Code telemetry does not mark non-interactive sessions, so prompts sent with `claude -p`, including the one a resumed `claude -p` repeats, count as human input. These figures are reported by the agents, not enforced by the broker, and are only as complete as the stored telemetry.

## Model request budget

A per-run budget on model generation requests (Claude `/messages`, Codex `/responses`) is off unless you set one. To set it, write a private (0600) `budget.json` in the AI Crew configuration directory with `{"model_requests_per_run": N}`; `0` turns it off. The budget covers every agent and sub-agent in the run's container, because all of them reach the model through the same run socket. Other model calls, such as token counting, are not counted.

The count is the number of generation requests the model proxy forwarded, as recorded in the run's audit, so it survives a broker restart and includes requests sent while the budget was off. At or above 80% of the budget, the audit records a warning when the proxy next handles a generation request. A broker restart with the same limit preserves the warning and exhaustion state. At the budget the proxy refuses further generation with a non-retryable `429` and audits each refusal; telemetry, capture, `ai logs` and GitHub access keep working, and all evidence stays readable.

The broker reads `budget.json` when it opens or rebinds a run and refuses the run if the file is invalid, so a changed budget applies to a running task after the broker restarts.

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

| Situation | Limit | What happens |
|-----------|-------|--------------|
| All telemetry and capture | 50 GiB | Before each run, `ai up` deletes and records the oldest finished runs' `otel.jsonl` and `wire/`, and refuses to start if active runs alone exceed the budget |
| Free space on the evidence volume | 1 GiB | Telemetry and capture stop and are counted as failed; the agent keeps working |
| One request or response body | 64 MiB | The traffic passes untouched; only the first 64 MiB is kept and the exchange is marked incomplete |
| Bodies held in memory | About 256 MiB across running requests | The traffic passes untouched; further bytes are not kept and those exchanges are marked incomplete |
| Evidence directory busy | 2 seconds per write | The exchange or telemetry batch is counted as failed; model traffic never waits for storage |
| Exchanges waiting to be stored | 256 | One writer stores exchanges in order; when 256 are waiting, each further exchange is counted as failed straight away |
| Shutdown | 10 seconds | Exchanges still waiting are counted as failed and never written later; every exchange ends up counted once, as stored or failed |
| Stream aborted midway | None | What reached the agent is kept and the exchange is marked incomplete |
| Model generation requests per run | Off unless `budget.json` sets one | Warning recorded at 80%; further generation is refused with a non-retryable `429`; evidence stays readable |

These bounded losses apply to telemetry and capture. Audit and required lifecycle evidence fail closed: a credential or host action is withheld if its audit cannot be stored, and a usage-limit or request-budget evidence failure stops further model forwarding or automatic resume. Phoenix delivery is separate; its failure warns without blocking work, and raw local evidence remains readable.
