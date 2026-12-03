#!/usr/bin/env bash
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-go-budget.sh"
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
mkdir -p "$fixture/cmd/ai" "$fixture/internal/product/demo"
awk 'BEGIN { print "package main"; for (i = 1; i < 12500; i++) print "" }' > "$fixture/cmd/ai/main.go"
awk 'BEGIN { for (i = 0; i < 13000; i++) print "" }' > "$fixture/internal/product/demo/ignored_test.go"
(cd "$fixture" && bash "$script") > "$fixture/result"
printf '\n' >> "$fixture/cmd/ai/main.go"
if (cd "$fixture" && bash "$script") > "$fixture/result" 2>&1; then
	printf '%s\n' 'a production source above the budget was accepted' >&2
	exit 1
fi
grep -q 'production Go budget exceeded' "$fixture/result"
mv "$fixture/cmd/ai/main.go" "$fixture/internal/product/demo/demo.go"
printf 'package main\n' > "$fixture/cmd/ai/main.go"
printf 'demo/\n' > "$fixture/.ignore"
if (cd "$fixture" && bash "$script") > "$fixture/result" 2>&1; then
	printf '%s\n' 'ignored production sources bypassed the budget' >&2
	exit 1
fi
grep -q 'production Go budget exceeded' "$fixture/result"
