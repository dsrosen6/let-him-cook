package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/github"
	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/limit"
)

func TestRunPublishesNothingThatBreaksAHardLimit(t *testing.T) {
	t.Parallel()
	const token = "the Claude token was found in it"
	for claude, comment := range map[string]string{
		"leaks the token in an undone commit":   token,
		"leaks the token in a commit message":   token,
		"leaks the token in the name of a file": token,
		"leaks the token in the title":          token,
		"leaks a token that was replaced since": token,
		"changes its own job":                   "it changes the job's own files",
		"changes a CI workflow":                 "it changes CI workflow files",
	} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			out, err := r.run(claude, "12")
			if err == nil {
				t.Error("cook run succeeded")
			}
			r.kept(out)
			r.nothingPublished()
			comments := r.hub.commentsOn(12)
			if len(comments) != 1 {
				t.Fatalf("the issue has the comments %q, want one", comments)
			}
			contains(t, comments[0], "wasn't published", comment)
			if strings.Contains(comments[0]+out, madeUpToken) {
				t.Errorf("the token is shown in the comment or by cook:\n%s\n%s", comments[0], out)
			}
		})
	}
}

func TestRunPublishesALiftedWorkflowChange(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
	r.commit()
	// Committing the lift isn't enough.
	if out, err := r.run("changes a CI workflow", "12"); err == nil {
		t.Errorf("cook run published a change that nobody approved:\n%s", out)
	}
	r.nothingPublished()
	r.mustApply()
	r.hub.changeApp(workflowsToo)
	r.mustRun("changes a CI workflow", "12")
	contains(t, r.hub.git(r.hub.repo, "ls-tree", "-r", "--name-only", r.hub.openPulls()[0].Head), ".github/workflows/ci.yml")
	if comments := r.hub.commentsOn(12); len(comments) != 1 {
		t.Errorf("the issue has the comments %q, want only that of the first run", comments)
	}
	// The second session doesn't take that one for the maintainer's.
	contains(t, r.message(), "Left out of issue owner/repo#12: 1 comment.")
}

func TestRunNeedsATokenToLookFor(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	for _, text := range []string{"", "\n", "two words"} {
		r.putToken(text)
		out, err := r.run("builds", "12")
		if err == nil {
			t.Errorf("cook run succeeded with the token %q", text)
		}
		contains(t, out, "doesn't hold a Claude token")
	}
	if err := os.Remove(filepath.Join(r.madeUpServer.dir, "state/claude-token")); err != nil {
		t.Fatal(err)
	}
	out, err := r.run("builds", "12")
	if err == nil {
		t.Error("cook run succeeded without a token")
	}
	contains(t, out, "is missing", "cook install")
	r.nothingPublished()
	if _, err := os.Stat(filepath.Join(r.madeUpServer.dir, "claude.json")); !os.IsNotExist(err) {
		t.Errorf("a session started: %v", err)
	}
}

// A run doesn't merge the base branch yet, so these histories go to GitHub without
// one.
func TestPushComparesWithTheBaseBranch(t *testing.T) {
	t.Parallel()
	const (
		ci    = ".github/workflows/ci.yml"
		own   = ".claude/let-him-cook/repo.toml"
		ciNo  = "changes CI workflow files, which this job may not do: " + ci
		ownNo = "changes the job's own files, which a job may never do: " + own
	)
	tests := []struct {
		name, script string
		lift         []string
		want         string // empty when the push is fine
	}{
		{"other files", "put README new", nil, ""},
		{"files with a similar name", "put .github/workflows.md new; put .claude/let-him-cook.md new", nil, ""},
		{"a changed workflow", "put " + ci + " new", nil, ciNo},
		{"a deleted workflow", "git rm -q " + ci + "; git commit -q -m x", nil, ciNo},
		{"a workflow that moved away", "git mv " + ci + " ci.yml; git commit -q -m x", nil, ciNo},
		{"a workflow behind a link", "git rm -q -r .github; ln -s elsewhere .github; put elsewhere/workflows/ci.yml new; git add .github; git commit -q -m x", nil, ciNo},
		{"an undone change", "put " + ci + " new; git revert --no-edit HEAD", nil, ciNo},
		{"a lifted change", "put " + ci + " new", []string{job.CIWorkflows}, ""},
		{"own files, with a lift", "put " + own + " new", []string{job.CIWorkflows}, ownNo},
		{"a base branch that moved on", "put README new; base", nil, ""},
		{"a merge of the base branch", "put README new; base; git merge -q -m x main", nil, ""},
		{"a merge that keeps the old workflow", "put README new; base; git merge -q --no-commit main; git checkout -q HEAD -- " + ci + "; git commit -q -m x", nil, ciNo},
		{"a merge that keeps the old own files", "put README new; base; git merge -q --no-commit main; git checkout -q HEAD -- " + own + "; git commit -q -m x", nil, ownNo},
		{"a merge that slips in a change", "put README new; base; git merge -q --no-commit main; echo slipped >" + ci + "; git add .; git commit -q -m x", nil, ciNo},
		{"a merge of unrelated history", "git checkout -q --orphan other; git rm -q -r -f .; put " + ci + " new; git checkout -q work; git merge -q -s ours --allow-unrelated-histories -m x other", nil, ciNo},
		{"the token in unrelated history", "git checkout -q --orphan other; git rm -q -r -f .; put README " + madeUpToken + "; git checkout -q work; git merge -q -s ours --allow-unrelated-histories -m x other", nil, "the Claude token is in what was about to be published"},
		{"the token in the name of an author", "git commit -q --allow-empty -m x --author '" + madeUpToken + " <a@example.com>'", nil, "the Claude token is in what was about to be published"},
	}
	const helpers = `put() { mkdir -p "$(dirname "$1")"; echo "$2" >"$1"; git add "$1"; git commit -q -m "change $1"; }
base() { git checkout -q main; put ` + ci + ` newer; put ` + own + ` newer; git checkout -q work; git -C "$hub" fetch -q "$PWD" main:main; }
`
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			var hub *fakeGitHub
			script := func(text string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "sh", "-ec", helpers+text)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
					"GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@example.com")
				if hub != nil {
					cmd.Env = append(cmd.Env, "hub="+hub.repo)
				}
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			}
			script("git init -q -b main; put " + ci + " old; put " + own + " old")
			hub = newGitHub(t, dir)
			script("git checkout -q -b work; " + tt.script)

			app := filepath.Join(t.TempDir(), "app")
			putApp(t, app, github.App{ClientID: clientID, Key: appsKey().text})
			if slices.Contains(tt.lift, job.CIWorkflows) {
				hub.changeApp(func(app *fakeApp) { app.permissions["workflows"] = "write" })
			}
			token := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(token, []byte(madeUpToken), 0o600); err != nil {
				t.Fatal(err)
			}
			check, err := limit.NewCheck(token)
			if err != nil {
				t.Fatal(err)
			}
			repo := gitHubAt(hub.url).Repo("owner/repo", check, app, time.Now)
			if _, err := repo.Fetch(t.Context(), dir, "main"); err != nil {
				t.Fatal(err)
			}
			p := limit.Push{Clone: dir, Commit: hub.git(dir, "rev-parse", "work"), Branch: "new", Base: "main", Lift: tt.lift}
			err = repo.Push(t.Context(), p)
			// GitHub has the branch only when the push was fine.
			branches := hub.branches()
			if tt.want == "" {
				if err != nil || len(branches) != 1 {
					t.Errorf("GitHub has the branches %q, and the push ended with: %v", branches, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.want) || len(branches) > 0 {
				t.Errorf("GitHub has the branches %q, and the push ended with: %v, want %q", branches, err, tt.want)
			}

			p.Branch = "main"
			if err := repo.Push(t.Context(), p); err == nil || !strings.Contains(err.Error(), "never pushes to it") {
				t.Errorf("a push to the base branch ended with: %v", err)
			}
		})
	}
}
