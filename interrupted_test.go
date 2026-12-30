package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// allowPushes ends what refusePushes began.
func (g *fakeGitHub) allowPushes() {
	g.t.Helper()
	if err := os.Remove(g.refused); err != nil {
		g.t.Fatal(err)
	}
}

// wantReady checks that issue 12 is as it was before any run.
func (r runnable) wantReady() {
	r.t.Helper()
	r.wantLabels("bug", "Ready-for-agent")
	if comments := r.hub.commentsOn(12); len(comments) > 0 {
		r.t.Errorf("issue 12 has the comments %q", comments)
	}
}

// waiting checks how many runs have finished work that isn't on GitHub yet.
func (r runnable) waiting(want int) {
	r.t.Helper()
	found, err := filepath.Glob(r.state("runs/*/finished.json"))
	if err != nil || len(found) != want {
		r.t.Errorf("the work of %q waits (%v), want %d", found, err, want)
	}
}

// newRefused is a scheduled job whose finished work for issue 12 GitHub refuses, while issue
// 13 is ready too.
func newRefused(t *testing.T, claude string) runnable {
	t.Helper()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	r.hub.refusePushes()
	contains(t, r.at(0, claude), "GitHub refuses the push", "The job is broken, and issue 500 says so.")
	r.waiting(1)
	r.nothingPublished()
	return r
}

func TestAReasonOutsideTheIssueIsNoTry(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		claude, review, says string
		prepare, fix         func(r runnable)
		sessions             int
	}{
		"the network, for the builder":  {claude: "loses the network", says: "Claude can't be reached", sessions: 1},
		"the API, for the builder":      {claude: "finds the API down", says: "Claude can't be reached", sessions: 1},
		"the network, for the reviewer": {claude: "builds", review: "loses the network, loses the network, loses the network", says: "Claude can't be reached", sessions: 1},
		"the sign-in": {claude: "builds", says: "cook token claude", sessions: 1,
			prepare: func(r runnable) { r.putToken("sk-ant-oat01-ended\n") }, fix: func(r runnable) { r.putToken(madeUpToken + "\n") }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			if tt.prepare != nil {
				tt.prepare(r)
			}
			failing := r
			failing.env = append(slices.Clone(r.env), "STANDIN_REVIEW="+tt.review)
			for i := range 3 { // more often than an issue has tries
				contains(t, failing.at(time.Duration(i)*time.Hour, tt.claude), tt.says)
				r.wantReady()
				r.nothingPublished()
				r.waiting(0)
			}
			if tt.fix != nil {
				tt.fix(r)
			} else if got := r.sessions(); got != 3*tt.sessions {
				t.Errorf("%d sessions started, want one for each start", got)
			}
			r.at(3*time.Hour, "builds")
			r.wantBuilt(12)
		})
	}
}

// A kill is what a reboot does to a runner, and here the session outlives it.
func TestTheNextStartCleansUpAfterAKilledRun(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		review string
		next   func(r runnable) string
		built  []int
	}{
		"and builds the issue": {"", func(r runnable) string { return r.at(time.Hour, "builds") }, []int{12}},
		"with nothing to build": {"", func(r runnable) string {
			r.hub.change(func(i *fakeIssue) { i.closed = true })
			return r.at(time.Hour, "builds")
		}, nil},
		"after a review": {"hangs", func(r runnable) string { return r.at(time.Hour, "builds") }, []int{12}},
		"by hand": {"", func(r runnable) string {
			r.hub.addIssue(13, "Another", "")
			r.setClock(startOfTests.Add(time.Hour))
			return r.mustRun("builds", "13")
		}, []int{13}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			killed := r
			claude := "hangs"
			if tt.review != "" {
				claude, killed.env = "builds", append(slices.Clone(r.env), "STANDIN_REVIEW="+tt.review)
			}
			killed.elapse(claude, 1)
			r.waitFor("hanging")
			shift, err := strconv.Atoi(r.left(shiftUnit + ".pid"))
			if err != nil {
				t.Fatal(err)
			}
			r.leavesUnits()
			if err := syscall.Kill(-shift, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			r.shiftEnds()
			r.wantLabels("bug", "Ready-for-agent", inProgress)
			spaces := func() []string {
				found, err := filepath.Glob(filepath.Join(r.madeUpServer.dir, "workspaces/*/*"))
				if err != nil {
					t.Fatal(err)
				}
				return found
			}
			if len(spaces()) == 0 {
				t.Fatal("the killed run left no workspace, so this shows nothing")
			}
			var units []int
			pids, err := filepath.Glob(filepath.Join(r.madeUpServer.dir, "let-him-cook-*@*.pid"))
			if err != nil {
				t.Fatal(err)
			}
			for _, path := range pids {
				var pid int
				text, _ := os.ReadFile(path)
				if _, err := fmt.Sscan(string(text), &pid); err == nil && syscall.Kill(-pid, 0) == nil {
					units = append(units, pid)
				}
			}
			if len(units) == 0 {
				t.Fatalf("no job unit outlived its runner, so this shows nothing: %q", pids)
			}
			// Git was killed too, a while ago.
			stale := r.state("clone.git/packed-refs.lock")
			if err := os.WriteFile(stale, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			old := time.Now().Add(-2 * time.Minute)
			if err := os.Chtimes(stale, old, old); err != nil {
				t.Fatal(err)
			}

			contains(t, tt.next(r), "Cleaned up after the interrupted run 12-20261227T120000Z.")
			if left := spaces(); len(left) > 0 {
				t.Errorf("there are still the workspaces %q", left)
			}
			for _, pid := range units {
				eventually(t, "the job unit ends", func() bool { return syscall.Kill(-pid, 0) != nil })
			}
			if _, err := os.Stat(stale); !os.IsNotExist(err) {
				t.Errorf("git's old lock is still there (%v)", err)
			}
			if _, err := os.Stat(r.state("runs/" + firstRun + "/programs")); !os.IsNotExist(err) {
				t.Errorf("the programs of the killed run are still there (%v)", err)
			}
			if labels := r.hub.issue().labels; slices.Contains(labels, inProgress) {
				t.Errorf("the issue has the labels %q", labels)
			}
			r.wantBuilt(tt.built...)
			contains(t, r.unfinished(), "Issue 12, from the run of 2026-12-27 12:00:00")
			contains(t, r.must("status", "12"), "It was killed")
		})
	}
}

func TestARefusedPushIsTriedAgainWithoutASession(t *testing.T) {
	t.Parallel()
	r := newRefused(t, "builds")
	r.wantReady()
	contains(t, r.report().body, "GitHub refuses the push of finished work", "The work for #12 is kept", "`cook stop 12`")
	contains(t, r.must("status", "12"), "not all of that is on GitHub yet", "cook stop 12", "cook run 12")
	contains(t, r.must("run"), "The finished work of 12 waits to be pushed, and nothing new starts until it is. The next start tries that first.")
	contains(t, r.unfinished(), "finished and waiting to be pushed")
	r.wantSessions(0, 1)

	contains(t, r.at(time.Hour, "builds"), "The finished work of issue 12", "Trying that again.", "so no new session starts")
	contains(t, r.mustFailOn("builds", "13"), "still waits to be pushed, so no new session starts", "cook stop 12")
	r.report() // still one
	r.wantReady()
	// It isn't deleted as old unfinished work is.
	r.at(40*24*time.Hour, "builds")
	r.waiting(1)
	contains(t, r.unfinished(), "Issue 12, from the run of 2026-12-27 12:00:00, finished and waiting to be pushed")
	r.wantSessions(0, 1)

	r.hub.allowPushes()
	r.at(41*24*time.Hour, "builds")
	r.wantBuilt(12, 13)
	r.wantSessions(0, 2)
	r.closed()
	r.waiting(0)
	r.wantLabels("bug")
	if got := r.hub.git(r.hub.repo, "log", "--format=%s", "main.."+firstBranch); got != "build it" {
		t.Errorf("the branch adds %q", got)
	}
	contains(t, r.must("status", "12"), "It opened a pull request")
	lacks(t, r.unfinished(), "Issue 12")
}

func TestARefusedPushIsTriedAgainByHand(t *testing.T) {
	t.Parallel()
	r := newRefused(t, "builds")
	contains(t, r.mustFailOn("builds", "12"), "GitHub refuses the push", "cook stop 12")
	r.hub.allowPushes()
	contains(t, r.mustRun("builds", "12"), "Opened ")
	r.wantSessions(0, 1)
	r.wantBuilt(12)
	r.waiting(0)
}

func TestStopDropsFinishedWork(t *testing.T) {
	t.Parallel()
	t.Run("that was refused", func(t *testing.T) {
		t.Parallel()
		r := newRefused(t, "builds")
		out := r.must("stop", "12")
		contains(t, out, "Dropping the finished work of issue 12", "It was stopped")
		contains(t, r.handedOver(out), "this run was stopped by hand", "is kept on the server")
		r.waiting(0)
		contains(t, r.unfinished(), "Issue 12")
		lacks(t, r.unfinished(), "Issue 12, from the run of 2026-12-27 12:00:00, finished")
		r.hub.allowPushes()
		r.at(time.Hour, "builds")
		r.wantBuilt(13)
		r.closed()
	})
	t.Run("whose branch is on GitHub", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.hub.fail("open pull", 1)
		r.mustFail("builds")
		r.wantBranches(firstBranch)
		r.handedOver(r.must("stop", "12"))
		r.wantBranches()
		r.waiting(0)
	})
	t.Run("whose pull request is open", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.hub.fail("open pull, only the answer", 1)
		r.mustFail("builds")
		r.waiting(1)
		contains(t, r.must("stop", "12"), "It opened a pull request")
		r.wantBranches(firstBranch)
		r.wantBuilt(12)
		r.wantLabels("bug")
		r.waiting(0)
	})
	t.Run("of a follow-up", func(t *testing.T) {
		t.Parallel()
		r := newRunnable(t)
		r.opened("says", nil)
		tip := r.hub.tip(r.hub.pull().Head)
		r.hub.commentOnPull(comments("Do it.")...)
		r.answers(map[string]any{"reply": "Done."})
		r.hub.refusePushes()
		contains(t, r.mustFailOn("continues", "100"), "cook stop 100")
		r.waiting(1)
		r.must("stop", "100")
		r.waiting(0)
		r.waits(tip)
		contains(t, r.lastComment("gave up on", "C_0"), "Nothing was pushed", "stopped by hand")
	})
}

// Hours or days can lie between the end of a session and the push.
func TestADelayedPushIsCheckedAgain(t *testing.T) {
	t.Parallel()
	lift := func(r runnable, now string) {
		file := filepath.Join(r.dir, jobFiles, "jobs/build-issues/job.toml")
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		before, after, _ := strings.Cut(string(text), "lift = [")
		_, after, _ = strings.Cut(after, "]")
		r.write("jobs/build-issues/job.toml", before+"lift = ["+now+"]"+after)
		r.commit()
		r.mustApply()
	}
	for name, tt := range map[string]struct {
		claude  string
		prepare func(r runnable)
		change  func(r runnable)
		says    string
		comment string // or none
	}{
		"closed": {"builds", nil, func(r runnable) { r.hub.change(func(i *fakeIssue) { i.closed = true }) }, "issue 12 was closed", ""},
		"not ready": {"builds", nil, func(r runnable) { r.hub.change(func(i *fakeIssue) { i.labels = []string{"bug"} }) },
			"the label ready-for-agent was taken off issue 12", ""},
		"a hard limit": {"changes a CI workflow", func(r runnable) { r.hub.changeApp(workflowsToo); lift(r, `"ci-workflows"`) },
			func(r runnable) { lift(r, "") }, ".github/workflows/ci.yml", "`.github/workflows`, which this job may not do"},
		"the token": {"commits what becomes the token", nil, func(r runnable) { r.putToken(laterToken + "\n") },
			"token", "token"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			if tt.prepare != nil {
				tt.prepare(r)
			}
			r.hub.refusePushes()
			r.at(0, tt.claude)
			r.waiting(1)
			r.hub.allowPushes()
			tt.change(r)
			contains(t, r.at(time.Hour, "builds"), tt.says)
			r.nothingPublished()
			r.waiting(0)
			r.wantSessions(0, 1)
			comments := r.hub.commentsOn(12)
			if tt.comment == "" && len(comments) > 0 || tt.comment != "" && len(comments) != 1 {
				t.Fatalf("the issue has the comments %q", comments)
			}
			if tt.comment != "" {
				contains(t, comments[0], tt.comment)
				r.wantLabels("bug", "needs-maintainer")
			}
			r.closed()
		})
	}
	t.Run("changed", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.hub.refusePushes()
		r.at(0, "builds")
		r.hub.allowPushes()
		r.hub.change(func(i *fakeIssue) { i.body = "As JSON, please." })
		r.at(time.Hour, "builds")
		r.wantBuilt(12)
		contains(t, r.hub.pull().Body, "The issue changed after the build started.")
		r.wantSessions(0, 1)
	})
}

func TestADelayedFollowUpIsCheckedAgain(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change   func(r runnable)
		sessions int
		subjects string
	}{
		"closed":   {func(r runnable) { r.hub.closePull(100, false) }, 0, ""},
		"assigned": {func(r runnable) { r.hub.changePull(func(p *fakePull) { p.assignees = []string{"maintainer"} }) }, 0, "build it"},
		// The new session starts from the maintainer's commit.
		"pushed to": {func(r runnable) { r.hub.pushAs("maintainer", r.hub.pull().Head, "theirs.txt", "x") }, 1, "build it, by maintainer, do more"},
		"nothing":   {func(runnable) {}, 0, "build it, do more"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.opened("says", nil)
			r.hub.commentOnPull(comments("Do it.")...)
			r.answers(map[string]any{"reply": "Done."})
			r.hub.refusePushes()
			r.at(2*time.Hour, "continues")
			r.waiting(1)
			before := r.sessions()
			r.hub.allowPushes()
			tt.change(r)
			r.at(3*time.Hour, "continues")
			r.wantSessions(before, tt.sessions)
			r.waiting(0)
			if tt.subjects != "" {
				if got := r.subjects(); got != tt.subjects {
					t.Errorf("the branch adds %q, want %q", got, tt.subjects)
				}
			}
			replies := 0
			for _, c := range r.hub.pull().comments {
				if strings.Contains(c.body, "replied to") {
					replies++
				}
			}
			if want := strings.Count(tt.subjects, "do more"); replies != want {
				t.Errorf("there are %d replies, want %d", replies, want)
			}
		})
	}
}

func TestLostAnswersMakeNothingTwice(t *testing.T) {
	t.Parallel()
	for _, what := range []string{"push, only the answer", "open pull", "open pull, only the answer"} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.hub.fail(what, 2)
			r.mustFail("builds")
			r.waiting(1)
			contains(t, r.at(time.Hour, "builds"), "Trying that again.") // which can fail once more
			r.at(2*time.Hour, "builds")
			r.waiting(0)
			r.wantSessions(0, 1)
			r.wantBuilt(12)
			r.wantBranches(firstBranch)
			r.wantLabels("bug")
			if got := r.hub.pull().labels; !slices.Equal(got, []string{"needs-maintainer"}) {
				t.Errorf("the pull request has the labels %q", got)
			}
		})
	}
	t.Run("the runner is killed during the push", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.hub.beforeNextPush(func() { r.signal(12, syscall.SIGKILL) })
		r.at(0, "builds")
		eventually(t, "the push goes through without the runner", func() bool { return r.hub.tip(firstBranch) != "" })
		r.at(time.Hour, "builds")
		r.waiting(0)
		r.wantSessions(0, 1)
		r.wantBuilt(12)
		r.wantBranches(firstBranch)
		r.wantLabels("bug")
	})
	t.Run("the runner is killed during the push of a follow-up", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.opened("says", nil)
		head := r.hub.pull().Head
		tip := r.hub.tip(head)
		r.hub.commentOnPull(comments("Do it.")...)
		r.answers(map[string]any{"reply": "Done."})
		before := r.sessions()
		r.hub.beforeNextPush(func() { r.signal(100, syscall.SIGKILL) })
		r.at(2*time.Hour, "continues")
		eventually(t, "the push goes through without the runner", func() bool { return r.hub.tip(head) != tip })
		r.at(3*time.Hour, "continues")
		r.waiting(0)
		r.wantSessions(before, 1)
		if got := r.subjects(); got != "build it, do more" {
			t.Errorf("the branch adds %q", got)
		}
		r.lastComment("replied to", "C_0")
		if n := len(r.hub.pull().comments); n != 2 {
			t.Errorf("there are %d comments, want 2", n)
		}
	})
	for _, what := range []string{"push, only the answer", "rewrite", "comment", "comment, only the answer"} {
		t.Run("a follow-up, "+what, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.opened("says", twoDecisions)
			r.hub.commentOnPull(comments("Do it.")...)
			r.answers(map[string]any{"reply": "Done.", "decisions": []string{"New?"}})
			before := r.sessions()
			r.hub.fail(what, 5)
			r.at(2*time.Hour, "continues")
			r.hub.fail(what, 0)
			r.at(3*time.Hour, "continues")
			r.waiting(0)
			r.wantSessions(before, 1)
			if got := r.subjects(); got != "build it, do more" {
				t.Errorf("the branch adds %q", got)
			}
			r.lastComment("replied to", "C_0")
			if n := len(r.hub.pull().comments); n != 2 {
				t.Errorf("there are %d comments, want 2", n)
			}
			if n := strings.Count(r.hub.pull().Body, "New?"); n != 1 {
				t.Errorf("the text has the new decision %d times", n)
			}
		})
	}
}

func TestAnInterruptedRunByHandSaysHowToStartItAgain(t *testing.T) {
	t.Parallel()
	for name, s := range map[string]syscall.Signal{"ended": syscall.SIGTERM, "killed": syscall.SIGKILL} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			cmd := r.start("hangs", "12")
			var said strings.Builder
			cmd.Stdout, cmd.Stderr = &said, &said
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			r.waitFor("hanging")
			r.signal(12, s)
			if err := cmd.Wait(); err == nil {
				t.Error("cook run succeeded")
			}
			contains(t, said.String(), "cook run 12")
			contains(t, r.mustRun("builds", "12"), "Opened ")
		})
	}
}
