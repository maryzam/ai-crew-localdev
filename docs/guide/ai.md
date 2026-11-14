# Running Agents with `ai`

**Scope: the one path from a fresh checkout to Claude Code or Codex working in a task container.** Login details are in [Agent Login](login.md) and evidence details in [Telemetry and Wire Capture](telemetry.md).

## What you get

`ai up` starts the unmodified native CLI in a rootless Podman container that mounts only your project. The agent works there without approval prompts. Everything that reaches outside goes through a broker on the host:

- Model requests carry a placeholder; the broker swaps in your subscription login, which never enters the container.
- GitHub reads use a short-lived read-only token for the project's repository. `git push`, `gh pr create`, `gh pr edit`, and `gh pr comment` are performed by the host, only for branches under `ai/<task>/` and the draft pull request of such a branch.
- AWS access is a 15-minute read-only session for the project's role.
- Every credential release and host action is written to the run's audit before it happens, and all telemetry the CLIs emit is stored locally.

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

It runs each agent you logged in through the real provider, records the ones that pass in `${XDG_CONFIG_HOME:-~/.config}/ai-crew/supported-agents`, and prints one line per proof: `passed`, `FAILED`, or `not run`. A proof is never reported as passed when it did not run. The command exits 0 when every proof passed, 1 when any failed, and 3 when none failed but some did not run; an agent whose model check passed is recorded as supported in either of the last two cases. The GitHub and AWS proofs run when you name a sandbox:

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

Every flag is optional; plain `ai init` gives agents the project and their models only. `ai init --cache /path/in/container`, repeated for each path, keeps dependency caches across container replacement; everything else in the container is discarded with it. `ai init --containerfile` creates `.ai-crew/Containerfile`, layered on the task image, for project tools; after you edit it, run `ai init --containerfile` again to approve the new content. `ai init --containerfile` prints the SHA-256 it approved so you can compare, and `ai up` refuses a Containerfile whose content you have not approved.

The profile is stored on the host, not in the checkout, so an agent cannot change it. `ai init` refuses a checkout that contains your home directory, overlaps host login or AI Crew state, or sits inside another profiled checkout.

## Working

```text
ai up                                   a shell in the task container
ai up -- claude                         Claude Code, interactive
ai up --task fix-login -- codex exec "Fix the login test"
```

One task container runs per checkout. `ai up` with the same task label attaches to it; use another clone or worktree for a second task. The container, its run ID, and its evidence last until the container is replaced. To pick up a changed Containerfile or a newer `ai` build, stop the container (`podman ps --filter name=ai-crew-` lists them, `podman stop <name>` ends one); the next `ai up` replaces it and starts a new run. Both CLIs are installed in every container, and their settings and session history live in volumes that survive replacement.

Inside the container, agents publish with ordinary commands: `git push origin HEAD:ai/<task>/<name>`, then `gh pr create`, `gh pr edit`, and `gh pr comment`. Published history is append-only: a rewritten branch, a push outside the prefix, or a pull request aimed at anything but the default branch or the run's own branches is refused with the supported alternative. Other `gh` commands run with the read-only token.

If a subscription usage limit stops a command started as `ai up -- <agent command>`, `ai up` waits for the provider's reset time and resumes the same session, at most five times and never for a reset more than eight days away. Interrupt it to cancel the wait. Claude Code waits by itself inside a running session.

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
