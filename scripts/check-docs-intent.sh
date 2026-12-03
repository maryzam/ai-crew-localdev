#!/usr/bin/env bash
set -euo pipefail

design_note_words=800
history_reference='(\bPR ?#?[0-9]+\b|(^|[^[:alnum:]_/&])#[0-9]+\b|\b[0-9a-f]{40}\b|\bcommit [0-9a-f]{7,40}\b|\b20[0-9]{2}-[01][0-9]-[0-3][0-9]\b)'

mapfile -t docs < <(find docs -type f -name '*.md' 2>/dev/null; [ -f README.md ] && echo README.md)
failed=0
if [ "${#docs[@]}" -gt 0 ] && grep -nPH "$history_reference" "${docs[@]}" >&2; then
	printf '%s\n' 'docs must not cite PRs, issues, commits, or dates; git history and the code are the source of truth' >&2
	failed=1
fi
for note in docs/*.md; do
	[ -f "$note" ] || continue
	words=$(wc -w < "$note")
	if [ "$words" -gt "$design_note_words" ]; then
		printf '%s has %d words; design notes stay under %d and record intent, not what the code defines\n' "$note" "$words" "$design_note_words" >&2
		failed=1
	fi
done
exit "$failed"
