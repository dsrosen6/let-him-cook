package main

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/job"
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

	// Neither a command that never ends nor a program that one leaves running keeps it
	// waiting, and neither goes on after it.
	begin := time.Now()
	said = try("--limit", "0.02", "echo on; sleep 301", "setsid sleep 302 & echo left", "echo next")
	contains(t, said,
		"on\n=> ended by the limit of 0.02 minutes",
		"left\n=> exit code 0", "it left a program running",
		"next\n=> exit code 0",
		"Ended by the limit of 0.02 minutes, which --limit changes:\n  echo on; sleep 301\n\n")
	if took := time.Since(begin); took > time.Minute {
		t.Errorf("it took %s", took)
	}
	if left, _ := exec.CommandContext(t.Context(), "pgrep", "-fx", "sleep 30[12]").Output(); len(left) > 0 {
		t.Errorf("still running: %s", left)
	}
	if _, err := os.Stat(filepath.Join(folder, "repo", "planted")); err != nil {
		t.Error(err)
	}
}

// Setup reads the job files that it wrote with a script, because there is no cook on the
// server yet. The script may refuse more than cook does, but never less.
func TestSetupReadsJobFilesLikeCook(t *testing.T) {
	t.Parallel()
	const repoFile, jobFile, instructions = "repo.toml", "jobs/build-issues/job.toml", "jobs/build-issues/instructions.md"
	saved := job.Files{}
	for _, name := range []string{repoFile, jobFile, instructions} {
		text, err := os.ReadFile(filepath.Join("job/testdata/saved", name))
		if err != nil {
			t.Fatal(err)
		}
		saved[name] = string(text)
	}
	read := func(t *testing.T, files job.Files) (said string, accepted bool) {
		t.Helper()
		folder := t.TempDir()
		for name, text := range files {
			path := filepath.Join(folder, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out, err := exec.CommandContext(t.Context(), "plugin/skills/setup/read-job.py", folder).CombinedOutput()
		if strings.Contains(string(out), "Traceback") {
			t.Fatalf("the script failed: %s", out)
		}
		return string(out), err == nil
	}
	// The saved files have every setting, so a new one that the script doesn't know fails here.
	if said, accepted := read(t, saved); !accepted {
		t.Fatalf("the saved files are refused: %s", said)
	}

	// The templates that setup fills in can be used as they are.
	text, err := os.ReadFile("plugin/skills/setup/job-files.md")
	if err != nil {
		t.Fatal(err)
	}
	blocks := regexp.MustCompile("(?s)```(?:toml|markdown)\n(.*?)```").FindAllStringSubmatch(string(text), -1)
	if len(blocks) != 3 {
		t.Fatalf("there are %d templates", len(blocks))
	}
	templates := job.Files{repoFile: blocks[0][1], jobFile: blocks[1][1], instructions: blocks[2][1]}
	if _, err := job.Read(templates); err != nil {
		t.Error(err)
	}
	if said, accepted := read(t, templates); !accepted {
		t.Errorf("the templates are refused: %s", said)
	}

	setting := regexp.MustCompile(`(?m)^(\w+) = (.*)$`)
	inner := regexp.MustCompile(`(\w+) = ("[^"]*"|\d+)`)
	values := []string{`""`, `" "`, `"x"`, `"a b"`, `"-x"`, `"/x"`, `"../x"`, `"x/../y"`, `"*"`, `"X.example"`, `"a.example\n"`, `"a\u0000b"`,
		`"0s"`, `"2h"`, `"-2h"`, `"99999999h"`, `"24:00"`, `"none"`, "0", "-1", "1", "101", "3000000000", "1.5", "inf", "true", "[]", "[1]", `[""]`,
		`["x"]`, `["../x"]`, `["*.sh"]`, `["localhost"]`, `["https://a.example"]`, `["127.0.0.1"]`, "{}", `{ x = "y" }`, `{ "a-b" = "y" }`,
		`{ CLAUDE_X = "y" }`, `{ X = 1 }`}
	type change struct{ name, file, text string }
	var changes []change
	add := func(name, file, text string) { changes = append(changes, change{name, file, text}) }
	for _, file := range []string{repoFile, jobFile} {
		text := saved[file]
		for _, at := range setting.FindAllStringSubmatchIndex(text, -1) {
			name := text[at[2]:at[3]]
			add(name+" missing", file, text[:at[0]]+text[at[1]:])
			for _, value := range values {
				add(name+" = "+value, file, text[:at[4]]+value+text[at[5]:])
			}
			for _, in := range inner.FindAllStringSubmatchIndex(text[at[4]:at[5]], -1) {
				from, to := at[4]+in[4], at[4]+in[5]
				for _, value := range values {
					add(name+" with "+text[at[4]+in[2]:at[4]+in[3]]+" = "+value, file, text[:from]+value+text[to:])
				}
			}
		}
		add("unknown", file, "unknown = 1\n"+text)
		add("no TOML", file, text+"\nx")
		add("a label twice", file, strings.ReplaceAll(text, "in-progress", "READY-for-agent"))
	}
	for _, file := range []string{"jobs/build-issues/notes.md", "jobs/-x/job.toml", "jobs/other/instructions.md", "README.md"} {
		add(file, file, "")
	}

	places := make(chan struct{}, 8)
	for _, c := range changes {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			files := maps.Clone(saved)
			files[c.file] = c.text
			_, err := job.Read(files)
			if err == nil {
				return // so whatever the script says is right
			}
			places <- struct{}{}
			defer func() { <-places }()
			if said, accepted := read(t, files); accepted {
				t.Errorf("the script accepts what cook refuses:\n%s\ncook: %v", said, err)
			}
		})
	}
}

func TestSetupSaysWhenAScheduleWorks(t *testing.T) {
	t.Parallel()
	const never = "CAREFUL: start 1 has a start time at 22:00, which doesn't come before its stop time 22:00"
	for name, tt := range map[string]struct {
		schedule string
		want     string // a pattern
		careful  bool
	}{
		"none":                  {"schedule = []", "only started by hand", false},
		"starts all day":        {entry("*:0/15", "22:00"), `to \w+ .* 22:00, start 1`, true},
		"starts until the stop": {entry("*-*-* 08..22:00/15", "22:00"), `to \w+ .* 22:00, start 1`, true},
		"starts end before it":  {entry("*-*-* 08..21:00/15", "22:00"), `from \w+ .* 08:00 to \w+ .* 22:00, start 1`, false},
		"over midnight":         {entry("*-*-* 22,23,00..05:00/15", "06:00"), `from \w+ .* 22:00 to \w+ .* 06:00, start 1`, false},
		"the day into the night": {entry("*-*-* 08..22:00/15", "22:00") + entry("*-*-* 22,23,00..05:00", "06:00"),
			`from \w+ .* 22:15 to \w+ .* 23:00, start 1`, true},
		"by day and by night": {entry("*-*-* 08..21:00/15", "22:00") + entry("*-*-* 22,23,00..05:00", "06:00"),
			`from \w+ .* 22:00 to \w+ .* 06:00, start 2`, false},
		"every six hours": {entry("*-*-* 04,10,16,22:00", "22:00"), `to \w+ .* 22:00, start 1`, true},
		"once a night":    {entry("22:00", "07:00"), `from \w+ .* 22:00 to \w+ .* 07:00, start 1`, false},
		"no stop time":    {entry("*:0/15", "none"), "start 1: at each start until nothing is left", false},
		"systemd refuses": {entry("at noon", "none"), "'at noon', which systemd doesn't accept", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			folder := t.TempDir()
			if err := os.CopyFS(folder, os.DirFS("job/testdata/saved")); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(folder, "jobs/build-issues/job.toml")
			text, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			before, _, _ := strings.Cut(string(text), "[[schedule]]")
			if err := os.WriteFile(path, []byte(before+tt.schedule), 0o600); err != nil {
				t.Fatal(err)
			}
			said, _ := exec.CommandContext(t.Context(), "plugin/skills/setup/read-job.py", folder).CombinedOutput()
			if !regexp.MustCompile(tt.want).Match(said) || strings.Contains(string(said), "CAREFUL") != tt.careful || tt.careful && !strings.Contains(string(said), never) {
				t.Errorf("%s", said)
			}
		})
	}
}
