#!/usr/bin/env bash
# Runs the GitHub tests on the real GitHub, in a private scratch repo. They close every
# issue and pull request there, delete its branches and overwrite main, before and
# after each test. A repo without the topic let-him-cook-scratch is left alone.
#
# It reads the name of the repo and a person's token for it from a file outside this
# repo, and works as the GitHub App that cook has on this server.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() {
	echo "scratch tests: $*" >&2
	exit 1
}

config=${COOK_SCRATCH_FILE:-$HOME/.config/let-him-cook/scratch.json}
app=$HOME/.local/state/let-him-cook/github-app.json
[ -f "$config" ] || fail "there is no $config; README.md says how to make a scratch repo and what goes in there"
[ -f "$app" ] || fail "cook has no GitHub App on this server; enter one with: cook app"
[[ $(stat -Lc %a "$config") =~ 00$ ]] || fail "other accounts can read the token; run: chmod 600 $config"
COOK_SCRATCH_REPO=$(jq -er .repo "$config") || fail "$config has no repo"
COOK_SCRATCH_TOKEN=$(jq -er .token "$config") || fail "$config has no token"
[[ $COOK_SCRATCH_REPO =~ ^[A-Za-z0-9._-]+/[A-Za-z0-9._-]+$ ]] || fail "repo in $config isn't a name such as owner/repo"
export COOK_SCRATCH_REPO COOK_SCRATCH_TOKEN COOK_SCRATCH_APP=$app

# Two at once would sweep away each other's work.
exec {lock}<"$config"
flock --nonblock "$lock" || fail "they are running already"

echo "Testing on $COOK_SCRATCH_REPO."
scripts/all-passed.sh '^TestOnGitHub' ./e2e -timeout 30m
