#!/usr/bin/env bash
set -euo pipefail

source_list=$(find cmd/ai internal/product \( -type f -o -type l \) -name '*.go' ! -name '*_test.go')
if [ -z "$source_list" ]; then
	printf '%s\n' 'production Go budget: no sources found' >&2
	exit 1
fi
mapfile -t sources <<< "$source_list"
awk -v budget=12500 '
FNR == 1 {
	split(FILENAME, path, "/")
	package = path[1] == "cmd" ? "cmd/ai" : "internal/product/" path[3]
}
{ lines[package]++ }
END {
	for (package in lines) printf "%5d %s\n", lines[package], package
	printf "%5d total / %d budget\n", NR, budget
	if (NR > budget) {
		print "production Go budget exceeded; simplify or obtain an explicit budget decision" > "/dev/stderr"
		exit 1
	}
}' "${sources[@]}" | sort -nr
