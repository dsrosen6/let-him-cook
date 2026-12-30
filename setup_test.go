package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Setup tries a repo's checks with a script, before there is a cook on the server. What it
// says about them has to hold in the job unit.
func TestSetupTriesChecksLikeTheJobUnit(t *testing.T) {
	t.Parallel()
	origin := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		said, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", origin}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v\n%s", args, err, said)
		}
		return string(said)
	}
	git("init", "--quiet", "--initial-branch=trunk")
	git("-c", "user.name=a", "-c", "user.email=a@example.com", "commit", "--quiet", "--allow-empty", "--message=first")
	before := git("for-each-ref") + git("status", "--porcelain", "--ignored")

	folder := t.TempDir()
	try := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "plugin/skills/setup/try-checks.py", append([]string{folder}, args...)...)
		cmd.Env = append(os.Environ(), "OF_THE_MAINTAINER=secret")
		said, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, said)
		}
		return string(said)
	}

	said := try("--clone", origin, "--branch", "trunk", "--env", "OF_THE_REPO=1=2",
		`echo "umask $(umask), of the repo $OF_THE_REPO, of the maintainer <$OF_THE_MAINTAINER>"`,
		`echo "$PATH"; echo "$DOCKER_HOST"; ls -A "$HOME" | wc -l`,
		"git remote; touch planted",
		"echo why; exit 3")
	contains(t, said,
		"umask 0077, of the repo 1=2, of the maintainer <>",
		"/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin\nunix:///nonexistent/docker.sock\n0\n",
		"$ git remote; touch planted\n\n=> exit code 0",
		"why\n=> exit code 3",
		"Hosts asked for: none")
	if after := git("for-each-ref") + git("status", "--porcelain", "--ignored"); after != before {
		t.Errorf("the repo changed from %q to %q", before, after)
	}

	// A second time goes on in the same clone. Neither request leaves this server.
	const connect = `python3 -c 'import os, socket, sys
host, port = os.environ["HTTPS_PROXY"].split("/")[2].split(":")
s = socket.create_connection((host, int(port)))
s.sendall(("%s HTTP/1.1\r\n\r\n" % sys.argv[1]).encode())
print(s.recv(100).decode().split("\r\n")[0])' `
	said = try("ls planted", connect+"'CONNECT made-up.invalid:443'", connect+"'CONNECT made-up.invalid:22'",
		connect+"'GET http://me:secret@made-up.invalid/path'")
	contains(t, said, "planted\n=> exit code 0", "502 Bad Gateway", "403 Forbidden",
		"Hosts asked for: made-up.invalid\n",
		"only HTTPS on port 443 out: http://made-up.invalid, made-up.invalid:22\n")
	if strings.Contains(strings.SplitAfter(said, "Hosts asked for:")[1], "secret") {
		t.Errorf("a password is shown: %s", said)
	}
	if _, err := os.Stat(filepath.Join(folder, "repo", "planted")); err != nil {
		t.Error(err)
	}
}
