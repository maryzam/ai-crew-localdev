# Check Containers

## Purpose

An agent needs evidence that a commit passes the owner's gate, and that evidence must not depend on trusting the agent. A check lets an agent ask the host to run an owner-approved check on a commit it has pushed and get back a result it cannot forge and a pull request can cite.

## Trust boundary

- The owner decides what runs. Check definitions are approved on the host with their images pinned, so an agent's edit to them changes nothing until the owner approves it again.
- The agent decides only which pushed commit to check. The script the check runs comes from that commit, so a pass means "this commit's own gate passed".
- That script is agent-written code running on the host. It runs in a rootless container under a user ID that is not the broker's, with no credentials, no AI Crew state, no host sockets, no capabilities, fixed resource and time limits, and no network unless the owner's definition allows it.
- The agent sees only a small structured reply and bounded excerpts. Full logs and outputs stay on the host.

## Invariants

- A check starts only for a commit on a branch the requesting run pushed through the host, and its source comes from the host's mirror, never from the agent's checkout.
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
copy source from the mirror ──► audit admission ──► run ──► clean up ──► audit and publish result
```

The broker assigns the slot before gating and copying. A second caller asking about the same check sees `preparing` with no execution ID until its admission is durable.

## Decisions and accepted risks

- Reading a stored result is not gated by run. A result is a fact about immutable commits, and every run can already read the whole repository. Revisit this if read access becomes per run.
- Caches are shared within a repository so checks stay fast. A check can poison them for later checks of the same repository; this is accepted on a single-user workstation, and each result names the last writer of each cache.
- Disk use is not capped while a check runs. The time limit bounds it, and retention bounds what is kept afterwards.
- A pass, a failure and a timeout are final. A fault on the host's side can be retried, and the earlier attempt is archived, not deleted.
- Failure policy follows what is at stake. If evidence cannot be recorded or a container or workspace cannot be removed, the broker refuses new checks until it restarts. If housekeeping fails (cleanup, pruning, recovery after a crash), checks wait or are refused, but the broker keeps serving runs.
- Only the owner can force a rerun of a final result, and only from the host.
