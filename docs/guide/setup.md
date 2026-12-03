# Host Setup

Do this once per machine. Steps 3 and 4 are needed only if agents should use GitHub or AWS.

| Step | Do | Details |
|---|---|---|
| 1. Install | Linux, rootless Podman, Git 2.46 or newer and Go, then `make install` | |
| 2. Log in | `ai login claude`, `ai login codex`, or both, in an interactive terminal | [Agent login](login.md) |
| 3. GitHub | Create and install a GitHub App | [Below](#github-app) |
| 4. AWS | Create a role for agents | [Below](#aws-role) |
| 5. Accept | `make v0-acceptance` | [Below](#accept-the-agents) |

## GitHub App

Create a GitHub App you own, install it on the repositories agents will work on, and download its private key.

| Repository permission | Access |
|---|---|
| Contents | Read and write |
| Pull requests | Read and write |
| Metadata | Read |
| Workflows | **None**, so GitHub rejects any agent push that changes workflow files |

Point the broker at it in `${XDG_CONFIG_HOME:-~/.config}/ai-crew/github-app.json`, readable only by you:

```json
{"app_id": "123456", "private_key": "/home/you/.config/ai-crew/github-app.pem"}
```

## AWS role

- The host needs the `aws` CLI, signed in as someone who may assume the role.
- The role's trust policy must allow your host identity both `sts:AssumeRole` and `sts:SetSourceIdentity`; every session carries the run ID as its source identity.
- The role's permissions are the most a session can have. Each session is further limited to `ReadOnlyAccess` and cannot assume other roles.
- Turn off `cli_history` for the profile the broker uses; otherwise the AWS CLI stores each session's keys on disk.

## Accept the agents

`ai up` launches an agent only after it passes a live check on this host with the pinned CLI version. Stop any running broker first so the check covers your current build (`pkill -f 'ai broker'`; live runs reconnect on their next `ai up`), then run `make v0-acceptance`. Run it again after every pinned CLI version change.

It prints one line per proof: `passed`, `FAILED` or `not run`. An agent becomes supported only when its required proofs pass in this run; a proof that did not run never counts as passed.

| Exit code | Meaning |
|---|---|
| 0 | Every proof passed |
| 1 | A proof failed |
| 3 | None failed, but some did not run (for example, login refresh when the login never needed refreshing) |

GitHub and AWS proofs run only when you name a sandbox, and their results never affect model support:

| Variable | Value |
|---|---|
| `AI_CREW_ACCEPTANCE_REPOSITORY` | `owner/name` of a sandbox repository with the App installed; each run leaves one branch under `ai/acceptance-github/` and one draft pull request |
| `AI_CREW_ACCEPTANCE_AWS_ROLE` | ARN of a sandbox role the host may assume; nothing is created in the account |
| `AI_CREW_ACCEPTANCE_AWS_PROFILE` | Host AWS CLI profile, when not the default |
| `AI_CREW_ACCEPTANCE_AWS_REGION` | Region; `us-east-1` when unset |
