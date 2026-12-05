# Running Agents with `ai`

**Scope: the one path from a fresh checkout to Claude Code or Codex working in a task container.** Login details are in [Agent Login](login.md) and evidence details in [Telemetry and Wire Capture](telemetry.md).

## What you get

`ai up` starts the unmodified native CLI in a rootless Podman container with your checkout and dedicated home and cache volumes. The agent works there without approval prompts. A broker on the host controls model subscription access and GitHub and AWS authority; other network egress is open:

- Model requests carry a placeholder; the broker swaps in your subscription login, which never enters the container.
- GitHub reads use a short-lived read-only token for the project's repository. `git push`, `gh pr create`, `gh pr edit`, and `gh pr comment` are performed by the host, only for branches under `ai/<task>/` and the draft pull request of such a branch.
- AWS access is a 15-minute read-only session for the project's role.
- Task containers and image builds ignore Podman's `containers.conf`, its overrides, `CONTAINER_HOST`, and `mounts.conf`, so host settings cannot add environment variables, volumes, or a remote engine. The container starts with no host proxy variables.
- Every credential release and host action is written to the run's audit before it happens. Native telemetry is stored locally, with counters for refused or lost data.

## Before you start

You need Linux, rootless Podman, Git 2.46 or newer, and Go to build the tool. For AWS access the host also needs the `aws` CLI, signed in as someone who may assume the project's role.

```text
make install
```

## Host setup, once

**Model logins.** Run `ai login claude`, `ai login codex`, or both, from an interactive terminal.

**GitHub, if agents should read or publish.** Create a GitHub App you own, install it on the repositories agents will work on, and download its private key. Grant it repository permissions *Contents: read and write*, *Pull requests: read and write*, and *Metadata: read*. Do not grant *Workflows*: without it GitHub rejects any agent push that changes workflow files. Then tell the broker about the App in `${XDG_CONFIG_HOME:-~/.config}/ai-crew/github-app.json`, readable only by you:

```json
{"app_id": "123456", "private_key": "/home/you/.config/ai-crew/github-app.pem"}
```

**AWS, if agents should read cloud resources.** Create a role for agents. Its trust policy must let your host identity call both `sts:AssumeRole` and `sts:SetSourceIdentity`, because every session carries the run ID as its source identity. The role's own permissions are the most a session can ever have; each session is further limited to the AWS managed `ReadOnlyAccess` policy and may not assume other roles. If your AWS CLI has `cli_history` enabled, it stores each session's keys under `~/.aws/cli/history`; turn it off for the profile the broker uses.

## Accept the agents on this host

`ai up` launches an agent only after its live check passed on this host with the pinned CLI version. Stop any running broker first (`pkill -f 'ai broker'`; live runs reconnect on their next `ai up`) so the check certifies the build you just made, then run:

```text
make v0-acceptance
```

It runs each agent you logged in through the real provider and prints one line per proof: `passed`, `FAILED`, or `not run`. A proof is never reported as passed when it did not run. Support for the candidate version is removed before testing and restored in `${XDG_CONFIG_HOME:-~/.config}/ai-crew/supported-agents` only after its model, copied-placeholder, exact request-to-telemetry correlation, and applicable host-refresh proofs pass. Refresh must occur during this candidate run and be followed by a successful model request. An unexpired login that never refreshes leaves that proof not run; historical refresh records cannot certify the candidate.

The command exits 0 when every proof passed, 1 when any failed, and 3 when none failed but some did not run. GitHub or AWS failures do not grant model support or erase independently completed model proofs. The GitHub and AWS proofs run when you name a sandbox:

| Variable | Meaning |
|---|---|
| `AI_CREW_ACCEPTANCE_REPOSITORY` | `owner/name` of a sandbox repository where the GitHub App is installed. Each run leaves one branch under `ai/acceptance-github/` and one draft pull request there. |
| `AI_CREW_ACCEPTANCE_AWS_ROLE` | ARN of a sandbox role the host may assume. The checks create nothing in the account. |
| `AI_CREW_ACCEPTANCE_AWS_PROFILE` | Host AWS CLI profile to assume the role with, when not the default. |
| `AI_CREW_ACCEPTANCE_AWS_REGION` | Region for the checks; `us-east-1` when unset. |

Run it again after every pinned CLI version change.

## Per project

From the project's checkout:

```text
ai init --repository owner/name --aws-role arn:aws:iam::123456789012:role/agents --aws-region eu-west-1
```

Every flag is optional; plain `ai init` creates a profile with project and model access only and refuses an existing profile. Re-run with explicit update flags to preserve unspecified settings. Repeated `--cache /path/in/container` flags replace the previous cache list; paths must be clean absolute container paths outside reserved home, checkout, system, and broker locations. Declared caches survive container replacement alongside the checkout, native home volumes, and host evidence; the container's writable layer is discarded. Cache initialization has a 10-second budget and must finish before any task command starts; a failed or interrupted setup is refused and a later `ai up` retries with a fresh container.

`ai init --containerfile` creates `.ai-crew/Containerfile`, layered on the task image, for project tools; after you edit it, run the command again to approve the new content. It prints the SHA-256 it approved so you can compare, and `ai up` refuses content you have not approved.

The profile is stored on the host, not in the checkout, so an agent cannot change it. `ai init` refuses a checkout that contains your home directory, overlaps host login or AI Crew state, or sits inside another profiled checkout.

## Working

```text
ai up                                   a shell in the task container
ai up -- claude                         Claude Code, interactive
ai up --task fix-login -- codex exec "Fix the login test"
```

One task container runs per checkout. `ai up` with the same task label attaches to it; use another clone or worktree for a second task. To pick up a changed Containerfile or a newer `ai` build, stop the container (`podman ps --filter name=ai-crew-` lists them, `podman stop <name>` ends one); the next `ai up` replaces it and starts a new run. Earlier evidence remains on the host. Both CLIs are installed in every container, and their settings and session history live in volumes that survive replacement. Use native `claude --continue` or `codex exec resume --last` to resume a previous session.

Inside the container, agents publish with ordinary commands: `git push origin HEAD:ai/<task>/<name>`, then `gh pr create`, `gh pr edit`, and `gh pr comment`. Published history is append-only: a rewritten branch, a push outside the prefix, or a pull request aimed at anything but the default branch or the run's own branches is refused with the supported alternative. Other `gh` commands run with the read-only token.

If a subscription usage limit stops a command started as `ai up -- <agent command>`, `ai up` waits for a readable provider reset time and resumes the same session, at most five times and never for a reset more than eight days away. An unreadable reset is recorded without automatic continuation. For Codex automatic continuation, put the prompt last, after all options. Interrupt `ai up` to cancel the wait. Claude Code waits by itself inside a running session.

## Checks

Agents can run your project's gates on commits they pushed, in a sandbox on the host, and cite the result in a pull request. List the checks in `.ai-crew/checks.json` and approve them with `ai init --checks`, which pins each image to its local image ID:

```json
{"checks": {"verify": {"image": "localhost/myproject-check:1", "command": ["scripts/check"], "network": false, "timeout_seconds": 1800}}}
```

`image` and `command` are required. `network` defaults to false and `timeout_seconds` to 1800. The optional `memory_mib`, `cpus` and `pids` settings can lower the default limits. An edited `checks.json` makes `ai up` refuse until you approve it again, and a running task keeps the checks it started with.

Before starting checks, provision a directory owned by the broker user with mode `0700` at `<evidence>/checks/.scratch`, or set `AI_CREW_CHECK_SCRATCH` in the host broker environment before starting it. Use a writable filesystem separate from evidence, capped at 16 GiB and 4,194,304 inodes. Keep the directory and limits stable through execution and crash recovery. Check fetches, source copies and writable outputs use scratch, so exhausting it leaves audit storage available.

Every check runs `command` from `/src`, a copy of the commit, in a rootless Podman container with up to 4 GiB of memory, two CPUs and 4,096 processes. It has a read-only root, a 256 MiB `/tmp`, no credentials and no AI Crew state. A check may write up to 1 KiB to `$AI_CREW_CHECK_SUMMARY` for the reply and other bounded outputs in `$AI_CREW_CHECK_OUT` for the host. A check with `network: true` connects directly, without the host proxy.

```text
ai check run <name> [head]       in the task container: start a check of a pushed commit (default HEAD), or read its result
ai check rerun <execution>       on the host: set a stored result aside so the next request runs the check again
```

`ai check run` waits for source preparation and admission, which have an 18-minute preparation budget, then returns while the check runs. It prints one JSON line of at most 4 KiB with the check, head, state, execution and available result details, including the end of the log on failure. Exit codes are 0 for a pass, 75 while preparing, running or busy, and 1 for a failure, timeout, host error or refusal. Repeat the command to poll. Retryable host errors and work interrupted by a broker restart are kept as evidence, and a subsequent request can start a new attempt.

Only a commit on a pushed branch under the run's prefix is eligible. One check at a time occupies the host slot, including source preparation and cleanup, so a request for another check gets `busy` and should be retried later. A pass, a failure and a timeout are final for the repository, check, definition and head. Run `ai check rerun` with the execution from the reply to set a final result aside and record that action in the producing run's audit. Full logs stay on the host under `evidence/checks/`. [The design note](../check-containers.md) has the details.

## Evidence

```text
ai logs [run-id]                        what a run stored, usage, and anything lost
ai capture status|on|off|export         full request and response capture
```

Each run's files are under `${XDG_DATA_HOME:-~/.local/share}/ai-crew/evidence/runs/<run-id>/`: `audit.jsonl`, `otel.jsonl`, `run.jsonl`, and `wire/`. Hook payloads from both CLIs are stored in `otel.jsonl` as `ai_crew.hook` records.

The broker's own log is `${XDG_DATA_HOME:-~/.local/share}/ai-crew/broker/broker.log`.

Traces also appear in a local Phoenix at <http://127.0.0.1:6006>, which the broker starts in the background the first time a run registers; the first start downloads its images. Phoenix is a view, not the record: when it is down, work continues, `ai logs` still reads the run, and the unsent traces follow once it is back.

## When something fails

| Symptom | What to do |
|---|---|
| `no supported agent` or `is not a supported agent here` | Run `ai login <agent>`, then `make v0-acceptance`; the agent is launched only once its line is in `supported-agents`. |
| `already runs for this checkout` | One task container runs per checkout. Attach with the same `--task` label, or use another clone or worktree. |
| `was started without AI Crew's isolation` | The running task container predates `ai up` ignoring host Podman settings. Run the `podman stop` command shown; the next `ai up` replaces it. |
| `refusing to build: the host proxy variable` | Image builds pass your proxy variables to build steps, which could copy them into the image, so a proxy URL with a user name or password is refused. Point the named variable at a proxy without credentials, or unset it, for `ai up`. |
| `start task container with Podman's containers.conf ignored` | Podman settings that the container needs to start, such as a runtime or network setting made only in `containers.conf`, are not applied to task containers. |
| `refusing to start` | Evidence storage is over its 50 GiB budget with active runs alone, or the evidence volume has less than 1 GiB free. Free space or end other runs. |
| The agent reports that its host login is unavailable | The broker cannot read a published login. Run `ai login <agent>` again and start a new run. |
| `GitHub access failed on the host` or `AWS access failed on the host` | The reason is in the run's `audit.jsonl`, which the container cannot read. Typical causes are a missing `github-app.json`, an App that is not installed on the repository, or a role whose trust policy lacks `sts:SetSourceIdentity`. |
| Nothing appears in Phoenix | `ai logs` shows how much was forwarded and how much is still unsent; the broker log says why the view did not start. |
| A run's socket stopped answering | The broker exited. The next `ai up` starts it and reconnects the run when its container is still the same. |

## What is not protected

Network egress from the container is open, so project content can leave it. The container connects directly: your host's proxy variables are not passed into it. Image builds use credential-free host proxy variables. A compromised agent can spend subscription quota while its run is live and can use its read-only GitHub token and AWS session until they expire. CI triggered by `ai/**` pushes runs agent-written code with whatever your workflows grant, so keep deployment secrets and self-hosted runners away from workflows that such branches trigger.
