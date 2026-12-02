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

`Gateway.Materialize` uses the per-repository mirror and lock that pushes already use. Waiting for the lock respects the caller's deadline and cancellation. Steps 2 to 4 run under the lock; step 5 copies outside it, which is safe because the mirror never runs `gc` or maintenance, so validated objects cannot disappear.

1. Head and base are full 40-hex SHAs. Base is optional.
2. Refresh the mirror from GitHub using the run's read token. This step is audited like `github/heads`. A fetch that started after a caller arrived already reflects GitHub at that moment, so every caller that waited on the lock behind it, pushes included, reuses it instead of fetching again.
3. Stale check: `for-each-ref --contains <head> refs/heads/<run prefix>` must list at least one branch. Otherwise the request is refused because head is not on a pushed branch under the prefix. This covers unpushed commits and commits that only exist under another run's prefix.
4. When a base is given, `merge-base --is-ancestor base head` must succeed. Otherwise the request is refused.
5. `git init` a private sibling of `dest`, then fetch only `head` (and `base`) from the mirror over protocol v2, under the untrusted-git limits (pushed content is agent-written). Then point `refs/heads/check` and `refs/heads/base` at them and run `checkout --detach head` with hooks off and no system or global config, so no filters run. The tree therefore carries only head's history, which the agent already has. Objects are copied, never hardlinked, so a check cannot corrupt the mirror's packs. The finished copy is renamed into `dest`; any failure removes the sibling, so `dest` is either complete or absent.

These steps run only when a request starts a job, because that is the only point where the host builds and runs agent-written content. Reading or reusing a stored result needs no gate: a result is a fact about immutable SHAs, and every run's read token already reads the whole repository, so a prefix rule on reads would restrict a label, not access. Revisit this if read access is ever scoped per run.

## Container run contract

The broker creates each container under its execution ID in local rootless Podman. It disables host-configured defaults (`CONTAINERS_CONF=/dev/null`, `--default-mounts-file=/dev/null`, an empty `--hooks-dir`), proxy inheritance, image volumes and health checks, so the create flags alone define the container. The only workspace mounts are `/src`, `/out` and the approved per-repository cache volumes. Podman assigns a new cache volume to the check UID on its first mount.

- The container gets no host environment, secrets, run or control socket, AI Crew config, data or runtime directory, login state, Podman socket, display or devices. Work directories live under the broker's state directory, which `ai up` already refuses to mount into a task container.
- The command is installed as a JSON entrypoint, and runs in `/src` as container root mapped to a subordinate host UID. The check namespace excludes the broker UID. The source and writable mounts are assigned to the check UID, and the broker reclaims the raw output tree after it verifies container removal. The container has no capabilities, cannot gain privileges, and uses private PID, IPC and UTS namespaces. Networking defaults to `none`. An approved networked definition uses `pasta:--no-map-gw`.
- The definition sets CPU, memory, swap, PID and runtime limits. Exit code 0 means `passed`, a nonzero command exit means `failed`, and a timeout or runner fault means `error`. On interruption the broker stops and reaps the attach process, force-removes the container by its execution name before cleaning the workspace. Podman enforces a backstop one second after the broker deadline. Cleaning a workspace renames its source and raw output trees into `.trash`, which a background janitor empties with `podman unshare rm -rf` in one-minute rounds that retry until the trash is empty, so a check that leaves a huge tree cannot stall its lane or the broker. Shutdown makes one more bounded pass. A container that cannot be removed, or an audit or store write that fails, leaves the attempt recoverable and blocks the repository's lane until the broker restarts.
- The broker requires a durable `check.started` audit event before creating a container. A check whose start cannot be recorded never launches.
- Disk use during execution is governed by the runtime limit. The broker measures the materialized source before launch and caps the log at 32 MiB, keeping the last 64 KiB separately. From `/out` it copies at most 64 regular files totaling 16 MiB, using the output name pattern `^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$` and a 4,096-entry scan budget. Collection failures produce an error result.
- Cache volumes use a digest of the canonical repository name and cache path. The result cites the execution ID of the last completed attempt that could write the cache, or identifies the interrupted attempt that left the writer unknown. Cache poisoning within a repository remains an accepted single-user risk.

## Result store

- Key: `sha256(repository \n check name \n definition digest \n head \n base)`. The name is part of the key because the check receives it as `AI_CREW_CHECK`, so two checks sharing a definition can do different work.
- Layout: `<evidence>/checks/<owner>/<repo>/<key>/` holds `result.json`, `log`, `log.tail` and `out/`, plus a `caches.json` per canonical repository with each volume's writer evidence. Pending attempts have an owner-only `.work/<execution ID>/attempt.json` record. Terminal audit events are written through an idempotent replay keyed by execution ID, so recovery never duplicates or contradicts them.
- Every accepted request gets a random 16-hex execution ID when it reserves its slot. It names the job's work directory, the container label, every `check.*` audit event and `result.json`, and every reply carries it, so a pull request can cite the exact execution and an owner rerun of the same key gets a new one.
- The broker stages owner-only `result.json` and publishes the result directory atomically after the terminal audit event is durable. An `error` from a host fault carries `retryable: true`, so a later request can run it again; before the retry starts, the previous attempt is archived with its evidence. A pass, a failure from the check command, and a timeout remain reusable. It records the execution ID, check, definition and digest, head, base, state, exit code, reason, start and finish times, the requesting run, cache identity and last writer, log size and truncation, and output names.
- The requesting run's audit records `check.queued`, `check.started`, `check.finished` and `check.abandoned`. Queueing and refusals of requests for approved checks are charged against the run's audit budget. Requests for checks the run does not have, status reads and excerpt reads write nothing.
- Forcing a rerun is host-only: `ai check rerun NAME HEAD [--base SHA]` on the host loads the checkout profile, computes the key, and renames the result directory to `<key>.superseded-<time>`, then writes `superseded.json` into it. Evidence is never deleted. The agent's next request then runs the check again.
- The check store keeps up to 5 GiB of logs, tails, and named outputs across finalized, superseded, and abandoned attempts. Startup and completion sweeps measure those artifacts and prune the oldest first. When a sweep is over budget, `checks-pruning.jsonl` records the measured size and each removal before it happens. A failed sweep is retried by the next one and reported when the broker stops; it never blocks checks. Result metadata, attempt records, run audits, live workspaces, and cache volumes are retained.

## Queue

- Each repository has one worker and up to eight waiting requests in FIFO order. A full lane refuses new keys immediately.
- A request returns the stored result if one exists, then the queued or running job with the same key (with its position); none of these touches the network. Otherwise the runner persists and audits a new attempt before acknowledging it, so the request can disconnect once admitted.
- The worker gates and copies only the attempt at the head of its lane: it obtains the run's read token, refreshes the mirror, checks the run's prefix and the base, and materializes the source under its own cancellable 18-minute budget. So the token, fetch and copy happen only for work that starts. A refusal at that point ends the attempt in a retryable `error`.
- Status and excerpt reads look up the key and never start a job, fetch or write.
- The broker takes its single-instance lock before startup recovery. The independent check-store lock protects the same evidence directory even if it is accessed from different runtime directories. The runner holds this lock through reconciliation and worker shutdown. Recovery runs before the runner serves requests; if it fails, for example because Podman cannot list containers, the broker still starts and serves runs, while check requests are refused with the reason until the broker restarts. Stored results stay readable. It replays terminal audit events by execution ID, publishes finalized results, and archives abandoned attempts at `.unfinished/<execution ID>` with their logs. On graceful shutdown it stops admission, cancels and joins the workers, then releases the locks. A subsequent request can run an abandoned check again.

## Route and CLI

| Run socket route | Effect |
|---|---|
| `POST /checks/{name}?head=&base=` | return the result or job state, starting a job at most once and only for a head under the run's prefix |
| `GET /checks/{name}?head=&base=` | status only: `absent`, `queued`, `running` or a final state |
| `GET /checks/{name}/excerpt?head=&base=&file=log` or `file=<output>` | tail of `log.tail` or of an output file, within the reply cap; `log` always means the log, so an output named `log` is not readable |

Every reply, refusals included, is JSON under 4 KiB, using the binary-search truncation from PR 157, with request fields capped at 128 characters; a reply that still exceeds the cap is replaced by its state and execution alone. Each reply carries `check`, `head`, `base`, `state`, `execution`, `position`, `exit_code`, `reason`, `duration_ms`, `excerpt` and `truncated`. Inside the container, `ai check run|status NAME [HEAD] [--base SHA]` and `ai check excerpt NAME FILE [HEAD] [--base SHA]` default HEAD to `git rev-parse HEAD`. On the host, `ai check rerun` resolves HEAD and `--base` with `git rev-parse` in the checkout.

## Proofs

| PR | Black-box proof |
|---|---|
| 1 definitions | `ai init --checks` pins the image ID and later retagging changes nothing; an edited `checks.json` makes `ai up` refuse until approved; `run.bound` records the definitions |
| 2 source | an unpushed head, a head under another run's prefix, and a base that is not an ancestor are refused; the tree equals head's tree and holds no other branch |
| 3 runner | a check written into the SHA under test finds no config, data, runtime or login paths, no credential-shaped environment variables and no network; repeated status reads start zero containers; checks for two repositories run at the same time, while a second check for the same repository queues |
| 4 CLI and route | from a real task container: a stale SHA is refused, status reads start zero jobs, excerpts stay under 4 KiB, and the raw log path is not readable |
