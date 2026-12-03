# Raw body capture

## Question

Can native telemetry supply the complete model requests and responses that a deep analysis of agent behaviour needs: why a cache missed, which instructions or tools fill the context, and what the model saw before a poor decision?

## Answer

No. Inline bodies are unusable for that analysis, so complete bodies are captured around the model proxy. The per-request numbers in the native `api_request` event are complete and remain the source for usage and cost.

## Measurements

The pinned Claude Code 2.1.302 ran against a scripted local model with a 200,000 character prompt and no real credential.

| Mode | Request recorded | Holds |
|------|------------------|-------|
| On the wire | 317,542 characters | `model`, `messages`, `system`, `tools`, in that order |
| `OTEL_LOG_RAW_API_BODIES=1` | 61,440 characters | `model` and the oldest part of `messages`; no `system`, `tools`, cache markers, or latest messages |
| `OTEL_LOG_RAW_API_BODIES=file:<dir>` | 317,542 characters | Everything, in a directory the agent can write |

`system` and `tools` were about 106 KB in this run, so every inline body is cut, and in a long session each record repeats the same opening messages. The CLI's code also redacts thinking and withholds memory operations in both modes.

Native transcripts hold `api-request-shape` records with `system` and `tools`, and `api-request` records with cache markers and parameters. The format is absent from the monitoring documentation. Across 6,521 local requests, 12,459 of 22,244 message references had no stored blob, so exact requests could not be rebuilt.

Codex exports no raw bodies over OpenTelemetry.

Estimated from local usage counts over three weeks at 4 bytes per token, whole Claude request bodies come to about 7 GiB across 6,264 requests, against about 0.4 GiB when each body and tool output is cut at 60 KB. Native Codex volume is about 300 KB to 600 KB per model response in the scripted run, or an estimated 2 to 4 GiB a month.

## Mechanism

[`internal/product/wirecapture`](../../internal/product/wirecapture) wraps the model proxy from the outside. It therefore sees only the placeholder credential and responses the proxy has already redacted, and it stores an allowlist of headers rather than filtering a denylist.

Bodies are stored as exact bytes, deduplicated by content-defined chunks. That needs no knowledge of either provider's format and tolerates new messages landing mid-request; in simulated long conversations it stored under a tenth of the wire bytes, though a run with little repeated history stores far more. Writes happen after the response, under a memory budget, so slow or failing storage never delays model traffic, and every failure is counted.

## Not verified

- Live subscription traffic beyond what `make v0-acceptance` proves. The hermetic scenarios use the genuine CLIs against scripted models, so real rate-limit header names, request compression on the real backends and real deduplication ratios are confirmed only by live runs.
- `cleanupPeriodDays` in managed settings. It is set, but no automated check proves it takes effect.
