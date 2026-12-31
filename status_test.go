package main

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// queryLabelled answers the query for the open issues or pull requests with a label.
func (g *fakeGitHub) queryLabelled(w http.ResponseWriter, pulls bool, label string, after *string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failing(w, "labelled") {
		return
	}
	found := []any{}
	add := func(number int, title, address string, labels []string, closed bool) {
		if !closed && slices.ContainsFunc(labels, func(l string) bool { return strings.EqualFold(l, label) }) {
			found = append(found, map[string]any{"number": number, "title": title, "url": address})
		}
	}
	if pulls {
		for i, p := range g.pulls {
			add(firstPull+i, p.Title, p.Address, p.labels, p.closed)
		}
	} else {
		for _, name := range slices.Sorted(maps.Keys(g.issues)) {
			var number int
			if n, _ := fmt.Sscanf(name, "owner/repo#%d", &number); n == 1 {
				add(number, g.issues[name].title, fmt.Sprint(g.url, "/owner/repo/issues/", number), g.issues[name].labels, g.issues[name].closed)
			}
		}
	}
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{
		"repository": map[string]any{"labelled": onePage(found, after)},
	}})
}

// status returns what cook status says so long after the start of the tests. It checks
// that this changes nothing, here or on GitHub, and starts no session.
func (r runnable) status(after time.Duration) string {
	r.t.Helper()
	r.setClock(startOfTests.Add(after))
	server := func() []string {
		names := []string{}
		for _, name := range namesIn(r.t, r.state(".")) {
			// The look for conflicts can fetch into the runner's own clone, and git tidies that up.
			if !strings.HasPrefix(name, "clone.git") {
				names = append(names, slices.Sorted(maps.Keys(filesUnder(r.t, r.state(name))))...)
			}
		}
		return names
	}
	readings := func() string {
		text, _ := os.ReadFile(filepath.Join(r.madeUpServer.dir, "claude.readings"))
		return string(text)
	}
	files, changes, sessions, read := server(), r.hub.changed(), r.sessions(), readings()
	out := r.must("status")
	if now := server(); !slices.Equal(now, files) {
		r.t.Errorf("cook status changed the files %q to %q", files, now)
	}
	if now := r.hub.changed(); !slices.Equal(now, changes) {
		r.t.Errorf("cook status changed GitHub: %q, before %q", now, changes)
	}
	if r.sessions() != sessions || readings() != read {
		r.t.Error("cook status started a session")
	}
	lacks(r.t, strings.ReplaceAll(out, "The scheduled job `build-issues` needs", ""), "%!", "`", madeUpToken)
	return out
}

func TestStatusOfAnIdleJob(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	out := r.status(0)
	inOrder(t, out, "The job build-issues of owner/repo is idle.\n", "Last start: none yet.", "Next start: 2026-12-27 21:00, in 9h0m",
		"Usage: no session has reported it yet.", "Nothing waits on a person.", "Issue 12 is next: Export the list",
		"The start at 2026-12-27 21:00 takes it. To start it now, run: cook run 12", "No other work is passed over.")
	lacks(t, out, "What needs you", "couldn't be read", "let-him-cook-s")

	r.shift("builds")
	out = r.status(30 * time.Minute)
	inOrder(t, out, "is idle.", "Last start: 2026-12-27 12:00. It ended at 2026-12-27 12:00: Nothing is left to do.",
		"5-hour window: ", "as reported ", "Waits on a person:\n  100: ", "Read the pull request, then merge or close it.")
	contains(t, out, "No issue and no pull request of cook's is ready")
	lacks(t, out, "What needs you")
}

func TestStatusSaysThatTheJobIsPaused(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.must("pause")
	out := r.status(0)
	contains(t, out, "is paused.\n", "Next start: none, because the job is paused. To turn its schedule on, run: cook resume",
		"Trial run: no run has opened a reviewed pull request yet.",
		"The job is paused, so run cook resume.")
	r.shift("builds") // by a start time that came just before
	contains(t, r.status(0), "The job is paused, so no scheduled run starts.")
}

func TestStatusOfAJobWithoutStartTimes(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	before, _, _ := strings.Cut(jobToml, "[[schedule]]")
	r.write("jobs/build-issues/job.toml", before+"schedule = []\n")
	r.commit()
	r.mustApply()
	out := r.status(0)
	contains(t, out, "is idle.\n", "the schedule has no start times. Runs start only by hand", "Trial run: ", "To start it now, run: cook run 12")
	lacks(t, out, "cook resume", "Last start", "What needs you")
}

func TestStatusShowsWhatIsGoingOn(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	r.elapse("hangs", 1)
	r.waitFor("hanging")
	out := r.status(time.Minute)
	contains(t, out, "is working.\n", "Last start: 2026-12-27 12:00. Its shift is going.", "- the scheduled run of issue 12, now at: ",
		"Issue 13 is next", "The shift that is going looks at it after its current run.")
	lacks(t, out, "  12: ")
	r.must("pause")
	contains(t, r.status(time.Minute), "is working and paused.")
	r.must("pause", "--now")
	contains(t, r.status(time.Hour), "is paused.", "It was ended from outside")
}

func TestStatusKnowsAboutLists(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	end := r.follows("hangs", "64", "71", "62")
	out := r.status(0)
	contains(t, out, "is working", "- the run by hand of issue 64", "- the list 64 71 62 of cook run, in which these still wait: 71, 62",
		"  71: Second\n     It waits in a list, so see what comes before it with: cook status 71")
	lacks(t, out, "before these had their turn", "  64: ")

	// As a reboot does.
	for _, p := range slices.Concat(r.commands("carry-out-list"), r.commands("carry-out")) {
		_ = syscall.Kill(p.pid, syscall.SIGKILL)
	}
	end()
	r.listIsOver()
	const cutOff = "The list 64 71 62 ended before these had their turn: "
	contains(t, r.status(time.Hour), cutOff+"71, 62.", "cook run 71 62")
	r.setClock(startOfTests.Add(2 * time.Hour))
	r.mustRun("builds", "71")
	contains(t, r.status(2*time.Hour), cutOff+"62.", "cook run 62")
	lacks(t, r.status(8*24*time.Hour), cutOff)
}

func TestStatusIsQuietAboutAListThatWasStopped(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	end := r.follows("hangs", "64", "71")
	r.must("stop", "--list", "64")
	end()
	r.listIsOver()
	lacks(t, r.status(time.Hour), "had their turn")
}

func TestStatusNamesAListThatNoRunCouldWorkFor(t *testing.T) {
	t.Parallel()
	r := newListed(t)
	r.setChecks([]string{failingCheck}, nil)
	r.mustFailList("builds", "64", "71", "62")
	contains(t, r.status(0), "ended before these had their turn: 71, 62.")
}

func TestStatusSaysWhatBrokeTheJob(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.setChecks([]string{failingCheck}, nil)
	r.at(0, "builds")
	out := r.status(time.Minute)
	inOrder(t, out, "is broken.\n", "It failed at 2026-12-27 12:00, as below.", "What needs you:",
		"A command in checks fails on the base branch main. The last start said: the run of issue 12 ended", "has been broken since 2026-12-27 12:00. Issue 500 says so too.",
		"To fix it: Fix what fails on main.", "500: The scheduled job", "It closes by itself once a start works.", "It waits until the job isn't broken any more.")
	good(r)
	r.at(time.Hour, "builds")
	lacks(t, r.status(time.Hour), "broken")
}

func TestStatusNamesABrokenRepoBeforeTheNextStart(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		breakIt func(r runnable)
		want    []string
	}{
		"a label":       {func(r runnable) { r.hub.lack("in-progress") }, []string{"has no label in-progress", "To fix it: add it on GitHub"}},
		"GitHub Issues": {func(r runnable) { r.hub.turnIssues(false) }, []string{"GitHub Issues is off for owner/repo", "To fix it: turn it on"}},
		"the App": {func(r runnable) {
			r.hub.changeApp(func(app *fakeApp) { app.permissions["pull_requests"] = "read" })
		}, []string{"Pull requests"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			tt.breakIt(r)
			contains(t, r.status(0), append(tt.want, "is idle.", "On GitHub:", "The next start would fail: ")...)
			r.at(0, "builds")
			out := r.status(0)
			contains(t, out, "is broken.")
			lacks(t, out, "The next start would fail")
		})
	}
}

func TestStatusTellsWhatMayPassFromABrokenJob(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.fail("setup", 1)
	r.at(0, "builds")
	out := r.status(time.Minute)
	contains(t, out, "is idle.", "The last start failed: ", "that may pass by itself")
	r.hub.fail("setup", 100)
	r.at(24*time.Hour, "builds")
	r.hub.fail("setup", 0)
	contains(t, r.status(24*time.Hour), "is broken.", "No start has worked for a full day.", "Read the log on the server")
}

func TestStatusOfACrashedShift(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.elapse("hangs", 1)
	r.waitFor("hanging")
	kill(processesIn(r.madeUpServer.dir)) // as systemd does, or a power cut
	r.shiftEnds()
	contains(t, r.status(time.Minute), "How it ended isn't known, such as after a power cut")
	r.crash("signal")
	contains(t, r.status(time.Minute), "It failed at ", "The last start failed: the runner ended before it could say why")
}

func TestStatusShowsUsageAndWhatItHoldsBack(t *testing.T) {
	t.Parallel()
	high := strings.Replace(entry("20:00", "none"), "max_5h = 60", "max_5h = 100", 1)
	r := newScheduled(t, entry("21:00", "none"), high)
	r.reports("usage", uses(0.7, 0.1))
	r.shift("builds")
	r.wantReadings(1)
	out := r.status(20 * time.Minute)
	contains(t, out, "70% of the 5-hour window is used, and max_5h is 60, so no run starts. It resets at 2026-12-27 14:00.",
		"5-hour window: 70% used, as reported 20m", `So the start time "21:00" starts no run until 2026-12-27 14:00: 70% of`,
		"The start at 2026-12-27 20:00 takes it.")
	lacks(t, out, `"20:00"`, "What needs you")
	r.wantReadings(1)
	r.setSchedule(entry("21:00", "none")) // by then the limit has reset
	out = r.status(20 * time.Minute)
	contains(t, out, "The start at 2026-12-27 21:00 takes it. To start it now")
	lacks(t, out, "hold it back", "holds back the ones")
	r.setSchedule(entry("*:0/15", "none"))
	contains(t, r.status(20*time.Minute), "The usage limits above hold it back.")
	lacks(t, r.status(3*time.Hour), "starts no run until", "hold it back")
}

// dayAndNight has less of the week for the starts by day than for those from 22:00 on.
var dayAndNight = []string{
	strings.Replace(entry("*-*-* 08..21:00/15", "none"), "max_week = 75", "max_week = 10", 1),
	strings.Replace(entry("22:00", "none"), "max_week = 75", "max_week = 80", 1),
}

const (
	atNight    = "The start at 2026-12-27 22:00 "
	othersHeld = " A usage limit holds back the ones before it."
)

func TestStatusNamesTheFirstStartThatNoLimitHoldsBack(t *testing.T) {
	t.Parallel()
	low := func(at string) string { return strings.Replace(entry(at, "none"), "max_5h = 60", "max_5h = 10", 1) }
	const soon, end = "The start at 2026-12-27 ", " To start it now, run: cook run 12"
	for name, tt := range map[string]struct {
		schedule []string
		starts   int // the entry that is held back now
		usage    string
		want     string
	}{
		"the other entry": {dayAndNight, 1, uses(0.1, 0.21), atNight + "takes it." + othersHeld + end},
		"the same entry, after the reset": {[]string{low("*:0/15"), entry("22:00", "none")}, 1, uses(0.5, 0.1),
			soon + "14:00 takes it." + othersHeld + end},
		"of two in the same minute, the later entry is held back": {[]string{entry("13:00", "none"), low("*:0/15")}, 2, uses(0.5, 0.1),
			soon + "14:00 takes it." + othersHeld + end},
		"of two in the same minute, the later entry isn't held back": {[]string{low("*:0/15"), entry("13:00", "none")}, 1, uses(0.5, 0.1),
			soon + "13:00 takes it." + othersHeld + end},
		"every entry is held back": {[]string{low("*:0/15"), low("13:00")}, 1, uses(0.5, 0.1), "The usage limits above hold it back." + end},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t, tt.schedule...)
			r.reports("usage", tt.usage)
			r.elapse("builds", tt.starts)
			r.shiftEnds()
			r.wantBuilt()
			contains(t, r.status(time.Minute), "Issue 12 is next: Export the list\n"+tt.want+"\n")
		})
	}
}

// A start tests a merge only after the run of what is next, so a limit holds back both.
func TestStatusOfPullRequestsWhileALimitHoldsBackTheNextStart(t *testing.T) {
	t.Parallel()
	r := newScheduled(t, dayAndNight...)
	r.numbered(startOfTests)
	r.reports("usage", uses(0.1, 0.21))
	contains(t, r.at(hour, "crashes"), "two migrations 12", "21% of the week is used")
	r.hub.changePulls(func(pulls []fakePull) { pulls[1].closed, pulls[1].merged = false, false })
	const next, passed = "Pull request 100 is next: Add users, " + checkFails + "\n" + atNight + "takes it." + othersHeld, atNight + "does that by itself." + othersHeld
	out := r.status(hour)
	contains(t, out, next, "The checks still have to run on it merged with main. "+passed)
	lacks(t, out, "The next start does that")
	contains(t, r.must("run"), "The checks still have to run on it merged with main. "+passed)
}

func TestStatusOfAnInterruptedRunWhileALimitHoldsBackTheNextStart(t *testing.T) {
	t.Parallel()
	r := newScheduled(t, dayAndNight...)
	r.reports("usage", uses(0.1, 0.05))
	r.elapse("hangs", 1)
	r.waitFor("hanging")
	r.must("pause", "--now")
	r.mustResume()
	contains(t, r.must("status", "12"), "The next start takes it again. To have it built before that")
	r.reports("usage", uses(0.1, 0.21))
	r.at(hour, "builds")
	contains(t, r.must("status", "12"), "It was interrupted", atNight+"takes it again."+othersHeld+" To have it built before that")
}

func TestStatusNamesWhatWaitsOnAPerson(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.set(map[string]fakeIssue{
		"owner/repo#12": {title: "Which\x1b[2J one", labels: []string{"Needs-maintainer"}},
		"owner/repo#13": {title: "Closed", labels: []string{"needs-maintainer"}, closed: true},
		"owner/repo#14": {title: "Not mine", labels: []string{"bug"}},
		"owner/repo#15": {title: "By hand", labels: []string{"needs-maintainer"}},
		"owner/repo#16": {title: "On a later page", labels: []string{"needs-maintainer"}},
		"owner/repo#17": ready("Assigned", func(i *fakeIssue) { i.assignees = []string{"colleague"} }),
		"owner/repo#18": ready("Blocked", func(i *fakeIssue) { i.blockedBy = []int{14} }),
	})
	r.hub.setPulls(fakePull{Title: "A change", labels: []string{"needs-maintainer"}, by: "colleague"})
	out := r.status(0)
	inOrder(t, out, "Waits on a person:\n", "  12: Which", "add the ready-for-agent label or close it", "  15: By hand", "  16: On a later page",
		"  100: A change\n     Read the pull request, then merge or close it",
		"Passed over:\n", "  17: Assigned\n     It is assigned to colleague, so unassign it", "  18: Blocked\n     It is blocked by ")
	lacks(t, out, "\x1b", "Closed", "Not mine", "is next")
}

// The step that a run left for a person is what status shows, too.
func TestStatusSaysWhatARunLeftToDo(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.mustFail("asks")
	runs := r.must("status", "12")
	_, next, _ := strings.Cut(runs, "What to do: ")
	contains(t, r.status(0), "  12: Export the list\n     "+strings.TrimSpace(next))
}

func TestStatusComparesTheCommittedFiles(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	const differ = "differ from the approved copy"
	lacks(t, r.status(0), "What needs you")
	r.write("jobs/build-issues/instructions.md", "Do it another way.\n")
	out := r.status(0)
	contains(t, out, "aren't committed, so cook apply leaves them out")
	lacks(t, out, differ)
	r.commit()
	contains(t, r.status(0), "The job files of the last commit here, on ", differ, "run: cook apply")
	r.mustApply()
	lacks(t, r.status(0), "cook apply")

	r.write("repo.toml", "base = 7\n")
	r.commit()
	contains(t, r.status(0), "can't be applied: ", "correct them, commit that and run: cook apply")
	r.deleteJob()
	r.git("rm", "-qr", jobFiles)
	r.commit()
	contains(t, r.status(0), "There is no job any more in the last commit here, on ", "remove it here too with: cook apply")
}

func TestStatusNamesSkippedSteps(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.says("Export", map[string]any{"skipped": []string{"make e2e, which needs a browser"}})
	r.mustRun("says", "12")
	out := r.status(0)
	contains(t, out, "The newest finished work, of issue 12, went without:\n    - make e2e, which needs a browser", "instructions.md", "cook apply")
	r.hub.addIssue(13, "Another", "")
	r.setClock(startOfTests.Add(time.Hour))
	r.says("Export", map[string]any{"skipped": []string{}})
	r.mustRun("says", "13")
	lacks(t, r.status(time.Hour), "make e2e")
}

func TestStatusNamesFinishedWorkThatWaits(t *testing.T) {
	t.Parallel()
	r := newRefused(t, "builds")
	contains(t, r.status(time.Minute), "The finished work of issue 12 waits to be pushed", "run: cook run 12. To drop the work, run: cook stop 12")
}

func TestStatusWorksWithoutGitHub(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.shift("builds")
	unreachable := r
	unreachable.env = append(slices.Clone(r.env), "STANDIN_GITHUB=http://127.0.0.1:1")
	contains(t, unreachable.status(0), "is idle.", "Next start: 2026-12-27 21:00", "5-hour window",
		"This couldn't be read:\n  - What waits on a person and what is ready: ")
	r.hub.fail("labelled", 100)
	out := r.status(0)
	contains(t, out, "- What waits on a person: ", "No issue and no pull request of cook's is ready")
	lacks(t, out, "Nothing waits on a person")
}

func TestStatusWorksWithADamagedApprovedCopy(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.shift("builds")
	for _, text := range []string{"{", `{"repo.toml": "base = 7"}`} {
		if err := os.WriteFile(r.state("approved.json"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		out := r.status(0)
		contains(t, out, "The job build-issues of owner/repo is broken.", "cook apply", "Next start: 2026-12-27 21:00",
			"Nothing is left to do.", "5-hour window", "What waits on a person and what is ready: that needs the approved copy")
		lacks(t, out, "partly removed", "Nothing waits on a person")
	}
}

func TestStatusNamesEachRecordThatIsDamaged(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.shift("builds")
	for file, what := range map[string]string{"starts/build-issues.json": "The last start: ", "broken/build-issues.json": "Whether the job is broken: ",
		"rehearsals/build-issues.json":     "The last rehearsal: ",
		"records/12-20261227T120000Z.json": "The records of the runs: "} {
		if err := os.MkdirAll(filepath.Dir(r.state(file)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(r.state(file), []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		contains(t, r.status(0), "This couldn't be read:", what, "Next start: 2026-12-27 21:00")
	}
}

func TestStatusOfAJobThatIsPartlyRemoved(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	if err := os.Remove(r.state("approved.json")); err != nil {
		t.Fatal(err)
	}
	const partly = "The job is partly removed: its approved copy is gone"
	out := r.status(0)
	contains(t, out, partly, "To have the job again, run: cook apply.")
	lacks(t, out, "differ from")
	r.deleteJob()
	contains(t, r.status(0), partly, "To finish that, run: cook apply")
	r.mustRemove("apply", removal{})
	contains(t, r.must("status"), "This server has no job for owner/repo.", "has no job in "+jobFiles)
	r.wantJob(false) // cook status made no folder
}

func TestStatusAfterAnUninstallThatStoppedPartway(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	units, err := filepath.Glob(filepath.Join(r.madeUpServer.dir, "let-him-cook-*@.service"))
	if err != nil || len(units) == 0 {
		t.Fatalf("the units are %q (%v)", units, err)
	}
	for _, unit := range units {
		if err := os.Remove(unit); err != nil {
			t.Fatal(err)
		}
	}
	contains(t, r.status(0), "cook isn't installed as a whole", "let-him-cook-session@.service", "To fix it: cook install.", "cook uninstall")
	if err := os.Remove(r.state("approved.json")); err != nil {
		t.Fatal(err)
	}
	contains(t, r.status(0), "The job is partly removed", "To finish that, run: cook uninstall")
}

func TestStatusNamesWhatKeepsTheScheduleFromStarting(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.env = append(r.env, "STANDIN_TIMERS=elapsed", "STANDIN_LINGER=no")
	contains(t, r.status(0), "Next start: none, because no start time lies ahead.", "correct the schedule in job.toml",
		"Lingering is off for this account", "To fix it: loginctl enable-linger ")
	units, err := filepath.Glob(filepath.Join(r.home(), ".config/systemd/user/let-him-cook-*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range units {
		if err := os.Remove(unit); err != nil {
			t.Fatal(err)
		}
	}
	contains(t, r.status(0), "The start times of the job aren't set up on this server", "To fix it: cook apply")
}

func TestStatusBeforeTheFirstApply(t *testing.T) {
	t.Parallel()
	c := newClone(t)
	c.installUnits()
	r := runnable{clone: c, hub: newHub(c)}
	contains(t, r.must("status"), "This server has no job for owner/repo.", "aren't applied on this server", "run: cook apply")
	r.wantJob(false)
}

func TestStatusShowsTheLastRehearsal(t *testing.T) {
	t.Parallel()
	r := newPaused(t)
	lacks(t, r.status(0), "rehearsal")
	r.mustRehearse()
	out := r.status(time.Hour)
	inOrder(t, out, "is paused.\n", "Last start: none yet.\n", "Last rehearsal: 2026-12-27 12:00. It passed.\n", "Next start: none")
	lacks(t, out, "0001", "isn't known", "What needs you")

	r.hub.lack("in-progress")
	r.mustFailRehearsal("labels")
	contains(t, r.status(2*time.Hour), "Last rehearsal: 2026-12-27 13:00. It failed at: labels. To see why, or whether that is fixed, run: cook rehearse\n")
}

// A rehearsal uses the note of the last start, and must not change what is known of that.
func TestStatusKeepsTheLastStartAfterARehearsal(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.set(map[string]fakeIssue{"owner/repo#12": {title: "Not ready"}})
	r.shift("builds")
	r.setClock(startOfTests.Add(time.Hour))
	r.mustRehearse()
	contains(t, r.status(time.Hour), "Last start: 2026-12-27 12:00. It ended at 2026-12-27 12:00: Nothing is left to do.\n",
		"Last rehearsal: 2026-12-27 13:00. It passed.")
}

func TestStatusDuringARehearsal(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, wait := r.rehearsing()
	out := r.status(0)
	contains(t, out, "is rehearsing.\n", "Last start: none yet.", "- a rehearsal, which starts no run", "The start at 2026-12-27 21:00 takes it.")
	lacks(t, out, "working", "Its shift is going")
	r.elapse("builds", 1)
	contains(t, r.status(0), "Last start: 2026-12-27 12:00. It waits until the rehearsal has ended.")
	pid, err := strconv.Atoi(r.left(shiftUnit + ".pid"))
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	_, _ = wait()
	r.shiftEnds()
}

// The crash of a rehearsal is none of a start.
func TestStatusAfterARehearsalThatCrashed(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, wait := r.rehearsing()
	r.madeUpServer.leavesUnits()
	for _, p := range r.commands("shift") {
		_ = syscall.Kill(p.pid, syscall.SIGKILL)
	}
	_, _ = wait()
	r.crash("signal")
	out := r.status(0)
	contains(t, out, "is idle.", "Last start: none yet.")
	lacks(t, out, "Last rehearsal", "What needs you")
}
