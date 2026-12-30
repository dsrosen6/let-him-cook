package main

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	waitsOnAPerson = "needs-maintainer"
	checkFails     = `because the check "echo \"check on $(git log -1 --format=%s)\" >> \"$STANDIN_SERVER/order\" …" fails once it is merged with main`
)

// wantWaiting checks whether the pull request has the label for what waits on a person.
func (r runnable) wantWaiting(want bool) {
	r.t.Helper()
	labels := []string{}
	if want {
		labels = append(labels, waitsOnAPerson)
	}
	if got := r.hub.pull().labels; !slices.Equal(got, labels) {
		r.t.Errorf("the pull request has the labels %q, want %q\n%s", got, labels, r.left("shift.log"))
	}
}

// relabel is what a person does with the labels of the pull request.
func (r runnable) relabel(labels ...string) {
	r.hub.changePulls(func(pulls []fakePull) { pulls[0].labels = labels })
}

// failsAndIsHeld has a start find out that the checks fail on pull request 100 merged with
// the base branch, while a usage limit keeps every run from starting.
func (r runnable) failsAndIsHeld() {
	r.t.Helper()
	r.numbered(startOfTests)
	r.reports("usage", uses(0.6, 0.1))
	contains(r.t, r.at(hour, "crashes"), "two migrations 12", "60% of the 5-hour window is used")
	r.wantSessions(0, 0)
}

func TestWaitingLabelComesOffWhenTheChecksFailOnTheMerge(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.failsAndIsHeld()
	r.wantWaiting(false)
	const next = "Pull request 100 is next: Add users, " + checkFails + "\n"
	out := r.status(hour)
	contains(t, out, "Nothing waits on a person.", next)
	contains(t, r.must("run"), "Next in owner/repo is pull request 100: Add users, "+checkFails+"\n")

	// Status goes by what the runner does, also when the label couldn't be changed.
	r.relabel(waitsOnAPerson)
	contains(t, r.status(hour), "Nothing waits on a person.", next)
	r.at(hour+time.Minute, "crashes")
	r.wantWaiting(false)
}

func TestWaitingLabelThatCannotBeChanged(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.numbered(startOfTests)
	r.reports("usage", uses(0.6, 0.1))
	r.hub.fail("label", 100)
	contains(t, r.at(hour, "crashes"), "Whether pull request 100 waits for a person couldn't be shown by its label", "60% of the 5-hour window is used")
	r.wantWaiting(true)
	contains(t, r.status(hour), "Nothing waits on a person.", "Pull request 100 is next: Add users, "+checkFails)
	r.hub.fail("label", 0)
	r.at(hour+time.Minute, "crashes")
	r.wantWaiting(false)

	// The same goes for putting it back.
	r.hub.changePulls(func(pulls []fakePull) { pulls[0].assignees = []string{"maintainer"} })
	r.hub.fail("label", 100)
	r.at(hour+2*time.Minute, "crashes")
	r.wantWaiting(false)
	r.hub.fail("label", 0)
	r.at(hour+3*time.Minute, "crashes")
	r.wantWaiting(true)
}

// No run takes the failure in these, and the pull request waits on a person again.
func TestWaitingLabelComesBackWithoutARun(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(r runnable){
		"after a push":           func(r runnable) { r.hub.pushAs("maintainer", "users", "fixed", "yes\n") },
		"with a new base branch": func(r runnable) { r.merged(startOfTests, map[string]string{"fixed": "yes\n"}) },
		"once it is assigned": func(r runnable) {
			r.hub.changePulls(func(pulls []fakePull) { pulls[0].assignees = []string{"maintainer"} })
		},
		"once it goes into another branch": func(r runnable) {
			r.hub.changePulls(func(pulls []fakePull) { pulls[0].Base = "release" })
		},
		"once it isn't the runner's any more": func(r runnable) {
			r.hub.changePulls(func(pulls []fakePull) { pulls[0].Body = "Closes #12\n" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.numbered(startOfTests)
			r.setChecks([]string{"test -e fixed || {\n" + oneTwelve + "\n}"}, nil)
			r.reports("usage", uses(0.6, 0.1))
			r.at(hour, "crashes")
			r.wantWaiting(false)
			change(r)
			contains(t, r.at(hour+time.Minute, "crashes"), "Nothing is left to do.")
			r.wantWaiting(true)
			r.wantSessions(0, 0)
			contains(t, r.status(hour+time.Minute), "Waits on a person:\n  100: Add users\n")

			// What a person takes off after that stays off.
			r.relabel()
			r.at(hour+2*time.Minute, "crashes")
			r.wantWaiting(false)
		})
	}
}

// The runner puts back only what it took off.
func TestWaitingLabelThatAPersonTookOff(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.numbered(startOfTests)
	r.relabel()
	r.reports("usage", uses(0.6, 0.1))
	r.at(hour, "crashes")
	r.hub.changePulls(func(pulls []fakePull) { pulls[0].assignees = []string{"maintainer"} })
	r.at(hour+time.Minute, "crashes")
	r.wantWaiting(false)
}

func TestWaitingLabelOfAConflict(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	now := startOfTests.Add(hour)
	r.merged(now, map[string]string{theirs: "theirs\n"}) // which has to wait for 30 minutes
	r.at(hour, "crashes")
	r.wantWaiting(false)
	contains(t, r.status(hour), "Nothing waits on a person.", "  100: Add an export\n     It has a conflict with main, where something was merged")

	const next = "pull request 100: Add an export, because it conflicts with main\n"
	r.setClock(now.Add(hour))
	contains(t, r.must("run"), "Next in owner/repo is "+next)
	r.hub.commentOnPull(comments("Do it.")...)
	contains(t, r.must("run"), "Add an export, because it has new comments, and it conflicts with main\n")
	r.hub.changePulls(func(pulls []fakePull) { pulls[0].comments = nil })

	// Somebody else resolves it.
	r.merged(startOfTests, map[string]string{theirs: "built\n"})
	r.at(2*hour, "crashes")
	r.wantWaiting(true)
}

func TestStatusOfAFailedMergeThatWaitsOnAPerson(t *testing.T) {
	t.Parallel()
	t.Run("assigned", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.failsAndIsHeld()
		r.hub.changePulls(func(pulls []fakePull) { pulls[0].assignees = []string{"maintainer"} })
		r.at(hour+time.Minute, "crashes")
		r.wantWaiting(true)
		out := r.status(hour + time.Minute)
		contains(t, out, "Waits on a person:\n  100: Add users\n     It is assigned to maintainer, so unassign it to have its merge with the base branch repaired.")
		lacks(t, out, "is next", "then merge or close")
		if strings.Count(out, "100: Add users") != 1 {
			t.Errorf("the pull request isn't there once:\n%s", out)
		}
	})
	t.Run("given up on", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.numbered(startOfTests)
		r.at(hour, "asks")
		r.wantWaiting(true)
		out := r.status(hour)
		contains(t, out, "Waits on a person:\n  100: Add users\n     Answer in a new comment, or run: cook run 100")
		lacks(t, out, "is next", "then merge or close")
	})
}

// A run that settles nothing leaves the work to the runner.
func TestWaitingLabelAfterARunThatIsNoTry(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, before := r.numbered(startOfTests)
	contains(t, r.at(hour, "reaches the limit"), "The run of pull request 100 ended: ")
	r.wantSessions(0, 1)
	r.wantWaiting(false)
	contains(t, r.status(hour), "Nothing waits on a person.")
	r.at(7*hour, "merges and renumbers")
	r.resolved(before)
	contains(t, r.status(7*hour), "Waits on a person:\n  100: Add an export\n     Read what it says now, then merge or close")
}

func TestWaitingLabelWhenARepairIsPushedLater(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, before := r.numbered(startOfTests)
	r.hub.refusePushes()
	contains(t, r.at(hour, "merges and renumbers"), "GitHub refuses the push")
	r.waiting(1)
	r.wantWaiting(false)
	r.hub.allowPushes()
	r.mustRun("crashes", "100") // by hand, so no choice puts the label right
	r.waiting(0)
	r.resolved(before)
}

// Without a runner, everything waits on a person.
func TestRemovalPutsTheWaitingLabelBack(t *testing.T) {
	t.Parallel()
	for name, told := range map[string]bool{"GitHub is told": true, "GitHub can't be told": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.failsAndIsHeld()
			r.deleteJob()
			if !told {
				r.hub.fail("label", 100)
			}
			out := r.mustRemove("apply", removal{})
			r.wantWaiting(told)
			const byHand = "Pull request 100 in owner/repo without the label for what waits on a person, because GitHub couldn't be told. Add it by hand."
			if told {
				lacks(t, out, byHand)
			} else {
				contains(t, out, byHand)
			}
		})
	}
}

// An issue can have both labels, until its run takes the waiting one off.
func TestReadyIssueDoesNotWaitOnAPerson(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	both := func(i *fakeIssue) { i.labels = append(i.labels, waitsOnAPerson) }
	r.hub.set(map[string]fakeIssue{
		"owner/repo#12": ready("First", both),
		"owner/repo#13": ready("Second", both),
		"owner/repo#14": ready("Assigned", func(i *fakeIssue) { both(i); i.assignees = []string{"colleague"} }),
	})
	out := r.status(0)
	inOrder(t, out, "Waits on a person:\n  14: Assigned\n     It is assigned to colleague", "Issue 12 is next: First\n", "Passed over:\n  13: Second\n     It comes after issue 12")
	if strings.Count(out, "14: Assigned") != 1 {
		t.Errorf("the issue isn't there once:\n%s", out)
	}
}

// Without what the runner would take, nobody can say what waits on a person.
func TestStatusWhenTheChoiceCannotBeMade(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.failsAndIsHeld()
	r.relabel(waitsOnAPerson)
	if err := os.WriteFile(r.state("merges/100.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := r.status(hour)
	contains(t, out, "- What waits on a person and what is ready: ", "merges/100.json")
	lacks(t, out, "Waits on a person:", "Nothing waits on a person", "is next")
}
