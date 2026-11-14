# User Guide

For people **running** AI Crew localdev against their own repos. Everything here assumes a pre-built release binary — you never need a source checkout.

**Start with the [User Manual](user-manual.md).** It has the 5-minute quick start, a plain-English "how it works," and the everyday commands. The rest is reference you reach for when you need it.

| Doc | What's in it |
|-----|--------------|
| [User Manual](user-manual.md) | Start here: quick start, how the broker works, everyday commands |
| [Setup](setup.md) | Install, GitHub App, `identities.json`/`policy.json`, broker service, env vars, file locations |
| [CLI Reference](cli-reference.md) | Every command and flag |
| [Running Agents with `ai`](ai.md) | The greenfield path: host setup, acceptance, `ai init`, `ai up`, publishing through the host, and evidence |
| [Agent Login](login.md) | `ai login claude` and `ai login codex`: broker-held subscription logins, generations, and their evidence |
| [Telemetry and Wire Capture](telemetry.md) | `ai logs` and `ai capture`: run evidence, usage, cache, and full request and response capture |
| [Using the Container](using-the-container.md) | What's in the image, project mode, agent login state, re-entering, driving it by hand |
| [Quality Gates](quality-gates.md) | Manifest contracts, verify-and-retry, home isolation, token and output budgets |
| [Observability](observability.md) | Raw run evidence, Phoenix, the advisory analyzer, findings ledger |
| [Security — What Protects You](security-for-users.md) | What the tool guarantees about your credentials, and what it does not |
| [Troubleshooting](troubleshooting.md) | Symptom → fix |

Building the tool or contributing to it? That is a different audience — see the [design docs](../design/README.md).
