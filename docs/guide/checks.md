# Checks

Agents run your project's gates on commits they pushed, in a sandbox on the host with no credentials and no access to AI Crew state, and cite the result in a pull request.

## Approve them (owner)

List the checks in `.ai-crew/checks.json`, then run `ai init --checks`, which pins each image to its local image ID:

```json
{"checks": {"verify": {"image": "localhost/myproject-check:1", "command": ["scripts/check"], "network": false, "timeout_seconds": 1800}}}
```

| Field | Meaning |
|---|---|
| `image`, `command` | Required. The command runs in `/src`, a copy of the pushed commit |
| `timeout_seconds` | Optional; 1800 by default |
| `network` | Optional; off unless `true`. A check with network connects directly, without the host proxy |

An edited `checks.json` makes `ai up` refuse until you approve it again, and a running task keeps the checks it started with.

Every check gets 4 GiB of memory, two CPUs, 4,096 processes, a read-only root and a 256 MiB `/tmp`. It may write up to 1 KiB to the file named by `$AI_CREW_CHECK_SUMMARY`; that text is returned in the reply.

## Run them (agent)

| Command | Where | What it does |
|---|---|---|
| `ai check run <name> [head]` | Task container | Starts a check of a pushed commit (default `HEAD`), or reads its result |
| `ai check rerun <execution>` | Host | Sets a stored result aside so the next request runs the check again |

`ai check run` does not wait. It prints one JSON line of at most 4 KiB with the check, head, state, execution, exit code, reason, duration, summary and, for a check that did not pass, the end of its log. Run the same command again to poll.

| Exit | Meaning |
|---|---|
| 0 | Passed |
| 75 | Running, or another check is using the host; run the command again later |
| 1 | Failed, timed out, hit a host error, was abandoned by a broker restart, or was refused |

## What to expect

- Only a commit pushed through the host to a branch under the run's prefix is eligible.
- One check runs at a time on the host.
- A pass, a failure and a timeout are final for the repository, check, definition and commit. `ai check rerun` with the execution from the reply sets one aside and is recorded in the audit of the run that produced it.
- A host error or an abandoned check is reported once; the next run of the command starts the check again.
- Full logs stay on the host under `evidence/checks/`. Each reply names its `execution`, which a pull request can cite.

[The design note](../check-containers.md) explains what a check can and cannot reach.
