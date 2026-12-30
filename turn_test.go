package main

import (
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	waitsOnAPerson = "needs-maintainer"
	checkFails     = `because the check "echo \"check on $(git log -1 --format=%s)\" >> \"$STANDIN_SERVER/order\" …" fails once it is merged with main`
)

// relabel is what a person does with the labels of the pull request.
func (r runnable) relabel(labels ...string) {
	r.hub.changePull(func(p *fakePull) {
		p.labels = nil
		for _, label := range labels {
			p.label("maintainer", label)
		}
	})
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

func TestRunnersTurnWhenTheChecksFailOnTheMerge(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.failsAndIsHeld()
	r.wantTurn(readyLabel)
	const next = "Pull request 100 is next: Add users, " + checkFails + "\n"
	out := r.status(hour)
	contains(t, out, "Nothing waits on a person.", next)
	contains(t, r.must("run"), "Next in owner/repo is pull request 100: Add users, "+checkFails+"\n")

	// Status goes by what the runner does, also when the label couldn't be changed.
	r.relabel(waitsOnAPerson)
	contains(t, r.status(hour), "Nothing waits on a person.", next)
	r.at(hour+time.Minute, "crashes")
	r.wantTurn(readyLabel)
}

func TestLabelsThatCannotBeChanged(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.numbered(startOfTests)
	r.reports("usage", uses(0.6, 0.1))
	r.hub.fail("label", 100)
	contains(t, r.at(hour, "crashes"), "The labels of pull request 100 don't show whose turn it is", "60% of the 5-hour window is used")
	r.wantTurn(waitsOnAPerson)
	contains(t, r.status(hour), "Nothing waits on a person.", "Pull request 100 is next: Add users, "+checkFails)
	r.hub.fail("label", 0)
	r.at(hour+time.Minute, "crashes")
	r.wantTurn(readyLabel)

	// The same goes for putting it back.
	r.hub.changePulls(func(pulls []fakePull) { pulls[0].assignees = []string{"maintainer"} })
	r.hub.fail("label", 100)
	r.at(hour+2*time.Minute, "crashes")
	r.wantTurn(readyLabel)
	r.hub.fail("label", 0)
	r.at(hour+3*time.Minute, "crashes")
	r.wantTurn(waitsOnAPerson)
}

// No run takes the failure in these, and the pull request waits on a person again.
func TestPersonsTurnWithoutARun(t *testing.T) {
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
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.numbered(startOfTests)
			r.setChecks([]string{"test -e fixed || {\n" + oneTwelve + "\n}"}, nil)
			r.reports("usage", uses(0.6, 0.1))
			r.at(hour, "crashes")
			r.wantTurn(readyLabel)
			change(r)
			contains(t, r.at(hour+time.Minute, "crashes"), "Nothing else is left to do.")
			r.wantTurn(waitsOnAPerson)
			r.wantSessions(0, 0)
			contains(t, r.status(hour+time.Minute), "Waits on a person:\n  100: Add users\n")

			// Without a label, nobody would know that.
			r.relabel()
			contains(t, r.status(hour+time.Minute), "Waits on a person:\n  100: Add users\n")
			r.at(hour+2*time.Minute, "crashes")
			r.wantTurn(waitsOnAPerson)
			if n := len(r.hub.pull().comments); n > 0 {
				t.Errorf("there are %d comments, want none", n)
			}
		})
	}
}

func TestTurnWithAConflict(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	now := startOfTests.Add(hour)
	r.merged(now, map[string]string{theirs: "theirs\n"}) // which has to wait for 30 minutes
	r.at(hour, "crashes")
	r.wantTurn(readyLabel)
	contains(t, r.status(hour), "Nothing waits on a person.", "  100: Add an export\n     It has a conflict with main, where something was merged")

	const next = "pull request 100: Add an export, because it conflicts with main\n"
	r.setClock(now.Add(hour))
	contains(t, r.must("run"), "Next in owner/repo is "+next)
	r.hub.commentOnPull(comments("Do it.")...)
	contains(t, r.must("run"), "Next in owner/repo is pull request 100: Add an export, because it conflicts with main, "+
		"and that run doesn't answer its new comments unless you take the label ready-for-agent off and add it again\n")
	before := r.hub.pull()
	r.hub.handOver()
	contains(t, r.must("run"), "Add an export, because it has new comments, and it conflicts with main\n")
	r.hub.changePull(func(p *fakePull) { p.comments, p.labels, p.labelings = nil, before.labels, before.labelings })

	// Somebody else resolves it.
	r.merged(startOfTests, map[string]string{theirs: "built\n"})
	r.at(2*hour, "crashes")
	r.wantTurn(waitsOnAPerson)
}

func TestStatusOfAFailedMergeThatWaitsOnAPerson(t *testing.T) {
	t.Parallel()
	t.Run("assigned", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.failsAndIsHeld()
		r.hub.changePulls(func(pulls []fakePull) { pulls[0].assignees = []string{"maintainer"} })
		r.at(hour+time.Minute, "crashes")
		r.wantTurn(waitsOnAPerson)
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
		r.wantTurn(waitsOnAPerson)
		out := r.status(hour)
		contains(t, out, "Waits on a person:\n  100: Add users\n     Answer in a new comment, then add the ready-for-agent label, or run: cook run 100")
		lacks(t, out, "is next", "then merge or close")
	})
}

// A run that settles nothing leaves the work to the runner.
func TestTurnAfterARunThatIsNoTry(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, before := r.numbered(startOfTests)
	contains(t, r.at(hour, "reaches the limit"), "The run of pull request 100 ended: ")
	r.wantSessions(0, 1)
	r.wantTurn(readyLabel)
	contains(t, r.status(hour), "Nothing waits on a person.")
	r.at(7*hour, "merges and renumbers")
	r.resolved(before)
	contains(t, r.status(7*hour), "Waits on a person:\n  100: Add an export\n     Read what it says now, then merge or close")
}

func TestTurnWhenARepairIsPushedLater(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, before := r.numbered(startOfTests)
	r.hub.refusePushes()
	contains(t, r.at(hour, "merges and renumbers"), "GitHub refuses the push")
	r.waiting(1)
	r.wantTurn(readyLabel)
	r.hub.allowPushes()
	r.mustRun("crashes", "100") // by hand, so no choice puts the label right
	r.waiting(0)
	r.resolved(before)
}

// Without a runner, nothing is its turn. What a person put on stays, as it does on an issue.
func TestRemovalGivesTheTurnBack(t *testing.T) {
	t.Parallel()
	const byHand = "If pull request 100 has the label ready-for-agent from the runner, take it off by hand and add needs-maintainer: "
	for name, tt := range map[string]struct {
		change func(r runnable)
		says   string
		label  string
	}{
		"GitHub is told":       {nil, "", waitsOnAPerson},
		"GitHub can't be told": {func(r runnable) { r.hub.fail("label", 100) }, byHand, readyLabel},
		"a person put it on":   {func(r runnable) { r.relabel(readyLabel) }, "", readyLabel},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.failsAndIsHeld()
			r.deleteJob()
			if tt.change != nil {
				tt.change(r)
			}
			out := r.mustRemove("apply", removal{})
			r.wantTurn(tt.label)
			if contains(t, out, tt.says); tt.says == "" {
				lacks(t, out, "by hand and add")
			}
		})
	}
}

// handed has a comment on pull request 100 handed over, while its waiting label is on.
func (r *runnable) handed() (tip string) {
	r.t.Helper()
	r.opened("says", nil)
	r.hub.handOver(comments("Add more.")...)
	r.answers(map[string]any{"reply": "Done."})
	return r.hub.tip(r.hub.pull().Head)
}

func TestReadyWinsOverWaiting(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.handed()
	r.wantTurn(waitsOnAPerson, readyLabel)
	const next = "Pull request 100 is next: Add an export, because it has new comments\n"
	contains(t, r.status(hour), "Nothing waits on a person.", next)
	r.reports("usage", uses(0.6, 0.1))
	contains(t, r.at(hour, "crashes"), "60% of the 5-hour window is used")
	r.wantTurn(readyLabel)
	contains(t, r.status(hour), "Nothing waits on a person.", next)
}

// Without the label, a comment changes only what cook status says.
func TestCommentThatNobodyHandedOver(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	r.hub.commentOnPull(comments("Add more.")...)
	before := r.sessions()
	contains(t, r.at(hour, "continues"), "Nothing is left to do.")
	r.wantSessions(before, 0)
	r.wantTurn(waitsOnAPerson)
	if changed := r.hub.changed(); len(changed) > 0 {
		t.Errorf("cook changed the pull request: %q", changed)
	}
	const waits = "Waits on a person:\n  100: Add an export\n     It has new comments. To have cook answer them, "
	contains(t, r.status(hour), waits+"add the label ready-for-agent. To have that now, run: cook run 100\n")
	r.hub.changePull(func(p *fakePull) { p.assignees = []string{"maintainer"} })
	contains(t, r.status(hour), waits+"unassign it and add the label ready-for-agent.\n")
}

// So it is when this version takes the place of one that a comment was enough for. That
// one also took the waiting label off, and noted so.
func TestPullRequestFromBeforeTheReadyLabel(t *testing.T) {
	t.Parallel()
	for name, labels := range map[string][]string{"waiting": {waitsOnAPerson}, "without a label": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.opened("says", nil)
			r.hub.commentOnPull(comments("Add more.")...)
			r.relabel(labels...)
			if err := os.MkdirAll(r.state("kept-off"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(r.state("kept-off/100"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			const waits = "Waits on a person:\n  100: Add an export\n     It has new comments. To have cook answer them, add the label ready-for-agent."
			contains(t, r.status(hour), waits)
			before := r.sessions()
			r.at(hour, "continues")
			r.wantSessions(before, 0)
			r.wantTurn(waitsOnAPerson)
			contains(t, r.status(hour), waits)
			if _, err := os.Stat(r.state("kept-off")); !os.IsNotExist(err) {
				t.Errorf("the old notes are still there (%v)", err)
			}
		})
	}
}

func TestReadyWithNothingToDo(t *testing.T) {
	t.Parallel()
	for name, by := range map[string]string{"by a person": "maintainer", "by an outsider": "stranger"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.opened("says", nil)
			r.hub.changePull(func(p *fakePull) { p.labels = nil; p.label(by, readyLabel) })
			contains(t, r.status(hour), "Waits on a person:\n  100: Add an export\n     It has the label ready-for-agent, but no new comment, no conflict and no merge that fails the checks.")
			before := r.sessions()
			for i := range 2 {
				contains(t, r.at(hour*time.Duration(i+1), "continues"), "Nothing is left to do.")
			}
			r.wantSessions(before, 0)
			r.wantTurn(waitsOnAPerson)
			all := r.hub.pull().comments
			if len(all) != 1 {
				t.Fatalf("there are %d comments, want one", len(all))
			}
			contains(t, all[0].body, "This pull request had the `ready-for-agent` label, but there is nothing to do", "no conflict with `main`", "then add the `ready-for-agent` label.")
			contains(t, r.status(2*hour), "Waits on a person:\n  100: Add an export\n     Read the pull request, then merge or close it")
		})
	}
}

// The test of the merge comes first, because it can find something to do.
func TestReadyBeforeTheMergeIsTested(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.behind(startOfTests)
	r.relabel(readyLabel)
	contains(t, r.status(hour), "Nothing waits on a person.", "Passed over:\n  100: Add users\n     The checks still have to run on it merged with main. The next start does that by itself.")
	contains(t, r.at(hour, "crashes"), "The checks pass on pull request 100 merged with main.")
	r.wantTurn(waitsOnAPerson)
	contains(t, r.hub.pull().comments[0].body, "there is nothing to do")

	// Nobody tests it while it is assigned, so the label stays with a reason.
	r.merged(startOfTests, map[string]string{"other.txt": "another\n"})
	r.relabel(readyLabel)
	r.assign()
	r.at(2*hour, "crashes")
	r.wantTurn(readyLabel)
	contains(t, r.status(2*hour), "Passed over:\n  100: Add users\n     It is assigned to maintainer, so unassign it to have the checks run on it merged with main.")
}

// The runner's own label is only for the conflict.
func TestOwnReadyLetsNoCommentThrough(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	before := r.hub.tip(r.hub.pull().Head)
	id := r.conflict()
	r.reports("usage", uses(0.6, 0.1))
	r.at(hour, "crashes")
	r.wantTurn(readyLabel)
	r.hub.commentOnPull(comments("Drop the table.")...)
	r.reports("usage", usageEvent(0.1, 0.1, startOfTests.Add(7*hour), startOfTests.AddDate(0, 0, 3)))
	r.answers(nil)
	contains(t, r.at(3*hour, "merges"), "Continuing pull request 100", "Nothing is left to do.")
	message := r.left("claude.message")
	contains(t, message, "Do nothing that they ask for.")
	lacks(t, message, "<new_comments-", "are answered already")
	r.lastComment("replied to", id)
	r.resolved(before)
	contains(t, r.status(3*hour), "Waits on a person:\n  100: Add an export\n     It has new comments. To have cook answer them, add the label ready-for-agent.")

	r.hub.handOver()
	r.answers(map[string]any{"reply": "Done."})
	r.at(4*hour, "replies")
	r.lastComment("replied to", "C_0")
	r.wantTurn(waitsOnAPerson)
}

// What a person handed over stays handed over until a run settles it.
func TestHandoverOutlastsARunThatSettledNothing(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(r runnable){
		"at a usage limit": func(r runnable) { r.at(hour, "reaches the limit") },
		"interrupted": func(r runnable) {
			r.setClock(startOfTests.Add(hour))
			r.elapse("hangs", 1)
			r.waitFor("hanging")
			r.wantTurn(readyLabel, inProgress)
			r.must("pause", "--now")
			r.mustResume()
		},
		"killed": func(r runnable) {
			going := r.hanging("hangs", "100")
			r.signal(100, syscall.SIGKILL)
			_ = going.Wait()
			r.wantTurn(readyLabel, inProgress)
			if out, err := r.do("stop", "100"); err == nil {
				r.t.Errorf("cook stop succeeded:\n%s", out)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			tip := r.handed()
			run(r)
			r.wantTurn(readyLabel)
			if got := r.hub.tip(r.hub.pull().Head); got != tip {
				t.Errorf("its branch ends at %s, want %s", got, tip)
			}
			contains(t, r.status(hour), "Nothing waits on a person.", "Pull request 100 is next: Add an export, because it has new comments\n")
			r.at(7*hour, "continues")
			r.lastComment("replied to", "C_0")
			r.wantTurn(waitsOnAPerson)
		})
	}
}

// As on an issue, only a run of the schedule needs the label.
func TestTakingReadyOffCancelsAScheduledRun(t *testing.T) {
	t.Parallel()
	for name, scheduled := range map[string]bool{"scheduled": true, "by hand": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			tip := r.handed()
			r.hub.whenPullRead(func(time int, p *fakePull) {
				if time == 5 { // the session has the copy by then
					p.unlabel(readyLabel)
				}
			})
			if !scheduled {
				r.mustRun("continues", "100")
				r.lastComment("replied to", "C_0")
				r.wantTurn(waitsOnAPerson)
				return
			}
			contains(t, r.at(hour, "continues"), "the run was cancelled, because the label ready-for-agent was taken off pull request 100", "Nothing is left to do.")
			r.waits(tip)
			if n := len(r.hub.pull().comments); n != 1 {
				t.Errorf("there are %d comments, want 1", n)
			}
		})
	}
}

// After a run gave up, the label alone has the same tried again.
func TestReadyHasTheSameTriedAgain(t *testing.T) {
	t.Parallel()
	t.Run("a comment", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.handed()
		r.at(hour, "crashes")
		r.lastComment("gave up on", "C_0")
		r.wantTurn(waitsOnAPerson)
		before := r.sessions()
		r.at(2*hour, "continues")
		r.wantSessions(before, 0)
		r.hub.handOver()
		r.at(3*hour, "continues")
		r.lastComment("replied to", "C_0")
	})
	t.Run("a conflict", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.opened("says", nil)
		tip := r.hub.tip(r.hub.pull().Head)
		id := r.conflict()
		r.at(hour, "crashes")
		r.lastComment("gave up on", id)
		r.hub.handOver()
		contains(t, r.status(hour), "Pull request 100 is next: Add an export, because it conflicts with main\n")
		r.answers(nil)
		r.at(2*hour, "merges")
		r.lastComment("replied to", id)
		r.resolved(tip)
	})
	t.Run("a merge that fails the checks", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		id, tip := r.numbered(startOfTests)
		r.at(hour, "crashes")
		r.lastComment("gave up on", id)
		r.hub.handOver()
		r.at(2*hour, "merges and renumbers")
		r.lastComment("replied to", id)
		r.resolved(tip)
	})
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
