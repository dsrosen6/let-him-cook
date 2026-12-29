#!/usr/bin/env bash
# Runs the tests whose names match, and fails unless each of them ran and passed. go
# test itself is content when one was skipped, or when there is none.
#   scripts/all-passed.sh '^TestSome' PACKAGE [FLAG...]
set -euo pipefail
cd "$(dirname "$0")/.."

fail() {
	echo "tests: $*" >&2
	exit 1
}

pattern=$1 package=$2
shift 2
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

go test "$@" -list "$pattern" "$package" >"$work/list"
grep '^Test' "$work/list" >"$work/names" || fail "no test matches $pattern"
go test "$@" -count=1 -v -run "$pattern" "$package" | tee "$work/said" ||
	fail "they failed"
if grep -q -- '--- SKIP' "$work/said"; then
	fail "a test was skipped, and that isn't a pass"
fi
while read -r name; do
	grep -q -- "^--- PASS: $name " "$work/said" || fail "$name didn't run to its end"
done <"$work/names"
echo "All $(wc -l <"$work/names") tests ran and passed."
