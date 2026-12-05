# Check Containers

## Purpose

An agent needs evidence that a commit passes the owner's gate, and that evidence must not depend on trusting the agent. A check lets an agent ask the host to run an owner-approved check on a commit it has pushed and get back a result it cannot forge and a pull request can cite.

## Trust boundary

- The owner decides what runs. Check definitions are approved on the host with their images pinned, so an agent's edit to them changes nothing until the owner approves it again.
- The agent decides only which pushed commit to check. The script the check runs comes from that commit, so a pass means "this commit's own gate passed".
- That script is agent-written code running on the host. It runs in a rootless container under a user ID that is not the broker's, with no credentials, no AI Crew state, no host sockets, no capabilities, fixed resource and time limits, and no network unless the owner's definition allows it.
- The agent sees only a small structured reply and bounded excerpts. Full logs and outputs stay on the host.

## Invariants

- A check starts only for a commit on a pushed branch under the requesting run's prefix. The broker fetches those branches into a temporary mirror on check scratch and copies the approved head and base from it.
- A result is final for its repository, check, definition, head and base. Repeating a request or reading status never starts a second run.
- Every check that starts is recorded in the requesting run's audit, and every recorded start ends in exactly one terminal record, including across a broker crash.
- One check occupies the broker-wide slot from source preparation through container and workspace cleanup. A different check receives a retryable `busy` response, and each check may use up to 4 GiB of memory and two CPUs.
- A failing check cannot stop the broker from serving runs.

The black-box suites under `test/product` prove each invariant.

## How a request flows

```text
request ──► stored result, or the same job already preparing or running? ──yes──► reply
   │ no
   ▼
gate: pushed under this run's prefix? ──no──► refuse
   │ yes
   ▼
fetch and copy source on scratch ──► audit admission ──► run ──► clean up ──► audit and publish result
```

The broker assigns the slot before gating and copying. A second caller asking about the same check sees `preparing` with no execution ID until its admission is durable.

## Local storage

Provision a directory owned by the broker user with mode `0700` at `<evidence>/checks/.scratch` on a dedicated local filesystem with at most 16 GiB and 4,194,304 inodes. To use a different mount, set `AI_CREW_CHECK_SCRATCH` in the host broker environment before starting it. Reserve its backing space separately from evidence and allow execution from the mount if a check invokes a script or binary in `/src` directly. The broker checks the filesystem limits and requires at least 1 GiB free on the evidence filesystem before admitting a check. If the mount is absent, shares the evidence filesystem, or exceeds either limit, new runs are refused and stored results remain readable.

Check fetches, source trees and raw output all use scratch. The container root is read-only and `/tmp` is temporary storage capped at 256 MiB. Persistent check caches are disabled. Remove a check's `caches` setting and approve the definition again before requesting a new run. The attempt records the scratch directory identity and its byte and inode limits. Keep the same scratch directory and limits through crash recovery. If they differ, restore them and restart the broker to resume cleanup. Audit, result metadata and retained artifacts stay on the evidence filesystem, which retains a 5 GiB artifact budget.

## Decisions and accepted risks

- Reading a stored result is not gated by run. A result is a fact about immutable commits, and every run can already read the whole repository. Revisit this if read access becomes per run.
- A pass, a failure and a timeout are final. A fault on the host's side can be retried, and the earlier attempt is archived, not deleted.
- Failure policy follows what is at stake. If evidence cannot be recorded or a container or workspace cannot be removed, the broker refuses new checks until it restarts. If housekeeping fails (cleanup, pruning, recovery after a crash), checks wait or are refused, but the broker keeps serving runs.
- Only the owner can force a rerun of a final result, and only from the host.
