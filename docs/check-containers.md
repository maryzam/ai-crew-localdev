# Check Containers

## Purpose

An agent needs evidence that a commit passes the owner's gate, and that evidence must not depend on trusting the agent. A check lets an agent ask the host to run an owner-approved check on a commit it has pushed and get back a result it cannot forge and a pull request can cite.

## Trust boundary

- The owner decides what runs. Check definitions are approved on the host with their images pinned, so an agent's edit to them changes nothing until the owner approves it again.
- The agent decides only which pushed commit to check. The script the check runs comes from that commit, so a pass means "this commit's own gate passed".
- That script is agent-written code running on the host. It runs in a rootless container under a user ID that is not the broker's, with no credentials, no AI Crew state, no host sockets, no capabilities, no host Podman configuration, fixed resource and time limits, and no network unless the owner's definition allows it.
- The agent sees only a small structured reply: the result, a short summary the check writes, and the tail of a failed check's log. Full logs stay on the host.

## Invariants

- A check starts only for a commit on a branch under the requesting run's prefix in the broker's own mirror. A push through the host adds its commit to the mirror, so the gate needs no network and no token. The source is a copy of that single commit.
- A result is final for its repository, check, definition and head. Repeating a request or reading status never starts a second run.
- Every check that starts is recorded in the requesting run's audit, and every recorded start ends in exactly one terminal record, including across a broker crash. An owner rerun is recorded in the audit of the run that produced the result.
- One check occupies the broker-wide slot from admission through container and workspace cleanup. A different check receives a retryable `busy` response.
- A failing check, or a check store that cannot open, cannot stop the broker from serving runs.

The black-box suites under `test/product` prove each invariant.

## How a request flows

```text
request ──► final result stored, or this check is running? ──yes──► reply
   │ no
   ▼
slot busy? ──yes──► busy
   │ no
   ▼
gate: in the mirror under this run's prefix? ──no──► refuse
   │ yes
   ▼
audit admission ──► reply running ──► copy source ──► run ──► clean up ──► audit and publish result
```

## Local storage

Each execution has one directory under `<evidence>/checks/executions/<id>` that never moves. It holds the attempt record, `result.json`, the first 32 MiB of the log and its last 64 KiB. The source copy and the container's raw output live there only while the check runs. A check may write a summary of up to 1 KiB to `$AI_CREW_CHECK_SUMMARY`; it is stored in `result.json`.

Each check gets 4 GiB of memory, two CPUs, 4,096 processes, a read-only root and a 256 MiB `/tmp`. The definition sets only the image, the command, network access and the timeout.

## Decisions and accepted risks

- Reading a stored result is not gated by run. A result is a fact about an immutable commit, and every run can already read the whole repository. Revisit this if read access becomes per run.
- A commit pushed to GitHub outside the broker is not eligible until the broker's mirror next refreshes, which happens on every push and branch listing through the host.
- Disk use is not capped while a check runs. The timeout bounds it, the broker requires 1 GiB free on the evidence filesystem before admitting a check, and retention keeps logs within 5 GiB.
- A pass, a failure and a timeout are final. A fault on the host's side or a check abandoned by a broker restart is kept as evidence and reported once, to the next request for the same check and head; the request after that runs the check again.
- Failure policy follows what is at stake. If evidence cannot be recorded or a container or workspace cannot be removed, the broker refuses new checks until it restarts. Housekeeping failures never stop the broker from serving runs.
- Only the owner can force a rerun of a final result, by its execution ID and only from the host.
- Polls and reads of stored results are not audited. The execution ID a pull request cites links it to the producing run's audit.
- Persistent caches, a base commit and named outputs are not offered. Dependencies belong in the approved image.
