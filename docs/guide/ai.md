# Running Agents with `ai`

**Scope: the one path from a fresh checkout to Claude Code or Codex working in a task container.** Login details are in [Agent Login](login.md) and evidence details in [Telemetry and Wire Capture](telemetry.md).

## What you get

`ai up` starts the unmodified native CLI in a rootless Podman container with your checkout and dedicated home and cache volumes. The agent works there without approval prompts. A broker on the host controls model subscription access and GitHub and AWS authority; other network egress is open:

- Model requests carry a placeholder; the broker swaps in your subscription login, which never enters the container.
- GitHub reads use a short-lived read-only token for the project's repository. `git push`, `gh pr create`, `gh pr edit`, and `gh pr comment` are performed by the host, only for branches under `ai/<task>/` and the draft pull request of such a branch.
- AWS access is a 15-minute read-only session for the project's role.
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

### Checks

Agents can run your project's gates against pushed commits without running them on the host. List the checks in `.ai-crew/checks.json` and approve them with `ai init --checks`, which pins each image reference to its local image ID:

```json
{"checks": {"verify": {"image": "localhost/myproject-check:1", "command": ["scripts/check", "verify"], "timeout_seconds": 1800}}}
```

Optional fields are `network` (default false), `memory_mib` (4096), `pids` (4096), `cpus` (2) and `caches` (container paths kept in volumes shared by the repository's checks). Like the Containerfile, an edited `checks.json` makes `ai up` refuse until you approve it again, and a running task keeps the checks it started with.

```text
ai check run verify [head] [--base <sha>]          request a check of a pushed commit (default HEAD)
ai check status verify [head] [--base <sha>]       read its state without starting it
ai check excerpt verify log|<output> [head]        the last 4 KiB of the log or of a file the check wrote to $AI_CREW_CHECK_OUT
ai check rerun verify <commit> [--base <commit>]   on the host: set the stored result aside so the next request runs again
```

The broker starts a check only for a head on a pushed branch under the run's prefix and a base that is an ancestor of it, and builds the source tree from its own mirror. Any run of the repository can read a stored result, since every run can already read the whole repository. The check runs `command` from `/src` in a rootless Podman container with no network unless enabled, no credentials, no AI Crew or login state, and every capability dropped. One check runs per repository at a time and up to eight more wait. A result is stored once per repository, definition, head and base under `evidence/checks/`; replies to the task container stay under 4 KiB and the full log stays on the host. Each reply names the check's `execution`, which a pull request can cite; a rerun gets a new one. [The design note](../check-containers.md) has the details.

If a subscription usage limit stops a command started as `ai up -- <agent command>`, `ai up` waits for a readable provider reset time and resumes the same session, at most five times and never for a reset more than eight days away. An unreadable reset is recorded without automatic continuation. For Codex automatic continuation, put the prompt last, after all options. Interrupt `ai up` to cancel the wait. Claude Code waits by itself inside a running session.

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
| `refusing to start` | Evidence storage is over its 50 GiB budget with active runs alone, or the evidence volume has less than 1 GiB free. Free space or end other runs. |
| The agent reports that its host login is unavailable | The broker cannot read a published login. Run `ai login <agent>` again and start a new run. |
| `GitHub access failed on the host` or `AWS access failed on the host` | The reason is in the run's `audit.jsonl`, which the container cannot read. Typical causes are a missing `github-app.json`, an App that is not installed on the repository, or a role whose trust policy lacks `sts:SetSourceIdentity`. |
| Nothing appears in Phoenix | `ai logs` shows how much was forwarded and how much is still unsent; the broker log says why the view did not start. |
| A run's socket stopped answering | The broker exited. The next `ai up` starts it and reconnects the run when its container is still the same. |

## What is not protected

Network egress from the container is open, so project content can leave it. A compromised agent can spend subscription quota while its run is live and can use its read-only GitHub token and AWS session until they expire. CI triggered by `ai/**` pushes runs agent-written code with whatever your workflows grant, so keep deployment secrets and self-hosted runners away from workflows that such branches trigger.
