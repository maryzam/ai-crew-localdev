# Host-run project checks

An AI Crew task can ask the host to run an owner-approved check at an exact revision and read bounded evidence about it. The host executes an owner-pinned runner and returns JSON capped at 4 KiB. Runner logs, build environments and artifacts stay on the host.

AI Crew knows nothing about any particular project. Each check is a local approval in a private (0600) `checks.json` in the AI Crew configuration directory (`$XDG_CONFIG_HOME/ai-crew`, or `~/.config/ai-crew`). The file is never committed. Approve each exact revision in a separate entry, and only revisions you trust to build and test on your host.

```json
[
  {
    "repository": "owner/project",
    "name": "unit",
    "sha": "0123456789abcdef0123456789abcdef01234567",
    "checkout": "/home/owner/approved/project",
    "runner": "/home/owner/check-runners/project/run-check",
    "runner_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
    "protected_paths": ["/home/owner/check-runs/project"]
  }
]
```

`repository` must equal the task's GitHub repository. `name` is lowercase letters, digits, `-` and `_`. The `checkout` is a separate host clone held clean at `sha`. The `runner` lives in an owner-private (0700) directory outside the checkout, and its SHA-256 is pinned. `protected_paths` lists every other host path the check reads or writes, such as artifact directories and the sources of any container mounts the runner uses. Paths must exist and be absolute and canonical. Unknown fields are rejected. To revoke an approval, remove its entry.

The broker refuses a request unless the runner digest matches and no running Podman container mounts the checkout, its Git metadata, the runner directory, a protected path or the AI Crew configuration directory. `ai up` also refuses a task checkout that overlaps any of them. If the runner uses its own container, mount the runner directory read-only there; the broker cannot see inside another container engine.

## Runner contract

The broker runs the runner in the approved checkout with one of these argument lists and reads at most 4 KiB from its standard output. Each call must finish within 20 seconds, so `start` must detach long work and return a `running` reply.

| Arguments | Purpose |
|---|---|
| `start NAME SHA` | Start the check. The broker first verifies the checkout is clean at `SHA`. |
| `status NAME SHA RUN` | Report a run. |
| `excerpt NAME SHA RUN DIAGNOSTIC` | Report a run with a bounded excerpt for one named test or step in `summary`. |

The runner exits 0 and prints one JSON object. A nonzero exit, invalid JSON or oversized output is a rejected request.

```json
{"run_id": "run-42", "name": "unit", "head": "<SHA>", "clean": true, "state": "failed", "exit_code": 1, "summary": "2 of 40 tests failed", "tests": {}}
```

`name` and `head` must match the approval, `clean` must be `true`, `run_id` must match the requested run, and `state` is one of `running`, `passed`, `failed` or `error`. `tests` is optional JSON. The broker replaces approved host paths in `summary` and `tests` with `[host path]` before replying.

## Use from a task

Inside an AI Crew task container, use the full SHA and the run ID from the initial reply.

```sh
ai check unit SHA
ai check unit SHA RUN
ai check unit SHA RUN DIAGNOSTIC
```

The first command requests a check. The others read its status and a diagnostic excerpt. Treat a `passed` or `failed` result with matching identity as evidence for that revision. The CLI exits zero when it receives a valid response, including a running or failed check, so inspect `state` and `exit_code`. A CLI failure indicates a rejected request or a transport error. Repeated start requests for the same checkout, check and SHA on the running broker reuse the run while it is `running`.
