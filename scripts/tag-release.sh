#!/usr/bin/env bash
# Tests the newest commit of main on the scratch repo, and pushes its version tag only
# if that passes. The tag starts the release workflow, which runs all other tests and
# publishes only if they pass too.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() {
	echo "release: $*" >&2
	echo "No tag was made." >&2
	exit 1
}

unchanged() {
	[ -z "$(git status --porcelain)" ] && [ "$(git rev-parse HEAD)" = "$commit" ]
}

git fetch --quiet origin main
commit=$(git rev-parse FETCH_HEAD)
unchanged || fail "a release is made from the newest commit of main on GitHub, without local changes; run: git switch --detach $commit"
version=$(jq -er .version plugin/.claude-plugin/plugin.json)
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "the version in plugin/.claude-plugin/plugin.json is $version, and has to be three numbers"
tag=v$version
exists=$(git ls-remote origin "refs/tags/$tag")
[ -z "$exists" ] || fail "$tag is on GitHub already; raise the version in plugin/.claude-plugin/plugin.json"

releases=$(gh release list --exclude-drafts --limit 1000 --json tagName --jq '.[].tagName')
last=$(sort -V <<<"$releases" | tail -n 1)
if [ -n "$last" ]; then
	[ "$(printf '%s\n' "$last" "$tag" | sort -V | tail -n 1)" = "$tag" ] || fail "$last is released already, and is newer than $tag"
	git fetch --quiet --no-tags origin "refs/tags/$last"
	# The prompts, and the default models as the prompt test has them.
	changed=$(git diff --name-only FETCH_HEAD "$commit" -- internal/prompt internal/prompttest/jot/.claude)
fi
ci=$(gh run list --workflow ci.yml --commit "$commit" --event push --limit 1 --json status,conclusion \
	--jq 'if length == 0 then "none" elif .[0].status == "completed" then .[0].conclusion else .[0].status end')
weekly=$(gh api 'repos/{owner}/{repo}/actions/workflows/ci.yml' --jq .state)

echo "Release $tag from commit $(git log -1 --format='%h, %s' "$commit")"
echo
question="Go on?"
if [ -z "$last" ]; then
	echo "Prompts: there is no release to compare them with."
	question="Did somebody read a prompt test of these prompts and find them good?"
elif [ -n "$changed" ]; then
	echo "Prompts: CHANGED since $last:"
	while read -r file; do echo "  $file"; done <<<"$changed"
	question="Did somebody read a prompt test of these prompts and find them good?"
else
	echo "Prompts: unchanged since $last."
fi
[ "$question" = "Go on?" ] || echo "  If not, run make prompt-test first. It spends Claude usage."

if [ "$weekly" = active ]; then
	echo "Weekly runs with the newest Claude Code: on."
else
	echo "Weekly runs with the newest Claude Code: OFF ($weekly). Turn them on with: gh workflow enable ci.yml"
fi

case $ci in
success) echo "GitHub's checks of this commit: passed." ;;
none | queued | in_progress | waiting | pending | requested) echo "GitHub's checks of this commit: NOT DONE ($ci)." ;;
*) fail "GitHub's checks of this commit ended with: $ci" ;;
esac

not_tested() {
	echo "NOT tested on this server:"
	echo "  the everyday tests, the real job unit with systemd, and the downloads"
	echo "  an update from the release before, an undo, and job files of earlier releases"
	echo "GitHub tests them after the tag is pushed, and publishes nothing if one fails."
}

echo
echo "Tested now: cook on the scratch repo."
not_tested
echo
read -r -p "$question [y/N] " answer || true
[[ $answer =~ ^[Yy]$ ]] || fail "nothing was started"

scripts/scratch-tests.sh || fail "the tests on the scratch repo didn't pass"
unchanged || fail "the files here changed during the tests, so they don't say anything about commit $commit"

# Straight to GitHub, so a refused push leaves no tag here either.
git push --quiet origin "$commit:refs/tags/$tag" || fail "GitHub didn't take the tag"
echo
echo "The tests on the scratch repo passed, and $tag is on GitHub."
not_tested
echo "Follow it: gh run list --workflow release.yml"
