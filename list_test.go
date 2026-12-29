package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// newListed is a runnable with the issues 64, 71 and 62, whose lists are made of those.
func newListed(t *testing.T) runnable {
	t.Helper()
	r := newRunnable(t)
	r.hub.addIssue(64, "First", "")
	r.hub.addIssue(71, "Second", "")
	r.hub.addIssue(62, "Third", "")
	return r
}

// changeIssue changes an issue as a person does.
func (r runnable) changeIssue(number int, f func(*fakeIssue)) {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	name := fmt.Sprintf("owner/repo#%d", number)
	issue := r.hub.issues[name]
	f(&issue)
	r.hub.issues[name] = issue
}

func (r runnable) mustFailList(claude string, numbers ...string) string {
	r.t.Helper()
	out, err := r.run(claude, numbers...)
	if err == nil {
		r.t.Errorf("cook run succeeded:\n%s", out)
	}
	return out
}

// commands returns the processes of cook that carry out something.
func (r runnable) commands(name string) []process {
	return slices.DeleteFunc(processesIn(r.madeUpServer.dir), func(p process) bool {
		return !strings.HasPrefix(p.command, "cook "+name+" ")
	})
}

func (r runnable) listIsOver() {
	r.t.Helper()
	eventually(r.t, "the list ends", func() bool { return len(r.commands("carry-out-list")) == 0 })
}

// noRuns checks that nothing was started.
func (r runnable) noRuns() {
	r.t.Helper()
	if runs := namesIn(r.t, r.state("records")); len(runs) > 0 {
		r.t.Errorf("there are the runs %q", runs)
	}
}

func TestAListTakesOneRunAfterAnother(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	var going []int
	r.hub.whenAsked(func() { going = append(going, len(r.commands("carry-out"))) })
	out := r.mustRun("builds", "64", "71", "62")
	r.wantBuilt(64, 71, 62)
	if !slices.Equal(going, []int{1, 1, 1}) {
		t.Errorf("while each run read its issue, so many were going: %v", going)
	}
	pull := r.hub.url + "/owner/repo/pull/"
	inOrder(t, out, "goes on in the background", "cook stop --list 64",
		"=== 64, number 1 of 3 in the list ===", "Building issue 64", "=== 71, number 2 of 3 in the list ===", "Building issue 71",
		"=== 62, number 3 of 3 in the list ===", "Building issue 62",
		"The list is over:\n  64 opened a pull request: "+pull+"100\n  71 opened a pull request: "+pull+"101\n  62 opened a pull request: "+pull+"102\n")
	for _, number := range []string{"64", "71", "62"} {
		contains(t, r.must("status", number), "started by hand", "It opened a pull request")
		contains(t, r.must("logs", number), "Building issue "+number)
	}
	r.noWorkspace()
}

func TestAListGoesOnWithoutItsTerminal(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]string{"Ctrl-C": "\x03", "a closed terminal": hangUp} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newListed(t)
			gone, reached := make(chan struct{}), make(chan struct{})
			var once sync.Once
			r.hub.whenAsked(func() { once.Do(func() { close(reached) }); <-gone })
			said, err := converse(t, r.start("builds", "64", "71", "62"), func(said string) string {
				if !strings.Contains(said, "cook stop --list 64") {
					return ""
				}
				<-reached
				return end
			})
			if name == "Ctrl-C" {
				if err != nil {
					t.Errorf("cook run: %v", err)
				}
				contains(t, said, "The rest of the list 64 71 62 goes on in the background.")
			}
			close(gone)
			r.listIsOver()
			r.wantBuilt(64, 71, 62)
		})
	}
}

func TestAListGoesOnAfterARunWithoutAPullRequest(t *testing.T) {
	t.Parallel()
	for _, claude := range []string{"in turn, builds, crashes, crashes, builds", "in turn, builds, asks, builds"} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			r := newListed(t)
			inOrder(t, r.mustFailList(claude, "64", "71", "62"), "The list is over:", "64 opened",
				"71 ended without a pull request, and the issue says why. See: cook status 71", "62 opened")
			r.wantBuilt(64, 62)
		})
	}
	t.Run("killed", func(t *testing.T) {
		t.Parallel()
		r := newListed(t)
		cmd := r.start("in turn, hangs, builds", "64", "71")
		var out strings.Builder
		cmd.Stdout = &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		r.waitFor("hanging")
		r.signal(64, syscall.SIGKILL)
		if err := cmd.Wait(); err == nil {
			t.Error("cook run succeeded")
		}
		inOrder(t, out.String(), "The list is over:", "64 was killed. See: cook status 64", "71 opened")
		r.wantBuilt(71)
	})
}

func TestAListEndsWhenNoOtherRunCouldWork(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		claude  string
		prepare func(r runnable)
		says    []string
		built   []int
	}{
		"a check that fails on the base branch": {claude: "builds", prepare: func(r runnable) { r.setChecks([]string{"false"}, nil) },
			says: []string{"the job is broken until the checks pass", "64 failed"}},
		"no base branch": {claude: "builds", prepare: func(r runnable) { r.hub.git(r.hub.repo, "branch", "-m", "main", "old") },
			says: []string{"owner/repo has no branch main", "64 failed"}},
		"a usage limit": {claude: "in turn, builds, reaches the limit", built: []int{64},
			says: []string{"a usage limit of Claude is reached", "64 opened", "71 ended at a usage limit of Claude"}},
		"a refused push": {claude: "builds", prepare: func(r runnable) { r.hub.refusePushes() },
			says: []string{"GitHub refuses the push", "64 finished its work, and not all of that is on GitHub yet"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newListed(t)
			if tt.prepare != nil {
				tt.prepare(r)
			}
			out := r.mustFailList(tt.claude, "64", "71", "62")
			inOrder(t, out, append([]string{"No other run could work either, so the list ends: "}, tt.says...)...)
			contains(t, out, "62 wasn't started, because the list ended before")
			r.wantBuilt(tt.built...)
			contains(t, r.must("status", "62"), "62 of owner/repo has no run yet.", "In the list 64 71 62", "62 wasn't started, because the list ended before", "cook run 62")
		})
	}
}

func TestAListPushesFinishedWorkFirst(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	r.hub.refusePushes()
	r.mustFailOn("builds", "71")
	contains(t, r.mustFailList("builds", "64", "71"), "still waits to be pushed, so no new session starts")
	contains(t, r.must("status", "64"), "There is no run of 64")
	r.hub.allowPushes()
	inOrder(t, r.mustRun("builds", "64", "71"), "The list is over:", "64 opened", "71 opened")
	r.wantBuilt(71, 64)
	r.wantSessions(0, 2)
}

func TestAListAsksAndRefusesBeforeItsFirstRun(t *testing.T) {
	t.Parallel()
	const goesOn = "goes on in the background"
	r := newListed(t)
	r.changeIssue(64, func(i *fakeIssue) { i.closed = true })
	r.changeIssue(71, func(i *fakeIssue) { i.blockedBy = []int{12} })
	out := r.mustFailList("builds", "64", "71", "62", "999")
	contains(t, out, "nothing was started", "issue 64 is closed; reopen it", "reading issue 999")
	lacks(t, out, "[y/N]", goesOn)
	r.noRuns()

	contains(t, r.mustFailList("builds", "62", "71", "062"), "62 is in the list twice, so nothing was started")
	contains(t, r.mustFailList("builds", "62", "x"), `"x" isn't the number`)
	r.noRuns()

	r.changeIssue(64, func(i *fakeIssue) { i.closed, i.subIssues = false, 2 })
	r.answer = "y\nn\n"
	out = r.mustFailList("builds", "64", "71", "62")
	inOrder(t, out, "Issue 64 is split into sub-issues (2)", "Build it anyway? [y/N]", "Issue 71 is blocked by #12", "Build it anyway? [y/N]", "nothing was started")
	lacks(t, out, goesOn)
	r.noRuns()

	r.answer = "y\ny\n"
	inOrder(t, r.mustRun("builds", "64", "71", "62"), "Issue 64 is split", "Issue 71 is blocked by #12", goesOn, "The list is over:")
	r.wantBuilt(64, 71, 62)
}

func TestAListLooksAgainAtEachNumber(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	r.hub.addIssue(63, "Fourth", "")
	r.changeIssue(63, func(i *fakeIssue) { i.blockedBy = []int{12} })
	r.answer = "y\n"
	var once sync.Once
	r.hub.whenAsked(func() {
		once.Do(func() {
			r.changeIssue(71, func(i *fakeIssue) { i.closed = true })
			r.changeIssue(62, func(i *fakeIssue) { i.blockedBy = []int{12} })
		})
	})
	out := r.mustFailList("builds", "64", "71", "62", "63")
	inOrder(t, out, "The list is over:", "64 opened", "71 was skipped: issue 71 is closed; reopen it to have it built",
		"62 was skipped: Issue 62 is blocked by #12, which is still open. Nobody was asked about that", "63 opened")
	r.wantBuilt(64, 63)
	contains(t, r.must("status", "71"), "71 was skipped: issue 71 is closed")
	// A run of its own makes that old news.
	r.changeIssue(71, func(i *fakeIssue) { i.closed = false })
	r.setClock(startOfTests.Add(hour))
	r.mustRun("builds", "71")
	lacks(t, r.must("status", "71"), "skipped")
}

func TestAListTakesPullRequestsToo(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "nothing")
	r.opened("says", nil)
	r.hub.addIssue(64, "First", "")
	r.hub.commentOnPull(comments("Why CSV?")...)
	r.hub.changePull(func(p *fakePull) { p.assignees = []string{"maintainer"} })
	r.answers(map[string]any{"reply": "The issue asks for it."})
	r.answer = "y\n"
	out := r.mustRun("in turn, says, replies, says", "100", "64") // the first was that of opened
	inOrder(t, out, "Pull request 100 is assigned to maintainer", "goes on in the background", "Continuing pull request 100",
		"The list is over:", "100 answered the comments on the pull request: "+r.hub.url+"/owner/repo/pull/100", "64 opened a pull request")
}

// follows starts a list whose first session hangs, and returns what waits for its end.
func (r runnable) follows(claude string, numbers ...string) (end func() string) {
	r.t.Helper()
	cmd := r.start(claude, numbers...)
	var out strings.Builder
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.waitFor("hanging")
	return func() string {
		r.t.Helper()
		if err := cmd.Wait(); err == nil {
			r.t.Error("cook run succeeded")
		}
		return out.String()
	}
}

func TestStopTakesOneNumberOffAList(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	end := r.follows("in turn, hangs, builds", "64", "71", "62")
	contains(t, r.must("status", "62"), "62 of owner/repo has no run yet.", "It waits in the list 64 71 62, started 2026-12-27",
		"Before it: 64, which is going, then 71\n", "cook stop 62", "cook stop --list 62")
	contains(t, r.mustFailList("builds", "12", "62"), "62 waits in the list 64 71 62 already", "cook stop 62")

	changes := r.hub.changed()
	contains(t, r.must("stop", "71"), "71 is taken off the list 64 71 62, which goes on.")
	if got := r.hub.changed(); !slices.Equal(got, changes) {
		t.Errorf("cook changed issues: %q, before %q", got, changes)
	}
	contains(t, r.must("status", "71"), "71 was taken off the list with cook stop")
	contains(t, r.must("status", "62"), "Before it: 64, which is going\n")
	if out, err := r.do("stop", "71"); err == nil {
		t.Errorf("a second cook stop succeeded:\n%s", out)
	}
	contains(t, r.must("stop", "64"), "Stopping the run of issue 64", "It was stopped")
	inOrder(t, end(), "The list is over:", "64 was stopped", "71 was taken off the list with cook stop", "62 opened")
	r.wantBuilt(62)
}

func TestStopEndsAWholeList(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	end := r.follows("in turn, hangs, builds", "64", "71", "62")
	contains(t, r.must("stop", "--list", "62"), "Nothing more of the list 64 71 62 is started.", "Stopping the run of issue 64", "It was stopped")
	inOrder(t, end(), "The list is over:", "64 was stopped", "71 wasn't started, because the list was ended with cook stop", "62 wasn't started")
	r.wantBuilt()
	r.listIsOver()
	out, err := r.do("stop", "--list", "62")
	if err == nil {
		t.Error("a second cook stop --list succeeded")
	}
	contains(t, out, "62 isn't in a list that is going")
	// Its numbers are free for another one.
	r.mustRun("builds", "71", "62")
	r.wantBuilt(71, 62)
}

func TestAListThatIsEndedFromOutsideStaysEnded(t *testing.T) {
	t.Parallel()
	for name, signal := range map[string]syscall.Signal{"at a shutdown": syscall.SIGTERM, "killed": syscall.SIGKILL} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newListed(t)
			end := r.follows("in turn, hangs, builds", "64", "71")
			going := r.commands("carry-out-list")
			if len(going) != 1 {
				t.Fatalf("these work through a list: %v", going)
			}
			if err := syscall.Kill(going[0].pid, signal); err != nil {
				t.Fatal(err)
			}
			end()
			r.must("stop", "64")
			contains(t, r.must("status", "71"), "71 wasn't started, because the list was ended before its turn, such as by a reboot", "cook run 71")
			r.wantBuilt()
			r.mustRun("builds", "71", "62")
			r.wantBuilt(71, 62)
			if left, err := filepath.Glob(r.state("lists/*.progress")); err != nil || len(left) > 0 {
				t.Errorf("there is still %q (%v)", left, err)
			}
		})
	}
}

// The run beside the list left work that GitHub refused, so the list could end over it.
func TestStopTakesOffANumberAndDropsItsFinishedWork(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	end := r.follows("in turn, hangs, the run beside it, builds", "64", "71", "62")
	r.hub.refusePushes()
	contains(t, r.mustFailOn("builds", "71"), "GitHub refuses the push")
	r.waiting(1)
	contains(t, r.must("stop", "71"), "71 is taken off the list 64 71 62", "Dropping the finished work of issue 71", "It was stopped")
	r.waiting(0)
	r.hub.allowPushes()
	r.must("stop", "64")
	inOrder(t, end(), "The list is over:", "71 was taken off the list", "62 opened")
	r.wantBuilt(62)
}

func TestAListOutlastsAShortFaultOfGitHub(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		times int
		says  []string
		built []int
	}{
		"short": {1, []string{"64 opened", "71 opened", "62 opened"}, []int{64, 71, 62}},
		"long": {1000, []string{"No other run could work either, so the list ends: reading issue 71: GitHub answered 502", "64 opened",
			"71 wasn't started, because the list ended before", "62 wasn't started"}, []int{64}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newListed(t)
			var once sync.Once
			r.hub.whenAsked(func() { once.Do(func() { r.hub.fail("standing", tt.times) }) })
			out, err := r.run("builds", "64", "71", "62")
			if (err == nil) != (len(tt.built) == 3) {
				t.Errorf("cook run ended with %v", err)
			}
			inOrder(t, out, tt.says...)
			lacks(t, out, "skipped")
			r.wantBuilt(tt.built...)
		})
	}
}

func TestAListLinksAPullRequestWhoseRunFailed(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "nothing")
	r.opened("says", nil)
	r.hub.addIssue(64, "First", "")
	r.hub.commentOnPull(comments("Why CSV?")...)
	inOrder(t, r.mustFailList("in turn, says, crashes, crashes, says", "100", "64"), "The list is over:",
		"100 ended without a push, and a comment on the pull request says why: "+r.hub.url+"/owner/repo/pull/100. See: cook status 100", "64 opened")
}
