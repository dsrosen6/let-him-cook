package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/github"
	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/limit"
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

func TestRunPublishesNoChangeToALockedFile(t *testing.T) {
	t.Parallel()
	lock := func(r runnable, path string) {
		r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`+"\nlocked = [\""+path+"\"]", 1))
		r.commit()
		r.mustApply()
		r.hub.changeApp(workflowsToo)
	}
	for name, tt := range map[string]struct{ claude, locked string }{
		"a file":             {"builds", "built.txt"},
		"a workflow, lifted": {"changes a CI workflow", ".github"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			lock(r, tt.locked)
			out, err := r.run(tt.claude, "12")
			if err == nil {
				t.Error("cook run succeeded")
			}
			r.kept(out)
			r.nothingPublished()
			comments := r.hub.commentsOn(12)
			if len(comments) != 1 {
				t.Fatalf("the issue has the comments %q, want one", comments)
			}
			contains(t, comments[0], "wasn't published", "locked for this job: `"+tt.locked+"`.", "take them out of `locked`")
		})
	}
	t.Run("in a follow-up", func(t *testing.T) {
		t.Parallel()
		r := newRunnable(t)
		r.opened("says", nil)
		lock(r, "more.txt")
		tip := r.hub.tip(r.hub.pull().Head)
		r.hub.commentOnPull(comments("Do it.")...)
		r.answers(map[string]any{"reply": "Done."})
		contains(t, r.mustFailOn("continues", "100"), "locked for this job: more.txt")
		r.waits(tip)
		contains(t, r.lastComment("gave up on", "C_0"), "locked for this job: `more.txt`.")
	})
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

// These histories go to GitHub without a run. In those that say what they merge, the
// branch is there already, as in a follow-up.
func TestPushComparesWithTheBaseBranch(t *testing.T) {
	t.Parallel()
	const (
		ci   = ".github/workflows/ci.yml"
		own  = ".claude/let-him-cook/repo.toml"
		ciNo = "changes CI workflow files, which this job may not do: " + ci
		// Not the job's change, but the fake GitHub has these files together on no branch.
		ask   = "GitHub doesn't take that from the App without the permission Workflows"
		ownNo = "changes the job's own files, which a job may never do: " + own
		// Each of these histories is pushed with the paths in locks locked.
		no = "changes files that are locked for this job: "
	)
	tests := []struct {
		name, script string
		lift         []string
		want         string // empty when the push is fine
	}{
		{"resolved: a merge of the base branch", "put README new; base; onto; git merge -q -m x main", nil, ""},
		{"resolved: work after a merge", "put README new; base; onto; git merge -q -m x main; put README newer", nil, ""},
		{"resolved: a merge that keeps the old workflow", "put README new; base; onto; git merge -q --no-commit main; git checkout -q HEAD -- " + ci + "; git commit -q -m x", nil, ciNo},
		{"resolved: a merge that keeps the old own files", "put README new; base; onto; git merge -q --no-commit main; git checkout -q HEAD -- " + own + "; git commit -q -m x", nil, ownNo},
		{"resolved: a merge that slips in a change", "put README new; base; onto; git merge -q --no-commit main; echo slipped >" + ci + "; git add .; git commit -q -m x", nil, ciNo},
		{"resolved: a merge that slips in a lifted change", "put README new; base; onto; git merge -q --no-commit main; echo slipped >" + ci + "; git add .; git commit -q -m x", []string{job.CIWorkflows}, ""},
		{"resolved: a merge that takes a new workflow away", "put README new; base; onto; git merge -q --no-commit main; git rm -q -f .github/workflows/new.yml; git commit -q -m x", nil, "may not do: .github/workflows/new.yml"},
		{"resolved: a workflow that goes back after the merge", "put README new; base; onto; git merge -q -m x main; put " + ci + " old", nil, ciNo},
		{"resolved: an undone change after the merge", "put README new; base; onto; git merge -q -m x main; put " + ci + " new; git revert --no-edit HEAD", nil, ciNo},
		{"resolved: beside a workflow of the maintainer's", "put .github/workflows/release.yml new; base; onto; git merge -q -m x main", nil, ask},
		{"resolved: with the maintainer's change to the same workflow", "put " + ci + " 'old\n\n\n\n\nmore'; base; onto; git merge -q -m x main || { git checkout -q --theirs " + ci + "; git add .; git commit -q -m x; }", nil, ""},
		{"resolved: a workflow where git puts both sides together", "long; onto; git merge -q -m x main", nil, ask},
		{"resolved: a workflow where git could put both sides together", "long; onto; git merge -q --no-commit main; echo slipped >>" + ci + "; git add .; git commit -q -m x", nil, ciNo},
		{"resolved: a conflict in a workflow that is left in it", "put " + ci + " mine; base; onto; git merge -q -m x main || { git add .; git commit -q -m x; }", nil, ciNo},
		{"resolved: a conflict in a workflow that keeps the branch's", "put " + ci + " mine; base; onto; git merge -q -m x main || { git checkout -q --ours " + ci + "; git add .; git commit -q -m x; }", nil, ciNo},
		{"resolved: the token in the merge", "put README new; base; onto; git merge -q --no-commit main; echo " + madeUpToken + " >README; git add .; git commit -q -m x", nil, "the Claude token is in what was about to be published"},
		{"other files", "put README new", nil, ""},
		{"files with a similar name", "put .github/workflows.md new; put .claude/let-him-cook.md new", nil, ""},
		{"a changed workflow", "put " + ci + " new", nil, ciNo},
		{"a deleted workflow", "git rm -q " + ci + "; git commit -q -m x", nil, ciNo},
		{"a workflow that moved away", "git mv " + ci + " ci.yml; git commit -q -m x", nil, ciNo},
		{"a workflow behind a link", "git rm -q -r .github; ln -s elsewhere .github; put elsewhere/workflows/ci.yml new; git add .github; git commit -q -m x", nil, ciNo},
		{"an undone change", "put " + ci + " new; git revert --no-edit HEAD", nil, ciNo},
		{"a lifted change", "put " + ci + " new", []string{job.CIWorkflows}, ""},
		{"own files, with a lift", "put " + own + " new", []string{job.CIWorkflows}, ownNo},
		{"a base branch that moved on", "put README new; git checkout -q main; put LICENSE new; git checkout -q work; git -C \"$hub\" fetch -q \"$PWD\" main:main", nil, ""},
		{"a base branch whose workflows moved on", "put README new; base", nil, "although the work changes no CI workflow file"},
		{"a merge of the base branch", "put README new; base; git merge -q -m x main", nil, ""},
		{"a merge that keeps the old workflow", "put README new; base; git merge -q --no-commit main; git checkout -q HEAD -- " + ci + "; git commit -q -m x", nil, ciNo},
		{"a merge that keeps the old own files", "put README new; base; git merge -q --no-commit main; git checkout -q HEAD -- " + own + "; git commit -q -m x", nil, ownNo},
		{"a merge that slips in a change", "put README new; base; git merge -q --no-commit main; echo slipped >" + ci + "; git add .; git commit -q -m x", nil, ciNo},
		{"a merge of unrelated history", "git checkout -q --orphan other; git rm -q -r -f .; put " + ci + " new; git checkout -q work; git merge -q -s ours --allow-unrelated-histories -m x other", nil, ciNo},
		{"the token in unrelated history", "git checkout -q --orphan other; git rm -q -r -f .; put README " + madeUpToken + "; git checkout -q work; git merge -q -s ours --allow-unrelated-histories -m x other", nil, "the Claude token is in what was about to be published"},
		{"the token in the name of an author", "git commit -q --allow-empty -m x --author '" + madeUpToken + " <a@example.com>'", nil, "the Claude token is in what was about to be published"},
		{"locked: another file", "put README new; put scripts/other.sh new; put scripts/release.sh.md new; put .claude/hooks.md new", nil, ""},
		{"locked: a changed file", "put scripts/release.sh new", nil, no + "scripts/release.sh"},
		{"locked: a deleted file", "put scripts/release.sh new; git branch -f main; git -C \"$hub\" fetch -q \"$PWD\" main:main; git rm -q scripts/release.sh; git commit -q -m x", nil, no + "scripts/release.sh"},
		{"locked: a file in a folder", "put .claude/hooks/a/b.sh new", nil, no + ".claude/hooks/a/b.sh"},
		{"locked: an undone change", "put scripts/release.sh new; git revert --no-edit HEAD", nil, no + "scripts/release.sh"},
		{"locked: an undone change in a merged branch", "git checkout -q -b side; put scripts/release.sh new; git revert --no-edit HEAD; git checkout -q work; put README new; git merge -q -m x side", nil, no + "scripts/release.sh"},
		{"locked: a link in place of the folder above", "put elsewhere/release.sh new; ln -s elsewhere scripts; git add scripts; git commit -q -m x", nil, no + "scripts"},
		{"locked: a link in place of the folder", "ln -s ../elsewhere .claude/hooks; git add .claude; git commit -q -m x", nil, no + ".claude/hooks"},
		{"locked: a file in another case", "put Scripts/Release.sh new", nil, no + "Scripts/Release.sh"},
		{"locked: a folder in another case", "put .claude/Hooks/a.sh new", nil, no + ".claude/Hooks/a.sh"},
		{"locked: a folder in another case, beyond ASCII", "put Ébauche/a.sh new", nil, no + "Ébauche/a.sh"},
		{"locked: an undone change in another case", "put .claude/Hooks/a.sh new; git revert --no-edit HEAD", nil, no + ".claude/Hooks/a.sh"},
		{"locked: a link in place of the folder above, in another case", "ln -s elsewhere Scripts; git add Scripts; git commit -q -m x", nil, no + "Scripts"},
		{"resolved: locked: a merge that slips in a change in another case", "put README new; base; onto; git merge -q --no-commit main; put .claude/Hooks/a.sh slipped", nil, no + ".claude/Hooks/a.sh"},
		{"locked: a lift doesn't open it", "put scripts/release.sh new", []string{job.CIWorkflows}, no + "scripts/release.sh"},
		{"locked: a merge of the base branch", "put README new; git checkout -q main; put scripts/release.sh new; git checkout -q work; git -C \"$hub\" fetch -q \"$PWD\" main:main; git merge -q -m x main", nil, ""},
		{"resolved: locked: a merge of the base branch", "put README new; git checkout -q main; put scripts/release.sh new; git checkout -q work; git -C \"$hub\" fetch -q \"$PWD\" main:main; onto; git merge -q -m x main", nil, ""},
		{"resolved: locked: a merge that slips in a change", "put README new; git checkout -q main; put scripts/release.sh new; git checkout -q work; git -C \"$hub\" fetch -q \"$PWD\" main:main; onto; git merge -q --no-commit main; echo slipped >scripts/release.sh; git add .; git commit -q -m x", nil, no + "scripts/release.sh"},
	}
	locks := []string{"scripts/release.sh", ".claude/hooks", "ébauche"}
	const helpers = `put() { mkdir -p "$(dirname "$1")"; echo "$2" >"$1"; git add "$1"; git commit -q -m "change $1"; }
base() { git checkout -q main; put ` + ci + ` newer; put .github/workflows/new.yml new; put ` + own + ` newer; git checkout -q work; git -C "$hub" fetch -q "$PWD" main:main; }
long() { git checkout -q main; seq 20 >lines; put ` + ci + ` "$(cat lines)"; git checkout -q work; git merge -q main; put ` + ci + ` "$(sed s/^3$/mine/ lines)"
	git checkout -q main; put ` + ci + ` "$(sed s/^17$/theirs/ lines)"; git checkout -q work; git -C "$hub" fetch -q "$PWD" main:main; }
onto() { git -C "$hub" fetch -q "$PWD" work:new; git branch from; }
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
			if strings.Contains(tt.name, "locked: ") {
				p.Locked = locks
			}
			if strings.HasPrefix(tt.name, "resolved: ") {
				p.From, p.Merged = hub.git(dir, "rev-parse", "from"), hub.git(dir, "rev-parse", "main")
				err := repo.Push(t.Context(), p)
				if tip := hub.tip("new"); tt.want == "" && (err != nil || tip != p.Commit) {
					t.Errorf("the push of %s ended with: %v, and the branch ends at %s", p.Commit, err, tip)
				} else if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want) || tip != p.From) {
					t.Errorf("the push ended with: %v, want %q", err, tt.want)
				}
				return
			}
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
