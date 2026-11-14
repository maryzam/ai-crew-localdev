# AI Crew localdev

A secure local environment for running native coding agents. It is not another coding-agent harness.

`ai up` starts unmodified Claude Code or Codex in a rootless Podman container that mounts only your project. The agent works there freely. Long-lived authority stays on the host with a broker: model subscription logins, the GitHub App key, and AWS credentials never enter the container. The broker hands out short-lived read-only access, performs the few supported GitHub writes itself, records every decision before acting, and stores everything the CLIs emit as local evidence.

## Quick start

Linux, rootless Podman, Git 2.46 or newer, and Go are required.

```bash
git clone https://github.com/maryzam/ai-crew-localdev.git
cd ai-crew-localdev
make install

ai login claude          # or: ai login codex
make v0-acceptance       # accepts the logged-in agents on this host

cd ~/code/my-project
ai init
ai up -- claude
```

The full path, including GitHub and AWS setup, is in [Running Agents with `ai`](docs/guide/ai.md).

## Commands

```text
ai init                              create or update this checkout's profile
ai login <claude|codex>              create a broker-held subscription login
ai up [--task <label>] [-- <command>]  start or attach to this checkout's task container
ai logs [run-id]                     show a run's stored telemetry, usage, and any loss
ai capture status|on|off|export      control and read full request and response capture
```

## Documentation

- [User guide](docs/guide/README.md): running agents, logins, and evidence.
- [Pivot proposal](pivot_proposal.md): the design, its accepted risks, and the proofs it must pass.
- [Native telemetry spike](docs/spikes/native-telemetry.md) and [raw body capture spike](docs/spikes/raw-body-capture.md): what the pinned CLIs emit and why evidence is collected the way it is.

## Development

```bash
make verify-code         # build, boundary checks, race tests, vet, lint
make up-check            # the genuine pinned CLIs through ai up, with scripted providers
make telemetry-check     # telemetry and wire capture against the genuine CLIs
```

Repository rules for contributors and agents are in [AGENTS.md](AGENTS.md).
