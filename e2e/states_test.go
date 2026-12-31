package e2e

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/run"
)

// A state is one that an issue, a pull request, a run, a shift or the job can be in, and
// what cook makes of it. docs/states.md has a row for each. Each is looked at with the job on
// and with it paused, and has to keep to the rules in agrees.
type state struct {
	covers  []any            // constants of the package run, or the function that has an Apart
	bring   func(r runnable) // brings it about, by an hour after the start of the tests
	labels  string           // on GitHub, of what is open
	early   []int            // what has the waiting label although the runner takes it
	late    []int            // what waits on a person without that label until the next start
	number  string           // whose cook status and cook stop are looked at
	status  []string         // what cook status says, in order
	one     []string         // the same of cook status with the number
	paused  []string         // what cook status says while the job is paused, in order
	claude  string           // what the sessions of the next start do
	start   []string         // what that start says, or nothing to leave it out
	after   string           // the labels after that start
	goes    bool             // something is going, so it is ended in the place of a start
	pause   []string         // what cook pause says
	end     []string         // the command that ends it: cook pause --now unless there is another
	ended   []string         // what that says
	comment string           // what the last comment on the number says after all that
	more    func(r runnable) // looks at more, after all that
	fresh   bool             // nothing came since the last start, so why it ended has to fit the rest
}

const (
	pausedNow = "The job is paused, so run cook resume."
	takesIt   = "The start at 2026-12-27 "
	noneReady = "No issue and no pull request of cook's is ready"
	both      = "12: bug, Ready-for-agent | 13: bug, Ready-for-agent"
)

// behind has pull request 100 on a branch that is behind the base branch, where something was
// merged at that time.
func (r runnable) behind(at time.Time) {
	r.t.Helper()
	r.setChecks([]string{oneTwelve}, nil)
	r.merged(startOfTests.Add(-24*time.Hour), map[string]string{"migrations/newest": "11\n"})
	r.hub.setPulls(r.adds("users", 9, nil))
	r.merged(at, map[string]string{"other.txt": "other\n"})
	r.hub.change(func(i *fakeIssue) { i.labels = nil })
}

// inBackground starts something that goes on until a row ends it.
func (r runnable) inBackground(cmd *exec.Cmd) {
	r.t.Helper()
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = cmd.Wait() })
	r.waitFor("hanging")
}

func (r runnable) assign() {
	r.hub.changePulls(func(pulls []fakePull) { pulls[0].assignees = []string{"maintainer"} })
}

var states = map[string]state{
	// An issue.
	"ready": {
		covers: []any{run.Build, run.ComesAfter}, bring: func(r runnable) { r.hub.addIssue(13, "Another", "") },
		labels: both, number: "13",
		status: []string{"is idle.", "Nothing waits on a person.", "Issue 12 is next: Export the list\n" + takesIt, "takes it. To start it now, run: cook run 12",
			"  13: Another\n     It comes after issue 12, so wait, or start it now with: cook run 13\n"},
		one:    []string{"There is no run of 13 in owner/repo. Start one with: cook run 13"},
		paused: []string{"is paused.", "Issue 12 is next: Export the list\n" + pausedNow + " To start it now, run: cook run 12", "It comes after issue 12. " + pausedNow + " To start it now, run: cook run 13\n"},
		claude: "builds", start: []string{"Opened ", "Opened ", "Nothing is left to do."}, after: "12: bug | 13: bug | 100: needs-maintainer | 101: needs-maintainer",
	},
	"ready, but not for the schedule": {
		covers: []any{run.MarkedBy, run.Edited, run.IsBlocked, run.IsSplit, run.Assigned},
		bring: func(r runnable) {
			r.hub.set(map[string]fakeIssue{
				"owner/repo#12": {title: "Done", closed: true},
				"owner/repo#4":  {title: "Open"},
				"owner/repo#5":  ready("Marked", func(i *fakeIssue) { i.markedBy = "stranger" }),
				"owner/repo#6":  ready("Edited", func(i *fakeIssue) { i.editedBy = []string{"stranger"} }),
				"owner/repo#7":  ready("Blocked", func(i *fakeIssue) { i.blockedBy = []int{4} }),
				"owner/repo#8":  ready("Split", func(i *fakeIssue) { i.subIssues = 2 }),
				"owner/repo#9":  ready("Assigned", func(i *fakeIssue) { i.assignees = []string{"colleague"} }),
			})
		},
		labels: "4:  | 5: bug, Ready-for-agent | 6: bug, Ready-for-agent | 7: bug, Ready-for-agent | 8: bug, Ready-for-agent | 9: bug, Ready-for-agent",
		number: "9",
		status: []string{"Nothing waits on a person.", "Passed over:", "  5: Marked\n     The label", "so take it off and add it again.", "  6: Edited\n     Its title or text was edited",
			"  7: Blocked\n     It is blocked by #4", "  8: Split\n     It is split into sub-issues (2)", "  9: Assigned\n     It is assigned to colleague, so unassign it to have it built."},
		paused: []string{"  7: Blocked\n     It is blocked by #4, which is still open, so finish and close that one first."},
		start: []string{"Issue 5 was left until a person with write access adds the label ready-for-agent. Issue 6 was left until a person accepts the edit of an outsider. " +
			"Issue 7 was left because of an open issue in the way. Issue 8 was left because of sub-issues. Issue 9 was left because of an assignee. Nothing else is left to do."},
		after: "4:  | 5: bug, Ready-for-agent | 6: bug, needs-maintainer | 7: bug, Ready-for-agent | 8: bug, Ready-for-agent | 9: bug, Ready-for-agent",
	},
	"ready, with too many pull requests": {
		covers: []any{run.TooManyPulls, run.HasPull},
		bring: func(r runnable) {
			r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "max_open_pull_requests = 5", "max_open_pull_requests = 1", 1))
			r.commit()
			r.mustApply()
			r.hub.addIssue(13, "Another", "")
			r.hub.setPulls(r.adds("users", 13, nil))
		},
		labels: both + " | 100: needs-maintainer", number: "12",
		status: []string{"Waits on a person:\n  100: Add users\n     Read the pull request", "  12: Export the list\n     The number of open pull requests", "so merge or close one.",
			"  13: Another\n     It already has an open pull request, so merge or close that first: "},
		start: []string{"Issue 12 was left until fewer pull requests are open than max_open_pull_requests allows. " +
			"Issue 13 was left because of an open pull request. Nothing else is left to do."},
		after: both + " | 100: needs-maintainer",
	},
	"ready, and the stop time came": {
		bring: func(r runnable) {
			r.setSchedule(entry("*:0/15", "12:30"))
			r.hub.addIssue(13, "Another", "")
			r.hub.whenPulls(func() { r.setClock(startOfTests.Add(30 * time.Minute)) })
			r.at(0, "crashes")
			r.hub.whenPulls(nil)
		},
		labels: both, number: "13", fresh: true,
		status: []string{"is idle.", "The stop time has passed. Issue 12 and issue 13 were left for a later start.\n", "Issue 12 is next: Export the list\n" + takesIt},
		paused: []string{"Issue 12 and issue 13 were left for a later start.\n", "Issue 12 is next: Export the list\n" + pausedNow},
		claude: "builds", start: []string{"Opened ", "Opened ", "Nothing is left to do."}, after: "12: bug | 13: bug | 100: needs-maintainer | 101: needs-maintainer",
	},
	"ready, and a usage limit holds back only the next starts": {
		bring: func(r runnable) {
			r.setSchedule(dayAndNight...)
			r.reports("usage", uses(0.1, 0.21))
			r.at(hour, "crashes")
		},
		labels: "12: bug, Ready-for-agent", number: "12", fresh: true,
		status: []string{"is idle.", `So the start time "*-*-* 08..21:00/15" starts no run until 2026-12-30 12:00: 21% of the week is used, and max_week is 10.`,
			"Nothing waits on a person.", "Issue 12 is next: Export the list\n" + atNight + "takes it." + othersHeld + " To start it now, run: cook run 12"},
		paused: []string{"Issue 12 is next: Export the list\n" + pausedNow + " To start it now, run: cook run 12"},
		start:  []string{"21% of the week is used, and max_week is 10, so no run starts."}, after: "12: bug, Ready-for-agent",
	},
	"handed over": {
		covers: []any{run.EndHandedOver}, bring: func(r runnable) { r.at(0, "asks") },
		labels: "12: bug, needs-maintainer", number: "12", fresh: true,
		status:  []string{"Nothing is left to do.\n", "Waits on a person:\n  12: Export the list\n     Answer in a new comment, then add the ready-for-agent label, or run: cook run 12", noneReady},
		one:     []string{"It ended without a pull request, and the issue says why", "What to do: Answer in a new comment"},
		start:   []string{"Nothing is left to do."},
		after:   "12: bug, needs-maintainer",
		comment: "add the `ready-for-agent` label",
	},
	"cancelled": {
		covers: []any{run.EndCancelled},
		bring: func(r runnable) {
			going := r.hanging("hangs", "12")
			r.hub.change(func(i *fakeIssue) { i.closed = true })
			r.must("stop", "12")
			_ = going.Wait()
		},
		number: "12",
		status: []string{"is idle.", "Nothing waits on a person.", noneReady},
		one:    []string{"It was cancelled", "What to do: To have it built after all, reopen the issue"},
		start:  []string{"Nothing is left to do."},
	},
	"stopped": {
		covers: []any{run.EndStopped},
		bring: func(r runnable) {
			going := r.hanging("hangs", "12")
			r.must("stop", "12")
			_ = going.Wait()
		},
		labels: "12: bug, needs-maintainer", number: "12",
		status:  []string{"Waits on a person:\n  12: Export the list\n     To have it built again, add the ready-for-agent label, or run: cook run 12"},
		one:     []string{"It was stopped", "What to do: "},
		start:   []string{"Nothing is left to do."},
		after:   "12: bug, needs-maintainer",
		comment: "this run was stopped by hand",
	},

	// A run that settled nothing, so that the runner takes the same again.
	"interrupted": {
		covers: []any{run.EndInterrupted},
		bring: func(r runnable) {
			r.elapse("hangs", 1)
			r.waitFor("hanging")
			r.must("pause", "--now")
			r.mustResume()
		},
		labels: "12: bug, Ready-for-agent", number: "12",
		status: []string{"is idle.", "Nothing waits on a person.", "Issue 12 is next: Export the list\n" + takesIt},
		one:    []string{"It was interrupted", "The next start takes it again. To have it built before that, start it again with: cook run 12"},
		paused: []string{pausedNow + " To start it now, run: cook run 12"},
		claude: "builds", start: []string{"Opened "}, after: "12: bug | 100: needs-maintainer",
	},
	"failed": {
		covers: []any{run.EndFailed, run.MayPass}, bring: func(r runnable) { r.at(0, "loses the network") },
		labels: "12: bug, Ready-for-agent", number: "12",
		status: []string{"is idle.", "The last start failed: ", "Nothing yet, because that may pass by itself. The next start tries again.", "Issue 12 is next: Export the list\n" + takesIt},
		one:    []string{"It failed", "Once the cause is fixed, the next start takes it again."},
		paused: []string{"is paused.", "Nothing tries again before cook resume, because the job is paused.", pausedNow},
		claude: "builds", start: []string{"Opened "}, after: "12: bug | 100: needs-maintainer",
	},
	"killed": {
		covers: []any{run.EndKilled},
		bring: func(r runnable) {
			r.hub.change(func(i *fakeIssue) { i.labels = []string{waitsOnAPerson} })
			going := r.hanging("hangs", "12")
			r.signal(12, syscall.SIGKILL)
			_ = going.Wait()
		},
		labels: "12: in-progress", number: "12",
		status: []string{"The run of issue 12 was killed, and the labels on GitHub still say that it is going.", "Nothing, because the next start corrects that.", "cook stop 12", "cook run 12"},
		one:    []string{"It was killed.", "Start it again with: cook run 12"},
		paused: []string{"The run of issue 12 was killed", "To have that corrected now, run: cook stop 12."},
		start:  []string{"The labels of issue 12 no longer say that a run has it.", "Nothing is left to do."}, after: "12: needs-maintainer",
	},
	"at a usage limit of Claude": {
		covers: []any{run.EndLimit, run.AtLimit}, bring: func(r runnable) { r.at(0, "reaches the limit") },
		labels: "12: bug, Ready-for-agent", number: "12", fresh: true,
		status: []string{"is idle.", "The run of issue 12 ended: ", "Issue 12 was left for a later start.\n", "Nothing waits on a person.", "Issue 12 is next: Export the list\n", "The usage limits above hold it back. To start it now, run: cook run 12"},
		one:    []string{"The schedule takes it again once the limit has reset."},
		paused: []string{pausedNow + " To start it now, run: cook run 12"},
		start:  []string{"so no run starts. It resets at", "Issue 12 was left for a later start."}, after: "12: bug, Ready-for-agent",
	},
	"at a usage limit of Claude, by hand": {
		bring: func(r runnable) {
			r.hub.change(func(i *fakeIssue) { i.labels = nil })
			_, _ = r.run("reaches the limit", "12")
		},
		labels: "12: ", number: "12",
		status: []string{"Nothing waits on a person.", noneReady},
		one:    []string{"As long as it is ready, the schedule takes it once the limit has reset."},
	},
	"finished work waits": {
		covers: []any{run.EndWaits, run.PushRefused},
		bring: func(r runnable) {
			r.hub.addIssue(13, "Another", "")
			r.hub.refusePushes()
			r.at(0, "builds")
		},
		labels: both + " | 500: needs-maintainer", number: "12",
		status: []string{"is broken.", "GitHub refuses the push of finished work", "The next start tries again.", "The finished work of issue 12 waits to be pushed, and nothing new starts until it is.",
			"Each start tries again. To try now, run: cook run 12. To drop the work, run: cook stop 12", "Waits on a person:\n  500: ", "It closes by itself once a start works.",
			"It waits until the job isn't broken any more."},
		one: []string{"cook stop 12"},
		paused: []string{"is broken and paused.", "Nothing tries again before cook resume, because the job is paused.", "  500: ", "Nothing tries again before cook resume",
			"It waits until the job isn't broken any more. The job is paused too, so then run cook resume."},
		start: []string{"The finished work of issue 12 waits to be pushed. Trying that again."}, after: both + " | 500: needs-maintainer",
	},

	// A pull request of cook's.
	"opened": {
		covers: []any{run.EndOpened}, bring: func(r runnable) { r.at(0, "builds") },
		labels: "12: bug | 100: needs-maintainer", number: "100", fresh: true,
		status: []string{"is idle.", "Nothing is left to do.\n", "Waits on a person:\n  100: Add an export\n     Read the pull request, then merge or close it."},
		one:    []string{"There is no run of 100 in owner/repo since the one of issue 12 opened it. See that with: cook status 12"},
		start:  []string{"Nothing is left to do."}, after: "12: bug | 100: needs-maintainer",
	},
	"closed, and its issue is open": {
		bring: func(r runnable) {
			r.at(0, "builds")
			r.hub.closePull(100, false)
			r.at(time.Minute, "crashes")
		},
		labels: "12: bug, needs-maintainer", number: "12",
		status: []string{"Waits on a person:\n  12: Export the list\n     Its pull request is closed, and the issue is still open. To have it built again, add the ready-for-agent label. Otherwise close it."},
		one:    []string{"It opened a pull request", "What to do: Nothing, because its pull request is closed."},
		start:  []string{"Nothing is left to do."}, after: "12: bug, needs-maintainer",
	},
	"with a comment that nobody handed over": {
		covers: []any{run.NotHanded},
		bring: func(r runnable) {
			r.opened("says", nil)
			r.hub.commentOnPull(comments("Why?")...)
		},
		labels: "12: bug | 100: needs-maintainer", number: "100",
		status: []string{"Waits on a person:\n  100: Add an export\n     It has new comments. To have cook answer them, add the label ready-for-agent. To have that now, run: cook run 100\n", noneReady},
		start:  []string{"Nothing is left to do."}, after: "12: bug | 100: needs-maintainer",
	},
	"with a comment that was handed over": {
		covers: []any{run.FollowUp},
		bring: func(r runnable) {
			r.opened("says", nil)
			r.hub.handOver(comments("Why?")...)
			r.answers(map[string]any{"reply": "Because."})
		},
		labels: "12: bug | 100: needs-maintainer, ready-for-agent", early: []int{100}, number: "100",
		status: []string{"Nothing waits on a person.", "Pull request 100 is next: Add an export, because it has new comments\n" + takesIt},
		paused: []string{"Pull request 100 is next: Add an export, because it has new comments\n" + pausedNow},
		claude: "replies", start: []string{"Continuing pull request 100", "Replied on "}, after: "12: bug | 100: needs-maintainer",
	},
	"with a comment that was handed over, and it is assigned": {
		bring: func(r runnable) {
			r.opened("says", nil)
			r.hub.handOver(comments("Why?")...)
			r.assign()
			r.at(time.Minute, "crashes")
		},
		labels: "12: bug | 100: ready-for-agent", number: "100", fresh: true,
		status: []string{"Pull request 100 was left because of an assignee. Nothing else is left to do.\n",
			"Nothing waits on a person.", "Passed over:\n  100: Add an export\n     It is assigned to maintainer, so unassign it to have its new comments answered."},
		start: []string{"Pull request 100 was left because of an assignee. Nothing else is left to do."}, after: "12: bug | 100: ready-for-agent",
	},
	"with a comment, and marked ready by an outsider": {
		covers: []any{run.MarkedBy},
		bring: func(r runnable) {
			r.opened("says", nil)
			r.hub.commentOnPull(comments("Why?")...)
			r.hub.changePull(func(p *fakePull) { p.label("stranger", readyLabel) })
		},
		labels: "12: bug | 100: needs-maintainer, ready-for-agent", number: "100",
		status: []string{"Waits on a person:\n  100: Add an export\n     It has new comments. The label ready-for-agent was last added by stranger, who has no write access, so take it off and add it again."},
		start:  []string{"Nothing is left to do."}, after: "12: bug | 100: needs-maintainer, ready-for-agent",
	},
	"ready, with nothing to do": {
		covers: []any{run.NothingToDo},
		bring: func(r runnable) {
			r.opened("says", nil)
			r.hub.handOver()
		},
		labels: "12: bug | 100: needs-maintainer, ready-for-agent", number: "100",
		status: []string{"Waits on a person:\n  100: Add an export\n     It has the label ready-for-agent, but no new comment, no conflict and no merge that fails the checks. Comment what is to change, or take the label off.\n"},
		start:  []string{"Nothing is left to do."}, after: "12: bug | 100: needs-maintainer", comment: "there is nothing to do",
	},
	"answered": {
		covers: []any{run.EndAnswered},
		bring: func(r runnable) {
			r.hub.change(func(i *fakeIssue) { i.labels = nil })
			r.setClock(startOfTests)
			r.opened("says", nil)
			r.hub.handOver(comments("Why?")...)
			r.answers(map[string]any{"reply": "Because."})
			r.at(time.Minute, "replies")
		},
		labels: "12:  | 100: needs-maintainer", number: "100",
		status: []string{"Waits on a person:\n  100: Add an export\n     Read what it says now, then merge or close the pull request, or comment again and add the ready-for-agent label."},
		one:    []string{"It answered the comments on the pull request"},
		start:  []string{"Nothing is left to do."}, after: "12:  | 100: needs-maintainer",
	},
	"its merge isn't tested": {
		covers: []any{run.Untested}, bring: func(r runnable) { r.behind(startOfTests) },
		labels: "12:  | 100: needs-maintainer", number: "100",
		status: []string{"Waits on a person:\n  100: Add users\n     The checks still have to run on it merged with main. The next start does that by itself. To have that done now, run: cook run 100. You can also merge it without that.\n",
			noneReady},
		paused: []string{"Waits on a person:\n  100: Add users\n     The checks still have to run on it merged with main. " + pausedNow + " To have that done now, run: cook run 100. You can also merge it without that.\n"},
		start:  []string{"The checks pass on pull request 100 merged with main."}, after: "12:  | 100: needs-maintainer",
		more: func(r runnable) {
			contains(r.t, r.must("status"), "Waits on a person:\n  100: Add users\n     Read the pull request, then merge or close it")
		},
	},
	"its merge isn't tested, and an issue is ready": {
		bring: func(r runnable) {
			r.behind(startOfTests)
			r.hub.addIssue(13, "Another", "")
		},
		labels: "12:  | 13: bug, Ready-for-agent | 100: needs-maintainer", number: "13",
		status: []string{"Waits on a person:\n  100: Add users\n", "Issue 13 is next: Another\n" + takesIt, "takes it once the checks ran on pull request 100 merged with main."},
		paused: []string{"Issue 13 is next: Another\n" + pausedNow},
		claude: "builds", start: []string{"The checks pass on pull request 100 merged with main.", "Opened "}, after: "12:  | 13: bug | 100: needs-maintainer | 101: needs-maintainer",
	},
	"its merge isn't tested, and something was just merged": {
		bring: func(r runnable) {
			r.behind(startOfTests.Add(hour))
			r.at(hour, "crashes")
		},
		labels: "12:  | 100: needs-maintainer", number: "100", fresh: true,
		status: []string{"The test of pull request 100 merged with main was left for a start at 2026-12-27 13:30 or later, because something had just been merged into main. Nothing else is left to do.\n", "Waits on a person:\n  100: Add users\n     The checks still have to run on it merged with main, where something was merged less than 30 minutes ago. " +
			"A start does that by itself once those have passed. To have that done now, run: cook run 100. You can also merge it without that.\n"},
		paused: []string{"Waits on a person:", "less than 30 minutes ago. " + pausedNow},
		start:  []string{"The checks pass on pull request 100 merged with main.", "Nothing is left to do."}, after: "12:  | 100: needs-maintainer",
	},
	"its merge isn't tested, something was just merged, and a comment that nobody handed over": {
		bring: func(r runnable) {
			r.behind(startOfTests.Add(hour))
			r.hub.commentOnPull(comments("Why?")...)
			r.at(hour, "crashes")
		},
		labels: "12:  | 100: needs-maintainer", number: "100", fresh: true,
		status: []string{"The test of pull request 100 merged with main was left for a start at 2026-12-27 13:30 or later, because something had just been merged into main. Nothing else is left to do.\n", "Waits on a person:\n  100: Add users\n     It has new comments."},
		start:  []string{"The checks pass on pull request 100 merged with main.", "Nothing is left to do."}, after: "12:  | 100: needs-maintainer",
	},
	"with a conflict, and something was just merged": {
		covers: []any{run.NotCalm},
		bring: func(r runnable) {
			r.hub.change(func(i *fakeIssue) { i.labels = nil })
			r.opened("says", nil)
			r.merged(startOfTests.Add(hour), map[string]string{theirs: "theirs\n"})
			r.at(hour, "crashes")
		},
		labels: "12:  | 100: ready-for-agent", number: "100", fresh: true,
		status: []string{"Pull request 100 was left for a start at 2026-12-27 13:30 or later, because something had just been merged into main. Nothing else is left to do.\n", "Nothing waits on a person.", "  100: Add an export\n     It has a conflict with main, where something was merged less than 30 minutes ago, so wait, or have it resolved now with: cook run 100"},
		paused: []string{"Nothing waits on a person.", "less than 30 minutes ago. " + pausedNow + " To have it resolved now, run: cook run 100"},
		claude: "asks", start: []string{"Continuing pull request 100"}, after: "12:  | 100: needs-maintainer",
	},
	"with a conflict, and a comment that nobody handed over": {
		bring: func(r runnable) {
			r.failsAndIsHeld()
			r.hub.commentOnPull(comments("Why?")...)
		},
		labels: "12: bug, Ready-for-agent | 100: ready-for-agent", number: "100",
		status: []string{"Nothing waits on a person.", "Pull request 100 is next: Add users, " + checkFails +
			", and that run doesn't answer its new comments unless you take the label ready-for-agent off and add it again\nThe usage limits above hold it back."},
		start: []string{"60% of the 5-hour window is used"}, after: "12: bug, Ready-for-agent | 100: ready-for-agent",
	},
	"its merge fails the checks": {
		covers: []any{run.Conflict}, bring: func(r runnable) { r.failsAndIsHeld() },
		labels: "12: bug, Ready-for-agent | 100: ready-for-agent", number: "100", fresh: true,
		status: []string{"so no run starts. It resets at", "Pull request 100 was left for a later start. Issue 12 was left because of an open pull request.\n", "Nothing waits on a person.", "Pull request 100 is next: Add users, " + checkFails + "\nThe usage limits above hold it back."},
		paused: []string{"Nothing waits on a person.", "Pull request 100 is next: Add users, " + checkFails + "\n" + pausedNow},
		start:  []string{"60% of the 5-hour window is used"}, after: "12: bug, Ready-for-agent | 100: ready-for-agent",
	},
	"its merge failed the checks, and the base branch moved since": { // so it may still break that
		bring: func(r runnable) {
			r.failsAndIsHeld()
			r.merged(startOfTests, map[string]string{"other.txt": "other\n"})
		},
		labels: "12: bug, Ready-for-agent | 100: ready-for-agent", number: "100",
		status: []string{"Nothing waits on a person.", "  100: Add users\n     The checks still have to run on it merged with main. The next start does that by itself. To have that done now, run: cook run 100\n"},
		paused: []string{"Nothing waits on a person.", "  100: Add users\n     The checks still have to run on it merged with main. " + pausedNow + " To have that done now, run: cook run 100\n"},
		start:  []string{"two migrations 12"}, after: "12: bug, Ready-for-agent | 100: ready-for-agent",
	},
	"its merge fails the checks, and it is assigned": {
		bring: func(r runnable) {
			r.failsAndIsHeld()
			r.assign()
		},
		labels: "12: bug, Ready-for-agent | 100: ready-for-agent", late: []int{100}, number: "100",
		status: []string{"Waits on a person:\n  100: Add users\n     It is assigned to maintainer, so unassign it to have its merge with the base branch repaired."},
		start:  []string{"Issue 12 was left because of an open pull request. Nothing else is left to do."}, after: "12: bug, Ready-for-agent | 100: needs-maintainer",
	},
	"its merge failed the checks, and a push fixed that": {
		bring: func(r runnable) {
			r.failsAndIsHeld()
			r.hub.git(r.hub.repo, "branch", "-f", "users", "main")
			r.hub.pushAs("maintainer", "users", "fixed", "yes\n")
		},
		labels: "12: bug, Ready-for-agent | 100: ready-for-agent", late: []int{100}, number: "100",
		status: []string{"Waits on a person:\n  100: Add users\n     Read the pull request, then merge or close it"},
		start:  []string{"Issue 12 was left because of an open pull request. Nothing else is left to do."}, after: "12: bug, Ready-for-agent | 100: needs-maintainer",
	},

	// The job, when nothing goes on.
	"a label is gone": {
		covers: []any{run.LabelGone}, bring: func(r runnable) { r.hub.lack(inProgress) },
		labels: "12: bug, Ready-for-agent", number: "12",
		status: []string{"The next start would fail: ", "Issue 12 is next: Export the list\nIt waits until what is wrong on GitHub is fixed."},
		paused: []string{"It waits until what is wrong on GitHub is fixed. The job is paused too, so then run cook resume."},
		start:  []string{"has no label in-progress"}, after: "12: bug, Ready-for-agent | 500: needs-maintainer",
	},
	"a part of cook is missing": {
		bring: func(r runnable) {
			if err := os.Remove(filepath.Join(r.madeUpServer.dir, jobunit.UnitFiles(os.Getuid())[0].Name)); err != nil {
				r.t.Fatal(err)
			}
		},
		labels: "12: bug, Ready-for-agent", number: "12",
		status: []string{"cook isn't installed as a whole, so no run can start.", "Issue 12 is next: Export the list\nIt waits until cook has what is missing."},
		paused: []string{"It waits until cook has what is missing. The job is paused too, so then run cook resume."},
	},

	// What goes on.
	"a scheduled run": {
		covers: []any{run.HasRun}, goes: true,
		bring: func(r runnable) {
			r.hub.addIssue(13, "Another", "")
			r.elapse("hangs", 1)
			r.waitFor("hanging")
		},
		labels: "12: bug, Ready-for-agent, in-progress | 13: bug, Ready-for-agent", number: "12",
		status: []string{"is working.", "- the scheduled run of issue 12, now at: ", "Issue 13 is next: Another\nThe shift that is going looks at it after its current run."},
		one:    []string{"Going for ", "To end it, run: cook stop 12"},
		pause:  []string{"The scheduled run of 12 finishes. To end it at once, run: cook pause --now"},
		paused: []string{"is working and paused.", "Issue 13 is next: Another\n" + pausedNow},
		ended:  []string{"Ending the run of 12.", "The scheduled run of 12 has ended.", "It was interrupted"},
		after:  both,
	},
	"a scheduled run of a pull request": {
		goes: true,
		bring: func(r runnable) {
			r.hub.change(func(i *fakeIssue) { i.labels = nil })
			r.setClock(startOfTests)
			r.opened("says", nil)
			r.hub.handOver(comments("Why?")...)
			r.elapse("hangs", 1)
			r.waitFor("hanging")
		},
		labels: "12:  | 100: ready-for-agent, in-progress", number: "100",
		status: []string{"is working.", "- the scheduled run of pull request 100, now at: ", "Nothing waits on a person."},
		one:    []string{"Going for ", "To end it, run: cook stop 100"},
		pause:  []string{"The scheduled run of 100 finishes. To end it at once, run: cook pause --now"},
		paused: []string{"is working and paused.", "Nothing waits on a person."},
		ended:  []string{"Ending the run of 100.", "It was interrupted"}, after: "12:  | 100: ready-for-agent",
	},
	"a run by hand": {
		goes: true, bring: func(r runnable) { r.inBackground(r.start("hangs", "12")) },
		labels: "12: bug, Ready-for-agent, in-progress", number: "12",
		status: []string{"is working.", "- the run by hand of issue 12, now at: ", "Nothing waits on a person."},
		one:    []string{"Going for ", "To end it, run: cook stop 12"},
		pause:  []string{"The run of 12 was started by hand and goes on. To end it, run: cook stop 12", "No scheduled run is going."},
		paused: []string{"is working and paused."},
		end:    []string{"stop", "12"}, ended: []string{"It was stopped"}, after: "12: bug, needs-maintainer", comment: "this run was stopped by hand",
	},
	"a run by hand, and a start finds nothing else": {
		goes: true, fresh: true,
		bring: func(r runnable) {
			r.inBackground(r.start("hangs", "12"))
			r.at(hour, "crashes")
		},
		labels: "12: bug, Ready-for-agent, in-progress", number: "12",
		status: []string{"is working.", "Issue 12 was left to a run that was going already. Nothing else is left to do.\n", "- the run by hand of issue 12, now at: "},
		pause:  []string{"The run of 12 was started by hand and goes on. To end it, run: cook stop 12", "No scheduled run is going."},
		paused: []string{"is working and paused."},
		end:    []string{"stop", "12"}, ended: []string{"It was stopped"}, after: "12: bug, needs-maintainer",
	},
	"a list": {
		goes: true,
		bring: func(r runnable) {
			r.hub.addIssue(13, "Another", "")
			r.inBackground(r.start("hangs", "12", "13"))
		},
		labels: "12: bug, Ready-for-agent, in-progress | 13: bug, Ready-for-agent", number: "13",
		status: []string{"is working.", "the list 12 13", "these still wait: 13", "Issue 13 is next: Another\nIt waits in a list, so see what comes before it with: cook status 13"},
		one:    []string{"It waits in the list 12 13", "Before it: 12, which is going"},
		pause:  []string{"The run of 12 was started by hand and goes on.", "The list 12 13 was started by hand and goes on too. To end all of it, run: cook stop --list 13"},
		paused: []string{"It waits in a list, so see what comes before it with: cook status 13"},
		end:    []string{"stop", "--list", "13"}, after: "12: bug, needs-maintainer | 13: bug, Ready-for-agent",
	},
	"a test of a merge": {
		covers: []any{"testMerge"}, goes: true,
		bring: func(r runnable) {
			r.hub.change(func(i *fakeIssue) { i.labels = nil })
			r.testsAMerge()
		},
		labels: "12:  | 100: needs-maintainer", number: "100",
		status: []string{"is working.", "- the shift of the schedule, which is " + testing100,
			"Waits on a person:\n  100: Add users\n     The shift is running the checks on it merged with main now. You can also merge it without that.\n"},
		one:    []string{"There is no run of 100", "The shift is " + testing100 + " now. To end that, run: cook pause --now"},
		pause:  []string{"The shift is " + testing100 + ". That ends by itself, and no run starts after it. To end it at once, run: cook pause --now"},
		paused: []string{"is working and paused.", "The shift is running the checks on it merged with main now."},
		ended:  []string{"Ending the shift, which is " + testing100 + ".", "The test has ended. Unless it had a result by then, the next start after cook resume makes it again."},
		after:  "12:  | 100: needs-maintainer",
	},
	"a new try of what failed": {
		covers: []any{"tryAgain", run.ChecksFail}, goes: true,
		bring: func(r runnable) {
			r.link("sleep")
			r.setChecks([]string{`test ! -e "$STANDIN_SERVER/hang" || { : > "$STANDIN_SERVER/hanging"; sleep 3600; }; exit 1`}, nil)
			r.at(0, "builds")
			r.reports("hang", "")
			r.setClock(startOfTests.Add(hour))
			r.elapse("builds", 1)
			r.waitFor("hanging")
		},
		labels: "12: bug, Ready-for-agent | 500: needs-maintainer", number: "12",
		status: []string{"is broken and working.", "The next start tries again.", "- the shift of the schedule, which is trying again what failed before", "Issue 12 is next: Export the list\nIt waits until the job isn't broken any more."},
		pause:  []string{"The shift is trying again what failed before. That ends by itself"},
		paused: []string{"is broken and working and paused."},
		ended:  []string{"Ending the shift, which is trying again what failed before.", "The shift has ended."},
		after:  "12: bug, Ready-for-agent | 500: needs-maintainer",
	},
	"a reading of the usage": {
		covers: []any{"takeReading"}, goes: true,
		bring: func(r runnable) {
			r.env = append(r.env, "STANDIN_CLAUDE_STANDIN=hangs")
			r.elapse("builds", 1)
			r.waitFor("hanging")
		},
		labels: "12: bug, Ready-for-agent", number: "12",
		status: []string{"is working.", "- the shift of the schedule, which is reading how much of the usage limits is used", "The shift that is going looks at it after what it does now."},
		pause:  []string{"The shift is reading how much of the usage limits is used. That ends by itself"},
		paused: []string{pausedNow},
		ended:  []string{"The shift has ended."}, after: "12: bug, Ready-for-agent",
	},
	"a push of finished work": {
		covers: []any{"sendFinished"}, goes: true,
		bring: func(r runnable) {
			r.hub.refusePushes()
			r.at(0, "builds")
			r.hub.allowPushes()
			reached := make(chan struct{})
			r.hub.beforeNextPush(func() {
				close(reached)
				comes(func() bool { _, err := os.Stat(filepath.Join(r.madeUpServer.dir, "ending")); return err == nil })
			})
			r.setClock(startOfTests.Add(hour))
			r.elapse("builds", 1)
			<-reached
		},
		labels: "12: bug, Ready-for-agent | 500: needs-maintainer", number: "12",
		status: []string{"- the scheduled run of issue 12, now at: Publishing the finished work."},
		pause:  []string{"The shift is publishing the finished work of issue 12. That ends by itself"},
		ended:  []string{"Ending the shift, which is publishing the finished work of issue 12.", "The shift has ended."},
		after:  "12: bug, Ready-for-agent | 500: needs-maintainer",
	},
	"an update of cook": {
		covers: []any{"awaitHold"}, goes: true,
		bring: func(r runnable) {
			gate, err := run.CloseGate(r.home())
			if err != nil {
				r.t.Fatal(err)
			}
			r.t.Cleanup(gate.Open)
			r.elapse("builds", 1)
			eventually(r.t, "the shift waits", func() bool { return strings.Contains(r.left("shift.log"), "Waiting, because") })
		},
		labels: "12: bug, Ready-for-agent", number: "12",
		status: []string{"- the shift of the schedule, which is waiting until cook update has changed", "- cook update, which lets no new run start", "It waits until cook update has ended."},
		pause:  []string{"The shift is waiting until cook update has changed the parts of cook that need root. That ends by itself"},
		paused: []string{"It waits until cook update has ended. The job is paused too, so then run cook resume."},
		ended:  []string{"The shift has ended."}, after: "12: bug, Ready-for-agent",
	},
	"a rehearsal": {
		goes: true,
		bring: func(r runnable) {
			_, wait := r.rehearsing()
			r.t.Cleanup(func() { _, _ = wait() })
		},
		labels: "12: bug, Ready-for-agent", number: "12",
		status: []string{"is rehearsing.", "- a rehearsal, which starts no run", "Issue 12 is next: Export the list\n" + takesIt},
		pause:  []string{"A rehearsal is going, which starts no run."},
		paused: []string{"is rehearsing and paused.", pausedNow},
		ended:  []string{"Ending the rehearsal.", "The rehearsal has ended."}, after: "12: bug, Ready-for-agent",
	},
}

// everyCause covers those that a start can't get past, all of which cook says in the same way.
var everyCause = []run.Cause{run.ChecksFail, run.FullChecksFail, run.UnitFails, run.GitHubApp, run.ClaudeToken, run.ClaudeCode, run.LabelGone, run.BaseGone, run.IssuesOff,
	run.Crashed, run.PushRefused, run.MayPass, run.NoUsage}

// elsewhere is what other tests look at, because it leaves nothing for these rules.
var elsewhere = []any{run.NotApproved} // TestStatusOfAJobThatIsDamaged and its like

func TestStates(t *testing.T) {
	t.Parallel()
	for name, s := range states {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.setClock(startOfTests.Add(hour))
			s.bring(r)
			r.setClock(startOfTests.Add(hour))

			r.wantOnGitHub(s.labels)
			inOrder(t, r.agrees(s, false), s.status...)
			contains(t, r.quick("status", s.number), s.one...)
			out := r.quick("pause")
			if contains(t, out, s.pause...); !s.goes {
				contains(t, out, "No scheduled run is going.")
			}
			if s.goes == strings.Contains(out, "No scheduled run is going.") && s.end == nil {
				t.Errorf("cook pause doesn't know what goes on:\n%s", out)
			}
			inOrder(t, r.agrees(s, true), s.paused...)

			switch {
			case s.goes:
				end := s.end
				if end == nil {
					end = []string{"pause", "--now"}
				}
				ending := time.AfterFunc(time.Second, func() { r.reports("ending", "") }) // for what can't be cut short
				contains(t, r.quick(end...), s.ended...)
				ending.Stop()
				lacks(t, r.must("status"), "is working")
				r.wantOnGitHub(s.after)
			case s.start != nil:
				r.mustResume()
				inOrder(t, r.at(hour+45*time.Minute, s.claude), s.start...)
				r.wantOnGitHub(s.after)
				r.endFits(r.quick("status"))
				out, err := r.do("stop", s.number)
				if err == nil {
					contains(t, out, "Dropping the finished work")
				} else {
					contains(t, out, "is going")
				}
			}
			if s.comment != "" {
				number, _ := strconv.Atoi(s.number)
				all := r.hub.commentsOn(number)
				if len(all) == 0 || !strings.Contains(all[len(all)-1], s.comment) {
					t.Errorf("the comments are %q, and the last doesn't say %q", all, s.comment)
				}
			}
			if s.more != nil {
				s.more(r)
			}
		})
	}
}

// wantOnGitHub checks the labels of every open issue and pull request.
func (r runnable) wantOnGitHub(want string) {
	r.t.Helper()
	labels := r.onGitHub()
	var lines []string
	for _, number := range slices.Sorted(maps.Keys(labels)) {
		lines = append(lines, fmt.Sprintf("%d: %s", number, strings.Join(labels[number], ", ")))
	}
	if got := strings.Join(lines, " | "); got != want {
		r.t.Errorf("GitHub has the labels\n%s, want\n%s", got, want)
	}
}

func (r runnable) onGitHub() map[int][]string {
	r.hub.mu.Lock()
	defer r.hub.mu.Unlock()
	labels := map[int][]string{}
	for name, issue := range r.hub.issues {
		var number int
		if n, _ := fmt.Sscanf(name, "owner/repo#%d", &number); n == 1 && !issue.closed {
			labels[number] = slices.Clone(issue.labels)
		}
	}
	for i, pull := range r.hub.pulls {
		if !pull.closed {
			labels[firstPull+i] = slices.Clone(pull.labels)
		}
	}
	return labels
}

var (
	itemLines = regexp.MustCompile(`(?m)^  (\d+): .*\n((?:     .*\n)*)`)
	nextLines = regexp.MustCompile(`(?m)^(?:Next in owner/repo is )?(?:[Ii]ssue|[Pp]ull request) (\d+)(?: is next)?: (.*)\n(?:Nothing was started\. )?(.*)\n`)
)

// items returns the numbers under a title, each with what is said about it.
func items(out, title string) map[int]string {
	found := map[int]string{}
	_, part, _ := strings.Cut(out, "\n"+title+"\n")
	part, _, _ = strings.Cut(part, "\n\n")
	for _, item := range itemLines.FindAllStringSubmatch(part+"\n", -1) {
		number, _ := strconv.Atoi(item[1])
		found[number] = strings.TrimSpace(item[2])
	}
	return found
}

// promises are what holds only while the schedule is on.
var promises = []string{"so wait", "The start at", "ext start tries", "ach start tries", "next start corrects", "that is going looks at it", "once a start works"}

// agrees checks the rules that hold in every state, and returns what cook status says.
func (r runnable) agrees(s state, paused bool) string {
	r.t.Helper()
	t := r.t
	status := r.quick("status")
	waiting, passed := items(status, "Waits on a person:"), items(status, "Passed over:")
	next, about := 0, ""
	if found := nextLines.FindStringSubmatch(status); found != nil {
		next, _ = strconv.Atoi(found[1])
		about = found[3]
		if about == "" {
			t.Errorf("%d is next, and nothing says when:\n%s", next, status)
		}
	}
	for _, found := range []map[int]string{waiting, passed} {
		for number, why := range found {
			if why == "" {
				t.Errorf("%d has no reason:\n%s", number, status)
			}
			if number == next {
				t.Errorf("%d is next and in a list too:\n%s", number, status)
			}
		}
	}
	for number := range waiting {
		if _, twice := passed[number]; twice {
			t.Errorf("%d waits on a person and is passed over:\n%s", number, status)
		}
	}

	// The waiting label and "Waits on a person" mean the same, but for what the row names. A new
	// exception goes into the rules in docs/states.md too.
	for number, labels := range r.onGitHub() {
		_, waits := waiting[number]
		labelled := slices.Contains(labels, waitsOnAPerson)
		switch {
		case waits && !labelled && !slices.Contains(s.late, number):
			t.Errorf("%d waits on a person and has the labels %q:\n%s", number, labels, status)
		case !waits && labelled && !slices.Contains(s.early, number):
			t.Errorf("%d has the waiting label and doesn't wait on a person:\n%s", number, status)
		case !waits && slices.Contains(s.late, number), waits && slices.Contains(s.early, number):
			t.Errorf("%d isn't the exception that its row says:\n%s", number, status)
		}
	}

	// cook run without a number says the same.
	picks, err := r.whatIsNext()
	if err != nil {
		contains(t, status, "What needs you:") // because it needs all of cook
	} else {
		found := nextLines.FindStringSubmatch(picks)
		if (found != nil) != (next != 0) || found != nil && (found[1] != strconv.Itoa(next) || !strings.HasSuffix(about, found[3])) {
			t.Errorf("cook run and cook status name different work or another reason:\n%s\n%s", picks, status)
		}
		others := items(picks, "Passed over:")
		for number, why := range passed {
			if others[number] != why {
				t.Errorf("of %d, cook run says %q, and cook status %q", number, others[number], why)
			}
		}
		for number, why := range others {
			_, isPassed := passed[number]
			if !isPassed && waiting[number] != why && !strings.HasPrefix(why, "A run has it already") {
				t.Errorf("of %d, cook run says %q, and cook status only %q", number, why, waiting[number])
			}
		}
	}

	if s.fresh {
		r.endFits(status)
	}

	one := r.quick("status", s.number)
	if !paused {
		return status
	}
	for _, promise := range promises {
		lacks(t, status+picks, promise)
	}
	for _, promise := range []string{"next start", "the schedule takes", "The schedule takes", "Each start"} {
		if strings.Contains(one, promise) && !strings.Contains(one, "The job is paused") {
			t.Errorf("cook status %s says %q of a paused job:\n%s", s.number, promise, one)
		}
	}
	return status
}

var (
	endLine   = regexp.MustCompile(`(?m)^Last start: .* It (ended|failed) at \S+ \d+:\d+(?:: (.*)|, as below\.)$`)
	workNamed = regexp.MustCompile(`(?:[Ii]ssue|[Pp]ull request) (\d+)`)
)

// endFits checks that why the last start ended fits the rest of cook status. Nothing may
// have come since that start.
func (r runnable) endFits(status string) {
	r.t.Helper()
	found := endLine.FindStringSubmatch(status)
	if found == nil {
		r.t.Errorf("cook status doesn't say how the last start ended:\n%s", status)
		return
	}
	if found[1] == "failed" {
		return // it says what failed, and that holds up everything
	}
	said := map[string]bool{}
	for _, name := range workNamed.FindAllStringSubmatch(found[2], -1) {
		said[name[1]] = true
	}
	_, rest, _ := strings.Cut(status, found[0])
	left := map[string]bool{} // what a start didn't take, and has to be named
	if next := nextLines.FindStringSubmatch(rest); next != nil {
		left[next[1]] = true
	}
	for number := range items(rest, "Passed over:") {
		left[strconv.Itoa(number)] = true
	}
	for number, why := range items(rest, "Waits on a person:") {
		if strings.Contains(why, "The checks still have to run on it") {
			left[strconv.Itoa(number)] = true
		}
	}
	for number := range left {
		if !said[number] {
			r.t.Errorf("the last start left %s, and why it ended doesn't say so:\n%s", number, status)
		}
	}
	for number := range said {
		if !left[number] && !regexp.MustCompile(`(?m)^  `+number+`: |^  - .* of (issue|pull request) `+number+`\b`).MatchString(rest) {
			r.t.Errorf("why the last start ended names %s, and the rest doesn't:\n%s", number, status)
		}
	}
	if len(left) > 0 && strings.Contains(found[2], "Nothing is left to do.") {
		r.t.Errorf("nothing is left to do, and there is work:\n%s", status)
	}
}

func (r runnable) whatIsNext() (string, error) { return r.quickly("run") }

// quick runs a command of cook that has to work.
func (r runnable) quick(args ...string) string {
	r.t.Helper()
	out, err := r.quickly(args...)
	if err != nil {
		r.t.Fatalf("cook %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

// quickly runs a command of cook, which may not be silent for long.
func (r runnable) quickly(args ...string) (string, error) {
	r.t.Helper()
	const silent, most = 15 * time.Second, 30 * time.Second // on a busy machine
	ctx, cancel := context.WithTimeout(r.t.Context(), most)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(r.madeUpServer.dir, "bin", "cook"), args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = r.dir, r.env, time.Second
	out := &timed{last: time.Now()}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	_, _ = out.Write(nil)
	if out.silent > silent || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		r.t.Errorf("cook %s said nothing for %s:\n%s", strings.Join(args, " "), out.silent, out.text.String())
	}
	return out.text.String(), err
}

// timed keeps what is written, and the longest time without anything.
type timed struct {
	mu     sync.Mutex
	text   strings.Builder
	last   time.Time
	silent time.Duration
}

func (w *timed) Write(text []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := time.Now()
	w.silent, w.last = max(w.silent, now.Sub(w.last)), now
	return w.text.Write(text)
}

func TestEveryCauseOfABrokenJob(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	r.at(0, "loses the network") // so that there was a start
	s := state{number: "12"}
	for _, cause := range everyCause {
		text, err := json.Marshal(map[string]any{"cause": cause, "since": startOfTests.Add(-48 * time.Hour), "said": "It failed.", "crashes": 2})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(r.state("broken"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r.state("broken/build-issues.json"), text, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, paused := range []bool{false, true} {
			if paused {
				r.quick("pause")
			}
			out := r.agrees(s, paused)
			inOrder(t, out, "is broken", "What needs you:", "It failed.", "Issue 12 is next: Export the list\nIt waits until the job isn't broken any more.")
			if t.Failed() {
				t.Fatalf("that was with the cause %q", cause)
			}
		}
		r.mustResume()
	}
}

// Nothing waits for GitHub in silence.
func TestCommandsSayThatTheyAskGitHub(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"status"}, {"run"}, {"run", "12"}, {"run", "12", "13"}, {"stop", "12"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.hub.addIssue(13, "Another", "")
			if args[0] == "stop" { // which only asks when there is something to correct
				going := r.hanging("hangs", "12")
				r.signal(12, syscall.SIGKILL)
				_ = going.Wait()
			}
			said := make(chan struct{})
			r.hub.mu.Lock()
			r.hub.slow = said
			r.hub.mu.Unlock()
			cmd := exec.CommandContext(t.Context(), filepath.Join(r.madeUpServer.dir, "bin", "cook"), args...)
			cmd.Dir, cmd.Env = r.dir, append(slices.Clone(r.env), "STANDIN_CLAUDE=asks")
			out := &waiting{phrase: "Still asking GitHub, which can take a few minutes.", said: said}
			cmd.Stdout, cmd.Stderr = out, out
			start := time.Now()
			_ = cmd.Run()
			contains(t, out.text.String(), "Still asking GitHub")
			if took := time.Since(start); took > 45*time.Second {
				t.Errorf("it took %s:\n%s", took, out.text.String())
			}
		})
	}
}

// waiting closes a channel once something is said.
type waiting struct {
	timed
	phrase string
	once   sync.Once
	said   chan struct{}
}

func (w *waiting) Write(text []byte) (int, error) {
	n, err := w.timed.Write(text)
	w.mu.Lock()
	defer w.mu.Unlock()
	if strings.Contains(w.text.String(), w.phrase) {
		w.once.Do(func() { close(w.said) })
	}
	return n, err
}

// TestEveryStateHasARow fails for a new kind of work, end, cause, reason, or thing that a shift
// does apart from its runs, until a row says what cook makes of it.
func TestEveryStateHasARow(t *testing.T) {
	t.Parallel()
	covered := map[string]bool{}
	cover := func(what any) { covered[fmt.Sprintf("%T %v", what, what)] = true }
	for _, s := range states {
		for _, what := range s.covers {
			cover(what)
		}
	}
	for _, cause := range everyCause {
		cover(cause)
	}
	for _, what := range elsewhere {
		cover(what)
	}
	const where = "add a row to the table in e2e/states_test.go and to docs/states.md"

	files, err := filepath.Glob("../internal/run/*.go")
	if err != nil || len(files) == 0 {
		t.Fatalf("there are no files (%v)", err)
	}
	counted := map[string]int{}
	fileSet := token.NewFileSet()
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			if group, ok := decl.(*ast.GenDecl); ok && group.Tok == token.CONST {
				typed := ""
				for i, spec := range group.Specs {
					spec := spec.(*ast.ValueSpec)
					if name, ok := spec.Type.(*ast.Ident); ok {
						typed = name.Name
					} else if len(spec.Values) > 0 {
						typed = ""
					}
					if !slices.Contains([]string{"Kind", "End", "Cause", "Reason"}, typed) {
						continue
					}
					counted[typed]++
					value := strconv.Itoa(i) // as with iota
					if len(spec.Values) > 0 {
						if text, ok := spec.Values[0].(*ast.BasicLit); ok {
							value, _ = strconv.Unquote(text.Value)
						}
					}
					for _, name := range spec.Names {
						if typed == "Kind" {
							value = fmt.Sprint(run.Kind(i))
						}
						if !covered[fmt.Sprintf("run.%s %s", typed, value)] {
							t.Errorf("%s has no row, so %s", name.Name, where)
						}
					}
				}
			}
			function, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(function, func(n ast.Node) bool {
				literal, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				name, _ := literal.Type.(*ast.Ident)
				if name == nil {
					return true
				}
				has := func(key string) bool {
					return slices.ContainsFunc(literal.Elts, func(e ast.Expr) bool {
						pair, ok := e.(*ast.KeyValueExpr)
						return ok && pair.Key.(*ast.Ident).Name == key
					})
				}
				switch {
				case name.Name == "Apart" && len(literal.Elts) > 0:
					counted["Apart"]++
					if !covered["string "+function.Name.Name] {
						t.Errorf("what a shift does in %s has no row, so %s", function.Name.Name, where)
					}
				case name.Name == "Skipped" && has("Why") && !has("Reason"):
					t.Errorf("%s passes work over without a Reason", function.Name.Name)
				}
				return true
			})
		}
	}
	// So that a renamed type doesn't turn this off.
	for _, what := range []string{"Kind", "End", "Cause", "Reason", "Apart"} {
		if counted[what] < 3 {
			t.Errorf("only %d of %s were found", counted[what], what)
		}
	}
}

func TestStatesAreInTheDocs(t *testing.T) {
	t.Parallel()
	text, err := os.ReadFile("../docs/states.md")
	if err != nil {
		t.Fatal(err)
	}
	var rows []string
	_, table, _ := strings.Cut(string(text), "\n## The table\n")
	for _, row := range regexp.MustCompile(`(?m)^\| ([^|]+?) +\|`).FindAllStringSubmatch(table, -1) {
		if row[1] != "State" && !strings.HasPrefix(row[1], "--") {
			rows = append(rows, row[1])
		}
	}
	slices.Sort(rows)
	if want := slices.Sorted(maps.Keys(states)); !slices.Equal(rows, want) {
		for _, name := range want {
			if !slices.Contains(rows, name) {
				t.Errorf("docs/states.md has no row %q", name)
			}
		}
		for _, name := range rows {
			if !slices.Contains(want, name) {
				t.Errorf("docs/states.md has the row %q, and the tests don't", name)
			}
		}
	}
}
