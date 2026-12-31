#!/usr/bin/env bash
# Tests this version against the releases before it: reading the job files that each
# has saved, and an update from the last one and back. The release workflow runs it on a
# machine that is thrown away. Needs gh, and COOK_THROWAWAY_MACHINE=yes for the update.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() {
	echo "earlier releases: $*" >&2
	exit 1
}

tag=v$(jq -er .version plugin/.claude-plugin/plugin.json)
releases=$(gh release list --exclude-drafts --limit 1000 --json tagName --jq '.[].tagName')
earlier=$(grep -vxF "$tag" <<<"$releases" | sort -V || true)
if [ -z "$earlier" ]; then
	echo "::notice::There is no release before $tag, so there is nothing to compare with: no update, no undo and no older job files were tested."
	exit 0
fi

while read -r release; do
	git fetch --quiet --no-tags --depth=1 origin "+refs/tags/$release:refs/tags/$release"
done <<<"$earlier"
COOK_EARLIER_RELEASES=$(tr '\n' ' ' <<<"$earlier")
export COOK_EARLIER_RELEASES
scripts/all-passed.sh '^TestReadJobFilesOfEarlierReleases$' ./internal/job

# These tests get the downloads of the release before, and skip themselves without them,
# as in ci.yml.
last=$(tail -n 1 <<<"$earlier")
COOK_RELEASE_BEFORE=$(mktemp -d)
export COOK_RELEASE_BEFORE
trap 'rm -rf "$COOK_RELEASE_BEFORE"' EXIT
gh release download "$last" --dir "$COOK_RELEASE_BEFORE"
chmod 755 "$COOK_RELEASE_BEFORE" "$COOK_RELEASE_BEFORE"/*
scripts/all-passed.sh '^TestSystemdUpdateFromARelease' ./e2e -tags systemd ||
	fail "the update from $last and the undo weren't shown to work"
