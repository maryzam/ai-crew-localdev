#!/usr/bin/env bash
set -euo pipefail

source_list=$(rg --files --hidden --no-ignore cmd/ai internal/product -g '*.go' -g '!**/*_test.go')
mapfile -t sources <<< "$source_list"
if [ "${#sources[@]}" -eq 0 ]; then
	printf '%s\n' 'production Go budget: no sources found' >&2
	exit 1
fi
awk -v budget=11000 '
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
