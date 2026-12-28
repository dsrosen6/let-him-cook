//go:build systemd

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/jobunit"
)

// newRealScheduled is newRealRunnable with these entries in the schedule, which is off.
// The maintainer's own systemd is real too, and so are the times of its timers. Only
// cook sees the clock that the test sets.
func newRealScheduled(t *testing.T, claude string, entries ...string) runnable {
	t.Helper()
	r := newRealRunnable(t, claude, nil)
	if len(entries) > 0 {
		contains(t, r.setSchedule(entries...), "The schedule of the job build-issues is off")
	}
	bin := filepath.Join(r.madeUpServer.dir, "bin")
	r.systemctl("set-environment", "STANDIN_GITHUB="+r.hub.url, "STANDIN_CLOCK="+filepath.Join(r.madeUpServer.dir, "clock"),
		"TZ=UTC", "PATH="+bin+":/usr/local/bin:/usr/bin:/bin")
	t.Cleanup(func() {
		for _, args := range [][]string{{"disable", "--now", targetUnit}, {"stop", shiftUnit}} {
			if out, err := r.trySystemctl(args...); err != nil {
				t.Errorf("systemctl --user %q: %v\n%s", args, err, out)
			}
		}
		if t.Failed() {
			said, _ := exec.Command("sudo", "journalctl", "--no-pager", "--lines=60", "_SYSTEMD_USER_UNIT="+shiftUnit).CombinedOutput()
			t.Logf("the shifts said:\n%s", said)
		}
	})
	return r
}

func (r runnable) trySystemctl(args ...string) (string, error) {
	cmd := exec.Command("systemctl", append([]string{"--user"}, args...)...)
	cmd.Env = r.env
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func (r runnable) systemctl(args ...string) string {
	r.t.Helper()
	out, err := r.trySystemctl(args...)
	if err != nil {
		r.t.Fatalf("systemctl --user %q: %v\n%s", args, err, out)
	}
	return out
}

// quiet waits until no shift is going.
func (r runnable) quiet() {
	r.t.Helper()
	eventually(r.t, "the shift ends", func() bool {
		state, _ := r.trySystemctl("is-active", shiftUnit)
		return state == "inactive" || state == "failed"
	})
}

func TestSystemdTimersSetOffShifts(t *testing.T) {
	r := newRealScheduled(t, "builds", entry("*:*:0/2", "none"), entry("*:*:1/2", "none"))
	r.hub.addIssue(12, "Export the list", "")
	r.hub.addIssue(13, "Another", "")
	if timers := r.systemctl("list-timers", "--all", "--no-legend"); strings.Contains(timers, "let-him-cook") {
		t.Errorf("cook apply turned timers on:\n%s", timers)
	}
	r.systemctl("enable", "--now", targetUnit)
	eventually(t, "both issues get a pull request", func() bool { return len(r.hub.openPulls()) == 2 })
	if got := r.built(); !slices.Equal(got, []int{12, 13}) {
		t.Errorf("these issues were built: %v", got)
	}
	contains(t, r.must("status", "12"), "by the schedule", "It opened a pull request")
	state, _ := exec.CommandContext(t.Context(), "loginctl", "show-user", "--property=State", "--value", fmt.Sprint(os.Getuid())).Output()
	t.Logf("to logind, the account is %s", state) // lingering, when nobody is logged in
}

// Neither a start time that passed while the timers were off nor one that is new and
// has passed today sets off a shift.
func TestSystemdSkipsAMissedStart(t *testing.T) {
	in := func(d time.Duration) (time.Time, string) {
		at := time.Now().Add(d).Truncate(time.Second)
		return at, entry(at.UTC().Format("15:04:05")+" UTC", "none")
	}
	at, soon := in(4 * time.Second)
	r := newRealScheduled(t, "builds", soon)
	r.systemctl("enable", "--now", targetUnit)
	r.systemctl("disable", "--now", targetUnit)
	time.Sleep(time.Until(at.Add(time.Second)))
	r.systemctl("enable", "--now", targetUnit)
	time.Sleep(2 * time.Second)
	if looks := r.hub.looks(); looks > 0 {
		t.Error("a start that was missed is made up for")
	}

	at, soon = in(3 * time.Second)
	contains(t, r.setSchedule(soon), "The schedule of the job build-issues is on.")
	eventually(t, "the timer starts a shift", func() bool { return r.hub.looks() > 0 })
	time.Sleep(time.Until(at.Add(3 * time.Second)))
	r.quiet()
	before := r.hub.looks()
	r.setSchedule(entry(at.Add(time.Second).UTC().Format("15:04:05")+" UTC", "none"))
	time.Sleep(2 * time.Second)
	if r.hub.looks() != before {
		t.Error("a new start time that had passed set off a shift")
	}
}

// Each start comes as the shift before it is ending, or a little earlier or later.
// Handing an issue back takes no session, and shows that a shift knew of the start.
func TestSystemdLosesNoStart(t *testing.T) {
	r := newRealScheduled(t, "builds")
	for i := range 40 {
		r.hub.set(map[string]fakeIssue{"owner/repo#12": ready("Edited", func(i *fakeIssue) { i.editedBy = []string{"stranger"} })})
		r.setClock(startOfTests.Add(time.Duration(i) * time.Minute))
		r.systemctl("start", startUnit+"1.service")
		eventually(t, fmt.Sprint("start ", i, " has an effect"), func() bool { return len(r.hub.commentsOn(12)) > 0 })
		time.Sleep(time.Duration(i) * time.Millisecond)
	}
}

func TestSystemdEndsAShift(t *testing.T) {
	r := newRealScheduled(t, "hangs")
	r.hub.addIssue(12, "Export the list", "")
	r.systemctl("start", startUnit+"1.service")
	eventually(t, "the session hangs", func() bool { return strings.Contains(r.must("logs", "12"), "I hang.") })
	process := r.systemctl("show", "--property=MainPID", shiftUnit)
	r.systemctl("start", startUnit+"1.service")
	if now := r.systemctl("show", "--property=MainPID", shiftUnit); now != process {
		t.Errorf("a second start replaced the shift: %s, then %s", process, now)
	}

	r.systemctl("stop", shiftUnit)
	contains(t, r.must("status", "12"), "It was interrupted")
	if labels := r.hub.issue().labels; !slices.Equal(labels, []string{"bug", "Ready-for-agent"}) {
		t.Errorf("the issue has the labels %q", labels)
	}
	unit, err := jobunit.Session.Unit(realRun(t, 12))
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := exec.CommandContext(t.Context(), "systemctl", "is-active", unit).Output(); strings.TrimSpace(string(state)) == "active" {
		t.Error("the session goes on")
	}
	if state, _ := r.trySystemctl("is-failed", shiftUnit); state == "failed" {
		t.Error("systemd takes a shift that was stopped for a failed one")
	}
}

func TestSystemdApplyNamesTheCommandForLingering(t *testing.T) {
	r := newRealRunnable(t, "builds", nil)
	t.Cleanup(func() { _ = exec.Command("sudo", "loginctl", "enable-linger", fmt.Sprint(os.Getuid())).Run() })
	if out, err := exec.CommandContext(t.Context(), "sudo", "loginctl", "disable-linger", fmt.Sprint(os.Getuid())).CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	out, err := r.piped("")
	if err != nil {
		t.Fatalf("cook apply: %v\n%s", err, out)
	}
	command := regexp.MustCompile(`Turn it on with: loginctl (.+)`).FindStringSubmatch(out)
	if command == nil {
		t.Fatalf("cook apply doesn't say that lingering is off:\n%s", out)
	}
	if out, err := exec.CommandContext(t.Context(), "loginctl", strings.Fields(command[1])...).CombinedOutput(); err != nil {
		t.Fatalf("loginctl %s: %v\n%s", command[1], err, out)
	}
	if out, err = r.piped(""); err != nil {
		t.Fatalf("cook apply: %v\n%s", err, out)
	}
	lacks(t, out, "Lingering is off")
}
