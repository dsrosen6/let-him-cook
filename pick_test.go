package main

import (
	"cmp"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// queryMarked answers the query for the open issues with a label. The answer has the
// shape that GitHub's had on 2026-12-28.
func (g *fakeGitHub) queryMarked(w http.ResponseWriter, label string, after *string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.marked++
	found := []any{}
	for _, name := range slices.Sorted(maps.Keys(g.issues)) {
		issue := g.issues[name]
		has := func(l string) bool { return strings.EqualFold(l, label) }
		var number int
		if n, _ := fmt.Sscanf(name, "owner/repo#%d", &number); n != 1 || issue.closed || !slices.ContainsFunc(issue.labels, has) {
			continue
		}
		assignees, renames, edits := []any{}, []any{}, []any{}
		for _, name := range issue.assignees {
			assignees = append(assignees, account(name))
		}
		edit := func(name string) any { return map[string]any{"at": "2026-12-27T11:00:00Z", "by": account(name)} }
		for _, name := range issue.renamedBy {
			renames = append(renames, edit(name))
		}
		for _, name := range issue.editedBy {
			edits = append(edits, edit(name))
		}
		text := g.text(issue.fakeText)
		answer := g.standing(number, issue)
		maps.Copy(answer, map[string]any{
			"number":         number,
			"assignedActors": map[string]any{"nodes": assignees},
			"labelings": map[string]any{"nodes": []any{
				labeling("2026-12-27T09:00:00Z", "stranger", "ready-for-agent"),
				labeling(cmp.Or(issue.markedAt, "2026-12-27T10:00:00Z"), cmp.Or(issue.markedBy, "maintainer"), "Ready-for-agent"),
				labeling("2026-12-27T13:00:00Z", "stranger", "bug"),
			}},
			"renames":          map[string]any{"totalCount": len(renames), "nodes": renames},
			"userContentEdits": map[string]any{"totalCount": len(edits) + issue.edits, "nodes": edits},
			"editor":           text["editor"], "lastEditedAt": text["lastEditedAt"],
		})
		found = append(found, answer)
	}
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{
		"repository": map[string]any{"issues": onePage(found, after)},
	}})
}

func (g *fakeGitHub) setPulls(pulls ...fakePull) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pulls = pulls
}

// looks counts how often cook asked for the ready issues.
func (g *fakeGitHub) looks() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.marked
}

// ready is an issue with the ready label, but for the change.
func ready(title string, change func(*fakeIssue)) fakeIssue {
	issue := fakeIssue{title: title, labels: []string{"bug", "Ready-for-agent"}}
	if change != nil {
		change(&issue)
	}
	return issue
}

// filesUnder returns every file under a folder with its text.
func filesUnder(t *testing.T, folder string) map[string]string {
	t.Helper()
	files := map[string]string{}
	if err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		text, err := os.ReadFile(path)
		files[path] = string(text)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return files
}

func TestRunWithoutANumberShowsWhatIsNext(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.set(map[string]fakeIssue{
		"owner/repo#3":  ready("Closed", func(i *fakeIssue) { i.closed = true }),
		"owner/repo#4":  {title: "Not ready"},
		"owner/repo#5":  ready("Marked by a stranger", func(i *fakeIssue) { i.markedBy = "stranger" }),
		"owner/repo#6":  ready("Marked by a bot", func(i *fakeIssue) { i.markedBy = "colleague[bot]" }),
		"owner/repo#7":  ready("Edited", func(i *fakeIssue) { i.editedBy = []string{"stranger", "maintainer"} }),
		"owner/repo#8":  ready("Renamed\x1b[2J", func(i *fakeIssue) { i.renamedBy = []string{"stranger"} }),
		"owner/repo#9":  ready("Edited too often", func(i *fakeIssue) { i.editedBy, i.edits = []string{"maintainer"}, 5 }),
		"owner/repo#10": ready("Blocked", func(i *fakeIssue) { i.blockedBy = []int{3, 4} }),
		"owner/repo#11": ready("Assigned", func(i *fakeIssue) { i.assignees = []string{"colleague"} }),
		"owner/repo#12": ready("Partly built", nil),
		"owner/repo#13": ready("Split", func(i *fakeIssue) { i.subIssues = 2 }),
		"owner/repo#14": ready("Accepted again", func(i *fakeIssue) { i.editedBy, i.markedAt = []string{"stranger"}, "2026-12-27T12:00:00Z" }),
		"owner/repo#15": ready("Edited by a colleague", func(i *fakeIssue) { i.editedBy, i.renamedBy = []string{"colleague"}, []string{"maintainer"} }),
	})
	r.hub.setPulls(
		fakePull{Address: "https://example.com/pull/0", Body: "Closes #99\n", by: "colleague"},
		fakePull{Address: "https://example.com/pull/1", Body: "Text"},
		fakePull{Address: "https://example.com/pull/2", Head: "main", Body: "Part of #12\n\n<!-- let-him-cook: issue 12 -->\n"},
	)
	// Only the runner's clone gets the branches.
	kept := func() map[string]string {
		files := filesUnder(t, r.home())
		maps.DeleteFunc(files, func(path, _ string) bool { return strings.Contains(path, "/clone.git") })
		return files
	}
	before := kept()
	out := r.must("run")
	const outsider = ", who has no write access, so "
	want := `Next in owner/repo is issue 14: Accepted again
Nothing was started. The job is paused, so run cook resume. To start it now, run: cook run 14

Passed over:
  5: Marked by a stranger
     The label ready-for-agent was last added by stranger` + outsider + `take it off and add it again.
  6: Marked by a bot
     The label ready-for-agent was last added by the bot colleague, so take it off and add it again.
  7: Edited
     Its title or text was edited after it was marked ready, by stranger` + outsider + `read it, then take the label ready-for-agent off and add it again.
  8: Renamed\x1b[2J
     Its title or text was edited after it was marked ready, by stranger` + outsider + `read it, then take the label ready-for-agent off and add it again.
  9: Edited too often
     Its title or text was edited after it was marked ready, by an account that GitHub doesn't name, so read it, then take the label ready-for-agent off and add it again.
  10: Blocked
     It is blocked by #4, which is still open, so finish and close that one first.
  11: Assigned
     It is assigned to colleague, so unassign it to have it built.
  12: Partly built
     It already has an open pull request, so merge or close that first: https://example.com/pull/2
  13: Split
     It is split into sub-issues (2), so mark those ready instead, or build it as a whole with: cook run 13
  15: Edited by a colleague
     It comes after issue 14. The job is paused, so run cook resume. To start it now, run: cook run 15
`
	if out != want {
		t.Errorf("cook run printed:\n%s\nwant:\n%s", out, want)
	}
	if len(r.hub.changes) > 0 {
		t.Errorf("cook changed GitHub: %q", r.hub.changes)
	}
	if !maps.Equal(kept(), before) {
		t.Error("cook changed what the server keeps")
	}
	if _, err := os.Stat(filepath.Join(r.madeUpServer.dir, "claude.sessions")); !os.IsNotExist(err) {
		t.Errorf("a session started (%v)", err)
	}
}

func TestRunWithoutANumberAndNothingToPick(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.set(map[string]fakeIssue{"owner/repo#12": {title: "Export the list"}})
	contains(t, r.must("run"), "Nothing in owner/repo would be picked now, because no open issue and no pull request of cook's has the ready label, and none of those pull requests has a conflict or checks that fail once it is merged.")
}

func TestRunWithoutANumberKeepsToTheLimitOnPullRequests(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	limit := func(most string) {
		r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "max_open_pull_requests = 5", "max_open_pull_requests = "+most, 1))
		r.commit()
		r.mustApply()
	}
	own := func(issue int) fakePull {
		return fakePull{Head: "main", Body: fmt.Sprintf("Closes #%d\n\n<!-- let-him-cook: issue %d -->\n", issue, issue)}
	}
	fork, strangers, closed := own(20), own(21), own(22)
	fork.fork, strangers.by, closed.closed = true, "stranger", true
	r.hub.setPulls(own(23), fakePull{Body: "Closes #24\n"}, fork, strangers, closed)
	limit("2")
	contains(t, r.must("run"), "Next in owner/repo is issue 12")

	r.hub.mu.Lock()
	r.hub.pulls = append(r.hub.pulls, own(25))
	r.hub.mu.Unlock()
	contains(t, r.must("run"), "Nothing in owner/repo would be picked now.", "  12: Export the list\n",
		"The number of open pull requests that the runner opened is 2, and max_open_pull_requests is 2, so merge or close one.")
	limit(`"none"`)
	contains(t, r.must("run"), "Next in owner/repo is issue 12")
}

func TestRunWithoutANumberSkipsWhatIsBeingBuilt(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.addIssue(13, "Another", "")
	first := r.hanging("hangs", "12")
	contains(t, r.must("run"), "Next in owner/repo is issue 13", "A run has it already, so follow that with: cook status 12")
	r.must("stop", "12")
	_ = first.Wait()
}

func TestScheduleHandsAnEditedIssueBack(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.set(map[string]fakeIssue{
		"owner/repo#12": ready("Export the list", func(i *fakeIssue) { i.editedBy = []string{"stranger"} }),
		"owner/repo#13": ready("Another", func(i *fakeIssue) { i.renamedBy = []string{"colleague"} }),
		"owner/repo#14": ready("Marked by a stranger", func(i *fakeIssue) { i.markedBy = "stranger" }),
	})
	r.hub.addIssue(11, "Built", "") // the shift goes on with the others
	out := r.shift("builds")
	r.wantBuilt(11, 13)
	contains(t, r.onlyComment(out), "by `stranger` on 2026-12-27 at 11:00 UTC",
		"To accept it, add the `ready-for-agent` label.")
	if want := []string{"-ready-for-agent", "+needs-maintainer", "comment"}; !slices.Equal(r.hub.changes[:3], want) {
		t.Errorf("cook first changed %q, want %q", r.hub.changes[:3], want)
	}
	if want := []string{"bug", "needs-maintainer"}; !slices.Equal(r.hub.issue().labels, want) {
		t.Errorf("the issue has the labels %q, want %q", r.hub.issue().labels, want)
	}
	// Once it isn't ready any more, the next start says nothing again.
	r.setClock(startOfTests.Add(15 * time.Minute))
	r.shift("builds")
	r.onlyComment(out)

	issue := r.hub.issue()
	issue.labels, issue.markedAt = append(slices.Clone(issue.labels), "ready-for-agent"), "2026-12-27T12:00:00Z"
	r.hub.set(map[string]fakeIssue{"owner/repo#12": issue})
	r.setClock(startOfTests.Add(30 * time.Minute))
	r.shift("builds")
	r.onlyComment(out)
	r.wantBuilt(11, 13, 12)
}

// labeling is the event in which somebody added a label.
func labeling(at, by, label string) any {
	return map[string]any{"createdAt": at, "actor": account(by), "label": map[string]string{"name": label}}
}

func TestNoIssueIsBuiltTwiceWhileGitHubsListsAreBehind(t *testing.T) {
	t.Parallel()
	const open = "already has an open pull request"
	t.Run("by hand", func(t *testing.T) {
		t.Parallel()
		r := newRunnable(t)
		r.mustRun("builds", "12")
		r.hub.fallBehind()
		contains(t, r.mustFailFor("12"), "issue 12 "+open, "/pull/100")
		r.wantBuilt(12)

		r.hub.closePulls()
		r.mustRun("builds", "12")
		r.wantBuilt(12, 12)
	})
	t.Run("by a shift", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.mustRun("builds", "12")
		r.hub.fallBehind()
		r.hub.addIssue(12, "Export the list", "") // which is ready
		contains(t, r.must("run"), "Nothing in owner/repo would be picked now.", "It "+open, "/pull/100")
		before := r.sessions()
		contains(t, r.shift("builds"), "Issue 12 was left because of an open pull request.")
		r.wantSessions(before, 0)
		r.wantBuilt(12)
	})
}
