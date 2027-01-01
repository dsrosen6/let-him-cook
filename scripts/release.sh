#!/usr/bin/env bash
# Builds a release and publishes it. The release workflow runs it; only build and
# dry-run are meant to be typed.
#
#   release.sh build [TAG]   builds the downloads and their checksums into dist
#   release.sh dry-run       shows what publish would do, and changes nothing
#   release.sh publish TAG   publishes dist, then moves the release branch
#
# The version is the one in the plugin's manifest, and TAG has to match it.
set -euo pipefail
cd "$(dirname "$0")/.."

fail() {
	echo "release: $*" >&2
	exit 1
}

manifest=.claude-plugin/plugin.json
version=$(jq -er .version "plugin/$manifest")
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] ||
	fail "the version in plugin/$manifest is $version. Write it as three numbers, such as 1.2.3."

check_tag() {
	[ "$1" = "v$version" ] ||
		fail "the tag is $1, but plugin/$manifest has version $version. Change the version there, or tag v$version."
}

build() {
	rm -rf dist
	mkdir dist
	for arch in amd64 arm64; do
		CGO_ENABLED=0 GOOS=linux GOARCH=$arch \
			go build -trimpath -ldflags='-s -w' -o "dist/cook-linux-$arch" .
	done
	(cd dist && sha256sum cook-linux-* >checksums.txt)
	cat dist/checksums.txt
}

# prepare makes the next commit of the release branch, without pushing it. The
# branch holds the plugin alone. GitHub refuses a push from a workflow that
# changes workflow files, so the whole repo couldn't go there, and nobody who
# installs the plugin needs the rest.
prepare() {
	(cd dist && sha256sum --check --strict --quiet checksums.txt) || fail "dist doesn't match its checksums"

	export GIT_INDEX_FILE=$work/index
	git read-tree HEAD:plugin
	git update-index --add \
		--cacheinfo "100644,$(git rev-parse HEAD:LICENSE),LICENSE" \
		--cacheinfo "100644,$(git hash-object -w dist/checksums.txt),checksums.txt"
	tree=$(git write-tree)
	unset GIT_INDEX_FILE

	before=$(git ls-remote origin refs/heads/release | cut -f1)
	if [ -n "$before" ]; then
		git fetch --quiet --depth=1 origin "$before"
		released=$(git show "$before:$manifest" | jq -er .version)
		if [ "$released" = "$version" ]; then
			if [ "$(git rev-parse "$before^{tree}")" != "$tree" ]; then
				[ "$1" = dry-run ] ||
					fail "the release branch already has another build of version $version"
				# Between two releases, that is so for every change.
				echo "Version $version is already published, so there is nothing to show. For a new release, raise the version in plugin/$manifest."
				exit 0
			fi
			next=$before
			return
		fi
		[ "$(printf '%s\n' "$released" "$version" | sort -V | tail -n 1)" = "$version" ] ||
			fail "the release branch has version $released, which is newer than $version"
	fi
	next=$(git commit-tree "$tree" ${before:+-p "$before"} \
		-m "chore: release v$version" -m "Built from $(git rev-parse HEAD).")
}

# publish can run again after it failed halfway. The release stays a draft until
# both downloads are there, and the branch moves only once the published files
# match the checksums that go into the plugin.
publish() {
	local tag=$1 draft
	if ! draft=$(gh release view "$tag" --json isDraft --jq .isDraft); then
		gh release create "$tag" --verify-tag --draft --title "$tag" --generate-notes
		draft=true
	fi
	if [ "$draft" = true ]; then
		gh release upload "$tag" dist/cook-linux-* --clobber
		gh release edit "$tag" --draft=false
	fi

	mkdir "$work/published"
	gh release download "$tag" --dir "$work/published"
	(cd "$work/published" && sha256sum --check --strict "$OLDPWD/dist/checksums.txt") ||
		fail "the published downloads don't match, so the release branch stays where it is"

	git push origin "$next:refs/heads/release"
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

case "${1-} $#" in
"build 1") build ;;
"build 2")
	check_tag "$2"
	build
	;;
"dry-run 1")
	prepare dry-run
	echo "Would publish v$version with:"
	(cd dist && ls -l cook-linux-*)
	echo
	echo "Would then move the release branch from ${before:-nothing} to:"
	git show --format='%B' --no-patch "$next"
	git ls-tree -r --name-only "$next"
	echo
	echo "With these checksums in the plugin:"
	git show "$next:checksums.txt"
	;;
"publish 2")
	check_tag "$2"
	prepare publish
	publish "$2"
	;;
*) fail "usage: release.sh build [TAG] | dry-run | publish TAG" ;;
esac
