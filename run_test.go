package main

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/jobunit"
)

const madeUpToken = "sk-ant-oat01-made-up_token"

// runnable is a clone whose job files are approved, with issue 12 on a fake GitHub.
type runnable struct {
	clone
	hub    *fakeGitHub
	answer string // to what cook run asks
}

func newRunnable(t *testing.T) runnable {
	t.Helper()
	c := newClone(t)
	c.link("env", "sh")
	c.installUnits()
	c.mustApply()
	r := runnable{clone: c, hub: newGitHub(t, c.dir)}
	r.env = append(r.env, "STANDIN_GITHUB="+r.hub.url)
	r.putGitHubToken()
	r.hub.addIssue(12, "Export the list", "As CSV, please.")
	t.Cleanup(r.endAll)
	return r
}

// putToken saves a Claude token on the made-up server.
func (r runnable) putToken(text string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.madeUpServer.dir, "state/claude-token"), []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// gitHubTokenFile is where the GitHub token of owner/repo is.
func (c clone) gitHubTokenFile() string {
	return filepath.Join(c.home(), ".local/state/let-him-cook/repos/owner/repo/github-token")
}

// home is the home folder that cook gets.
func (c clone) home() string {
	c.t.Helper()
	for _, variable := range slices.Backward(c.env) {
		if home, found := strings.CutPrefix(variable, "HOME="); found {
			return home
		}
	}
	c.t.Fatal("there is no home folder")
	return ""
}

func (r runnable) putGitHubToken() {
	r.t.Helper()
	if err := os.WriteFile(r.gitHubTokenFile(), []byte(gitHubToken+"\n"), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// start prepares cook run with a fake claude that does the given thing.
func (r runnable) start(claude string, args ...string) *exec.Cmd {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), filepath.Join(r.madeUpServer.dir, "bin", "cook"), append([]string{"run"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = append(slices.Clone(r.env), "STANDIN_CLAUDE="+claude)
	cmd.Stdin = strings.NewReader(r.answer)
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
	_, bundle, found := strings.CutLast(out, "is kept in ")
	if !found {
		r.t.Fatalf("cook run doesn't say where the work is:\n%s", out)
	}
	bundle, _, _ = strings.Cut(bundle, "\n") // a shift says more after it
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
	for _, option := range [][]string{{"--model", "opus"}, {"--effort", "medium"}, {"--max-budget-usd", "25"}} {
		if i := slices.Index(asked, option[0]); i < 0 || asked[i+1] != option[1] {
			t.Errorf("%q isn't in %q", option, asked)
		}
	}
	contains(t, r.left("claude.message"), "issue 13", "Import it too")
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
		"builds and names no title":  "named no title for the pull request",
		"rewrites history":           "rewrote commits that were there before it",
		"asks":                       `its answer is "question"`,
		"asks nothing":               "the question is missing",
		"fills in another form":      "the answer has no decisions",
		"runs out of budget":         "it used up its budget, the usd in session_limit",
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
			// One more try for a crash. The others would end the same way.
			sessions := "stand-in\nreal\nreal\n"
			if claude == "asks" || claude == "rewrites history" {
				sessions = "stand-in\nreal\n"
			} else {
				contains(t, out, "The first try failed: ", "the second try failed too: ")
			}
			if got := r.left("claude.sessions"); got != sessions {
				t.Errorf("the sessions were:\n%swant:\n%s", got, sessions)
			}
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

func TestRunTriesOnceMore(t *testing.T) {
	t.Parallel()
	for claude, why := range map[string]string{
		"crashes":            "exit code 139",
		"runs out of budget": "it used up its budget",
		"commits nothing":    "it made no commit",
	} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			out := r.mustRun("at first, "+claude, "12")
			contains(t, out, "The first try failed: ", why, "Trying once more.", "Opened ")
			// It starts afresh, so what the first try made is only on the server.
			pulls := r.hub.openPulls()
			if len(pulls) != 1 {
				t.Fatalf("the pull requests are %+v", pulls)
			}
			if got := r.hub.git(r.hub.repo, "log", "--format=%s", "main.."+pulls[0].Head); got != "build it" {
				t.Errorf("the branch adds the commits %q", got)
			}
			if _, rest, found := strings.Cut(out, "What it made is kept in "); found == (claude == "commits nothing") {
				t.Errorf("cook run says this of the first try's work:\n%s", out)
			} else if found {
				path, _, _ := strings.Cut(rest, "\n")
				contains(t, r.kept("is kept in "+path), "build it")
			}
			r.noWorkspace()
		})
	}
}

// The result message and the work decide, and not the exit code.
func TestRunAcceptsWorkOfASessionThatEndsBadly(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	contains(t, r.mustRun("builds and ends badly", "12"), "Opened ")
}

func TestSessionGetsTheBuildersPrompt(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	const instructions = "Never start the server.\n\n{{CHECKS}} stays as it is."
	r.write("jobs/build-issues/instructions.md", instructions+"\n")
	r.commit()
	r.mustApply()
	option := func(name string) string {
		var asked []string
		if err := json.Unmarshal([]byte(r.left("claude.json")), &asked); err != nil {
			t.Fatal(err)
		}
		i := slices.Index(asked, name)
		if i < 0 {
			t.Fatalf("%s isn't in %q", name, asked)
		}
		return asked[i+1]
	}
	r.mustRun("builds", "12")
	prompt := option("--append-system-prompt")
	contains(t, prompt, "# How to work", "- **Must fix:**", "`git log -1`.", "`.claude/let-him-cook`, `.github/workflows`")
	if !strings.HasSuffix(prompt, "# This repo's instructions\n\n"+instructions+"\n") {
		t.Errorf("the prompt doesn't end with the job's instructions:\n%s", prompt)
	}
	if before := strings.TrimSuffix(prompt, instructions+"\n"); strings.Contains(before, "{{") {
		t.Errorf("a place in the prompt wasn't filled in:\n%s", prompt)
	}
	contains(t, option("--json-schema"), `"enum":["built","question","blocked"]`)
	if mode := option("--permission-mode"); mode != "bypassPermissions" {
		t.Errorf("the session has the permission mode %s", mode)
	}
	message := r.left("claude.message")
	contains(t, message, "Build issue 12.", "a fresh branch from `main`", "# Export the list\n\nAs CSV, please.")
	lacks(t, message, "{{")

	r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
	r.write("repo.toml", strings.NewReplacer(`["git log -1"]`, "[]", "full_checks = []", `full_checks = ["echo a", "echo b"]`).Replace(repoToml))
	r.commit()
	r.mustApply()
	r.hub.closePulls()
	r.setClock(startOfTests.Add(time.Hour))
	r.mustRun("builds", "12")
	prompt = option("--append-system-prompt")
	contains(t, prompt, "this repo has none", "the runner also runs `echo a`, `echo b`.")
	if strings.Contains(prompt, ".github/workflows") {
		t.Errorf("the prompt forbids what a person allowed:\n%s", prompt)
	}
}

func TestNewClaudeCodeIsTriedInAStandInSession(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	runWith := func(version, standIn string) (string, error) {
		t.Helper()
		os.Remove(filepath.Join(r.madeUpServer.dir, "claude.sessions"))
		cmd := r.start("builds", "12")
		cmd.Env = append(cmd.Env, "STANDIN_CLAUDE_VERSION="+version, "STANDIN_CLAUDE_STANDIN="+standIn)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	hour := 0
	for _, tt := range []struct{ version, standIn, sessions string }{
		{"2.1.358 (Claude Code)", "", "stand-in\nreal\n"},
		{"2.1.358 (Claude Code)", "", "real\n"},
		{"2.1.400 (Claude Code)", "crashes", "stand-in\n"},
		{"2.1.400 (Claude Code)", "commits nothing", "stand-in\n"}, // it still has to pass
		{"2.1.400 (Claude Code)", "asks", "stand-in\n"},
		{"2.1.358 (Claude Code)", "", "real\n"},
		{"2.1.400 (Claude Code)", "", "stand-in\nreal\n"},
		{"2.1.400 (Claude Code)", "", "real\n"},
	} {
		r.setClock(startOfTests.Add(time.Duration(hour) * time.Hour))
		hour++
		r.hub.closePulls()
		before := len(r.hub.openPulls())
		out, err := runWith(tt.version, tt.standIn)
		if got := r.left("claude.sessions"); got != tt.sessions {
			t.Errorf("%v: the sessions were:\n%s", tt, got)
		}
		opened := len(r.hub.openPulls()) - before
		if tt.standIn == "" {
			if err != nil || opened != 1 {
				t.Errorf("%v: %d pull requests, %v\n%s", tt, opened, err, out)
			}
			// The stand-in session's own commit must not come along.
			pulls := r.hub.openPulls()
			if got := r.hub.git(r.hub.repo, "log", "--format=%s", "main.."+pulls[len(pulls)-1].Head); got != "build it" {
				t.Errorf("%v: the branch adds the commits %q", tt, got)
			}
			continue
		}
		if err == nil || opened != 0 {
			t.Errorf("%v: %d pull requests, %v\n%s", tt, opened, err, out)
		}
		contains(t, out, "cook doesn't work with Claude Code 2.1.400", "no real session was started", "run: claude install 2.1.358\n")
	}
	if comments := r.hub.commentsOn(12); len(comments) > 0 {
		t.Errorf("issue 12 got the comments %q", comments)
	}
	r.noWorkspace()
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
			if err := os.Remove(filepath.Join(r.madeUpServer.dir, "hanging")); err != nil {
				r.t.Fatal(err)
			}
			r.setClock(startOfTests.Add(2 * time.Hour))
			r.waitFor("hanging") // the second try, which has as long
			r.setClock(startOfTests.Add(4*time.Hour - time.Second))
			select {
			case err := <-ended:
				r.t.Fatalf("cook run ended a second before the limit of the second try: %v", err)
			case <-time.After(300 * time.Millisecond):
			}
			r.setClock(startOfTests.Add(4 * time.Hour))
		}, "it took longer than 2h0m0s, the time in session_limit"},
		{"at a shutdown", func(r runnable, _ *exec.Cmd, _ <-chan error) { r.signal(12, syscall.SIGTERM) }, "the session was interrupted"},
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
			if tt.name == "at its time limit" {
				contains(t, r.handedOver(said.String()), "reached the time in `session_limit`")
			} else if comments := r.hub.commentsOn(12); len(comments) > 0 {
				t.Errorf("the issue has the comments %q", comments)
			}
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
		{"no such issue", "99", "Could not resolve to an Issue with the number of 99.", func() {}},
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

// ownPrograms gives the server a cook and a claude that a test may replace, with
// links to them on PATH as Claude Code's installer makes.
func (r runnable) ownPrograms() (cook, claude string) {
	r.t.Helper()
	program, err := os.Executable()
	if err != nil {
		r.t.Fatal(err)
	}
	content, err := os.ReadFile(program)
	if err != nil {
		r.t.Fatal(err)
	}
	place := func(name string) string {
		path := filepath.Join(r.madeUpServer.dir, "own-"+name)
		if err := os.WriteFile(path, content, 0o755); err != nil {
			r.t.Fatal(err)
		}
		link := filepath.Join(r.madeUpServer.dir, "bin", name)
		if err := errors.Join(os.Remove(link), os.Symlink(path, link)); err != nil {
			r.t.Fatal(err)
		}
		return path
	}
	return place("cook"), place("claude")
}

func TestRunKeepsItsPrograms(t *testing.T) {
	t.Parallel()
	replace := func(path string) error {
		if err := os.WriteFile(path+".new", []byte("#!/bin/sh\necho the new version ran >&2\nexit 1\n"), 0o755); err != nil {
			return err
		}
		return os.Rename(path+".new", path)
	}
	for name, change := range map[string]func(path string) error{"replaced": replace, "deleted": os.Remove} {
		for _, mode := range []os.FileMode{0o755, 0o700} {
			t.Run(fmt.Sprintf("%s with mode %o", name, mode), func(t *testing.T) {
				t.Parallel()
				r := newRunnable(t)
				cook, claude := r.ownPrograms()
				for _, path := range []string{cook, claude} {
					if err := os.Chmod(path, mode); err != nil {
						t.Fatal(err)
					}
				}
				before, err := os.Stat(claude)
				if err != nil {
					t.Fatal(err)
				}
				// The run has started, and no job unit has yet.
				r.hub.whenAsked(func() {
					kept, err := filepath.Glob(filepath.Join(r.madeUpServer.dir, "home/.local/state/let-him-cook/repos/owner/repo/runs/*/programs/claude"))
					if err != nil || len(kept) != 1 {
						t.Errorf("the run keeps %q (%v)", kept, err)
						return
					}
					// A file that only the maintainer can run would be no use in the unit.
					if got, err := os.Stat(kept[0]); err != nil || os.SameFile(got, before) != (mode == 0o755) || got.Mode() != 0o755 {
						t.Errorf("the run keeps %v (%v)", got, err)
					}
					if err := errors.Join(change(cook), change(claude)); err != nil {
						t.Error(err)
					}
				})
				r.mustRun("builds", "12")
				if len(r.hub.openPulls()) != 1 {
					t.Error("there is no pull request")
				}
				// The old version of Claude Code would fill the disk.
				left, err := filepath.Glob(filepath.Join(r.madeUpServer.dir, "home/.local/state/let-him-cook/repos/owner/repo/runs/*/programs"))
				if err != nil || len(left) > 0 {
					t.Errorf("the run left %q (%v)", left, err)
				}
			})
		}
	}
}

func TestRunStartsNoSessionInAnOpenUnit(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.env = append(r.env, "STANDIN_UNIT=plain process")
	out, err := r.run("builds", "12")
	if err == nil {
		t.Error("cook run succeeded")
	}
	contains(t, out, "no session was started", "from inside the job unit for a session", "run cook install",
		jobunit.ApprovedCopy+": "+filepath.Join(r.madeUpServer.dir, "home/.local/state/let-him-cook"), jobunit.ServerPort+": ", jobunit.Processes+": ")
	if _, err := os.Stat(filepath.Join(r.madeUpServer.dir, "claude.json")); !os.IsNotExist(err) {
		t.Errorf("a session started: %v", err)
	}
	r.nothingPublished()
}

func TestRunNeedsClaudeCode(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	if err := os.Remove(filepath.Join(r.madeUpServer.dir, "bin/claude")); err != nil {
		t.Fatal(err)
	}
	out, err := r.run("builds", "12")
	if err == nil {
		t.Error("cook run succeeded")
	}
	contains(t, out, "looking for Claude Code", "install it with: ")
}

func TestRunSetsPathFromEnv(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	path := filepath.Join(r.madeUpServer.dir, "bin") + ":/opt/tool/bin"
	r.write("repo.toml", strings.Replace(repoToml, "env = {}", `env = { PATH = "`+path+`" }`, 1))
	r.commit()
	r.mustApply()
	r.mustRun("builds", "12")
	i := strings.Index(r.left("claude.env"), "PATH=")
	line, _, _ := strings.Cut(r.left("claude.env")[max(i, 0):], "\n")
	if !strings.HasSuffix(line, ":"+path) || strings.Count(line, ":") != 2 {
		t.Errorf("the session got %s, want the run's folder and %s", line, path)
	}
}

func TestRunsAtOnceAllFinish(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.runAtOnce("builds", 12, 13, 14, 15, 16, 17, 18, 19)
}

// runAtOnce starts a run for each issue, and each has to open a pull request.
func (r runnable) runAtOnce(claude string, issues ...int) {
	r.t.Helper()
	// They all go on to the clone that they share at the same moment.
	var waiting sync.WaitGroup
	waiting.Add(len(issues))
	r.hub.whenAsked(func() { waiting.Done(); waiting.Wait() })
	var runs sync.WaitGroup
	for _, issue := range issues {
		r.hub.addIssue(issue, fmt.Sprint("Issue ", issue), "")
		runs.Go(func() {
			if out, err := r.run(claude, fmt.Sprint(issue)); err != nil {
				r.t.Errorf("cook run %d: %v\n%s", issue, err, out)
			}
		})
	}
	runs.Wait()
	var closes []string
	for _, p := range r.hub.openPulls() {
		first, _, _ := strings.Cut(p.Body, "\n")
		closes = append(closes, first)
	}
	for _, issue := range issues {
		if !slices.Contains(closes, fmt.Sprintf("Closes #%d", issue)) {
			r.t.Errorf("no pull request closes issue %d: %q", issue, closes)
		}
	}
}
