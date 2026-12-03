# Running Agents with `ai`

`ai` runs the unmodified Claude Code or Codex CLI in a rootless Podman container, one per checkout. A broker on the host holds every credential, performs every privileged action, and writes each one to the run's audit first.

```text
  task container                         host
 ┌──────────────────────┐  run socket  ┌──────────────────────┐
 │ claude / codex       │ ───────────► │ broker               │ ──► model provider (your login)
 │ your checkout        │              │ audit · telemetry    │ ──► GitHub App · AWS role
 └──────────────────────┘              └──────────────────────┘
```

First time on this machine: [host setup](setup.md). First time in a project: [project setup](project.md).

## Daily commands

| Command | What it does |
|---|---|
| `ai up` | Opens a shell in the task container |
| `ai up -- claude` | Starts Claude Code interactively |
| `ai up --task fix-login -- codex exec "Fix the login test"` | Starts a named task with Codex |
| `ai logs [run-id]` | Shows what a run stored, its usage and any loss ([telemetry](telemetry.md)) |
| `ai capture status\|on\|off\|export` | Controls full request and response capture ([telemetry](telemetry.md)) |
| `ai check run <name> [head]` | Runs one of the project's approved checks on a pushed commit, or reads its result ([checks](checks.md)) |

## What the agent can reach

| Access | How |
|---|---|
| Model | A placeholder credential; the broker swaps in your login, which never enters the container |
| GitHub read | A short-lived read-only token for the project's repository |
| GitHub write | `git push origin HEAD:ai/<task>/<name>` and `gh pr create`, `edit`, `comment`, performed by the host for that branch and its draft pull request only; history is append-only |
| AWS | A 15-minute read-only session for the project's role |
| Other network | Open; the container connects directly, without your host's proxy variables |
| Host Podman settings | Ignored: `containers.conf`, its overrides, `CONTAINER_HOST` and `mounts.conf` cannot add environment variables, volumes or a remote engine to task containers or image builds |

## Task containers

- One container runs per checkout. The same `--task` attaches to it; use another clone or worktree for a second task.
- To pick up a changed Containerfile or a new `ai` build, stop the container (`podman ps --filter name=ai-crew-`, then `podman stop <name>`). The next `ai up` replaces it and starts a new run.
- CLI settings, session history and declared caches survive replacement. Resume with `claude --continue` or `codex exec resume --last`.
- When a usage limit stops `ai up -- <agent command>`, `ai up` waits for the provider's reset and resumes the same session, up to five times. Interrupt it to cancel. For Codex, put the prompt last.

## When something fails

| Symptom | What to do |
|---|---|
| `no supported agent` | Run `ai login <agent>`, then [accept it](setup.md#accept-the-agents) |
| `already runs for this checkout` | Attach with the same `--task`, or use another clone or worktree |
| `was started without AI Crew's isolation` | The container predates `ai up` ignoring host Podman settings; run the `podman stop` command shown, and the next `ai up` replaces it |
| `refusing to build: the host proxy variable` | Builds pass proxy variables to build steps, so a proxy URL with a user name or password is refused; point the named variable at a proxy without credentials, or unset it |
| `start task container with Podman's containers.conf ignored` | A runtime or network setting made only in `containers.conf` is not applied to task containers; set it another way |
| `refusing to start` | Evidence storage is full ([limits](telemetry.md#limits-and-failures)); free space or end other runs |
| Agent says its host login is unavailable | Run `ai login <agent>` again and start a new run |
| `GitHub access failed on the host` or `AWS access failed on the host` | Read the reason in the run's `audit.jsonl`; usually a missing `github-app.json`, an App not installed on the repository, or a role trust policy without `sts:SetSourceIdentity` |
| Nothing in Phoenix | `ai logs` shows what is unsent; the broker log says why |
| The run socket stopped answering | The broker exited; the next `ai up` restarts it and reconnects the run |

The broker's own log is `${XDG_DATA_HOME:-~/.local/share}/ai-crew/broker/broker.log`.

## What is not protected

- Network egress from the container is open, so project content can leave it.
- A compromised agent can spend subscription quota while its run is live, and use its GitHub token and AWS session until they expire.
- CI triggered by `ai/**` pushes runs agent-written code with whatever your workflows grant. Keep deployment secrets and self-hosted runners away from those workflows.
