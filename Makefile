.PHONY: build test systemd-test vet

build:
	CGO_ENABLED=0 go build -o cook .

# The everyday tests: no root, no GitHub token, no Claude usage.
test:
	go test -race ./...

# The tests of the real job unit, in an LXD container that is deleted afterwards.
systemd-test:
	scripts/systemd-tests.sh

vet:
	go vet ./...
	go vet -tags systemd ./...
	shellcheck scripts/*.sh
