#!/usr/bin/env bash
# Runs the tests of the real job unit in an LXD container that is deleted
# afterwards. Nothing on this machine's own systemd is touched. Needs LXD, an
# account in the lxd group, Go, and Claude Code, which gets no login. Arguments go
# to the test program, such as -test.run TestSystemdAttack. $COOK_RELEASE_BEFORE can name
# a folder with the downloads of a release, for the tests of an update from it.
set -euo pipefail
cd "$(dirname "$0")/.."

image=${COOK_TEST_IMAGE:-ubuntu:26.04}
claude=$(readlink -f "$(command -v claude)")
container=let-him-cook-tests-$$
work=$(mktemp -d)
cleanup() {
	rm -rf "$work"
	lxc delete --force "$container" >/dev/null 2>&1 || true
}
trap cleanup EXIT

# The container and the test program don't wait for each other.
CGO_ENABLED=0 go test -c -tags systemd -o "$work/tests" ./e2e &
build=$!
lxc launch "$image" "$container" --ephemeral </dev/null
wait "$build"

lxc file push --mode 0755 "$work/tests" "$container/opt/tests"
lxc file push --mode 0755 "$claude" "$container/usr/local/bin/claude"
# As much of Go as downloading a module takes.
goroot=$(go env GOROOT)
lxc exec "$container" -- mkdir -p /opt/go/bin /opt/go/pkg/tool
lxc file push --mode 0755 "$goroot/bin/go" "$container/opt/go/bin/go"
lxc file push --mode 0644 "$goroot/go.env" "$container/opt/go/go.env"
lxc exec "$container" -- sh -euc '
	until [ -S /run/dbus/system_bus_socket ]; do sleep 0.2; done
	timeout 60 sh -c "until getent hosts github.com >/dev/null; do sleep 0.2; done"
	useradd --create-home --shell /bin/bash maintainer
	echo "maintainer ALL=(ALL) NOPASSWD: ALL" >/etc/sudoers.d/maintainer'
before=()
if [ -n "${COOK_RELEASE_BEFORE:-}" ]; then
	lxc exec "$container" -- mkdir /opt/before
	lxc file push --mode 0755 "$COOK_RELEASE_BEFORE"/* "$container/opt/before/"
	before=(COOK_RELEASE_BEFORE=/opt/before)
fi
lxc exec "$container" -- sudo -iu maintainer \
	env "${before[@]}" COOK_THROWAWAY_MACHINE=yes /opt/tests -test.v "$@"
