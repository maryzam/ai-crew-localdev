#!/usr/bin/env bash
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-docs-intent.sh"
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/docs/guide"
printf '# Note\n\nChecks run on pushed commits. See [the guide](guide/use.md#2-run).\n' > "$fixture/docs/note.md"
printf '# Use\n\nAccount 123456789012 and id 3f9c0a6e1b2d4c58 are examples.\n' > "$fixture/docs/guide/use.md"
(cd "$fixture" && bash "$script")

rejects() {
	if (cd "$fixture" && bash "$script") > "$fixture/result" 2>&1; then
		printf '%s\n' "$1" >&2
		exit 1
	fi
}
for reference in 'PR 157' 'PR #120' 'see #42' 'commit 41622f6' "$(printf 'a%.0s' {1..40})" '2026-12-03'; do
	printf 'Decided in %s.\n' "$reference" > "$fixture/docs/guide/history.md"
	rejects "a doc citing '$reference' was accepted"
	grep -q 'must not cite' "$fixture/result"
done
rm "$fixture/docs/guide/history.md"
awk 'BEGIN { for (i = 0; i < 801; i++) printf "word " }' > "$fixture/docs/long.md"
rejects 'a design note over the word budget was accepted'
grep -q 'design notes stay under' "$fixture/result"
mv "$fixture/docs/long.md" "$fixture/docs/guide/long.md"
(cd "$fixture" && bash "$script")
