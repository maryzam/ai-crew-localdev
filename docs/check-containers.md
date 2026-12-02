# Check Containers

A task agent asks the broker to run an owner-approved check at a pushed SHA. The broker builds the source tree from its own mirror, runs the check in a sibling rootless Podman container that holds no credentials, and stores a final result keyed by repository, definition, head and base. The agent gets back a JSON reply of at most 4 KiB plus bounded excerpts. Raw logs stay on the host.

## Profile schema

The owner writes `.ai-crew/checks.json` in the checkout. `ai init --checks` reads it with the same no-follow open used for the Containerfile, resolves each image reference to its local image ID with `podman image inspect`, and writes the resolved definitions and the file's SHA-256 into the host profile. `project.Load` refuses a checkout whose `checks.json` no longer matches the approved digest, the same rule the Containerfile follows. An agent's edit therefore changes nothing until the owner approves it.

```json
{
  "checks": {
    "verify": {
      "image": "sha256:<64 hex image ID>",
      "command": ["scripts/check", "verify"],
      "network": false,
      "memory_mib": 4096,
      "pids": 4096,
      "cpus": 2,
      "timeout_seconds": 1800,
      "caches": ["/root/.cache/go-build"]
    }
  },
  "checks_sha256": "<64 hex>"
}
```

- `checks.json` has the same shape, except that `image` may be a local reference such as `localhost/okbro-check:1`. The profile always holds the image ID, so retagging the reference later has no effect.
- Names match `^[a-z0-9][a-z0-9-]{0,39}$`. `command` is a non-empty argv that runs with `/src` as the working directory, with `command[0]` as the entrypoint. The script it names comes from the SHA under test, so the evidence reads "this SHA's own gate passed".
- Caps are optional, with defaults of 4096 MiB memory, 4096 pids, 2 CPUs and 1800 s. Cache paths follow the rules for the task container's `caches`. `network` defaults to false.
- The definition digest is the SHA-256 of the definition's canonical JSON. It goes into the result key, so changing the image, command, caps, network or caches produces new results.
- `ai up` copies the approved definitions into `RunSpec.Checks`, so they appear in the `run.bound` audit record. The broker validates them again and only accepts check names bound to the requesting run.
- The new package `internal/product/checks` owns the definition type, its validation and its digest. `project`, `up` and `broker` import it.

## Source materialization

The gateway gets `Eligible` and `Materialize`, which use the per-repository mirror and lock that pushes already use. Waiting for the lock respects the caller's deadline and cancellation.

1. Head and base are full 40-hex SHAs. Base is optional.
2. Refresh the mirror from GitHub using the run's read token. This step is audited like `github/heads`. A fetch that started after the request arrived already reflects GitHub at that moment, so every request that waited on the lock behind it reuses it instead of fetching again.
3. Stale check: `for-each-ref --contains <head> refs/heads/<run prefix>` must list at least one branch. Otherwise the request is refused because head is not on a pushed branch under the prefix. This covers unpushed commits and commits that only exist under another run's prefix.
4. When a base is given, `merge-base --is-ancestor base head` must succeed. Otherwise the request is refused.
5. `git init` a private sibling of `dest`, then fetch only `head` (and `base`) from the mirror over protocol v2, under the untrusted-git limits (pushed content is agent-written). Then point `refs/heads/check` and `refs/heads/base` at them and run `checkout --detach head` with hooks off and no system or global config, so no filters run. The tree therefore carries only head's history, which the agent already has. Objects are copied, never hardlinked, so a check cannot corrupt the mirror's packs. The finished copy is renamed into `dest`; any failure removes the sibling, so `dest` is either complete or absent.

`Gateway.Eligible` applies steps 2 to 4 without copying, or steps 3 and 4 against the mirror as last fetched, and refuses when the host never fetched the repository. `Gateway.Materialize` applies steps 3 to 5 against the mirror as last fetched, so a request validated by `Eligible` copies from that mirror without a second fetch.

## Container run contract

The broker creates each container under its execution ID in local rootless Podman. It disables host-configured defaults, mounts, hooks, proxy inheritance, image volumes and health checks. Before attaching and starting, it verifies the configured mounts, device settings and namespaces. The only workspace mounts are `/src`, `/out` and the approved per-repository cache volumes.

- The command is installed as a JSON entrypoint, and runs in `/src` as container root mapped to a subordinate host UID. The check namespace excludes the broker UID. The source and writable mounts are assigned to the check UID, and the broker reclaims the raw output tree after it verifies container removal. The container has no capabilities, cannot gain privileges, and uses private PID, IPC and UTS namespaces. Networking defaults to `none`. An approved networked definition uses `pasta:--no-map-gw`.
- The definition sets CPU, memory, swap, PID and runtime limits. Exit code 0 means `passed`, a nonzero command exit means `failed`, and a timeout or runner fault means `error`. On interruption the broker stops and reaps the attach process, removes the container by its recorded identity, and verifies it is gone before cleaning the workspace. Podman enforces a backstop one second after the broker deadline and cleanup has a one-minute budget. A failure leaves the attempt recoverable and blocks the repository's lane.
- The broker requires a durable `check.started` audit event before creating a container. A check whose start cannot be recorded never launches.
- Disk use during execution is governed by the runtime limit. The broker measures the materialized source before launch and caps the log at 32 MiB, keeping the last 64 KiB separately. From `/out` it copies at most 64 regular files totaling 16 MiB, using the output name pattern `^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$` and a 4,096-entry scan budget. Collection failures produce an error result.
- Cache volumes use a digest of the canonical repository name and cache path. The result cites the last completed attempt that could write the cache, or identifies the interrupted attempt that left the writer unknown. Cache poisoning within a repository remains an accepted single-user risk.

## Result store

- Key: `sha256(repository \n check name \n definition digest \n head \n base)`. The name is part of the key because the check receives it as `AI_CREW_CHECK`, so two checks sharing a definition can do different work.
- Layout: `<evidence>/checks/<owner>/<repo>/<key>/` holds `result.json`, `log`, `log.tail` and `out/`, plus a `caches.json` per canonical repository with each volume's writer evidence. Pending attempts have an owner-only `.work/<execution ID>/attempt.json` record.
- Every accepted request gets a random 16-hex execution ID when it reserves its slot. It names the job's work directory, the container label, every `check.*` audit event and `result.json`, and every reply carries it, so a pull request can cite the exact execution and an owner rerun of the same key gets a new one.
- The broker stages owner-only `result.json` and publishes the result directory atomically after the terminal audit event is durable. A later request can retry a host fault. Before the retry starts, the previous attempt is archived with its evidence. A pass, a failure from the check command, and a timeout remain reusable. It records the execution ID, check, definition and digest, head, base, state, exit code, reason, start and finish times, the requesting run, cache identity and last writer, log size and truncation, and output names.
- The requesting run's audit records `check.queued`, `check.started`, `check.finished` and `check.abandoned`. Queueing and refused requests are charged against the run's audit budget. Status and excerpt reads write nothing.
- Forcing a rerun is host-only: `ai check rerun NAME HEAD [--base SHA]` on the host loads the checkout profile, computes the key, and moves the result directory to `<key>.superseded-<time>` with a `superseded.json`. The agent's next request then runs the check again.

- The check store keeps up to 5 GiB of logs, tails, and named outputs across finalized, superseded, and abandoned attempts. Startup and completion sweeps measure those artifacts and prune the oldest first. `checks-pruning.jsonl` records the measured size and the decision before each removal. Result metadata, attempt records, run audits, live workspaces, and cache volumes are retained.

## Queue

- Each repository has one worker and up to eight waiting requests in FIFO order. The worker materializes only the head of the queue. A full lane refuses new keys immediately.
- A request that joins a queued or running check verifies eligibility against the mirror as last fetched. Any other request, including one that reuses a stored result, verifies eligibility against a refreshed mirror. A branch under the asking run's prefix must contain head, and base must be an ancestor. The runner persists and audits a new attempt before acknowledging it. The worker rechecks eligibility during materialization and uses its own cancellable 18-minute budget. The request can disconnect once admitted.
- Status and excerpt reads use the mirror as last fetched without network or audit writes. Historical evidence is readable only while a branch under the asking run's prefix holds the head.
- The broker takes its single-instance lock before startup recovery. The independent check-store lock protects the same evidence directory even if it is accessed from different runtime directories. The runner holds this lock through reconciliation and worker shutdown, and admits requests once recovery completes. It replays terminal audit events by execution ID, publishes finalized results, and archives abandoned attempts at `.unfinished/<execution ID>` with their logs. On graceful shutdown it stops admission, cancels and joins the workers, then releases the locks. A subsequent request can run an abandoned check again.

## Route and CLI

| Run socket route | Effect |
|---|---|
| `POST /checks/{name}?head=&base=` | check eligibility, then return the result or job state, enqueueing at most once |
| `GET /checks/{name}?head=&base=` | status only: `absent`, `queued`, `running` or a final state |
| `GET /checks/{name}/excerpt?head=&base=&file=log` or `file=<output>` | tail of `log.tail` or of an output file, within the reply cap |

Every reply, refusals included, is JSON under 4 KiB, using the binary-search truncation from PR 157, with request fields capped at 128 characters. Each reply carries `check`, `head`, `base`, `state`, `execution`, `position`, `exit_code`, `reason`, `duration_ms`, `excerpt` and `truncated`. Inside the container, `ai check run|status NAME [HEAD] [--base SHA]` and `ai check excerpt NAME FILE [HEAD] [--base SHA]` default HEAD to `git rev-parse HEAD`.

## Proofs

| PR | Black-box proof |
|---|---|
| 1 definitions | `ai init --checks` pins the image ID and later retagging changes nothing; an edited `checks.json` makes `ai up` refuse until approved; `run.bound` records the definitions |
| 2 source | an unpushed head, a head under another run's prefix, and a base that is not an ancestor are refused; the tree equals head's tree and holds no other branch |
| 3 runner | a check written into the SHA under test finds no config, data, runtime or login paths, no credential-shaped environment variables and no network; repeated status reads start zero containers; checks for two repositories run at the same time, while a second check for the same repository queues |
| 4 CLI and route | from a real task container: a stale SHA is refused, status reads start zero jobs, excerpts stay under 4 KiB, and the raw log path is not readable |
