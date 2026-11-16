# AI Crew localdev pivot

## Decision

AI Crew localdev is a secure local environment for running native coding agents. It is not another coding-agent harness.

The goal:

> Start Claude Code or Codex with one command in a rootless Podman container, let the agent work freely on the project, keep durable or excessive access to external systems out of its reach, and keep enough linked evidence to understand and improve the work later.

Claude Code and Codex run unmodified, with their own interface, reasoning, sessions, subagents, skills, hooks, reviews, and context handling. AI Crew adds only what neither CLI provides on its own: one way to launch them, custody of external credentials, local evidence, and later, guidance shared between agents and flows that use more than one agent. It stays small and shrinks whenever the native CLIs take over something it does.

## What changed

The previous design was a governed workflow: agent identities, custom plans, managed runs, private workspaces, an apply step, budgets, and per-provider orchestration. The native CLIs now handle the agent loop well, so rebuilding it added latency and maintenance without making the important boundaries stronger. The new design plugs into the CLIs through their supported hooks, skills, settings, structured output, and OpenTelemetry.

## Priorities

Security and evidence rules are never traded away. Within them, decide competing work in this order:

1. Durable, linked evidence with nothing required lost silently.
2. Fast autonomous progress with little human attention.
3. Simple, reliable operation with a small surface.
4. Security matched to each project's risk, including protection from irreversible external actions.
5. Efficient use of tokens, cache, models, and infrastructure.
6. Measured improvement of skills, rules, and workflow.
7. Support for more agents or older workflows.

Backward compatibility is not a reason to keep the current architecture. A general mechanism is added only after a second real use needs it.

Every operational trade-off has a measurable budget, recorded evidence, and a fixed failure behavior. Security paths fail closed. Optional views may fail without stopping work, because the evidence of record stays local.

## Who owns what

| Concern | Claude Code and Codex | AI Crew |
|---|---|---|
| Reasoning, coding, planning, subagents, context, review | Own | Never duplicate |
| Interactive and scripted use | Own | Launch unchanged |
| Waiting out a usage limit | Claude Code continues by itself; Codex stops | Record the limit and its reset time; rerun a stopped command as a native resume after the reset |
| Skills and project instructions | Load and run | Keep in sync later |
| Tool lifecycle | Expose hooks and events | Install thin adapters |
| Model login | Own the login flow and request format | Keep subscription credentials on the host; the container sees only placeholders |
| Isolation | Secondary safeguards | Rootless Podman is the main boundary |
| Network egress | Not owned | Open in v0, restricted in v0.5 |
| GitHub and AWS access | Use short-lived credentials | Hold long-lived credentials and enforce the maximum scope |
| External writes | Ask | Record, check scope, and perform on the host |
| Telemetry | Emit OpenTelemetry with every content switch on | Add run context on arrival, store as received, forward to views |
| Cross-agent flow and improvement | Not owned | Build later from measured evidence |

Hooks improve the experience and can rewrite or annotate tool calls, but they are not the security boundary: an agent with broad access inside its container can bypass a wrapper. External security comes from host custody, permissions the provider enforces, short credential lifetimes, and writes performed by the host.

## Architecture

```mermaid
flowchart TB
    Human["Human: goals, guardrails, critical decisions"]

    subgraph Later["Later layers"]
        Skills["Shared skills and project guidance"]
        Flow["Goals, review policy, scheduling, remote decisions"]
        Analysis["Run analysis and human-approved improvements"]
    end

    subgraph Host["Host (v0)"]
        CLI["ai CLI: init, login, up, logs, capture"]
        Broker["Broker: one socket per run; GitHub, AWS, and model credentials; write gateway; model proxy; telemetry receiver; audit before action"]
        Collector["OpenTelemetry Collector: forwards to views"]
        Evidence["Per-run evidence: audit, telemetry, model traffic, lifecycle"]
    end

    subgraph Task["Disposable task container (v0)"]
        Agents["Claude Code and Codex"]
        Adapters["Credential helpers, git push and gh wrappers, hooks"]
        Project["Selected project and declared caches"]
    end

    Views["Phoenix (v0), Langfuse (v0.5): rebuildable views"]
    Providers["GitHub, AWS, Anthropic, OpenAI: provider-enforced limits"]

    Human --> CLI
    Human --> Flow
    CLI --> Agents
    Skills --> Agents
    Flow --> Agents
    Agents <--> Project
    Agents --> Adapters
    Adapters --> Broker
    Broker --> Providers
    Agents -->|"telemetry, hook events"| Broker
    Broker --> Evidence
    Broker -->|"stored telemetry"| Collector
    Collector --> Views
    Evidence --> Analysis
    Analysis -->|"proposed changes"| Human
```

The CLIs run each agent loop, and the container is the execution boundary. The broker stays narrow: it holds external credentials, applies fixed rules, and records each decision durably before acting. Prompts, review procedures, and project conventions belong in skills or native instructions, not in broker code.

## v0

v0 has four parts.

### 1. The container environment

```text
ai init
ai login <claude|codex>
ai up [--task <label>] [-- <command>]
ai logs [run-id]
ai capture status|on|off|export
```

`ai init` creates a small project profile and an optional project Containerfile. `ai up` checks its prerequisites, builds or reuses the project image, starts or attaches to the task container, and connects it to the broker. With no command it opens a shell; `ai up --task feature-a -- codex` starts Codex directly.

A run is one task container's lifetime. The first `ai up --task <label>` creates the container and its run ID; later calls with the same label attach to it and record an attach event in the same run. Replacing the container, for example after an image change, starts a new run with the same label. A broker restart does not end a run: the next `ai up` rebinds it to the same socket, but only when the run's audit is intact, it names the same context and accepted agent versions, and the same container instance still runs. Otherwise the broker records the run's end, and `ai up` replaces the container with a new run. Native session IDs sit inside the run, so Codex and Claude working in one container share one run. The run ID is the only identifier AI Crew adds. It names the broker socket, the evidence directory, the telemetry attribute, and the AWS source identity, so it is at most 64 letters, digits, and hyphens.

The task label links evidence together; it is not a goal or an agent identity. Both CLIs are installed in every container, so Claude can review or take over work Codex started. v0 does not coordinate those roles.

One task container is allowed per checkout. A second fails with a message to use another clone or worktree; v0 does not create worktrees.

The container mounts only the project at `/workspaces/<project>`, declared caches, a home volume for each CLI, and its own broker socket. The project-specific path keeps session histories separate per project. Each home volume is the CLI's whole config home, selected through its config-home variable, so all its state, including Claude's settings file, lands in the volume. Volumes are mounted as directories, never single files, because the CLIs save files by atomic rename. The container never mounts the operator's home, host login state, SSH agent, AWS or GitHub configuration, or other repositories. Cache and home volumes survive container replacement; the container itself is disposable. Home volumes hold settings and session history but never real model credentials.

During container startup, the launcher gives the declared cache directories to the agent within ten seconds. A failure prevents the command, is recorded in the run, and triggers a container removal attempt with a separate ten-second budget that survives launch cancellation. Removal failures are reported; a retry replaces the unready container and repeats setup before executing anything. Attach requires recorded initialization success, so a second launcher cannot adopt a container still being prepared. Cache volume names depend on their paths so reordering the declared caches preserves their contents.

Egress is open in v0, and each run records that. Exposure is limited because every credential in the container is a placeholder or short-lived and read-only. v0.5 adds a restricted mode through an allowlisting host proxy.

The agent is trusted inside its container: it can install dependencies, run any project tool, and change project files without approval prompts. That trust does not reach the host or external systems.

### 2. External access

Long-lived GitHub App keys, AWS credentials, private keys, and similar authority stay on the host in one broker daemon. `ai up` starts it as a detached per-user process when it is not running.

Before starting the container, `ai up` asks the broker for a socket bound to the run and mounts only that socket. The broker fixes the repository, branch prefix, and AWS role for the socket's lifetime and takes all authority from the socket a request arrives on; requests never name a repository or role. The socket is removed when the container stops. Rootless Podman maps container processes to the operator's user ID, so the caller's user ID cannot tell containers apart and is never used for authorization.

The container gets credentials through the tools' own helper interfaces, backed by its socket. A git credential helper and the `gh` wrapper fetch a read-only token for the run's repository on demand. AWS `credential_process` returns a short-lived STS session for the project's approved role, with the run ID as source identity, role chaining denied, and read-only access by default. Helpers refresh on expiry, so no real credential is stored on disk or in the container's environment. Provider-side permissions are the final limit even if a helper or wrapper is bypassed.

**Model credentials stay on the host for both CLIs; this is required for v0.** `ai login claude` and `ai login codex` run the native login in a short-lived login container whose staging directory only the host reads. A checked credential is saved as a new owner-only generation and takes effect only once a durable record names that generation and its SHA-256. An interrupted login therefore leaves the previous generation in force, and a host-side refresh publishes a new generation instead of rewriting one. Claude uses a `claude setup-token` subscription token, accepted only after the genuine CLI completes one request with it. The Codex refresh binary is accepted only when its SHA-256 matches the pin for the host architecture.

Home volumes hold only placeholder credentials. Each CLI reaches its provider through a model proxy behind the run socket, exposed on container loopback by a small forwarder where a CLI needs an HTTP URL. The image entrypoint starts the forwarders as root and then switches to the agent user, so the agent cannot stop them. The operator's user ID maps to the agent user, so the agent owns its mounted socket and home volumes. The proxy swaps the placeholder for the real credential and refreshes tokens on the host, so a placeholder copied out of the container is useless. If the broker is down, agents cannot reach their models. Binding a model credential to a run is audit evidence; the proxy stores no content.

Wire capture wraps the proxy from the outside and stores each request and response exactly as the container sent and received it, so it never sees the real credential. It is on by default, and `ai capture off` turns it off for new runs. Usage numbers come from native telemetry.

Subscription login formats are vendor internals, not published contracts. CLI versions are pinned in the image, and a version bump is adopted only after the live model-proxy check passes. This gates upgrades, not feature work.

The Claude Code proxy was proven with a placeholder and host-side refresh in #120 and #123. Codex host refresh is proven by the live acceptance check, which does not block building. Each CLI that passes acceptance is a supported agent. A CLI that fails is unsupported: `ai up` refuses to launch it until the human decides otherwise, and it never falls back to real credentials in the container. v0 needs at least one supported agent; if neither passes, v0 stops for a decision. Whether substituting credentials for the genuine CLI fits each vendor's current consumer terms is a human check.

**The container never holds a GitHub write token.** The host gateway supports only three writes: normal append-only pushes under the run's branch prefix (`ai/<task>/` by default), creating or updating a draft pull request, and commenting on that pull request. It resolves the repository and branch itself, rejects force pushes, branch deletion, unexpected refspecs, and history that does not descend from the remote branch, records the authorization durably, and then acts with a short-lived credential that exists only on the host.

Host Git never runs against the agent-writable checkout. Settings in that repository can redirect a push and its credential (`url.<base>.insteadOf`), run host programs (hooks, fsmonitor, filters, `gpg.program`), or pull in host objects (`objects/info/alternates`). Instead, the `git push` wrapper bundles the new commits inside the container and sends the bundle over the run socket, refusing bundles over 100 MiB. The broker imports it into a host-owned bare repository per project, kept up to date from GitHub so the bundle's base commits exist, using the hardened Git runner with its own configuration, and pushes from there after the checks above.

v0 assumes the GitHub Free tier, where private repositories have no rulesets or branch protection, so the gateway alone enforces push scope. Provider-side push rules wait until evidence shows the gateway is not enough.

The branch prefix limits what is published, not what runs. A push to `ai/**` can trigger CI that runs agent-written code with repository secrets and runners. The gateway credential lacks GitHub's `workflows` permission, so agent pushes cannot change workflow files, but existing workflows still run. Each project must keep privileged secrets, deployment credentials, and self-hosted runners away from workflows that unreviewed branches trigger, or accept that exposure. Checking CI configuration is out of scope.

Published history is append-only. Review fixes are new or revert commits; amending or rebasing published work, hard resets, force pushes, and admin bypass are unsupported.

The `gh` wrapper adds a fresh read token to every call. Only `git push`, `gh pr create`, `gh pr edit`, and `gh pr comment` go to the host. Every wrapped call either runs a permitted read, submits a supported host action, or refuses with a hint naming the supported path, and the wrapper always says whether the original action happened. Hooks may give the same guidance earlier, but neither hooks nor wrappers enforce anything: a bypassed wrapper meets a read-only token. Refused host actions are audit evidence, and attempted commands show up in hook telemetry.

### 3. Evidence and telemetry

Evidence comes in two kinds with different guarantees.

**Audit** covers credential issuance, policy decisions, refusals, and host actions. The broker appends it to the run's audit file and fsyncs before releasing a credential or acting; if the write fails, the action fails. An audit write failure stops the broker's audit logger, and the broker refuses further credentials and host actions until storage is fixed and the broker restarts. Records a container causes count against a 256 MiB audit budget per run; past it the broker records that once and releases and publishes nothing more for that run, while other runs carry on.

**Telemetry** covers the CLIs' OpenTelemetry signals, hook events, and wire capture. It is best-effort, because native exporters do not wait for acknowledgement. Anything the run socket sees but cannot store is counted per run and shown by `ai logs`, and pruning is recorded, so nothing is dropped silently. The CLIs export logs and spans every second and metrics every 10 seconds, so a killed container loses at most its last interval.

Collecting telemetry and using it are kept apart:

- **Collection** stores everything each CLI can emit, as raw as the CLI provides it, plus run context stamped by the host. It never filters, redacts, samples, or reshapes. This content already passes between the container and the model provider, so storing it locally adds no new exposure.
- **Use** is where content risk is decided. Each reader, such as Phoenix, `ai logs`, or a later analyser, filters on read according to its own risk; one that sends evidence off the host or to a model filters first. Stored evidence is never rewritten for a reader, so new readers can be added without collecting again.

`ai up` therefore turns on every content switch each CLI offers, including prompts, responses, and tool input and output. Claude Code's inline raw API bodies stay off, because the CLI cuts each body at about 60 KB and keeps only the oldest messages; wire capture stores whole bodies for both CLIs. The switches, exporters, and endpoints are pinned in managed settings baked into the image. Managed settings override user settings, repository settings, the environment, and command-line flags, so the agent cannot turn collection off or redirect it, even by starting a CLI itself. AI Crew's hook adapters record hook payloads as received, with the same run context: each payload is the body of one `ai_crew.hook` log record in `otel.jsonl`. An adapter never changes or blocks the agent's action, even when its record cannot be stored. Everything stays local: the evidence directory is owner-only, and Phoenix listens only on localhost.

Collection is mandatory. Evidence lives in one per-user root shared by all projects, so history across projects is always available. Telemetry and wire capture share one 50 GiB budget with no per-run cap. Before each run, `ai up` deletes the oldest finished runs' telemetry and wire capture and records each deletion; it refuses to start when active runs alone exceed the budget, or when the evidence volume has less than 1 GiB free. Audit and lifecycle files are never pruned automatically. A telemetry write failure loses telemetry but never stops the agent.

Layout:

```text
pruning.jsonl   one record per budget deletion, written after the data is set aside and before it is removed
runs/<run-id>/
  audit.jsonl   broker decisions and host actions, fsynced before release
  otel.jsonl    OpenTelemetry JSON with the run context, appended before each request is acknowledged
  wire/         exact model requests and responses, with each repeated chunk stored once per recorder; pruned with telemetry
  run.jsonl     container lifecycle, attach events, image, configuration, egress mode, usage limits, waits and resumes, telemetry and capture counters
```

Each CLI exports to container loopback, which reaches the host only through the run socket. The host side stamps the `ai.*` context on every request: run ID, task label, agent and pinned version, project, repository, branch, image digest, and egress mode. It writes that context onto each record, replacing any value the container supplied, and appends the record before acknowledging. A process in the container therefore cannot attribute records to another run, every acknowledged record is stored, and every refused or unstorable one is counted. Records are stored as received; mapping to sessions, turns, models, and tools happens when reading, so vendor schema changes never damage stored evidence. Mapping never invents values: a value a CLI did not emit stays absent rather than zero. Read-side filters are tested against stored records, not against the field names a setting claims to cover.

Native session transcripts stay in the home volumes and are referenced by session ID.

An OpenTelemetry Collector fed from the run socket forwards stored telemetry to Phoenix, the v0 view. The broker starts the pinned Phoenix and Collector containers in the background, published on localhost only, reads each live run's stored trace batches back from `otel.jsonl`, and sends them to the Collector, retrying while the view is down. When a run's socket closes, `run.jsonl` records how many batches were forwarded, how many the Collector refused, and how many bytes were left unsent, and `ai logs` shows that. The Collector is not on the evidence path: its file exporter acknowledges before writing, truncates files it reopens, and keeps pruned files open, so it cannot give the guarantees above. Phoenix can be rebuilt and is not the record; `ai logs` still works when Phoenix or the network is down. If Phoenix needs spans a CLI does not emit, the conversion lives in Collector configuration where possible, in Go only when necessary, and only on the way to Phoenix.

`docs/spikes/native-telemetry.md` records what each pinned CLI emits, which settings can override telemetry, and why the run socket rather than the CLI adds the run context.

### 4. Continuing after a usage limit

A subscription usage limit stops an agent until the provider's reset time. v0 carries work past that stop without a human, using each CLI's own resume and adding no scheduler, queue, or budget.

The model proxy already sees every provider response. When a response refuses a request for a usage limit, the broker records the agent and the provider's stated reset time in the run's `run.jsonl`, and records when that agent's next request succeeds. It takes the time from the response as received, never estimates one, and puts no part of the response body in that record; the body is stored only by wire capture, like any other response. Anthropic states the reset in a response header and OpenAI in the refusal's error object; both are vendor internals.

Claude Code can wait for the reset and continue by itself, and that setting is pinned on in managed settings. Codex has no such setting, so `ai up` also covers the case where a limit ends the command. A limit is in force for an agent from its record until that agent's next successful request is recorded. When a command whose program is a supported agent, started with `ai up -- <agent command>`, exits by itself with a failure status while a limit recorded during that command is in force for that agent, `ai up` waits until the reset time, or not at all when it has passed, and runs the same command again with the CLI's native marker for resuming its latest session (`claude --continue`, `codex exec resume --last`), in the same container and the same run. The original arguments are kept, so the resumed session receives the original prompt again. It records the wait and the resume as run events. For Codex the prompt must be the last argument, because the resume marker goes in front of it. A command that a signal ended, or that failed with no limit in force, is not resumed. `ai up` never intervenes in a command that is still running: a CLI that waits by itself, as Claude Code does, is left to its own wait. An interactive Codex session that hits a limit shows its own message and stays open; it continues when the human sends the next message.

The wait is bounded and visible. `ai up` resumes one command at most five times and never waits for a reset more than eight days away; past either bound it records the reason and exits with the agent's own exit status. A limit whose reset time cannot be read is recorded without one, and nothing is resumed. Interrupting `ai up` cancels the wait, is recorded, and exits with the agent's exit status. If the container stops during the wait, the run has ended and `ai up` exits with that error instead of resuming. The container, its run, and the broker socket are otherwise unchanged, so the resumed session keeps its history, evidence, and access.

Usage-limit lifecycle evidence is mandatory. If the broker cannot record a limit or its clearance, that agent's model route refuses new requests until storage is fixed and the broker restarts. A restarted broker restores outstanding limits from the run's recorded events. `ai up` refuses to wait or resume when it cannot read or persist the required lifecycle evidence, reports the storage error, and preserves the agent's exit status.

## Accepted v0 risks

- Project content can leave the container through open egress.
- While a run is live, a compromised agent can spend subscription quota through the model proxy.
- A compromised agent can use its read-only GitHub token and AWS read session until they expire.
- A vendor change to subscription login can stop a CLI until the proxy is updated; pinned versions limit this to upgrades.
- Usage-limit responses are vendor internals and cannot be triggered on demand, so the hermetic proofs use a scripted refusal in the form the pinned CLIs handle. A vendor change can stop unattended resume, which then shows as a limit recorded without a reset time; recognition is checked against captured real refusals when they occur.
- An interactive Codex session does not continue by itself after a reset.
- One run can slow the host gateway, or other runs on the same repository. v0 serves one operator whose runs are all their own agents, so availability between runs is bounded by fixed caps instead of isolation: one gateway job per run at a time, a 100 MiB bundle, a 200-byte branch name, memory, processor, and time limits on host Git, and the audit budget per run. Scope and credential guarantees do not depend on these caps.
- CI triggered by `ai/**` pushes runs agent-written code with whatever authority the project's workflows grant.
- Telemetry can be lost before it reaches the host; loss the run socket sees is counted, not prevented.
- Telemetry and wire capture hold everything exchanged with model providers, including command output and any secrets in it. It stays on the owner-only local disk next to the native transcripts, and readers that send it elsewhere filter first.

## Alternatives considered

| Decision | Chosen | Why not the alternatives |
|---|---|---|
| Run identity | Container lifetime | Per launch splits one task's agents across runs. A task label is not unique and spans replaced containers. |
| Broker authorization | One host daemon, one socket per container, authority from the socket | A shared socket with a bearer token puts a reusable secret in the container. A broker per run has no supervisor for detached containers. The caller's user ID cannot tell rootless containers apart. |
| Model logins | Host custody, placeholders, and a model proxy | Real tokens in home volumes expose the account to any compromised agent. A scoped token in an environment variable still puts a long-lived token in the container. Per-project volumes add logins without reducing exposure. API-key billing is out of scope. |
| Egress | Open in v0, allowlisting proxy in v0.5 | Restricting from day one blocks dependency installs before the allowlist is learned. A logging-only proxy misses tools that ignore proxy settings. |
| GitHub writes | Host gateway only | Free-tier private repositories have no rulesets. A write token in the container would also allow arbitrary pull-request and comment writes. |
| Host Git publication | Bundle imported into a host-owned bare repository | Hardened Git on the mounted checkout cannot neutralize agent-written repository settings or object redirection. A broker `git receive-pack` endpoint works but exposes much more protocol. |
| Telemetry filtering | None when storing; each reader filters | Filtering at the source or in the Collector throws away evidence a local analyser could use and ties storage to one reader's risk. |
| Telemetry storage | The run socket appends before acknowledging | The Collector's file exporter can lose acknowledged records: it acknowledges buffered writes, ignores flush errors, and truncates files it reopens. |
| Full request and response bodies | Wire capture around the proxy, with repeated chunks stored once | Claude's inline bodies keep only the oldest messages. Claude's `file:` mode is exact but uses about 7 GiB per three weeks, is writable by the agent, and has no Codex equivalent. Exact requests could not be rebuilt from native transcripts. |
| Views | Phoenix in v0, Langfuse in v0.5 | Both in v0 adds a six-service Langfuse deployment and a second span mapping before the first is stable. |

## After v0

### v0.5

v0.5 starts after v0 is accepted and adds only what v0 evidence shows is missing:

- Langfuse as a second view, once the span mapping is stable against Phoenix.
- A SQLite index rebuilt from run directories, for searching across runs.
- Restricted egress: a Podman network whose only way out is a host proxy with an allowlist and a per-run destination log.
- Wrapper rewrites and project-declared safe alternatives, as explicit argument lists in host policy, if refusal evidence shows agents keep needing them.

### Not in v0

- Everything listed for v0.5.
- Goal or specification workflows.
- Cross-model or adversarial review orchestration.
- Scheduling, queued work, or unattended continuation beyond resuming one command after a usage-limit reset.
- Mobile approvals or Telegram integration.
- Automatic analysis, retrospectives, or automatic skill updates.
- AWS writes.
- GitHub rulesets or branch protection.
- Hard token or cost budgets. The legacy mechanism is not carried over; it is reconsidered only after continuing past a limit reset works, and only if it stays a small broker-side check.
- Per-agent identities.
- Gemini.
- A private checkout and apply step.
- Worktree policy or any prescribed development method.
- Devcontainer generation, Docker support, or general environment orchestration.
- Generic provider, plugin, or policy frameworks without a second real implementation.

Evidence attributes use the open `ai.*` namespace, so later layers can add goal, skill, or review identifiers without redesigning storage.

### Later layers

Each starts only when run evidence shows its trigger, and none widens the container's access or replaces a native agent loop.

1. One shared source of skills and project guidance, synced into both CLIs. Trigger: the same guidance is maintained twice.
2. Short goals: one sentence on the job to be done, constraints, the next testable step, and recorded check-ins instead of a full specification. Trigger: runs abandoned or redirected because the goal was unclear.
3. One agent as primary and another as reviewer, advisor, or rate-limit fallback, in the same task and evidence. Trigger: measured rate-limit stalls or repeated manual cross-agent review.
4. Review depth set by risk, stopping after three failed review rounds for an architecture-level review by a stronger model and a short report to the human; another failure stops work for a human decision. Trigger: runs with repeated review rounds.
5. Cancellable scheduling and short remote decisions that interrupt only when blocked or critical, building on v0's resume after a usage-limit reset. Trigger: human wait time dominates run time.
6. Analysis across runs that finds recurring failures and proposes human-approved changes to skills, rules, and routing. Trigger: the same failure patterns recur across runs.

## How v0 is built

v0 is new code in this repository. Everything outside `internal/product` and `cmd/ai` is frozen, including `.devcontainer`, `cmd/ai-agent`, and packages added after the pivot such as `internal/modelproxy`, `internal/evidence`, `internal/runtelemetry`, `internal/phoenix`, and `internal/platform`. `scripts/check-legacy-freeze.sh` rejects changes to the frozen tree, and the dependency check rejects imports from it. Proven mechanisms are copied into `internal/product` one at a time after review, with their focused tests:

- Git hardening: the hardened runner in `internal/runtime/workspace/git.go` and the checks in `internal/runtime/workspace/workspace.go`, with `TestCheckpointAndApplyIgnoreAgentControlledGitConfiguration`, `TestApplyDoesNotRunSourceHooks`, and `TestCheckpointRejectsGitMetadataEscapesBeforeGitRuns`.
- Durable audit: `FileAuditLogger` in `internal/broker/core/fileaudit.go`, with its persist-before-return, failure-latching, and unsafe-target tests.
- GitHub App signing and permission-subset logic in `internal/providers/github`.
- The model proxy in `internal/modelproxy`, with its compatibility tests.
- The Phoenix view in `internal/phoenix`. The telemetry receiver and evidence root are copied in by #125.
- Shared-guidance installation in `internal/app/agentdefaults`, kept for the shared-guidance layer rather than v0.

v0 has an 11,000-line production Go budget under `internal/product` and `cmd/ai`, excluding test files and counting blank lines. Containerfiles and Collector configuration are separate. The earlier 5,500-line estimate was too small for the required host boundaries: immutable login generations and native refresh, provider-scoped read credentials, quarantined Git publication, crash recovery, and durable evidence with retention and loss reporting. About half the implementation serves credential custody and external publication, a quarter serves evidence collection and storage, and the remainder serves launch, configuration, shims, and the local view. These are required v0 mechanisms rather than native agent-loop replacements or optional frameworks.

`make size-budget` emits the production line count by package and fails above the cap; CI runs the same check. An increase needs a concrete security or operability reason and an explicit decision. Before increasing it, remove duplication or simplify ownership without weakening a v0 proof.

Changes merge on hermetic evidence (see below). Live checks are batched into one acceptance run instead of gating each change. The implementing agent interrupts the human only for decisions: going over the line budget, vendor terms, creating provider accounts or credentials, and changing a proof.

Once the model proxy for both CLIs and telemetry have been copied in, legacy code and outdated documents are deleted in normal commits; anything still to be copied is taken from history. History is never rewritten.

## What v0 must prove

Each proof is tagged by what can demonstrate it:

- **Hermetic** proofs run on every change in CI with no human: the genuine pinned CLIs in rootless Podman, scripted model servers, real Git, and the real filesystem. v0 is **built** when every hermetic proof passes.
- **Live** proofs need real providers: the operator's subscriptions, a sandbox repository with its own GitHub App, and a sandbox AWS role. They run as one `make v0-acceptance` command: first as soon as the model path works through a thin `ai up`, then when v0 is built, and again on every pinned CLI bump. Without credentials it reports each live proof as not run, never as passed. v0 is **accepted** when every live proof has passed once on the built tool.

v0 is done when it is built and accepted for every supported agent:

- [hermetic] A new project starts each supported agent through one documented path, and `ai up` refuses an unsupported agent.
- [hermetic] The container cannot reach host GitHub or AWS credentials, the operator's home, host login state, or other repositories.
- [hermetic] A request on one run's socket cannot get credentials or act for another repository, branch prefix, or AWS role.
- [hermetic] The container holds no real model credential.
- [live] A placeholder copied out of the container cannot reach the provider, and host-side refresh keeps each supported agent working without forged tokens.
- [hermetic] Agents reach their models only through the model proxy, and model access stops when the broker is down.
- [live] A CLI version bump is adopted only after the model-proxy check passes.
- [live] GitHub reads work, direct writes fail at GitHub, and the gateway performs only recorded append-only writes under the run's branch prefix.
- [hermetic] A permitted push runs no planted hook or configured program on the host, sends no credential to a redirected URL, and carries no object from a host path outside the run.
- [live] The gateway credential lacks workflow permission, and a push that changes workflow files is rejected.
- [live] AWS access uses the configured role, a short lifetime, the run ID as source identity, and provider-enforced maximum permissions.
- [live] Bypassing a wrapper or helper cannot increase provider access.
- [hermetic] Audit evidence is durable before any credential or host action is released, and an audit write failure blocks the action.
- [hermetic] Telemetry, audit, and container lifecycle for a run carry the same run ID and land in one run directory.
- [hermetic] Each agent runs with every content switch on and pinned against agent and repository overrides, every stored record carries the host-stamped `ai.*` context, and Phoenix is reachable only from localhost.
- [hermetic] Telemetry the run socket refuses or cannot store is counted per run and shown by `ai logs`.
- [hermetic] Wire capture stores traffic byte for byte, stores no credential, never delays or changes model traffic, reports every lost or cut exchange in `ai logs`, and stores nothing while off.
- [live] Captured real provider traffic carries the headers needed to match each exchange to its telemetry record.
- [hermetic] The telemetry budget, recorded pruning, the free-space floor, and audit write failure behave exactly as stated.
- [hermetic] A run stays readable locally when Phoenix or the network is down, and appears in Phoenix when it is up.
- [hermetic] Each run records its egress mode.
- [hermetic] Container replacement keeps only the home volumes and declared caches, starts a new run with the same task label, and lets agents start without logging in again and resume earlier sessions.
- [hermetic] A second task container on the same checkout is refused.
- [hermetic] When the scripted provider refuses an agent's request for a usage limit with a reset a few seconds away, the run records the limit and the reset time without the response body and records the next successful request, and each supported agent's work continues in the same session, container, and run after the reset: by the CLI itself where it waits, and by `ai up` rerunning the command as a native resume where the limit ended it.
- [hermetic] A limit without a readable reset time is recorded and not resumed, a failure with no limit in force is not resumed, a sixth resume is refused, a reset more than eight days away is not waited for, and an interrupted wait is recorded.
- [hermetic] Claude Code's own continue-at-limit setting is pinned on against agent and repository overrides.
- [hermetic] Agents stay native, upgradeable CLIs, not forked or reimplemented.

A proposed feature that does not strengthen these proofs or build directly on their evidence is out of scope.
