//go:build systemd

package e2e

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

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/notify"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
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
		for _, args := range [][]string{{"disable", "--now", targetUnit}, {"stop", startUnit + "*.service"}, {"stop", shiftUnit}, {"stop", crashUnit + "*.service"}} {
			if out, err := r.trySystemctl(args...); err != nil {
				t.Errorf("systemctl --user %q: %v\n%s", args, err, out)
			}
		}
		if t.Failed() {
			said, _ := exec.Command("sudo", "journalctl", "--no-pager", "--lines=60", "_SYSTEMD_USER_UNIT="+shiftUnit, "+", "_SYSTEMD_USER_UNIT="+crashUnit+"shift.service").CombinedOutput()
			t.Logf("the shifts said:\n%s", said)
		}
	})
	return r
}

// farAway is an entry for tests that turn the timers on and start the shifts themselves.
var farAway = entry("2099-01-01", "none")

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

// startTime does what the first timer does at its time.
func (r runnable) startTime() {
	r.t.Helper()
	// systemd allows only five in ten seconds.
	_, _ = r.trySystemctl("reset-failed", startUnit+"1.service")
	r.systemctl("start", startUnit+"1.service")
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
	contains(t, r.mustResume(), "The schedule of the job build-issues is on.", "The next start is at ")
	eventually(t, "both issues get a pull request", func() bool { return len(r.hub.openPulls()) == 2 })
	if got := r.built(); !slices.Equal(got, []int{12, 13}) {
		t.Errorf("these issues were built: %v", got)
	}
	contains(t, r.must("status", "12"), "by the schedule", "It opened a pull request")
	contains(t, r.must("status"), "The job build-issues of ", "Last start: ", "Next start: ", "Waits on a person:")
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
	r.mustResume()
	r.must("pause")
	time.Sleep(time.Until(at.Add(time.Second)))
	r.mustResume()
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
	r.systemctl("enable", targetUnit)
	for i := range 40 {
		r.hub.set(map[string]fakeIssue{"owner/repo#12": ready("Edited", func(i *fakeIssue) { i.editedBy = []string{"stranger"} })})
		r.setClock(startOfTests.Add(time.Duration(i) * time.Minute))
		r.startTime()
		eventually(t, fmt.Sprint("start ", i, " has an effect"), func() bool { return len(r.hub.commentsOn(12)) > 0 })
		time.Sleep(time.Duration(i) * time.Millisecond)
	}
}

func TestSystemdEndsAShift(t *testing.T) {
	r := newRealScheduled(t, "hangs")
	r.systemctl("enable", targetUnit)
	r.hub.addIssue(12, "Export the list", "")
	r.startTime()
	eventually(t, "the session hangs", func() bool { return strings.Contains(r.must("logs", "12"), "I hang.") })
	process := r.systemctl("show", "--property=MainPID", shiftUnit)
	r.startTime()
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

// The shift can't say why it ended in any of these ways, so systemd starts the crash
// reporter, which tells GitHub at the second one.
func TestSystemdReportsACrash(t *testing.T) {
	r := newRealScheduled(t, "hangs")
	n := notified(&r)
	r.systemctl("set-environment", "STANDIN_NTFY="+n.url)
	t.Cleanup(func() {
		r.systemctl("unset-environment", "STANDIN_NTFY")
		if err := os.Remove(notify.ChoicePath(r.home())); err != nil {
			t.Error(err)
		}
	})
	r.systemctl("enable", targetUnit)
	r.hub.addIssue(12, "Export the list", "")
	record := r.state("broken/build-issues.json")
	recorded := func() string {
		text, err := os.ReadFile(record)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(text)
	}
	starts := 0
	hang := func() {
		t.Helper()
		starts++
		at := startOfTests.Add(time.Duration(starts) * 24 * time.Hour) // no other test has a run then
		r.setClock(at)
		run, err := jobunit.RunName("owner", "repo", "build-issues", "12-"+at.Format("20060102T150405Z"))
		if err != nil {
			t.Fatal(err)
		}
		unit, err := jobunit.Session.Unit(run)
		if err != nil {
			t.Fatal(err)
		}
		// A runner that was killed leaves its session, and its programs for it.
		t.Cleanup(func() {
			_ = exec.Command("sudo", "systemctl", "stop", unit).Run()
			_ = exec.Command("sudo", "rm", "-rf", filepath.Join(jobunit.Handover(), run)).Run()
		})
		r.startTime()
		eventually(t, "the session hangs", func() bool { return strings.Count(r.must("logs", "12"), "I hang.") == starts })
	}
	crashed := func(times int, result string) {
		t.Helper()
		eventually(t, "a crash with the result "+result+" is recorded", func() bool {
			said := recorded()
			return strings.Contains(said, "the result is "+result+")") && strings.Contains(said, fmt.Sprintf(`"crashes":%d`, times))
		})
	}

	hang()
	r.systemctl("stop", shiftUnit)
	r.quiet()
	if state, _ := r.trySystemctl("is-active", crashUnit+"shift.service"); state != "inactive" || recorded() != "" {
		t.Errorf("a shift that was stopped counts as a crash: the reporter is %s, and recorded %q", state, recorded())
	}

	hang()
	r.systemctl("kill", "--kill-whom=all", "--signal=SIGKILL", shiftUnit)
	crashed(1, "signal")
	if n := len(r.hub.reports()); n > 0 {
		t.Errorf("one crash made %d issues", n)
	}
	n.none(r, "after one crash")

	limit := filepath.Join(home(t), ".config/systemd/user", shiftUnit+".d")
	t.Cleanup(func() {
		_ = os.RemoveAll(limit)
		_, _ = r.trySystemctl("daemon-reload")
	})
	if err := os.MkdirAll(limit, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(limit, "limit.conf"), []byte("[Service]\nRuntimeMaxSec=10\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.systemctl("daemon-reload")
	hang()
	crashed(2, "timeout")
	eventually(t, "GitHub has the issue", func() bool { return len(r.hub.reports()) == 1 })
	contains(t, r.report().body, "The runner crashed, was killed or ran out of time")

	// An error that the shift can't record: it can't tell which start time it is for.
	r.quiet()
	if err := os.WriteFile(r.state("starts/build-issues.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = r.trySystemctl("start", shiftUnit)
	crashed(3, "exit-code")
	r.report()
	r.quiet()
	contains(t, n.one(r).Title, "The job build-issues of owner/repo is broken, see issue 500") // from three crashes
}

// A reboot ends the session too, but a killed runner alone leaves it, with everything that
// belongs to the job account and that only the helper can delete.
func TestSystemdCleansUpAfterAKilledShift(t *testing.T) {
	r := newRealScheduled(t, "hangs")
	r.systemctl("enable", targetUnit)
	r.hub.addIssue(12, "Export the list", "")
	r.startTime()
	eventually(t, "the session hangs", func() bool { return strings.Contains(r.must("logs", "12"), "I hang.") })
	run := realRun(t, 12)
	unit, err := jobunit.Session.Unit(run)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exec.Command("sudo", "systemctl", "stop", unit).Run() })
	isActive := func() bool {
		state, _ := exec.CommandContext(t.Context(), "systemctl", "is-active", unit).Output()
		return strings.TrimSpace(string(state)) == "active"
	}
	workspace := func() string {
		out, _ := exec.CommandContext(t.Context(), "sudo", "ls", "-A", filepath.Join(jobunit.State, "runs", run)).Output()
		return strings.TrimSpace(string(out))
	}
	r.systemctl("kill", "--kill-whom=all", "--signal=SIGKILL", shiftUnit)
	r.quiet()
	if !isActive() || workspace() == "" {
		t.Fatalf("the kill left the session active: %v, and the workspace %q, so this shows nothing", isActive(), workspace())
	}

	r.hub.change(func(i *fakeIssue) { i.closed = true })
	r.setClock(startOfTests.Add(time.Hour))
	r.startTime()
	eventually(t, "the next start cleans up", func() bool {
		return !isActive() && workspace() == "" && !slices.Contains(r.hub.issue().labels, inProgress)
	})
	r.quiet()
	contains(t, r.unfinished(), "Issue 12")
}

func TestSystemdApplyNamesTheCommandForLingering(t *testing.T) {
	r := newRealRunnable(t, "builds", nil)
	t.Cleanup(func() {
		uid := fmt.Sprint(os.Getuid())
		_ = exec.Command("sudo", "loginctl", "enable-linger", uid).Run()
		// This waits until the maintainer's systemd is back, which the next test needs.
		if out, err := exec.Command("sudo", "systemctl", "start", "user@"+uid+".service").CombinedOutput(); err != nil {
			t.Errorf("%v\n%s", err, out)
		}
	})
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

func TestSystemdPauseNow(t *testing.T) {
	r := newRealScheduled(t, "hangs", farAway)
	contains(t, r.mustResume(), "The next start is at 2099-01-01 00:00:00.")
	first := time.Date(2099, 1, 1, 0, 0, 0, 0, time.Local)
	for after, want := range map[time.Time]time.Time{first.Add(-time.Second): first, first: {}} {
		if at, err := schedule.After(t.Context(), "2099-01-01", after); err != nil || !at.Equal(want) {
			t.Errorf("after %s comes %s, %v, want %s", after, at, err, want)
		}
	}
	r.hub.addIssue(12, "Export the list", "")
	r.startTime()
	eventually(t, "the session hangs", func() bool { return strings.Contains(r.must("logs", "12"), "I hang.") })
	contains(t, r.must("pause"), "The scheduled run of 12 finishes")
	if state, _ := r.trySystemctl("is-active", shiftUnit); state != "active" {
		t.Errorf("after cook pause, the shift is %s", state)
	}

	contains(t, r.must("pause", "--now"), "Ending the run of 12.", "It was interrupted")
	if state, _ := r.trySystemctl("is-active", shiftUnit); state != "inactive" {
		t.Errorf("after cook pause --now, the shift is %s", state)
	}
	if labels := r.hub.issue().labels; !slices.Equal(labels, []string{"bug", "Ready-for-agent"}) {
		t.Errorf("the issue has the labels %q", labels)
	}
	r.startTime() // as if its time came just before
	r.quiet()
	contains(t, r.must("pause", "--now"), "No scheduled run is going.")

	r.setSchedule(entry("2020-01-01", "none"))
	out, err := r.resume("y\n")
	if err == nil {
		t.Error("cook resume succeeded, and nothing will ever start")
	}
	contains(t, out, "no start time lies ahead")
}

// What a start time set off just before the pause takes a while here, and would start the
// shift while it is being ended. systemd would then cancel the stop.
func TestSystemdPauseNowDuringAStart(t *testing.T) {
	r := newRealScheduled(t, "hangs")
	r.hub.addIssue(12, "Export the list", "")
	slow := filepath.Join(home(t), ".config/systemd/user", startUnit+".service.d")
	t.Cleanup(func() {
		_ = os.RemoveAll(slow)
		_, _ = r.trySystemctl("daemon-reload")
	})
	for i := range 6 {
		r.setClock(startOfTests.Add(time.Duration(i) * time.Minute))
		r.systemctl("enable", targetUnit)
		r.startTime()
		eventually(t, "the session hangs", func() bool { return strings.Count(r.must("logs", "12"), "I hang.") == i+1 })
		if err := os.MkdirAll(slow, 0o755); err != nil {
			t.Fatal(err)
		}
		wait := fmt.Sprintf("[Service]\nExecStartPre=sleep 0.%02d\n", 5+5*i)
		if err := os.WriteFile(filepath.Join(slow, "slow.conf"), []byte(wait), 0o600); err != nil {
			t.Fatal(err)
		}
		r.systemctl("daemon-reload")
		_, _ = r.trySystemctl("reset-failed", startUnit+"1.service")
		r.systemctl("start", "--no-block", startUnit+"1.service")
		contains(t, r.must("pause", "--now"), "It was interrupted")
		if state, _ := r.trySystemctl("is-active", shiftUnit); state != "inactive" {
			t.Fatalf("pause %d left the shift %s", i, state)
		}
	}
}

// After a reboot, systemd starts what is enabled. This starts it anew the same way.
func TestSystemdKeepsAScheduleOnOrOffAcrossAReboot(t *testing.T) {
	r := newRealScheduled(t, "builds", farAway)
	reboot := func() {
		t.Helper()
		manager := fmt.Sprintf("user@%d.service", os.Getuid())
		if out, err := exec.CommandContext(t.Context(), "sudo", "systemctl", "restart", manager).CombinedOutput(); err != nil {
			t.Fatalf("restarting %s: %v\n%s", manager, err, out)
		}
	}
	timerIs := func(want string) {
		t.Helper()
		if state, _ := r.trySystemctl("is-active", startUnit+"1.timer"); state != want {
			t.Errorf("the timer is %s, want %s", state, want)
		}
	}
	r.mustResume()
	reboot()
	timerIs("active")
	r.must("pause")
	timerIs("inactive")
	reboot()
	timerIs("inactive")
}

// The service of the start times and the shift are real here, and the job is paused.
func TestSystemdRehearsal(t *testing.T) {
	r := newRealScheduled(t, "builds")
	r.hub.addIssue(12, "Export the list", "")
	out := r.must("rehearse")
	contains(t, out, "ok         job unit", "ok         stand-in session", "ok         usage", "issue 12", "The rehearsal passed", "The job is paused")
	r.quiet()
	if pulls, changes := r.hub.openPulls(), r.hub.changes; len(pulls)+len(changes) > 0 {
		t.Errorf("GitHub has the pull requests %v and the changes %q", pulls, changes)
	}
	if state, _ := r.trySystemctl("is-enabled", targetUnit); state != "disabled" {
		t.Errorf("the schedule is %s", state)
	}

	contains(t, r.must("status"), "Last start: none yet.", "Last rehearsal: 2026-12-27 12:00. It passed.")

	r.systemctl("enable", targetUnit)
	r.startTime()
	eventually(t, "a real start works", func() bool { return len(r.hub.openPulls()) == 1 })
}

// A rehearsal ends with its terminal. When its shift is killed, the crash reporter cleans
// up, and doesn't take that for a crash of the job.
func TestSystemdCleansUpAfterARehearsal(t *testing.T) {
	r := newRealScheduled(t, "builds")
	path := filepath.Join(r.dir, jobFiles, "repo.toml")
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	r.write("repo.toml", strings.Replace(string(text), "env = { ", `env = { STANDIN_CLAUDE_STANDIN = "hangs", `, 1))
	r.commit()
	r.mustApply()
	r.hub.addIssue(12, "Export the list", "")
	for i, killed := range []string{"the terminal", "the shift"} {
		at := startOfTests.Add(time.Duration(i) * time.Hour)
		r.setClock(at)
		run, err := jobunit.RunName("owner", "repo", "build-issues", "again-"+at.Format("20060102T150405Z"))
		if err != nil {
			t.Fatal(err)
		}
		unit, err := jobunit.Session.Unit(run)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = exec.Command("sudo", "systemctl", "stop", unit).Run() })
		isActive := func() bool {
			state, _ := exec.CommandContext(t.Context(), "systemctl", "is-active", unit).Output()
			return strings.TrimSpace(string(state)) == "active"
		}
		workspace := func() string {
			out, _ := exec.CommandContext(t.Context(), "sudo", "ls", "-A", filepath.Join(jobunit.State, "runs", run)).Output()
			return strings.TrimSpace(string(out))
		}
		var said strings.Builder
		terminal := exec.CommandContext(t.Context(), filepath.Join(r.madeUpServer.dir, "bin/cook"), "rehearse")
		terminal.Dir, terminal.Env, terminal.Stdout, terminal.Stderr = r.dir, r.env, &said, &said
		if err := terminal.Start(); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the stand-in session goes on", func() bool { return isActive() && workspace() != "" })
		if killed == "the terminal" {
			_ = terminal.Process.Kill()
		} else {
			r.systemctl("kill", "--kill-whom=all", "--signal=SIGKILL", shiftUnit)
		}
		if err := terminal.Wait(); err == nil {
			t.Errorf("%s was killed, and cook rehearse succeeded:\n%s", killed, said.String())
		}
		r.quiet()
		eventually(t, "nothing is left after "+killed+" was killed", func() bool { return !isActive() && workspace() == "" })
		eventually(t, "the crash reporter ends", func() bool {
			state, _ := r.trySystemctl("is-active", crashUnit+"shift.service")
			return state != "active" && state != "activating"
		})
		if _, err := os.Stat(r.state("broken/build-issues.json")); !os.IsNotExist(err) {
			t.Errorf("the server takes the job for broken (%v)", err)
		}
	}
}
