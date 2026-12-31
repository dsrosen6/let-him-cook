package e2e

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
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
		cmd := exec.CommandContext(t.Context(), "../plugin/skills/setup/try-checks.py", append([]string{folder}, args...)...)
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
		text, err := os.ReadFile(filepath.Join("../internal/job/testdata/saved", name))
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
		out, err := exec.CommandContext(t.Context(), "../plugin/skills/setup/read-job.py", folder).CombinedOutput()
		if strings.Contains(string(out), "Traceback") {
			t.Fatalf("the script failed: %s", out)
		}
		return string(out), err == nil
	}
	// The saved files have every setting, so a new one that the script doesn't know fails here.
	const leftOut = "These settings aren't in them"
	if said, accepted := read(t, saved); !accepted || strings.Contains(said, leftOut) {
		t.Fatalf("the saved files are refused, or lack a setting: %s", said)
	}

	// The templates that setup fills in can be used as they are.
	text, err := os.ReadFile("../plugin/skills/setup/job-files.md")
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
			without, missing := strings.CutSuffix(c.name, " missing")
			if err == nil && !missing {
				return // so whatever the script says is right
			}
			places <- struct{}{}
			defer func() { <-places }()
			if err == nil { // an optional one, which setup offers in a repo that has a job
				if said, accepted := read(t, files); !accepted || !strings.Contains(said, leftOut) || !strings.Contains(said, c.file+": "+without+", which then is ") {
					t.Errorf("the script doesn't say that %s is left out: %s", without, said)
				}
				return
			}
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
			if err := os.CopyFS(folder, os.DirFS("../internal/job/testdata/saved")); err != nil {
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
			said, _ := exec.CommandContext(t.Context(), "../plugin/skills/setup/read-job.py", folder).CombinedOutput()
			if !regexp.MustCompile(tt.want).Match(said) || strings.Contains(string(said), "CAREFUL") != tt.careful || tt.careful && !strings.Contains(string(said), never) {
				t.Errorf("%s", said)
			}
		})
	}
}

// Setup downloads cook with a script, which has to get what was released and nothing else.
func TestSetupInstallsCook(t *testing.T) {
	t.Parallel()
	// As scripts/release.sh builds it. The script knows cook by what Go writes into it.
	built := filepath.Join(t.TempDir(), "cook")
	build := exec.CommandContext(t.Context(), "go", "build", "-race=false", "-trimpath", "-ldflags=-s -w", "-o", built, "..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	cook, err := os.ReadFile(built)
	if err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../plugin/skills/setup/get-cook.py")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(cook)
	released := hex.EncodeToString(sum[:])
	olderCook := string(cook) + "of another version"
	const other = "#!/bin/sh\necho the other cook\n"

	type server struct {
		home, script, target string
	}
	const there, elsewhere = ".local/bin/cook", "elsewhere/cook"
	for name, tt := range map[string]struct {
		has      map[string]string // programs in the home folder
		links    map[string]string
		timers   string // the cook that they start, in the home folder
		path     string // folders in the home folder that come first in a terminal
		sum      string // in the plugin
		answer   func(w http.ResponseWriter, target string)
		look     bool // without --install
		fails    bool
		says     []string
		silent   []string
		installs bool
	}{
		"nothing there": {sum: released, path: ".local/bin", installs: true,
			says: []string{"Installed version 1.2.3", "In a new terminal, cook starts this one."}},
		"only a look": {sum: released, look: true, fails: true,
			says: []string{"There is no cook on this server yet", "stay as they are: none"}},
		"a folder that isn't on PATH": {sum: released, installs: true,
			says: []string{"cook isn't found, because", "at the end of ~/.profile", `/.local/bin:$PATH"`, "Until then, write the whole path: "}},
		"another program in its place": {sum: released, has: map[string]string{there: other}, fails: true,
			says: []string{"Another program is at", "nothing was installed", "Move it to another folder"}, silent: []string{"Downloading"}},
		"a link that leads nowhere in its place": {sum: released, links: map[string]string{there: "gone"}, fails: true,
			says: []string{"Another program is at"}, silent: []string{"Downloading"}},
		"another program that comes first": {sum: released, has: map[string]string{elsewhere: other}, path: "elsewhere:.local/bin", installs: true,
			says: []string{"cook starts another program, which comes first on PATH: ", "elsewhere/cook", "To change that", "Until then"}},
		"another program that comes later": {sum: released, has: map[string]string{elsewhere: other}, path: ".local/bin:elsewhere", installs: true,
			says: []string{"cook starts this one"}},
		"the same version there": {sum: released, has: map[string]string{there: string(cook)}, path: ".local/bin",
			says: []string{"already", "It is version 1.2.3, as released", "cook starts this one"}, silent: []string{"Downloading"}},
		"another version there": {sum: released, has: map[string]string{there: olderCook},
			says: []string{"already", "It isn't version 1.2.3 as released", "cook update"}, silent: []string{"Downloading"}},
		"a cook that the timers start": {sum: released, has: map[string]string{`a "b" 50%/cook`: olderCook}, timers: `a "b" 50%/cook`,
			says: []string{"already", `a "b" 50%/cook`}, silent: []string{"Downloading"}},
		"a cook that the timers start, and another program in its place": {sum: released, timers: elsewhere,
			has:  map[string]string{elsewhere: string(cook), there: other},
			says: []string{"already", "elsewhere/cook"}, silent: []string{"Downloading"}},
		"a cook elsewhere on PATH": {sum: released, has: map[string]string{elsewhere: string(cook)}, path: "elsewhere",
			says: []string{"already", "elsewhere/cook", "cook starts this one"}, silent: []string{"Downloading"}},
		"another checksum": {sum: strings.Repeat("a", 64), fails: true,
			says: []string{"has the checksum " + released, "it isn't what was released", "nothing was installed"}},
		"no checksum": {fails: true, says: []string{"has no checksums.txt", "claude plugin install let-him-cook@dsrosen6"}, silent: []string{"Downloading"}},
		"a cook there and no checksum": {has: map[string]string{there: string(cook)},
			says: []string{"already", "can't be told"}},
		"no release": {sum: released, fails: true, answer: func(w http.ResponseWriter, _ string) { http.Error(w, "no", http.StatusNotFound) },
			says: []string{"404", "nothing was installed"}},
		"a download that breaks off": {sum: released, fails: true, answer: func(w http.ResponseWriter, _ string) {
			w.Header().Set("Content-Length", fmt.Sprint(len(cook)))
			_, _ = w.Write(cook[:len(cook)/2])
		}, says: []string{"nothing was installed"}},
		"another program that comes meanwhile": {sum: released, fails: true, has: map[string]string{elsewhere: other},
			answer: func(w http.ResponseWriter, target string) {
				if err := os.WriteFile(target, []byte(other), 0o755); err != nil {
					t.Error(err)
				}
				_, _ = w.Write(cook)
			}, says: []string{"Something else was put at", "nothing was installed"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			top := t.TempDir()
			s := server{home: filepath.Join(top, "home"), script: filepath.Join(top, "plugin/skills/setup/get-cook.py")}
			s.target = filepath.Join(s.home, there)
			write := func(path, text string, mode os.FileMode) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), mode); err != nil {
					t.Fatal(err)
				}
			}
			hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path != "/a/b/releases/download/v1.2.3/cook-linux-"+runtime.GOARCH:
					t.Errorf("it asked for %s", r.URL)
				case tt.answer != nil:
					tt.answer(w, s.target)
				default:
					_, _ = w.Write(cook)
				}
			}))
			defer hub.Close()

			write(s.script, string(script), 0o755)
			write(filepath.Join(top, "plugin/.claude-plugin/plugin.json"), fmt.Sprintf(`{"version":"1.2.3","repository":"%s/a/b"}`, hub.URL), 0o644)
			if tt.sum != "" {
				write(filepath.Join(top, "plugin/checksums.txt"),
					fmt.Sprintf("%s  cook-linux-other\n%s  cook-linux-%s\n", strings.Repeat("0", 64), tt.sum, runtime.GOARCH), 0o644)
			}
			path := "/usr/bin:/bin"
			if tt.path != "" {
				path = s.home + "/" + strings.ReplaceAll(tt.path, ":", ":"+s.home+"/") + ":" + path
			}
			write(filepath.Join(s.home, ".profile"), "PATH='"+path+"'\n", 0o644)
			for at, text := range tt.has {
				write(filepath.Join(s.home, at), text, 0o755)
			}
			for at, to := range tt.links {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(s.home, at)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(to, filepath.Join(s.home, at)); err != nil {
					t.Fatal(err)
				}
			}
			if tt.timers != "" {
				quoted := strings.NewReplacer(`"`, `\"`, "%", "%%").Replace(filepath.Join(s.home, tt.timers))
				write(filepath.Join(s.home, ".config/systemd/user/let-him-cook-shift-a.service"),
					"[Service]\nExecStart=\"@"+quoted+"\" cook shift a/b build-issues\n", 0o644)
			}

			var args []string
			if !tt.look {
				args = append(args, "--install")
			}
			cmd := exec.CommandContext(t.Context(), s.script, args...)
			// Claude Code's own PATH doesn't count.
			cmd.Env = []string{"HOME=" + s.home, "SHELL=/bin/sh", "PATH=" + s.home + "/of-claude:" + os.Getenv("PATH")}
			out, err := cmd.CombinedOutput()
			said := string(out)
			if (err != nil) != tt.fails {
				t.Errorf("it ended with %v", err)
			}
			contains(t, said, tt.says...)
			lacks(t, said, append(tt.silent, "Traceback")...)

			for at, text := range tt.has {
				if now, err := os.ReadFile(filepath.Join(s.home, at)); err != nil || string(now) != text {
					t.Errorf("%s was changed (%v)", at, err)
				}
			}
			if tt.installs {
				now, err := os.ReadFile(s.target)
				if err != nil || string(now) != string(cook) {
					t.Errorf("cook isn't what was released (%v)", err)
				}
				if info, err := os.Stat(s.target); err == nil && info.Mode().Perm() != 0o755 {
					t.Errorf("cook has the mode %v", info.Mode())
				}
			}
			for _, name := range namesIn(t, filepath.Dir(s.target)) {
				if name != "cook" {
					t.Errorf("%s was left", name)
				}
			}
		})
	}
}
