# Host-run project checks

An AI Crew task can request an approved project check from its run socket. The host executes the named runner and returns JSON capped at 4 KiB. An owner can inspect the original runner logs on the host.

Enable the OKBRO JPEG XL check by placing a private (0600) `checks.json` in the AI Crew configuration directory (`$XDG_CONFIG_HOME/ai-crew`, or `~/.config/ai-crew`). Approve each exact revision in a separate entry. Use only revisions you trust to build and test in the owner’s Docker environment.

```json
[
  {
    "repository": "gibapiu/okbro",
    "name": "jxl",
    "sha": "0123456789abcdef0123456789abcdef01234567",
    "checkout": "/home/owner/krita-revive-env/persistent/wt-approved",
    "runner": "/home/owner/approved-runner/okbro-check",
    "runner_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
    "artifacts": "/home/owner/krita-revive-env/persistent/runs/okbro-check"
  }
]
```

Paths must already exist and be absolute and canonical. Install the trusted runner and its required sibling tools in a separate owner-private directory. Set the directory and runner executable to mode 0700, record the runner executable’s SHA-256, and mount the directory read-only into Docker outside the writable persistent tree. Keep the approved checkout and Git metadata and all Docker runner mounts separate from the checkout mounted in the task container. Docker must be available to inspect these mounts when starting tasks with check approvals enabled. Use a separate clone if Git metadata for a linked worktree would be under a task mount. Set up the existing `krita-revive-env` mount and runner on the host as documented in OKBRO. The clean host checkout must be at the approved SHA. To revoke approval, remove its entry.

Inside an AI Crew task container, use the full SHA and the run ID from the initial reply.

```sh
ai check jxl SHA
ai check jxl SHA RUN
ai check jxl SHA RUN libs-ui-TestOkLabExport
```

The first command requests a check. The others read its status and a diagnostic for a named test or step. Status and diagnostic reads keep the source log on the host. A result reports its run ID, revision, selection, state and exit code. Treat a terminal result with matching identity as evidence for that revision. The CLI exits zero when it receives a valid response, including a pending or failed check. Inspect the JSON state and exit code for the check outcome. A CLI failure indicates a rejected request or a transport error. Repeated launch requests for the same checkout, check and SHA on the running broker reuse the ID while the check is in flight.
