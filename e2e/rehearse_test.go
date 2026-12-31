package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/run"
	"golang.org/x/sys/unix"
)

// newPaused is newScheduled with the job paused, as a new one is.
func newPaused(t *testing.T, entries ...string) runnable {
	t.Helper()
	r := newScheduled(t, entries...)
	r.must("pause")
	return r
}

// rehearse runs cook rehearse to its end. It may start no run, change nothing on GitHub
// and leave nothing on the server.
func (r runnable) rehearse(env ...string) (string, error) {
	r.t.Helper()
	r.env = append(slices.Clone(r.env), env...)
	out, err := r.do("rehearse")
	r.leavesNothing()
	return out, err
}

func (r runnable) mustRehearse(env ...string) string {
	r.t.Helper()
	out, err := r.rehearse(env...)
	if err != nil {
		r.t.Fatalf("cook rehearse: %v\n%s\nthe shift said:\n%s", err, out, r.left("shift.log"))
	}
	contains(r.t, out, "The rehearsal passed")
	return out
}

// mustFailRehearsal wants these checks to fail, in order.
func (r runnable) mustFailRehearsal(failed ...string) string {
	r.t.Helper()
	out, err := r.rehearse()
	if err == nil {
		r.t.Errorf("cook rehearse passed:\n%s", out)
	}
	var got []string
	for line := range strings.Lines(out) {
		if what, found := strings.CutPrefix(line, "FAILED"); found {
			what, _, _ = strings.Cut(strings.TrimSpace(what), ":")
			got = append(got, what)
		}
	}
	if !slices.Equal(got, failed) {
		r.t.Errorf("these checks failed: %q, want %q\n%s", got, failed, out)
	}
	contains(r.t, out, "The rehearsal failed.")
	return out
}

// leavesNothing says what a rehearsal left on GitHub or on the server.
func (r runnable) leavesNothing() {
	r.t.Helper()
	r.shiftEnds()
	r.nothingPublished()
	r.noReport("by a rehearsal")
	r.hub.mu.Lock()
	changes := slices.Clone(r.hub.changes)
	r.hub.mu.Unlock()
	if len(changes) > 0 {
		r.t.Errorf("GitHub was changed: %q", changes)
	}
	r.noWorkspace()
	if refs := r.refs(); refs != "" {
		r.t.Errorf("the runner's clone keeps:\n%s", refs)
	}
	for _, folder := range []string{"runs", "records", "logs"} {
		if left := namesIn(r.t, r.state(folder)); len(left) > 0 {
			r.t.Errorf("%s has %q", folder, left)
		}
	}
	if _, err := os.Stat(r.state("rehearsing/progress")); !os.IsNotExist(err) {
		r.t.Errorf("the progress is still there (%v)", err)
	}
	if text := r.note(); strings.Contains(text, `"rehearsal"`) {
		r.t.Errorf("the next shift would rehearse: %s", text)
	}
}

// refs returns what the runner's clone has of runs.
func (r runnable) refs() string {
	r.t.Helper()
	clones, err := filepath.Glob(r.state("*.git"))
	if err != nil {
		r.t.Fatal(err)
	}
	var all strings.Builder
	for _, clone := range clones {
		out, err := exec.CommandContext(r.t.Context(), "git", "-C", clone, "for-each-ref", "refs/let-him-cook/runs").CombinedOutput()
		if err != nil {
			r.t.Fatalf("%v\n%s", err, out)
		}
		all.Write(out)
	}
	return all.String()
}

func (r runnable) note() string {
	r.t.Helper()
	text, err := os.ReadFile(r.state("starts/build-issues.json"))
	if err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	return string(text)
}

func (r runnable) lastRehearsal() (run.Rehearsal, bool) {
	r.t.Helper()
	last, found, err := run.LastRehearsal(r.home(), "owner/repo", "build-issues")
	if err != nil {
		r.t.Fatal(err)
	}
	return last, found
}

// rehearsing starts cook rehearse and returns once its stand-in session hangs. What it
// said, wait returns.
func (r runnable) rehearsing() (cmd *exec.Cmd, wait func() (string, error)) {
	r.t.Helper()
	cmd = exec.CommandContext(r.t.Context(), filepath.Join(r.madeUpServer.dir, "bin/cook"), "rehearse")
	cmd.Dir, cmd.Env = r.dir, append(slices.Clone(r.env), "STANDIN_CLAUDE_STANDIN=hangs")
	var said strings.Builder
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.waitFor("hanging")
	return cmd, func() (string, error) {
		err := cmd.Wait()
		return said.String(), err
	}
}

func TestRehearsalPassesWhilePausedAndStartsNothing(t *testing.T) {
	t.Parallel()
	r := newPaused(t)
	r.setChecks([]string{"git log -1"}, []string{"exit 1"})
	out := r.mustRehearse()
	for _, check := range []string{"approved copy", "Claude Code", "saved Claude token", "GitHub App", "repo", "GitHub Issues", "labels",
		"write access to issues", "base branch", "push", "job unit", "stand-in session", "usage", "Claude token", "checks", "choice of work"} {
		contains(t, out, "\nok         "+check+": ")
	}
	contains(t, out, "10% of the 5-hour window and 20% of the week", "full_checks weren't run", "12", "Export the list",
		"Write access to pull requests shows only in the trial run", "The job is paused", "cook resume")
	if on := r.isOn(); len(on) > 0 {
		t.Errorf("these are on: %q", on)
	}
	if n := r.sessions(); n > 0 {
		t.Errorf("there were %d real sessions", n)
	}
	r.wantReadings(1)
	if !slices.Equal(r.hub.saved, []string{"ready-for-agent"}) && !slices.Equal(r.hub.saved, []string{"Ready-for-agent"}) {
		t.Errorf("these labels were saved: %q", r.hub.saved)
	}
	last, found := r.lastRehearsal()
	if !found || last.Failed() > 0 || len(last.Checks) != 16 || !last.Started.Equal(startOfTests) {
		t.Errorf("the result is %+v (%v)", last, found)
	}

	// Every time anew, and the stand-in session too.
	r.setClock(startOfTests.Add(time.Hour))
	contains(t, r.mustRehearse(), "The checks passed before on this commit")
	r.wantReadings(2)
	if n := strings.Count(r.left("claude.sessions"), "stand-in"); n != 2 {
		t.Errorf("there were %d stand-in sessions, want 2", n)
	}
}

// The shift that a rehearsal starts must not take the last start time for a new one.
func TestRehearsalStartsNoWorkWhenTheScheduleIsOn(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.set(map[string]fakeIssue{"owner/repo#12": {title: "Not ready"}})
	r.shift("builds")
	r.hub.addIssue(12, "Export the list", "")
	lacks(t, r.mustRehearse(), "The job is paused")
	if n := r.sessions(); n > 0 {
		t.Errorf("there were %d real sessions", n)
	}
	r.shift("builds")
	r.wantBuilt(12)
}

func TestARehearsalOverAUsageLimitPasses(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ said, want string }{
		"the job's":       {uses(0.9, 0.2), "90% of the 5-hour window is used, and max_5h is 60"},
		"Claude's":        {"refused", "100% of the 5-hour window is used"},
		"without figures": {"refused without figures", "Claude refuses sessions until a limit resets"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPaused(t)
			r.reports("usage", tt.said)
			contains(t, r.mustRehearse(), tt.want, "That doesn't fail a rehearsal.", "ok         Claude token")
		})
	}
}

func TestARehearsalNeedsAReading(t *testing.T) {
	t.Parallel()
	for _, said := range []string{"missing", "silent", "offline"} {
		t.Run(said, func(t *testing.T) {
			t.Parallel()
			r := newPaused(t)
			r.reports("usage", said)
			contains(t, r.mustFailRehearsal("usage"), "the usage couldn't be read", "To fix it: run cook rehearse again if the network was down",
				"ok         Claude token", "ok         choice of work")
		})
	}
}

func TestARehearsalNamesEachFaultAndItsFix(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		breaks func(r runnable)
		failed []string
		want   []string
	}{
		"no Claude Code": {
			func(r runnable) {
				if err := os.Remove(filepath.Join(r.madeUpServer.dir, "bin/claude")); err != nil {
					r.t.Fatal(err)
				}
			}, []string{"Claude Code"},
			[]string{"install it with: curl", "ok         push", "not tried  job unit: it needs this first: Claude Code", "ok         choice of work"},
		},
		"no Claude token": {
			func(r runnable) {
				if err := os.Remove(filepath.Join(r.madeUpServer.dir, "state/claude-token")); err != nil {
					r.t.Fatal(err)
				}
			}, []string{"saved Claude token"},
			[]string{"run: cook install", "ok         Claude Code", "not tried  GitHub App: it needs this first: saved Claude token"},
		},
		"a Claude token that ended": {
			func(r runnable) { r.putToken("sk-ant-oat01-ended") }, []string{"usage", "Claude token"},
			[]string{"cook token claude", "ok         stand-in session", "ok         push", "ok         checks"},
		},
		"no GitHub App": {
			func(r runnable) {
				if err := os.Remove(r.appFile()); err != nil {
					r.t.Fatal(err)
				}
			}, []string{"GitHub App"},
			[]string{"enter one with: cook app", "ok         job unit", "ok         usage", "not tried  push"},
		},
		"an App without write access to issues": {
			func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.permissions["issues"] = "read" }) }, []string{"GitHub App"},
			[]string{"ssues", "ok         stand-in session"},
		},
		"no labels": {
			func(r runnable) { r.hub.lack("ready-for-agent", "Ready-for-agent") }, []string{"labels"},
			[]string{"has no label", "add it on GitHub", "ok         write access to issues", "ok         checks"},
		},
		"Issues off": {
			func(r runnable) { r.hub.turnIssues(false) }, []string{"GitHub Issues"},
			[]string{"turn it on in the settings of the repo", "ok         labels", "ok         checks"},
		},
		"no base branch": {
			func(r runnable) {
				r.write("repo.toml", strings.Replace(repoToml, `base = "main"`, `base = "gone"`, 1))
				r.commit()
				r.mustApply()
			}, []string{"base branch"},
			[]string{"correct base in repo.toml", "ok         push", "ok         stand-in session", "ok         usage", "not tried  checks"},
		},
		"checks that fail": {
			func(r runnable) { r.setChecks([]string{failingCheck}, nil) }, []string{"checks"},
			[]string{"ended with exit code 3", "repair what fails on the base branch", "ok         usage", "ok         choice of work"},
		},
		"a Claude Code that cook can't work with": {
			func(r runnable) {}, []string{"stand-in session"},
			[]string{"cook doesn't work with Claude Code", "claude install VERSION", "ok         usage", "ok         checks"},
		},
		"no job unit": {
			func(r runnable) {
				units, err := filepath.Glob(filepath.Join(r.madeUpServer.dir, "let-him-cook-*@.service"))
				if err != nil || len(units) == 0 {
					r.t.Fatal(units, err)
				}
				for _, unit := range units {
					if err := os.Remove(unit); err != nil {
						r.t.Fatal(err)
					}
				}
			}, []string{"job unit"},
			[]string{"run cook install", "ok         push", "not tried  usage", "ok         Claude token"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newPaused(t)
			tt.breaks(r)
			if tt.failed[0] == "stand-in session" {
				r.env = append(r.env, "STANDIN_CLAUDE_STANDIN=crashes")
			}
			contains(t, r.mustFailRehearsal(tt.failed...), tt.want...)
			if last, found := r.lastRehearsal(); !found || last.Failed() != len(tt.failed) {
				t.Errorf("the result is %+v (%v)", last, found)
			}
		})
	}
}

func TestNoRehearsalDuringAShift(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.elapse("hangs", 1)
	r.waitFor("hanging")
	out, err := r.do("rehearse")
	if err == nil {
		t.Error("a rehearsal started beside a shift")
	}
	contains(t, out, "a shift of the schedule is going, so no rehearsal was started")
	contains(t, r.must("status", "12"), "Going for")
	r.must("pause", "--now")
	if _, found := r.lastRehearsal(); found {
		t.Error("there is a result")
	}
}

func TestOneRehearsalAtATime(t *testing.T) {
	t.Parallel()
	r := newPaused(t)
	first, wait := r.rehearsing()
	out, err := r.do("rehearse")
	if err == nil {
		t.Error("there were two rehearsals at once")
	}
	contains(t, out, "a rehearsal is going already")
	_ = first.Process.Signal(syscall.SIGINT)
	_, _ = wait()
	r.leavesNothing()
}

func TestARehearsalNeedsTheUnitsOfTheSchedule(t *testing.T) {
	t.Parallel()
	r := newPaused(t)
	path := filepath.Join(r.home(), ".config/systemd/user", startUnit+".service")
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	other := strings.ReplaceAll(string(text), filepath.Join(r.madeUpServer.dir, "bin/cook"), "/opt/other/cook")
	if err := os.WriteFile(path, []byte(other), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := r.do("rehearse")
	if err == nil {
		t.Error("another cook was rehearsed")
	}
	contains(t, out, "aren't as this cook sets them up", "cook apply")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if out, err = r.do("rehearse"); err == nil {
		t.Error("it passed without the service")
	}
	contains(t, out, "aren't set up; run: cook apply")
}

// However cook rehearse ends, the rehearsal does too, and cleans up.
func TestARehearsalEndsWithItsTerminal(t *testing.T) {
	t.Parallel()
	for _, signal := range []syscall.Signal{syscall.SIGINT, syscall.SIGKILL, syscall.SIGHUP} {
		t.Run(unix.SignalName(signal), func(t *testing.T) {
			t.Parallel()
			r := newPaused(t)
			cmd, wait := r.rehearsing()
			if err := cmd.Process.Signal(signal); err != nil {
				t.Fatal(err)
			}
			out, err := wait()
			if err == nil {
				t.Error("cook rehearse succeeded")
			}
			if signal == syscall.SIGINT {
				contains(t, out, "Stopping the rehearsal", "it doesn't show whether the schedule can work")
			}
			r.leavesNothing()
			if _, found := r.lastRehearsal(); found {
				t.Error("there is a result")
			}
			if err := os.Remove(filepath.Join(r.madeUpServer.dir, "hanging")); err != nil {
				t.Fatal(err)
			}
			r.setClock(startOfTests.Add(time.Hour))
			r.mustRehearse()
		})
	}
}

func TestARehearsalWhoseShiftEnds(t *testing.T) {
	t.Parallel()
	for _, signal := range []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL} {
		t.Run(unix.SignalName(signal), func(t *testing.T) {
			t.Parallel()
			r := newPaused(t)
			_, wait := r.rehearsing()
			pid, err := strconv.Atoi(r.left(shiftUnit + ".pid"))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, signal); err != nil {
				t.Fatal(err)
			}
			out, err := wait()
			if err == nil {
				t.Error("cook rehearse succeeded")
			}
			contains(t, out, "it was ended from outside")
			if signal == syscall.SIGKILL {
				contains(t, r.crash("signal"), "That doesn't count as a crash of the job.")
				r.leavesNothing()
				if _, err := os.Stat(r.state("broken/build-issues.json")); !os.IsNotExist(err) {
					t.Errorf("the server takes the job for broken (%v)", err)
				}
				contains(t, r.crash("signal"), "to systemd, the result is signal") // one of a real shift counts
			}
			r.leavesNothing()
		})
	}
}

// A real start time that comes during a rehearsal isn't lost.
func TestAStartDuringARehearsal(t *testing.T) {
	t.Parallel()
	for _, paused := range []bool{false, true} {
		t.Run(fmt.Sprint("paused ", paused), func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.env = append(r.env, "STANDIN_CLAUDE=builds")
			r.hub.whenPulls(func() {
				if paused {
					r.must("pause", "--now=false")
				}
				r.elapse("builds", 1)
			})
			out := r.must("rehearse")
			contains(t, out, "The rehearsal passed")
			r.shiftEnds()
			if paused {
				r.nothingPublished()
			} else {
				r.wantBuilt(12)
			}
		})
	}
}

func TestPauseDuringARehearsal(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	_, wait := r.rehearsing()
	contains(t, r.must("pause"), "A rehearsal is going, which starts no run.", "cook pause --now")
	if !r.shiftIsGoing() {
		t.Error("cook pause ended the rehearsal")
	}
	out := r.must("pause", "--now")
	contains(t, out, "The rehearsal has ended.")
	lacks(t, out, "No scheduled run is going")
	if out, err := wait(); err == nil {
		t.Errorf("cook rehearse succeeded:\n%s", out)
	}
	r.leavesNothing()
}

func TestRemovalNoticesARehearsal(t *testing.T) {
	t.Parallel()
	for _, command := range []string{"apply", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			r := newPaused(t)
			r.deleteJob()
			_, wait := r.rehearsing()
			out, err := r.remove(command, removal{runs: "n"})
			if err == nil {
				t.Error("it was removed beneath a rehearsal")
			}
			contains(t, out, "Nothing can be removed while something goes on:", "a rehearsal, which starts no run", "nothing was changed")
			r.wantJob(true)

			contains(t, r.mustRemove(command, removal{runs: "e"}), "Nothing goes on any more.")
			r.wantJob(false)
			if out, err := wait(); err == nil {
				t.Errorf("cook rehearse succeeded:\n%s", out)
			}
			r.nothingPublished()
			r.noWorkspace()
		})
	}
}

func TestRemovalForgetsTheRehearsal(t *testing.T) {
	t.Parallel()
	r := newPaused(t)
	r.mustRehearse()
	r.deleteJob()
	r.mustRemove("apply", removal{})
	if _, found := r.lastRehearsal(); found {
		t.Error("the result of the last rehearsal is still there")
	}
}
