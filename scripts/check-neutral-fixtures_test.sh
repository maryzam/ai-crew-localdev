#!/usr/bin/env bash
set -euo pipefail

script="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)/check-neutral-fixtures.sh"
real_git=$(command -v git)
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
git init -q "$fixture"
printf 'github:repo:example-owner/example-repo\n' > "$fixture/demo_test.go"
git -C "$fixture" add .
(cd "$fixture" && bash "$script")
printf 'github:repo:private-company/production\n' > "$fixture/demo_test.go"
if (cd "$fixture" && bash "$script") > "$fixture/result" 2>&1; then
	printf '%s\n' 'non-neutral fixture passed the check' >&2
	exit 1
fi
grep -q 'non-neutral GitHub repository resource' "$fixture/result"
printf 'github:repo:example-owner/example-repo\n' > "$fixture/demo_test.go"
mkdir "$fixture/bin"
printf '#!/usr/bin/env bash\nif [ "$1" = grep ]; then exit 2; fi\nexec "$FIXTURE_REAL_GIT" "$@"\n' > "$fixture/bin/git"
chmod +x "$fixture/bin/git"
if (cd "$fixture" && PATH="$fixture/bin:$PATH" FIXTURE_REAL_GIT="$real_git" bash "$script") > "$fixture/result" 2>&1; then
	printf '%s\n' 'fixture scan failure passed the check' >&2
	exit 1
fi
grep -q 'git grep failed with status 2' "$fixture/result"
