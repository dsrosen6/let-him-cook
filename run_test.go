package main

import (
	"encoding/json/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

const madeUpToken = "sk-ant-oat01-made-up_token"

// runnable is a clone whose job files are approved, with issue 12 on a fake GitHub.
type runnable struct {
	clone
	hub *fakeGitHub
}

func newRunnable(t *testing.T) runnable {
	t.Helper()
	c := newClone(t)
	c.link("env", "sh")
	c.installUnits()
	c.mustApply()
	r := runnable{c, newGitHub(t, c.dir)}
	r.env = append(r.env, "STANDIN_GITHUB="+r.hub.url)
	if err := os.MkdirAll(filepath.Join(r.madeUpServer.dir, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	r.putToken(madeUpToken + "\n")
	r.hub.addIssue(12, "Export the list", "As CSV, please.")
	return r
}

// putToken saves a Claude token on the made-up server.
func (r runnable) putToken(text string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.madeUpServer.dir, "state/claude-token"), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// start prepares cook run with a fake claude that does the given thing.
func (r runnable) start(claude string, args ...string) *exec.Cmd {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), filepath.Join(r.madeUpServer.dir, "bin", "cook"), append([]string{"run"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = append(slices.Clone(r.env), "STANDIN_CLAUDE="+claude)
	return cmd
}

func (r runnable) run(claude string, args ...string) (string, error) {
	r.t.Helper()
	out, err := r.start(claude, args...).CombinedOutput()
	return string(out), err
}

func (r runnable) mustRun(claude string, args ...string) string {
	r.t.Helper()
	out, err := r.run(claude, args...)
	if err != nil {
		r.t.Fatalf("cook run: %v\n%s", err, out)
	}
	return out
}

// left returns what a file of the made-up server holds.
func (r runnable) left(name string) string {
	r.t.Helper()
	text, err := os.ReadFile(filepath.Join(r.madeUpServer.dir, name))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(text)
}

// nothingPublished checks that a failed run put nothing on GitHub and left no
// workspace behind.
func (r runnable) nothingPublished() {
	r.t.Helper()
	if branches, pulls := r.hub.branches(), r.hub.openPulls(); len(branches)+len(pulls) > 0 {
		r.t.Errorf("GitHub has the branches %q and the pull requests %v", branches, pulls)
	}
	r.noWorkspace()
}

func (r runnable) noWorkspace() {
	r.t.Helper()
	left, err := filepath.Glob(filepath.Join(r.madeUpServer.dir, "workspaces/*/*"))
	if err != nil || len(left) > 0 {
		r.t.Errorf("the workspace still has %q (%v)", left, err)
	}
}

// kept returns the subjects of the commits in the bundle that a failed run says
// it kept.
func (r runnable) kept(out string) string {
	r.t.Helper()
	_, bundle, found := strings.Cut(out, "is kept in ")
	if !found {
		r.t.Fatalf("cook run doesn't say where the work is:\n%s", out)
	}
	dir := filepath.Join(r.t.TempDir(), "kept")
	r.hub.git("", "clone", "-q", "--bare", r.hub.repo, dir)
	r.hub.git(dir, "fetch", "-q", strings.TrimSpace(bundle), "refs/let-him-cook/work:refs/heads/kept")
	return r.hub.git(dir, "log", "--format=%s", "main..kept")
}

func TestRunOpensAPullRequest(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	out := r.mustRun("builds", "12")
	contains(t, out, "Building issue 12 of owner/repo: Export the list", "Opened "+r.hub.url+"/owner/repo/pull/100")

	branches, pulls := r.hub.branches(), r.hub.openPulls()
	if len(branches) != 1 || len(pulls) != 1 {
		t.Fatalf("GitHub has the branches %q and the pull requests %v", branches, pulls)
	}
	p := pulls[0]
	if first, _, _ := strings.Cut(p.Body, "\n"); first != "Closes #12" {
		t.Errorf("the pull request starts with %q", first)
	}
	if p.Head != branches[0] || p.Base != "main" || p.Title != "Add an export" {
		t.Errorf("the pull request is %+v, with the branch %s", p, branches[0])
	}
	// The name holds the time that the test set.
	if want := "let-him-cook/12-20261227T120000Z"; branches[0] != want {
		t.Errorf("the branch is %s, want %s", branches[0], want)
	}
	if got := r.hub.git(r.hub.repo, "log", "--format=%s", "main.."+p.Head); got != "build it" {
		t.Errorf("the branch adds the commits %q", got)
	}
	r.noWorkspace()
}

func TestRunStartsFromTheCurrentBaseWithApprovedSettings(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.addIssue(13, "Import it too", "")
	r.write("repo.toml", strings.NewReplacer("env = {}", `env = { TZ = "Europe/Paris" }`,
		`"git log -1"`, `"test $TZ = Europe/Paris"`).Replace(repoToml))
	r.commit()
	r.mustApply()
	r.hub.git(r.hub.repo, "fetch", "-q", r.dir, "main:main")
	r.mustRun("builds", "12")

	// The base branch moves on, and brings settings that nobody approved. The
	// maintainer's clone stays behind, on another branch and with a change.
	before := r.hub.git(r.dir, "rev-parse", "HEAD")
	r.write("repo.toml", strings.NewReplacer(`base = "main"`, `base = "other"`, `"proxy.golang.org"`, `"example.com"`).Replace(repoToml))
	r.write("jobs/build-issues/job.toml", strings.ReplaceAll(jobToml, `"opus"`, `"haiku"`))
	r.commit()
	r.hub.git(r.hub.repo, "fetch", "-q", r.dir, "main:main")
	r.git("reset", "-q", "--hard", before)
	r.git("checkout", "-q", "-b", "mine")
	r.write("notes", "unsaved")
	state := func() string {
		return r.hub.git(r.dir, "for-each-ref") + r.hub.git(r.dir, "status", "--porcelain") + r.hub.git(r.dir, "count-objects", "-v")
	}
	clone := state()

	r.setClock(startOfTests.Add(time.Hour))
	r.mustRun("builds", "13")
	pulls := r.hub.openPulls()
	if len(pulls) != 2 || pulls[1].Base != "main" {
		t.Fatalf("the pull requests are %+v", pulls)
	}
	if parent, base := r.hub.git(r.hub.repo, "rev-parse", pulls[1].Head+"^"), r.hub.git(r.hub.repo, "rev-parse", "main"); parent != base {
		t.Errorf("the run started from %s, and the base branch is at %s", parent, base)
	}
	if after := state(); after != clone {
		t.Errorf("the maintainer's clone changed from:\n%s\nto:\n%s", clone, after)
	}

	var asked []string
	if err := json.Unmarshal([]byte(r.left("claude.json")), &asked); err != nil {
		t.Fatal(err)
	}
	for _, option := range [][]string{{"--model", "opus"}, {"--effort", "medium"}} {
		if i := slices.Index(asked, option[0]); i < 0 || asked[i+1] != option[1] {
			t.Errorf("%q isn't in %q", option, asked)
		}
	}
	contains(t, asked[len(asked)-1], "issue 13", "Import it too")
	contains(t, r.left("claude.env"), "TZ=Europe/Paris")
	contains(t, r.left("claude.hosts"), "proxy.golang.org 403 proxy.golang.org can only be reached with HTTPS",
		"example.com 403 example.com isn't one of the allowed hosts")
}

func TestRunWithoutUsableWorkOpensNothing(t *testing.T) {
	t.Parallel()
	for claude, want := range map[string]string{
		"crashes":                    "it ended with exit code 139; the end of what it printed:\nSegmentation fault",
		"gives no answer":            "it gave no answer, and it printed nothing",
		"gives an unreadable answer": "its answer can't be read",
		"commits nothing":            "it made no commit",
		"rewrites history":           "rewrote commits that were there before it",
		"asks":                       `its answer is "question"`,
	} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			out, err := r.run(claude, "12")
			if err == nil {
				t.Error("cook run succeeded")
			}
			contains(t, out, want)
			r.nothingPublished()
			switch claude {
			case "commits nothing", "asks":
				if strings.Contains(out, "is kept in") {
					t.Errorf("there is no work to keep:\n%s", out)
				}
			case "rewrites history":
				contains(t, r.kept(out), "all of it")
			default:
				contains(t, r.kept(out), "build it")
			}
		})
	}
}

// waitFor waits until the fake claude has left a file.
func (r runnable) waitFor(name string) {
	r.t.Helper()
	for range 3000 {
		if _, err := os.Stat(filepath.Join(r.madeUpServer.dir, name)); err == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("%s never came", name)
}

func TestRunEndsASessionThatHangs(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		end  func(r runnable, cmd *exec.Cmd, ended <-chan error)
		want string
	}{
		{"at its time limit", func(r runnable, _ *exec.Cmd, ended <-chan error) {
			r.setClock(startOfTests.Add(2*time.Hour - time.Second))
			select {
			case err := <-ended:
				r.t.Fatalf("cook run ended a second before the limit: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			r.setClock(startOfTests.Add(2 * time.Hour))
		}, "it took longer than 2h0m0s, the time in session_limit"},
		{"at Ctrl-C", func(r runnable, cmd *exec.Cmd, _ <-chan error) {
			if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
				r.t.Fatal(err)
			}
		}, "the session was interrupted"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			cmd := r.start("hangs", "12")
			var said strings.Builder
			cmd.Stdout, cmd.Stderr = &said, &said
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			r.waitFor("hanging")
			ended := make(chan error, 1)
			go func() { ended <- cmd.Wait() }()
			tt.end(r, cmd, ended)
			if err := <-ended; err == nil {
				t.Error("cook run succeeded")
			}
			contains(t, said.String(), tt.want)
			contains(t, r.kept(said.String()), "build it")
			r.nothingPublished()
		})
	}
}

func TestRunKeepsTheWorkWhenGitHubRefusesThePush(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.refusePushes()
	out, err := r.run("builds", "12")
	if err == nil {
		t.Error("cook run succeeded")
	}
	contains(t, out, "pushing the branch let-him-cook/12-", "repository rule violations", "no pull request was opened")
	contains(t, r.kept(out), "build it")
	r.nothingPublished()
}

func TestRunNamesChangesThatWereNeverCommitted(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	contains(t, r.mustRun("builds and leaves a change", "12"), "changes that it never committed", "Opened ")
	files := r.hub.git(r.hub.repo, "ls-tree", "--name-only", r.hub.openPulls()[0].Head)
	if contains(t, files, "built.txt"); strings.Contains(files, "notes.txt") {
		t.Errorf("the pull request holds the unfinished change:\n%s", files)
	}
}

func TestRunRefusesToStart(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	for _, tt := range []struct {
		name, number, want string
		change             func()
	}{
		{"no such issue", "99", "GitHub answered 404 Not Found", func() {}},
		{"not a number", "twelve", "isn't the number of an issue", func() {}},
		{"two jobs", "12", "has 2 jobs", func() {
			r.write("jobs/other/job.toml", jobToml)
			r.write("jobs/other/instructions.md", "")
			r.commit()
			r.mustApply()
		}},
		{"nothing approved", "12", "owner/other has no approved job files", func() {
			r.git("remote", "set-url", "origin", "https://github.com/owner/other.git")
		}},
		{"no remote", "12", "clone whose remote named origin", func() { r.git("remote", "remove", "origin") }},
	} {
		tt.change()
		out, err := r.run("builds", tt.number)
		if err == nil {
			t.Errorf("%s: cook run succeeded", tt.name)
		}
		contains(t, out, tt.want)
	}
	r.nothingPublished()
	if _, err := os.Stat(filepath.Join(r.madeUpServer.dir, "claude.json")); !os.IsNotExist(err) {
		t.Errorf("a session started: %v", err)
	}
}
