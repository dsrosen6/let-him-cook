package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// oneTwelve is a check that fails once there are two migrations 12. It writes down the
// commit that it runs on.
const oneTwelve = `echo "check on $(git log -1 --format=%s)" >> "$STANDIN_SERVER/order"
set -- migrations/12*
test $# -lt 2 || { echo "two migrations 12: $*"; exit 1; }`

const clashes = "failed-merge-" // starts the id of a merge that fails the checks

// numbered has two pull requests of the runner's that each add a migration 12 and change
// the newest number in the same way. The second is merged at that time, and git sees no
// conflict with the first. It returns the id of the merge that fails, and where the
// branch of the first ends.
func (r runnable) numbered(at time.Time) (id, tip string) {
	r.t.Helper()
	r.setChecks([]string{oneTwelve}, nil)
	r.merged(startOfTests.Add(-24*time.Hour), map[string]string{"migrations/newest": "11\n"})
	id = clashes + r.hub.tip("main")
	first := r.adds("users", 12, nil)
	r.hub.setPulls(first, r.adds("orders", 9, nil))
	r.merged(at, map[string]string{"migrations/newest": "12\n", "migrations/12_orders.sql": "orders\n"})
	r.hub.changePulls(func(pulls []fakePull) { pulls[1].closed, pulls[1].merged = true, true })
	r.answers(nil)
	return id, r.hub.tip(first.Head)
}

// adds returns a pull request that adds a migration 12, built for an issue.
func (r runnable) adds(name string, issue int, change func(*fakePull)) fakePull {
	r.t.Helper()
	r.hub.git(r.hub.repo, "branch", name, "main")
	r.hub.pushAs("maintainer", name, "migrations/12_"+name+".sql", name+"\n")
	r.hub.pushAs("maintainer", name, "migrations/newest", "12\n")
	p := fakePull{Title: "Add " + name, Head: name, Base: "main", Address: r.hub.url + "/owner/repo/pull/" + name, labels: []string{"needs-maintainer"},
		Body: fmt.Sprintf("Closes #%d\n\n<!-- let-him-cook: issue %d -->\n", issue, issue)}
	if change != nil {
		change(&p)
	}
	return p
}

func (g *fakeGitHub) changePulls(change func([]fakePull)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	change(g.pulls)
}

func TestTwoPullRequestsThatAddTheSameNumber(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	id, before := r.numbered(startOfTests)
	r.setClock(startOfTests.Add(hour))
	contains(t, r.must("run"), notPicked, // which runs no checks
		"  100: Add users\n     The checks still have to run on it merged with main. The next start does that by itself. To have that done now, run: cook run 100. You can also merge it without that.")
	r.order()

	out := r.shift("merges and renumbers")
	contains(t, out, "On pull request 100 merged with main, the check ", "two migrations 12: migrations/12_orders.sql migrations/12_users.sql",
		"Continuing pull request 100", "Nothing else is left to do.")
	contains(t, r.must("logs", "100"), "Having a session repair the merge with main.")
	r.wantOrder("check on Try the merge", "check on Try the merge", "check on their change", "check on Merge branch 'main'",
		"review of Merge branch 'main'")
	r.wantSessions(0, 1)
	r.resolved(before)
	files := r.hub.git(r.hub.repo, "ls-tree", "-r", "--name-only", "users", "migrations")
	if want := "migrations/12_orders.sql\nmigrations/13_users.sql\nmigrations/newest"; files != want {
		t.Errorf("the branch has %q, want %q", files, want)
	}

	told := r.left("claude.told")
	contains(t, told, "Pull request 100, built for issue 12, fails a check once it is merged with `main`. You are on its branch, and the runner has started merging `main` into it.",
		"this one ended with exit code 1:\n\n    echo \"check on", "<output>\ntwo migrations 12: ")
	lacks(t, told, "{{", "conflicts with", "These files have conflicts")
	review := r.left("review.message")
	contains(t, review, "continued to repair its merge with `main`, on which the checks failed")
	lacks(t, review, "{{")
	if comment := r.lastComment("replied to", id); !strings.HasSuffix(comment, "-->\nThe checks failed once `main` was merged. It is merged now, and they pass.") {
		t.Errorf("the comment is:\n%s", comment)
	}
	contains(t, r.must("status", "100"), "It repaired the merge of the pull request with the base branch")
	contains(t, r.must("run"), notPicked)
}

// Each merge is tested once, without a session and without a change on GitHub.
func TestMergeThatPassesUsesNoSession(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.setChecks([]string{oneTwelve}, nil)
	r.merged(startOfTests.Add(-24*time.Hour), map[string]string{"migrations/newest": "11\n"})
	r.hub.setPulls(r.adds("users", 12, nil),
		r.adds("orders", 9, func(p *fakePull) { p.assignees = []string{"maintainer"} }),
		r.adds("bills", 9, func(p *fakePull) { p.Base = "release" }))
	contains(t, r.at(hour, "crashes"), "Nothing else is left to do.")
	r.wantOrder("") // no branch is behind

	r.merged(startOfTests, map[string]string{"other.txt": "other\n"})
	contains(t, r.at(2*hour, "crashes"), "The checks pass on pull request 100 merged with main.", "Nothing else is left to do.")
	r.wantOrder("check on Try the merge")
	r.at(3*hour, "crashes")
	r.wantOrder("")
	r.merged(startOfTests, map[string]string{"other.txt": "another\n"})
	r.at(4*hour, "crashes")
	r.wantOrder("check on Try the merge")
	r.wantSessions(0, 0)
	r.wantReadings(0)
	r.noWorkspace()
	if len(r.hub.changed()) > 0 {
		t.Errorf("cook changed GitHub: %q", r.hub.changed())
	}
}

func TestAssignedPullRequestIsNotTested(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, before := r.numbered(startOfTests)
	assigned := func(names ...string) {
		r.hub.changePulls(func(pulls []fakePull) { pulls[0].assignees = names })
	}
	assigned("maintainer")
	r.order()
	contains(t, r.at(hour, "crashes"), "Nothing else is left to do.")
	r.wantOrder("")

	// It can also be assigned while it is tested.
	assigned()
	r.hub.whenPullRead(func(time int, p *fakePull) {
		if time == 2 { // the first was for the test, and this is the choice after it
			p.assignees = []string{"maintainer"}
		}
	})
	contains(t, r.at(2*hour, "crashes"), "two migrations 12", "Nothing else is left to do.")
	contains(t, r.must("run"), "It is assigned to maintainer, so unassign it to have its merge with the base branch repaired.")
	r.wantSessions(0, 0)
	r.waits(before)
}

func TestTestOfAMergeWaitsUntilNothingIsMerged(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, before := r.numbered(startOfTests.Add(hour))
	r.order()
	contains(t, r.at(hour+29*time.Minute, "merges and renumbers"), "Nothing else is left to do.")
	r.wantOrder("")
	r.at(hour+30*time.Minute, "merges and renumbers")
	r.resolved(before)
}

func TestMergeThatIsNotRepaired(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	id, before := r.numbered(startOfTests)
	contains(t, r.at(hour, "asks"), "Nothing else is left to do.")
	contains(t, r.lastComment("gave up on", id), "The merge with `main` isn't repaired and nothing was pushed, because a session has a question first:\n\n> Which list?",
		"Answer in a new comment, then add the `ready-for-agent` label.")
	r.waits(before)

	// What is merged later has it neither tested nor tried again.
	r.order()
	r.merged(startOfTests.Add(hour), map[string]string{"other.txt": "other\n"})
	contains(t, r.at(2*hour, "crashes"), "Nothing else is left to do.")
	r.wantOrder("")
	r.wantSessions(0, 1)

	// A new comment that is handed over does, also for the merge that is there by now.
	r.hub.handOver(comments("Both lists.")...)
	r.answers(map[string]any{"reply": "Both."})
	r.at(3*hour, "merges and renumbers")
	contains(t, r.left("claude.message"), "Both lists.", "It also fails a check once it is merged with `main`", "two migrations 12")
	contains(t, r.lastComment("replied to", "C_1", id), "Both.\n\nThe checks failed once `main` was merged. It is merged now, and they pass.")
	r.resolved(before)
}

func TestMergesAreTestedBeforeIssuesAreBuilt(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	id, _ := r.numbered(startOfTests)
	r.hub.addIssue(13, "Another", "")
	r.order()
	r.at(hour, "in turn, merges and renumbers, builds")
	r.lastComment("replied to", id)
	r.wantSessions(0, 2)
	order := r.order()
	if want := "check on build it"; order[0] != "check on Try the merge" || order[len(order)-2] != want {
		t.Errorf("this ran: %q", order)
	}
}

// hangsOnce has the first check on a merge hang, and later ones not.
func (r runnable) hangsOnce() {
	r.t.Helper()
	r.link("sleep")
	r.setChecks([]string{`case "$(git log -1 --format=%s)" in "Try the merge")
test -e "$STANDIN_SERVER/hanging" || { : > "$STANDIN_SERVER/hanging"; sleep 3600; } ;; esac`, oneTwelve}, nil)
}

// testsAMerge has a shift go that tests pull request 100 and hangs there.
func (r runnable) testsAMerge() (id, before string) {
	r.t.Helper()
	id, before = r.numbered(startOfTests)
	r.hangsOnce()
	r.setClock(startOfTests.Add(hour))
	r.elapse("crashes", 1)
	r.waitFor("hanging")
	return id, before
}

const testing100 = "testing pull request 100 merged with the base branch main"

func TestPauseWhileTheScheduleTestsAMerge(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	id, before := r.testsAMerge()
	contains(t, r.status(hour), "is working.\n", "- the shift of the schedule, which is "+testing100, "The shift is running the checks on it merged with main now.",
		"The shift that is going looks at it after what it does now.")

	said := make(chan string, 1)
	go func() {
		out, _ := r.do("pause")
		said <- out
	}()
	select {
	case out := <-said:
		contains(t, out, "The schedule of owner/repo is off", "The shift is "+testing100+". That ends by itself, and no run starts after it.", "cook pause --now")
		lacks(t, out, "No scheduled run is going", "Waiting")
	case <-time.After(time.Minute):
		t.Fatal("cook pause waits for the test")
	}
	if !r.shiftIsGoing() {
		t.Error("cook pause ended the shift")
	}
	out := r.status(hour)
	contains(t, out, "is working and paused.\n", testing100, "The job is paused, so run cook resume.")
	lacks(t, out, "The shift that is going looks at it")

	out = r.must("pause", "--now")
	contains(t, out, "Ending the shift, which is "+testing100+".", "The test has ended.", "the next start after cook resume makes it again")
	lacks(t, out, "No scheduled run is going")
	if r.shiftIsGoing() {
		t.Error("the shift is still going")
	}
	r.noWorkspace()
	r.waits(before)
	if left := namesIn(t, r.state("runs")); len(left) > 0 {
		t.Errorf("these folders of runs are left: %q", left)
	}
	for _, name := range []string{"apart", "merges/100.json"} {
		if _, err := os.Stat(r.state(name)); !os.IsNotExist(err) {
			t.Errorf("%s is there (%v)", name, err)
		}
	}
	if len(r.hub.changed()) > 0 {
		t.Errorf("cook changed GitHub: %q", r.hub.changed())
	}
	contains(t, r.must("pause", "--now"), "No scheduled run is going.")
	contains(t, r.status(hour), "is paused.\n")

	r.mustResume()
	r.order()
	r.at(2*hour, "in turn, merges and renumbers, builds")
	if order := r.order(); order[0] != "check on Try the merge" {
		t.Errorf("this ran: %q", order)
	}
	r.lastComment("replied to", id)
	if r.hub.tip("users") == before {
		t.Error("the merge wasn't repaired")
	}
}

func TestRehearseWhileAMergeIsTested(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.testsAMerge()
	out, err := r.do("rehearse")
	if err == nil {
		t.Error("cook rehearse succeeded")
	}
	contains(t, out, "a shift of the schedule is "+testing100+", so no rehearsal was started")
	r.must("pause", "--now")
}

func TestRemovalWhileAMergeIsTested(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.testsAMerge()
			r.deleteJob()
			out, err := r.remove(command, removal{runs: "n"})
			if err == nil {
				t.Error("it was removed beneath the test")
			}
			contains(t, out, "In owner/repo, the shift of the schedule, which is "+testing100, "nothing was changed")
			lacks(t, out, "between two runs")
			contains(t, r.mustRemove(command, removal{runs: "e"}), testing100, "Nothing goes on any more.")
			r.wantJob(false)
			r.noWorkspace()
		})
	}
}

func TestUpdateOfRootPartsWaitsForTheTestOfAMerge(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.testsAMerge()
	u.publish(otherUnits)
	over := u.waitsFor("owner/repo: the shift of the schedule, which is "+testing100, nil)
	u.must("pause", "--now")
	end := <-over
	if end.err != nil {
		t.Fatalf("cook update: %v\n%s", end.err, end.out)
	}
	contains(t, end.out, "To end it, run in a clone of that repo: cook pause --now")
	u.wantVersion("0.2.0")
}

// The checks also run outside of a run when they failed on the base branch before.
func TestPauseWhileABrokenJobIsTriedAgain(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.link("sleep")
	r.setChecks([]string{`test ! -e "$STANDIN_SERVER/hang" || { : > "$STANDIN_SERVER/hanging"; sleep 3600; }; exit 1`}, nil)
	contains(t, r.shift("builds"), "the job is broken until the checks pass")
	if err := os.WriteFile(filepath.Join(r.madeUpServer.dir, "hang"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.elapse("builds", 1)
	r.waitFor("hanging")
	const again = "trying again what failed before"
	contains(t, r.must("pause"), "The shift is "+again)
	contains(t, r.must("status"), "the shift of the schedule, which is "+again)
	out := r.must("pause", "--now")
	contains(t, out, "Ending the shift, which is "+again, "The shift has ended.")
	lacks(t, out, "No scheduled run is going")
	r.noWorkspace()
}

// A test that was stopped has shown nothing, so the next start makes it again.
func TestStopWhileAMergeIsTested(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	id, before := r.numbered(startOfTests)
	r.hangsOnce()
	going := r.start("crashes", "100")
	if err := going.Start(); err != nil {
		t.Fatal(err)
	}
	r.waitFor("hanging")
	r.must("stop", "100")
	_ = going.Wait()
	all := r.hub.pull().comments
	if want := "The checks on this pull request merged with `main` didn't finish, because this run was stopped by hand.\n\n" +
		"To have it tested again, wait for the next start."; len(all) != 1 || all[0].body != want {
		t.Errorf("the comments are %+v, want %q", all, want)
	}
	r.waits(before)
	if n := r.sessions(); n != 0 {
		t.Errorf("%d sessions started", n)
	}

	r.at(hour, "merges and renumbers")
	r.lastComment("replied to", id)
	r.resolved(before)
}

// A run by hand tests the merge itself.
func TestRunByHandRepairsAMerge(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	id, before := r.numbered(startOfTests)
	contains(t, r.mustRun("merges and renumbers", "100"), "Checking pull request 100 merged with main", "Having a session repair the merge with main.")
	r.lastComment("replied to", id)
	r.resolved(before)
}

// When the base branch fails by itself, no pull request is to blame.
func TestMergeOnABrokenBaseBranch(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, before := r.numbered(startOfTests)
	r.merged(startOfTests, map[string]string{"migrations/12_bills.sql": "bills\n"})
	contains(t, r.at(hour, "crashes"), "the job is broken until the checks pass on the base branch main")
	contains(t, r.report().body, "A command in `checks` fails on the base branch `main`.")
	r.wantSessions(0, 0)
	r.waits(before)
}
