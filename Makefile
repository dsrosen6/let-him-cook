.PHONY: build test systemd-test scratch-test prompt-test release vet

build:
	CGO_ENABLED=0 go build -o cook .

# The everyday tests: no root, no GitHub App, no Claude usage. Many of them wait for
# something about half of the time, so there are two for each core.
test:
	go test -race -parallel $$(($$(nproc) * 2)) -timeout 20m ./...

# The tests of the real job unit, in an LXD container that is deleted afterwards.
systemd-test:
	scripts/systemd-tests.sh

# The GitHub tests on the real GitHub, in a private scratch repo that they empty.
scratch-test:
	scripts/scratch-tests.sh

# A trial of the prompts with real sessions. It spends Claude usage, and asks first.
prompt-test:
	@CGO_ENABLED=0 go run ./internal/prompttest/start

# Runs scratch-test on the newest commit of main, and pushes its version tag if it passes.
# The tag has GitHub publish the release.
release:
	scripts/tag-release.sh

vet:
	go vet ./...
	go vet -tags systemd ./...
	shellcheck scripts/*.sh
