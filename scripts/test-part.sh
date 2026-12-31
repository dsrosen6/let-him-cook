#!/usr/bin/env bash
# Runs one part of the everyday tests in e2e, so that CI can have several
# machines share them. All of them are in exactly one of the parts:
#   scripts/test-part.sh 1/4
set -euo pipefail
cd "$(dirname "$0")/.."

IFS=/ read -r part parts <<<"${1:?which part, such as 1/4}"
((part >= 1 && part <= parts))
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

go test -race -c -o "$work/tests" ./e2e
cd e2e # where go test runs them, too
"$work/tests" -test.list '^(Test|Example|Fuzz)' >"$work/all"
awk -v part="$part" -v parts="$parts" 'NR % parts == part % parts' "$work/all" >"$work/mine"
echo "Part $part of $parts has $(wc -l <"$work/mine") of $(wc -l <"$work/all") tests."
test -s "$work/mine"
"$work/tests" -test.run "^($(paste -sd '|' "$work/mine"))\$" -test.parallel $(($(nproc) * 2)) -test.timeout 20m
