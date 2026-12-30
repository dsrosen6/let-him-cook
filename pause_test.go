package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// isOn returns the units of the schedule that are on.
func (r runnable) isOn() []string {
	r.t.Helper()
	return namesIn(r.t, filepath.Join(r.madeUpServer.dir, "active"))
}

func TestPauseLetsTheCurrentRunFinish(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	r.elapse("at first, hangs", 1)
	r.waitFor("hanging")
	contains(t, r.must("pause"), "The schedule of owner/repo is off", "The scheduled run of 12 finishes", "cook pause --now")
	if on := r.isOn(); len(on) > 0 {
		t.Errorf("these units are still on: %q", on)
	}
	if !r.shiftIsGoing() {
		t.Error("cook pause ended the shift")
	}
	r.setClock(startOfTests.Add(3 * time.Hour)) // the session's time is over, and the next try builds
	contains(t, r.shiftEnds(), "The job is paused, so no scheduled run starts.")
	r.wantBuilt(12)

	contains(t, r.must("pause"), "No scheduled run is going.") // again does no harm
	looks := r.hub.looks()
	r.shift("builds") // by a start time that came just before
	r.wantBuilt(12)
	if r.hub.looks() != looks {
		t.Error("a shift of a paused job asked GitHub for work")
	}
	contains(t, r.mustResume(), "is on.")
	r.shift("builds")
	r.wantBuilt(12, 13)
}

// The person hears of no run only when none can start any more.
func TestPauseWhileAShiftPicksItsNextRun(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.whenPulls(func() {
		said := make(chan string)
		go func() {
			out, _ := r.do("pause")
			said <- out
			close(said)
		}()
		eventually(t, "the schedule is off", func() bool { return len(r.isOn()) == 0 })
		select {
		case out := <-said:
			t.Errorf("cook pause didn't wait for the shift:\n%s", out)
		case <-time.After(300 * time.Millisecond):
		}
		t.Cleanup(func() { <-said }) // it still writes to the server
	})
	contains(t, r.shift("builds"), "The job is paused, so no scheduled run starts.")
	r.nothingPublished()
	contains(t, r.must("pause"), "No scheduled run is going.")
}

func TestPauseNowEndsTheScheduledRunOnly(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "By hand", "")
	before := r.hub.issue().labels
	byHand := r.hanging("hangs", "13")
	if err := os.Remove(filepath.Join(r.madeUpServer.dir, "hanging")); err != nil {
		t.Fatal(err)
	}
	r.elapse("hangs", 1)
	r.waitFor("hanging")

	const goesOn = "The run of 13 was started by hand and goes on. To end it, run: cook stop 13"
	contains(t, r.must("pause"), "The scheduled run of 12 finishes", goesOn)
	out := r.must("pause", "--now") // also when the job is paused already
	contains(t, out, "Ending the run of 12.", "The scheduled run of 12 has ended.", "It was interrupted", goesOn)
	if r.shiftIsGoing() {
		t.Error("the shift is still going")
	}
	contains(t, r.must("status", "13"), "Going for ")
	if after := r.hub.issue().labels; !slices.Equal(after, before) {
		t.Errorf("issue 12 has the labels %q, want %q", after, before)
	}
	if comments := r.hub.commentsOn(12); len(comments) > 0 {
		t.Errorf("issue 12 has the comments %q", comments)
	}
	lacks(t, r.must("pause", "--now"), "run of 12") // that is over

	r.must("stop", "13")
	_ = byHand.Wait()
	// The interrupted run is no try, so the issue is still picked and built.
	r.setClock(startOfTests.Add(time.Hour))
	r.mustResume()
	r.shift("builds")
	r.wantBuilt(12)
}

func TestRunByHandWorksWhilePaused(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.must("pause")
	contains(t, r.mustRun("builds", "12"), "Opened ")
}

func TestResumeAsksUntilAReviewedPullRequestIsOpen(t *testing.T) {
	t.Parallel()
	const doubt = "No run has opened a reviewed pull request in owner/repo yet"
	r := newRunnable(t) // a new job
	r.env = append(r.env, "TZ=UTC")
	for _, no := range []string{"", "n\n"} {
		out, err := r.resume(no)
		if err == nil {
			t.Errorf("cook resume succeeded after %q", no)
		}
		contains(t, out, doubt, "cook run 12", "[y/N]", "the schedule stays off")
	}
	if on := r.isOn(); len(on) > 0 {
		t.Errorf("these units are on: %q", on)
	}

	unreviewed := r
	unreviewed.env = append(slices.Clone(r.env), "STANDIN_REVIEW=unreadable, unreadable")
	contains(t, unreviewed.mustRun("builds", "12"), "goes on without this review", "Opened ")
	if out, err := r.resume(""); err == nil {
		t.Errorf("a pull request that nobody reviewed was enough:\n%s", out)
	}

	r.hub.addIssue(13, "Another", "")
	r.mustRun("builds", "13")
	out, err := r.resume("")
	if err != nil {
		t.Fatalf("cook resume: %v\n%s", err, out)
	}
	lacks(t, out, doubt)
	contains(t, out, "The schedule of the job build-issues is on.", "The next start is at 2026-12-27 21:00:00.")
	if on := r.isOn(); !slices.Equal(on, []string{targetUnit, startUnit + "1.timer"}) {
		t.Errorf("these units are on: %q", on)
	}
	r.must("pause")
	lacks(t, r.status(0), "Trial run")
}

func TestResumeShowsTheFirstOfAllStarts(t *testing.T) {
	t.Parallel()
	r := newScheduled(t, entry("21:00", "none"), entry("20:00", "none"))
	out, err := r.resume("") // it is on, so there is nothing to confirm
	if err != nil {
		t.Fatalf("cook resume: %v\n%s", err, out)
	}
	contains(t, out, "The next start is at 2026-12-27 20:00:00.")

	r.env = append(r.env, "STANDIN_TIMERS=elapsed", "STANDIN_LINGER=no")
	if out, err = r.resume(""); err == nil {
		t.Error("cook resume succeeded, and nothing will ever start")
	}
	contains(t, out, "no start time lies ahead", "loginctl enable-linger")
}

func TestPauseAndResumeNeedASchedule(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	units, err := filepath.Glob(filepath.Join(r.home(), ".config/systemd/user/let-him-cook-*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, unit := range units {
		if err := os.Remove(unit); err != nil {
			t.Fatal(err)
		}
	}
	for want, command := range map[string]func() (string, error){
		"owner/repo has no schedule on this server": func() (string, error) { return r.do("pause") },
		"aren't set up; run: cook apply":            func() (string, error) { return r.resume("y\n") },
	} {
		out, err := command()
		if err == nil {
			t.Errorf("it succeeded:\n%s", out)
		}
		contains(t, out, want)
	}
}

// Pausing has to work when the job's own files are what is wrong.
func TestPauseNeedsNoApprovedCopy(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	err := filepath.WalkDir(r.state("."), func(path string, d os.DirEntry, err error) error {
		if err == nil && strings.Contains(d.Name(), "approved") {
			err = os.RemoveAll(path)
			if err == nil && d.IsDir() {
				err = filepath.SkipDir
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if out, err := r.resume("y\n"); err == nil {
		t.Errorf("the approved copy is still there:\n%s", out)
	}
	contains(t, r.must("pause"), "is off")
	if on := r.isOn(); len(on) > 0 {
		t.Errorf("these units are on: %q", on)
	}
}
