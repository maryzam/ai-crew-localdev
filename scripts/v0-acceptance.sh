#!/usr/bin/env bash
set -uo pipefail

command -v podman >/dev/null || { echo "podman is required" >&2; exit 1; }

go test -tags acceptance -count=1 -timeout 60m -v ./test/acceptance 2>&1 | tee /dev/stderr | awk '
/^ *--- (PASS|FAIL|SKIP): / {
	result = ($2 == "SKIP:") ? "not run" : (($2 == "PASS:") ? "passed" : "FAILED")
	lines[++count] = sprintf("  %-8s %s", result, $3)
}
END {
	print ""
	print "v0 live acceptance:"
	for (i = 1; i <= count; i++) print lines[i]
}'
exit "${PIPESTATUS[0]}"
