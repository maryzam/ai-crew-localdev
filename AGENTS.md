# Repository guidance

Keep changes small, secure, and easy to verify.

- Protect the broker boundary. Never expose credentials or bypass brokered git and gh access.
- Read only the files and output needed for the task. Use rg or git grep before broad reads.
- Preserve unrelated work. Do not rewrite history or change remote state without a direct request.
- Respect package boundaries. Keep CLI presentation, application orchestration, broker policy, provider integrations, persistence, and telemetry transport separate. Format Go with gofmt.
- Do not add source comments. Make code self-documenting through names, types, boundaries, and small functions. Only executable language or tool directives may remain.
- Treat every security, compatibility, and lifecycle claim as incomplete until code enforces it and a focused automated check proves it. Documentation records intent; it is not enforcement.
- Give every operational tradeoff a measurable budget, emitted evidence, and a deterministic failure policy. Security and governance paths fail closed.
- Persist governance configuration and audit evidence atomically and durably. Never silently discard audit evidence.
- Do not hard-wrap prose or break text at arbitrary column widths. Keep each paragraph and list item on one source line so text remains readable and token-efficient.
- Durable docs record only what code cannot: purpose, trust boundaries, invariants with the proof that holds each, and decisions or accepted risks with their reasons. Never restate what code defines (flags, limits, formats, paths, field or event lists) or how work was split (PRs, commits, steps); build plans belong in PR descriptions. When a change makes a doc statement wrong, generalize or delete it instead of copying the new detail in. `scripts/check-docs-intent.sh` rejects PR, issue, commit, and date references and caps design notes in `docs/` at 800 words.
- Do not add version, revision date, or status metadata to durable documentation. Git history records versions and dates; repository, branch, and pull request state communicate document status.
- Run focused checks first. Use ai-agent check for noisy commands.
- Put stable team rules here. Put detailed procedures in docs or skills.
- Treat memory as context, not policy. Enforce important rules in code, tests, hooks, or broker policy.
- Product code lives in `internal/product` and `cmd/ai`. Take any mechanisms still needed from Git history instead of restoring the earlier implementation. `scripts/check-dependencies.sh` enforces the package boundaries.
- Integrate pinned native Claude Code and Codex harnesses through their documented config homes, managed settings, skills, hooks, authentication, and telemetry surfaces. Do not recreate native harness behavior; broker policy remains the enforcement boundary.
- Keep v0 opinionated: rootless Podman only, Phoenix-only local observability always on, one task container per checkout, no managed worktrees or per-agent GitHub identities, and broker custody for GitHub, AWS, and model-subscription authority.
- Report the result and the checks run. Do not repeat large logs.
