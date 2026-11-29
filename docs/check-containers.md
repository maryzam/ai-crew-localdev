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

```text
podman run --rm --pull=never --log-driver=none --name ai-crew-check-<key prefix>
  --label ai-crew.check=<broker namespace> --label ai-crew.check-run=<run> --label ai-crew.check-instance=<broker process> --label ai-crew.check-execution=<execution ID>
  --network none            (pasta:--no-map-gw only when the definition sets network: true)
  --http-proxy=false        (and proxy variables are dropped from Podman's own environment)
  --user 0:0 --cap-drop all --security-opt no-new-privileges
  --memory <m>m --memory-swap <m>m --pids-limit <p> --cpus <c>
  --env AI_CREW_CHECK=<name> --env AI_CREW_CHECK_HEAD=<sha> --env AI_CREW_CHECK_BASE=<sha or empty> --env AI_CREW_CHECK_OUT=/out
  --volume <work>/src:/src --volume <work>/out:/out
  --mount type=volume,src=ai-crew-check-cache-<repo hash>-<path hash>,dst=<cache path>   (one per cache path)
  --workdir /src --entrypoint '<command as a JSON array>' <image ID>
```

- The container gets no host environment, secrets, run or control socket, AI Crew config, data or runtime directory, login state, Podman socket, display or devices. Work directories live under the broker's state directory, which `ai up` already refuses to mount into a task container.
- The process runs as container root, which is the host user, with every capability dropped, so all files it writes stay removable and readable by the broker. The JSON entrypoint replaces the image's entrypoint and CMD.
- Exit code 0 means `passed`, Podman's own exit code 125 means `error`, and any other exit code means `failed`. A timeout or a runner fault means `error` with a reason. The broker removes the container synchronously afterwards, then `src`. On a timeout it removes the container, kills the Podman client and waits at most 10 s for it. If the container cannot be removed, that repository's checks stop until the owner removes it and restarts the broker.
- A check whose `check.started` record the audit refuses ends in `error` without launching a container.
- Disk is not quota'd while a check runs (owner decision): source, outputs, caches and container storage are bounded only by the timeout, and sizes are recorded afterwards.
- stdout and stderr go to `log`, capped at 32 MiB with `log_truncated`, and the last 64 KiB is always kept in `log.tail`. Named outputs the check writes to `/out` are kept up to 64 files and 16 MiB in total, with names matching `^[A-Za-z0-9][A-Za-z0-9._-]{0,119}$`, and are read without following symlinks.
- Cache volumes are shared per repository. Each result records the volumes it used and the result key of each volume's last writer before the run. Cache poisoning is an accepted single-user risk.

## Result store

- Key: `sha256(repository \n check name \n definition digest \n head \n base)`. The name is part of the key because the check receives it as `AI_CREW_CHECK`, so two checks sharing a definition can do different work.
- Layout: `<evidence>/checks/<owner>/<repo>/<key>/` holds `result.json`, `log`, `log.tail` and `out/`, plus a `caches.json` per repository with each volume's last writer.
- Every accepted request gets a random 16-hex execution ID when it reserves its slot. It names the job's work directory, the container label, every `check.*` audit event and `result.json`, and every reply carries it, so a pull request can cite the exact execution and an owner rerun of the same key gets a new one.
- `result.json` is written atomically and owner-only, and is never overwritten. It records the execution ID, check, definition and digest, head, base, state, exit code, reason, start and finish times, the requesting run, cache identity and last writer, log size and truncation, and output names.
- The requesting run's audit records `check.queued`, `check.started`, `check.finished` and `check.abandoned`. Queueing and refused requests are charged against the run's audit budget. Status and excerpt reads write nothing.
- Forcing a rerun is host-only: `ai check rerun NAME HEAD [--base SHA]` on the host loads the checkout profile, computes the key, and moves the result directory to `<key>.superseded-<time>` with a `superseded.json`. Evidence is never deleted. The agent's next request then runs the check again.

## Queue

- The daemon keeps one lane per repository: one running check container and at most 8 jobs that are queued or still copying their source, in FIFO order across runs. A full lane refuses new requests with the queue size in the reply.
- A request first asks the runner, without network, whether its key already has a queued or running job, and whether its lane has room. A full lane refuses at once. A request that joins a queued or running job checks eligibility against the mirror as last fetched, like a status read, because it starts no work. Any other request, including one that reuses a stored result, checks eligibility against a refreshed mirror: a branch under the asking run's prefix must contain the head, and the base must be an ancestor. Only then does it return the stored result or join the job, or reserve a slot, copy the source tree from the validated mirror and queue the job, so concurrent and duplicate requests copy at most once. Admission, validation and the copy share one 18-minute deadline that also ends when the agent's request is cancelled.
- Status and excerpt reads answer `absent` when no job or result exists, which reveals nothing. Otherwise they check eligibility against the mirror as last fetched, without network or audit. Historical evidence therefore stays readable only while a branch under the asking run's prefix holds the head; once a refresh sees that branch deleted, the result reads as refused, although it stays on the host.
- The queue lives in memory. The broker takes its single-instance lock before any startup recovery, and the runner holds an exclusive lock on the check store until it closes, so a second broker that loses the race touches no work of the running one. Before its first job, the runner removes containers that carry its namespace label but come from an earlier broker process, and records `check.abandoned` in the run named on the label. When the broker stops, it stops the running check and records `check.abandoned` for it and for every queued job. Their work directories, and any found at startup, move to `.unfinished/<execution ID>` without the source tree, so logs from an interrupted check survive. A lost job reappears when the agent requests it again.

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
