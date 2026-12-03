# Project Setup

Run `ai init` once from the project's checkout. The profile is stored on the host, not in the checkout, so an agent cannot change it.

```text
ai init --repository owner/name --aws-role arn:aws:iam::123456789012:role/agents --aws-region eu-west-1
```

| Flag | Effect |
|---|---|
| *(none)* | Project and model access only |
| `--repository owner/name` | The GitHub repository agents read and publish to |
| `--aws-role <arn>`, `--aws-region <region>` | The AWS role and region for read-only sessions |
| `--cache <container path>` | A cache directory that survives container replacement; repeat for several, and the list you pass replaces the earlier one |
| `--containerfile` | Creates or approves `.ai-crew/Containerfile` for project tools |
| `--checks` | Approves `.ai-crew/checks.json` ([checks](checks.md)) |

- Plain `ai init` refuses an existing profile. To change one, run `ai init` with the flags to change; settings you do not name are kept.
- `ai init` refuses a checkout that contains your home directory, overlaps host login or AI Crew state, or sits inside another profiled checkout.

## Approved files

`.ai-crew/Containerfile` and `.ai-crew/checks.json` live in the checkout, where an agent could edit them, so they take effect only once you approve them:

1. Edit the file.
2. Run `ai init --containerfile` or `ai init --checks` again; it prints the SHA-256 it approved.
3. `ai up` refuses a file whose content you have not approved.

A running task keeps what it started with. Stop its container to pick up a newly approved Containerfile.
