# AI Crew localdev

A local environment for running native coding agents with broker-held credentials and local evidence.

`ai up` starts unmodified Claude Code or Codex in a rootless Podman container with your checkout and dedicated home and cache volumes. Long-lived authority stays on the host with a broker: model subscription logins, the GitHub App key, and AWS credentials never enter the task container. The broker provides short-lived read-only access, performs supported GitHub writes, audits decisions before acting, and stores native telemetry with counters for refused or lost data. Other network egress is open.

## Quick start

Linux, rootless Podman, Git 2.46 or newer, and Go are required.

```bash
git clone https://github.com/maryzam/ai-crew-localdev.git
cd ai-crew-localdev
make install

ai login claude
make v0-acceptance

cd ~/code/my-project
ai init
ai up -- claude
```

The full path, including GitHub and AWS setup, is in [host setup](docs/guide/setup.md); daily use is in [running agents](docs/guide/ai.md).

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
- Design notes: [check containers](docs/check-containers.md), [telemetry collection](docs/telemetry-collection.md) and [raw body capture](docs/spikes/raw-body-capture.md): why checks and evidence work the way they do.

## Development

```bash
make verify-code
make up-check
make product-telemetry-check
```

Repository rules for contributors and agents are in [AGENTS.md](AGENTS.md).
