# Telemetry and Wire Capture

**Scope: reading a run's evidence.** Starting a run is covered in [Running Agents with `ai`](ai.md).

## What is stored

Every path is under `${XDG_DATA_HOME:-~/.local/share}/ai-crew/evidence`, and every file is owner-only.

| Path | Contents | Pruned |
|------|----------|--------|
| `runs/<run>/audit.jsonl` | Every credential release, refusal, and host action, written before it takes effect | No |
| `runs/<run>/otel.jsonl` | Everything the native CLIs emit over OpenTelemetry and every hook payload, with host-stamped `ai.*` context | Yes |
| `runs/<run>/wire/` | Exact model requests and responses, when wire capture is on | Yes |
| `runs/<run>/run.jsonl` | Container lifecycle, usage limits, waits and resumes, and telemetry, capture, and Phoenix counters | No |
| `pruning.jsonl` | One record for each deletion, written after the data is set aside and before it is removed; an interrupted prune is finished and recorded by the next one | No |

## `ai logs`

```text
ai logs [run-id]
```

Shows the latest run or the one you name: stored records, receiver losses, capture counts and losses, what was forwarded to Phoenix, and one usage row per agent, session, and model with tokens, cache reads and writes, cache hit share, and estimated cost. A value a CLI did not report shows as `-` rather than zero. Claude Code reports an estimated cost; Codex reports none.

## `ai capture`

```text
ai capture status
ai capture on
ai capture off
ai capture export [run-id]
```

Wire capture stores each model request and response exactly as the container sent and received them. Native telemetry alone cannot do this: Claude Code cuts its inline bodies at about 60 KB and loses the system prompt, the tools, the cache markers, and the latest messages, and Codex exports no bodies at all.

Capture is **on by default**. `ai capture off` stops it for runs started afterwards; a running run keeps the state it started with. While off, nothing is written to `wire/`, and the run records that capture was off.

`ai capture export` prints one JSON line per exchange. Text bodies appear under `text`, and any other bytes under `base64`. Each exchange also keeps its status, timings, the request and correlation headers, and any rate-limit headers the provider sent. Join an exchange to its native `api_request` record with the provider's `Request-Id` response header. Export stops at damaged chunks rather than returning them. It prints every readable exchange but exits with an error when any record was unreadable, and it says how many were omitted.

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
