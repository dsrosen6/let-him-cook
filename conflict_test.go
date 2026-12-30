package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const theirs = "built.txt" // the file that the pull request has too

// merged puts a commit with files on the base branch on GitHub, as if it was merged
// there at that time.
func (r runnable) merged(at time.Time, files map[string]string) {
	r.t.Helper()
	for name, text := range files {
		path := filepath.Join(r.dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
	r.git("add", "-A")
	c := r.clone
	c.env = append(slices.Clone(c.env), "GIT_COMMITTER_DATE="+at.Format(time.RFC3339))
	c.git("commit", "-q", "-m", "their change")
	r.hub.git(r.hub.repo, "fetch", "-q", r.dir, "main:main")
}

// conflict merges something into the base branch that the first pull request conflicts
// with, long before the time of the clock. It returns the id of the conflict.
func (r runnable) conflict() string {
	r.t.Helper()
	id := "conflict-" + r.hub.git(r.hub.repo, "merge-base", "main", r.hub.pull().Head)
	r.merged(startOfTests, map[string]string{theirs: "theirs\n"})
	return id
}

// resolved checks that the branch of the pull request ends with a merge of the base
// branch, on top of what was there, and with the work after it.
func (r runnable) resolved(before string, after ...string) {
	r.t.Helper()
	head := r.hub.pull().Head
	merge := r.hub.git(r.hub.repo, "rev-list", "--min-parents=2", before+".."+head, "^main")
	if parents := r.hub.git(r.hub.repo, "show", "--no-patch", "--format=%P", merge); parents != before+" "+r.hub.tip("main") {
		r.t.Errorf("the merge has the parents %s, want %s and the base branch", parents, before)
	}
	want := strings.TrimPrefix(strings.Join(after, "\n")+"\nMerge branch 'main'", "\n")
	if got := r.hub.git(r.hub.repo, "log", "--format=%s", before+".."+head, "^main"); got != want {
		r.t.Errorf("the new commits are %q, want %q", got, want)
	}
	if got := r.hub.git(r.hub.repo, "log", "--format=%an <%ae>", before+".."+head, "^main"); strings.ReplaceAll(got, botAuthor, "") != strings.Repeat("\n", len(after)) {
		r.t.Errorf("the new commits are by %s", got)
	}
	r.hub.git(r.hub.repo, "merge-base", "--is-ancestor", "main", head)
	r.waits(r.hub.tip(head))
}

func TestScheduleResolvesAConflict(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "nothing, must fix, fixed 1")
	r.opened("says", twoDecisions)
	r.mustResume()
	head := r.hub.pull().Head
	before := r.hub.tip(head)
	id := r.conflict()
	contains(t, r.must("run"), "Next in owner/repo is pull request 100: Add an export")

	r.answers(map[string]any{"title": "", "choices": []string{"Kept both"}})
	out := r.shift("merges, fixes")
	contains(t, out, "Continuing pull request 100", "Nothing is left to do.")
	contains(t, r.must("logs", "100"), "Having a session resolve the conflict with main.")
	r.resolved(before, "fix it")
	r.wantOrder("fast on their change", "fast on Merge branch 'main'", "review of Merge branch 'main'", "fast on fix it", "review of fix it", "full on fix it")
	if got := r.hub.git(r.hub.repo, "show", head+":"+theirs); got != "built\ntheirs" {
		t.Errorf("the file has %q", got)
	}

	told := r.left("claude.told")
	contains(t, told, "Pull request 100, built for issue 12, conflicts with `main`. You are on its branch, and the runner has started merging `main` into it. "+
		"These files have conflicts:\n\n- `built.txt`\n\nFinish the merge so that what each side meant still holds.",
		"<pull_request-", "2.** Sorted by date", "# Export the list\n\nAs CSV, please.")
	lacks(t, told, "{{", "comment", "Continue pull request")
	main := r.hub.tip("main")
	if got, want := r.left("merge"), main+"\n"+main+"\nbuilt.txt\nbuild it\ntheir change"; got != want {
		t.Errorf("the session found this merge:\n%s\nwant:\n%s", got, want)
	}

	p := r.hub.pull()
	contains(t, p.Body, "- **1.** CSV", "- **2.** Sorted", "- Kept both", "Closes #12\n")
	if p.Title != "Add an export" {
		t.Errorf("the title is %q", p.Title)
	}
	if comment := r.lastComment("replied to", id); !strings.HasSuffix(comment, "-->\nThe conflict with `main` is resolved.") {
		t.Errorf("the comment is:\n%s", comment)
	}
	contains(t, r.must("status", "100"), "It resolved the conflict of the pull request")
	contains(t, r.unfinished(), "There is no unfinished work")
	contains(t, r.must("run"), notPicked)
	contains(t, r.mustFailFor("100"), "has no comment that waits for an answer, and no conflict with main")
}

// Each review is told what is new since the one before.
func TestReviewAfterAConflict(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "minor, nothing")
	r.opened("says", nil)
	before := r.hub.tip(r.hub.pull().Head)
	r.conflict()
	// The stand-in session for a new Claude Code has nothing to do with the merge.
	r.env = append(r.env, "STANDIN_CLAUDE_VERSION=9.9.9 (Claude Code)")
	contains(t, r.mustRun("merges", "100"), "A stand-in session")
	r.resolved(before)
	review := r.left("review.message")
	mergeCommit := strings.Fields(review[strings.Index(review, "--remerge-diff ")+len("--remerge-diff "):])[0]
	mergeCommit = strings.TrimSuffix(mergeCommit, "`")
	contains(t, review, "pull request 100, which was built for issue 12 and continued to resolve its conflict with `main`: `git diff "+r.hub.tip("main")+"...HEAD`",
		"An earlier reviewer read it up to `"+before+"`. Since then `main` was merged into it, with conflicts:",
		"what each side meant must still hold", "problem 1 of review 1")
	contains(t, review, "git diff "+mergeCommit+"..HEAD")
	lacks(t, review, "{{", "Then review what changed since")
	contains(t, r.hub.pull().Body, "problem 1 of review 1")
}

func TestConflictWaitsUntilNothingIsMerged(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	before := r.hub.tip(r.hub.pull().Head)
	now := startOfTests.Add(2 * time.Hour)
	r.merged(now.Add(-time.Hour), map[string]string{theirs: "theirs\n"})
	r.merged(now.Add(-29*time.Minute), map[string]string{"other.txt": "other\n"})
	r.setClock(now)
	contains(t, r.must("run"), notPicked, "  100: Add an export\n     It has a conflict with main, where something was merged less than 30 minutes ago, "+
		"so wait, or have it resolved now with: cook run 100")
	sessions := r.sessions()
	contains(t, r.shift("merges"), "Pull request 100 was left for a start at 2026-12-27 14:01 or later, because something had just been merged into main. Nothing else is left to do.")
	r.wantSessions(sessions, 0)
	r.wantReadings(0) // as nothing can start

	r.setClock(now.Add(time.Minute))
	contains(t, r.must("run"), "Next in owner/repo is pull request 100")
	r.shift("merges")
	r.wantSessions(sessions, 1)
	r.resolved(before)
}

// A branch that is only behind has no conflict.
func TestBranchThatIsBehindIsLeftAlone(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.opened("says", nil)
	r.merged(startOfTests, map[string]string{"other.txt": "other\n"})
	contains(t, r.must("run"), notPicked)
	contains(t, r.mustFailFor("100"), "no new conflict with main, and the checks pass once the two are merged")
	contains(t, r.mustFailFor("100"), "no conflict with main") // and it isn't tested again
}

func TestPickTakesConflictsAfterCommentsAndBeforeIssues(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	const own = "Part of #9\n\n<!-- let-him-cook: issue 9 -->\n"
	pull := func(title string, change func(p *fakePull)) fakePull {
		n := strings.ReplaceAll(strings.ToLower(title), " ", "-")
		r.hub.git(r.hub.repo, "branch", n, "main")
		r.hub.pushAs("maintainer", n, theirs, "built\n")
		p := fakePull{Title: title, Body: own, Head: n}
		if change != nil {
			change(&p)
		}
		return p
	}
	pulls := []fakePull{
		pull("Assigned", func(p *fakePull) { p.assignees = []string{"colleague"} }),
		pull("Into another branch", func(p *fakePull) { p.Base = "release" }),
		pull("By a colleague", func(p *fakePull) { p.by = "colleague" }),
		pull("Older", nil),
		pull("Newer", nil),
		pull("Commented", func(p *fakePull) { p.add(comments("Please.")...); p.label("maintainer", readyLabel) }),
	}
	r.hub.setPulls(pulls...)
	r.merged(startOfTests.Add(-time.Hour), map[string]string{theirs: "theirs\n"})
	want := `Next in owner/repo is pull request 105: Commented, because it has new comments, and it conflicts with main
Nothing was started. The job is paused, so run cook resume. To start it now, run: cook run 105

Passed over:
  12: Export the list
     The number of open pull requests that the runner opened is 5, and max_open_pull_requests is 5, so merge or close one.
  100: Assigned
     It is assigned to colleague, so unassign it to have its conflict resolved.
  103: Older
     It comes after pull request 105. The job is paused, so run cook resume. To start it now, run: cook run 103
  104: Newer
     It comes after pull request 105. The job is paused, so run cook resume. To start it now, run: cook run 104
`
	if out := r.must("run"); out != want {
		t.Errorf("cook run printed:\n%s\nwant:\n%s", out, want)
	}
	pulls[5].comments, pulls[5].labels = nil, nil
	pulls[5].closed = true
	r.hub.setPulls(pulls...)
	contains(t, r.must("run"), "Next in owner/repo is pull request 103: Older", "  12: Export the list\n     It comes after pull request 103")
	if len(r.hub.changes) > 0 {
		t.Errorf("cook changed GitHub: %q", r.hub.changes)
	}

	r.answer = "n\n"
	contains(t, r.mustFailFor("100"), "Pull request 100 is assigned to colleague", "nothing was started")
}

func TestOneRunTakesACommentAndAConflict(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "nothing")
	r.opened("says", nil)
	r.mustResume()
	before := r.hub.tip(r.hub.pull().Head)
	left := r.hub.git(r.hub.repo, "merge-base", "main", r.hub.pull().Head)
	// The 30 minutes are only for a conflict alone.
	r.merged(startOfTests.Add(time.Hour), map[string]string{theirs: "theirs\n"})
	r.hub.handOver(comments("Add more.")...)
	r.answers(map[string]any{"reply": "Added."})
	sessions := r.sessions()
	r.shift("merges and does more")
	r.wantSessions(sessions, 1)
	r.resolved(before, "do more")
	message := r.left("claude.message")
	inOrder(t, message, "Continue pull request 100", "git diff "+left+"...HEAD", "The maintainer has commented.",
		"It also conflicts with `main`, and the runner has started merging `main` into it.", "- `built.txt`", "Finish the merge", "Take each new comment",
		"<new_comments-", "Add more.")
	lacks(t, message, "{{")
	contains(t, r.lastComment("replied to", "C_0", "conflict-"+left), "Added.\n\nThe conflict with `main` is resolved.")
	contains(t, r.left("review.message"), "continued after the new comments and to resolve its conflict with `main`")
	contains(t, r.must("run"), notPicked)
}

func TestConflictThatIsNotResolved(t *testing.T) {
	t.Parallel()
	const (
		start = "The conflict with `main` isn't resolved and nothing was pushed, because "
		again = "To have it tried again, add the `ready-for-agent` label."
	)
	for claude, wants := range map[string][]string{
		"asks":              {start + "a session has a question first:\n\n> Which list?", "Answer in a new comment, then add the `ready-for-agent` label."},
		"merges and asks":   {start, "> Which of both?", "Answer in a new comment, then add the `ready-for-agent` label."},
		"waits for 5":       {start + "a session says that #5 has to be done first.", again},
		"commits nothing":   {start + "it failed twice.", "is kept on the server", again},
		"drops the merge":   {start + "it failed twice.", "is kept on the server", again},
		"crashes":           {start + "it failed twice.", again},
		"rewrites history":  {start + "the session rewrote commits", again},
		"leaves fast, fast": {start, "it failed twice", again},
	} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			r.opened("says", nil)
			r.mustResume()
			tip := r.hub.tip(r.hub.pull().Head)
			id := r.conflict()
			contains(t, r.shift(claude), "Nothing is left to do.")
			contains(t, r.lastComment("gave up on", id), wants...)
			r.waits(tip)
			contains(t, r.must("status", "100"), "It ended without a push", "or run: cook run 100")

			// Neither the time nor what is merged later has it tried again.
			sessions := r.sessions()
			r.merged(startOfTests.Add(30*time.Minute), map[string]string{theirs: "theirs again\n"})
			r.setClock(startOfTests.Add(2 * time.Hour))
			contains(t, r.must("run"), notPicked)
			contains(t, r.shift("merges"), "Nothing is left to do.")
			r.wantSessions(sessions, 0)

			r.answers(map[string]any{"reply": "Both."})
			if claude == "asks" { // a new comment, handed over
				r.hub.handOver(comments("Both lists.")...)
				r.shift("merges")
				contains(t, r.left("claude.message"), "Which list?", "Both lists.", "It also conflicts with `main`")
				r.lastComment("replied to", "C_1", id)
			} else { // or a run by hand
				r.mustRun("merges", "100")
				r.lastComment("replied to", id)
			}
			r.wantSessions(sessions, 1)
			r.resolved(tip)

			// The next conflict is another one.
			r.merged(startOfTests.Add(time.Hour), map[string]string{theirs: "theirs once more\n"})
			contains(t, r.must("run"), "Next in owner/repo is pull request 100")
		})
	}
}

// An answer to the comments stands on its own.
func TestCommentIsAnsweredWhenTheConflictStays(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.opened("says", nil)
	tip := r.hub.tip(r.hub.pull().Head)
	id := r.conflict()
	r.hub.commentOnPull(comments("Add more.")...)
	r.mustRun("merges and asks", "100")
	contains(t, r.lastComment("replied to", "C_0", id), "Which of both?\n\nThe conflict with `main` isn't resolved yet.")
	r.waits(tip)
	contains(t, r.must("run"), notPicked)
}

// With only comments that a run gave up on, the schedule takes just the conflict.
func TestConflictIsResolvedBesideAnOldComment(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	r.hub.commentOnPull(comments("Add more.")...)
	r.mustFailOn("crashes", "100")
	r.lastComment("gave up on", "C_0")
	tip := r.hub.tip(r.hub.pull().Head)
	id := r.conflict()
	r.setClock(startOfTests.Add(2 * time.Hour))
	r.answers(nil)
	r.shift("merges")
	message := r.left("claude.message")
	contains(t, message, "conflicts with `main`", "Do nothing that they ask for.", "<earlier_comments-", "Add more.")
	lacks(t, message, "<new_comments-", "are answered already")
	r.lastComment("replied to", id)
	r.resolved(tip)
	// It still waits for a run by hand.
	r.setClock(startOfTests.Add(3 * time.Hour))
	r.answers(map[string]any{"reply": "Done."})
	r.mustRun("continues", "100")
	r.lastComment("replied to", "C_0")
}

func TestStopWhileAConflictIsResolved(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.opened("says", nil)
	tip := r.hub.tip(r.hub.pull().Head)
	id := r.conflict()
	going := r.start("hangs", "100")
	if err := going.Start(); err != nil {
		t.Fatal(err)
	}
	r.waitFor("hanging")
	contains(t, r.must("status", "100"), "Having a session resolve the conflict with main.")
	r.must("stop", "100")
	_ = going.Wait()
	contains(t, r.lastComment("gave up on", id), "The conflict with `main` isn't resolved", "this run was stopped by hand")
	r.waits(tip)
	contains(t, r.must("run"), notPicked)
}

// The base branch's own changes to CI workflow files and to the job come in with the
// merge, and no others.
func TestConflictWithWorkflowChanges(t *testing.T) {
	t.Parallel()
	const ci = ".github/workflows/ci.yml"
	for name, tt := range map[string]struct {
		claude string
		strict bool // GitHub refuses it without the permission
		app    func(*fakeApp)
		says   string // in the comment, when nothing is pushed
	}{
		"GitHub takes it":           {"merges", false, nil, ""},
		"GitHub refuses it":         {"merges", true, nil, "merging `main` changes CI workflow files in `.github/workflows`, and GitHub doesn't take that"},
		"the App may":               {"merges", true, workflowsToo, ""},
		"the session keeps the old": {"merges and keeps the old workflow", false, workflowsToo, "it changes CI workflow files"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			r.merged(startOfTests, map[string]string{ci: "old\n"})
			r.opened("says", nil)
			r.mustResume()
			tip := r.hub.tip(r.hub.pull().Head)
			id := "conflict-" + r.hub.tip("main")
			r.merged(startOfTests, map[string]string{theirs: "theirs\n", ci: "new\n", jobFiles + "/notes.md": "theirs\n"})
			if tt.strict {
				r.hub.refuseWorkflows()
			}
			if tt.app != nil {
				r.hub.changeApp(tt.app)
			}
			contains(t, r.shift(tt.claude), "Nothing is left to do.")
			if tt.says == "" {
				r.resolved(tip)
				if got := r.hub.git(r.hub.repo, "show", r.hub.pull().Head+":"+ci); got != "new" {
					t.Errorf("the workflow has %q", got)
				}
				r.lastComment("replied to", id)
				return
			}
			contains(t, r.lastComment("gave up on", id), "The work wasn't published, because ", tt.says, "To have it tried again, add the `ready-for-agent` label.")
			r.waits(tip)
			contains(t, r.must("run"), notPicked)
			contains(t, r.unfinished(), "Pull request 100, from the run of ")
			lacks(t, fmt.Sprint(r.hub.changed()), "issue")
		})
	}
}

// Finished work knows by itself what it merged, and is pushed without another session.
func TestResolvedConflictWaitsToBePushed(t *testing.T) {
	t.Parallel()
	const ci = ".github/workflows/ci.yml"
	r := newScheduled(t)
	r.opened("says", nil)
	tip := r.hub.tip(r.hub.pull().Head)
	id := "conflict-" + r.hub.tip("main")
	r.merged(startOfTests, map[string]string{theirs: "theirs\n", ci: "new\n"})
	r.hub.refusePushes()
	contains(t, r.shift("merges"), "GitHub refuses the push")
	r.waiting(1)
	r.hub.allowPushes()
	sessions := r.sessions()
	r.setClock(startOfTests.Add(2 * time.Hour))
	r.shift("crashes")
	r.wantSessions(sessions, 0)
	r.waiting(0)
	r.resolved(tip)
	if comment := r.lastComment("replied to", id); !strings.HasSuffix(comment, "-->\nThe conflict with `main` is resolved.") {
		t.Errorf("the comment is:\n%s", comment)
	}
	contains(t, r.must("run"), notPicked)
}

// Somebody else can have resolved it since the choice.
func TestConflictThatIsGone(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	r.conflict()
	head := r.hub.pull().Head
	r.hub.whenPullRead(func(time int, p *fakePull) {
		if time == 2 { // the first was for the choice, and the third is the copy
			r.merged(startOfTests, map[string]string{theirs: "built\n"})
		}
	})
	before, tip := r.sessions(), r.hub.tip(head)
	contains(t, r.shift("merges"), "has no new comment and no new conflict with main", "Nothing is left to do.")
	r.wantSessions(before, 0)
	r.waits(tip)
	if n := len(r.hub.pull().comments); n > 0 {
		t.Errorf("there are %d comments, want none", n)
	}
}

func TestAUsageLimitWhileAConflictIsResolvedIsNoTry(t *testing.T) {
	t.Parallel()
	for claude, readings := range map[string]int{
		"reaches the limit": 1,
		"gives no answer":   2, // one more shows why
	} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.opened("says", nil)
			tip := r.hub.tip(r.hub.pull().Head)
			id := r.conflict()
			r.reports("usage.later", "refused")
			sessions := r.sessions()
			contains(t, r.at(hour, claude), "Continuing pull request 100", "The run of pull request 100 ended: ")
			r.wantSessions(sessions, 1)
			r.wantReadings(readings)
			r.wantTurn(readyLabel) // because the schedule takes it again
			if got := r.hub.tip(r.hub.pull().Head); got != tip {
				t.Errorf("its branch ends at %s, want %s", got, tip)
			}
			r.noWorkspace()
			if n := len(r.hub.pull().comments); n > 0 {
				t.Errorf("there are %d comments, want none", n)
			}
			contains(t, r.must("status", "100"), "It ended at a usage limit of Claude",
				"The pull request is as it was. This doesn't count as a try. The schedule takes it again once the limit has reset. "+
					"To have its conflict resolved before that, start it again with: cook run 100")
			r.noReport("after a usage limit")
			// The one after a silent end has nothing to do with the merge.
			if readings == 2 && strings.Contains(r.left("reading.objects"), r.hub.tip("main")) {
				t.Error("the workspace of the reading has the commit to merge")
			}

			contains(t, r.at(hour+30*time.Minute, "merges"), "100% of the 5-hour window is used")
			r.wantSessions(sessions, 1)
			r.reports("usage.later", usageEvent(0.1, 0.2, startOfTests.Add(7*hour), startOfTests.AddDate(0, 0, 3)))
			r.at(3*hour, "merges")
			r.resolved(tip)
			r.lastComment("replied to", id)
		})
	}
}

func TestTwoUsageLimitsInARowGiveUpOnAConflict(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	tip := r.hub.tip(r.hub.pull().Head)
	id := r.conflict()
	r.at(hour, "reaches the limit")
	r.at(3*hour, "reaches the limit")
	contains(t, r.lastComment("gave up on", id), "The conflict with `main` isn't resolved and nothing was pushed, because a usage limit of Claude was reached during this run, "+
		"and during the one before it", "To have it tried again, add the `ready-for-agent` label.")
	r.waits(tip)
	contains(t, r.must("run"), notPicked)
	r.noReport("after two usage limits")
}
