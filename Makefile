.PHONY: build test systemd-test prompt-test vet

build:
	CGO_ENABLED=0 go build -o cook .

# The everyday tests: no root, no GitHub App, no Claude usage. Many of them wait for
# something about half of the time, so there are two for each core.
test:
	go test -race -parallel $$(($$(nproc) * 2)) -timeout 20m ./...

# The tests of the real job unit, in an LXD container that is deleted afterwards.
systemd-test:
	scripts/systemd-tests.sh

# A trial of the prompts with real sessions. It spends Claude usage, and asks first.
prompt-test:
	@CGO_ENABLED=0 go run ./prompttest/start

vet:
	go vet ./...
	go vet -tags systemd ./...
	shellcheck scripts/*.sh
