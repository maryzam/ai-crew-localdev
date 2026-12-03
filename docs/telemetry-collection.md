# Telemetry Collection

## Purpose

After a run, the owner must be able to reconstruct what each agent did and attribute it to the right run, from evidence the agent could not suppress, forge or misattribute. The native CLIs already emit rich OpenTelemetry, so AI Crew collects all of it without modifying them.

## Trust boundary

- Anything in the container is untrusted. The agent controls its environment, its user and repository settings and its processes, and any process can post telemetry with any attributes. Nothing the container claims about identity counts.
- The host is the authority. The run socket stamps the run context on every record, replacing whatever the container supplied, and stores the record before acknowledging it.
- Telemetry settings that matter live in read-only managed settings, which override the environment, user and repository settings and command-line flags in both CLIs. Settings that only the launch environment carries are not authoritative.
- The forwarder in the container runs as root, so the agent cannot kill it to stop export.

## Invariants

- Every acknowledged record is stored, and every refused or unstorable one is counted. Counts survive restarts and show in `ai logs`.
- Stored records are raw: collection never filters, redacts or reshapes them. Mapping to sessions, models and tools happens on read and never invents a value a CLI did not emit.
- Storage never truncates, and pruning never hides an acknowledged record.
- A CLI killed mid-run loses at most its last export interval.
- Telemetry failures never block the agent; audit failures do.

The black-box suite under `test/product/telemetry` proves these against the pinned genuine CLIs with hostile settings and a hostile agent.

## Decisions and why

- **Collect everything, filter on read.** A local view, an AI analysis and an off-host share each carry different risk, so filtering belongs to the consumer. Raw storage also survives vendor schema changes.
- **The run socket is the evidence store, not the OpenTelemetry Collector.** The Collector's file exporter acknowledges before writing, truncates files it reopens and keeps pruned files open. The Collector only fans stored records out to views such as Phoenix.
- **Correlate with identifiers the CLIs already send.** Claude's request ID and Codex's trace context join a model request to its telemetry, so AI Crew injects no identifier of its own. Session IDs alone do not identify a request.
- **Bodies come from wire capture.** Native telemetry cuts or omits model request bodies; [raw body capture](spikes/raw-body-capture.md) explains why complete bodies are captured around the model proxy instead.
- **Reconcile counts.** Comparing the model proxy's request count with the agents' telemetry reveals calls the CLIs do not report.

## Not verified

Identity attributes added by real subscription logins, interactive TUI sessions, protobuf and gRPC transports, MCP tools and sub-agents, sustained throughput, and a genuinely full disk.
