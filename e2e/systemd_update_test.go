//go:build systemd

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
)

// These are the real job units, the real rule and the real timers, and three versions of
// cook. The last one has units that don't close a session off.
func TestSystemdUpdateAndBack(t *testing.T) {
	r := newRealScheduled(t, "builds", farAway)
	u := updatableAt(r, release{Version: "0.1.0"})
	u.must("apply") // the timers start that one from now on
	u.mustResume()
	t.Cleanup(func() { units.installed = units.installed && !t.Failed() })
	unit := func() string {
		out, err := exec.CommandContext(t.Context(), "systemctl", "cat", "let-him-cook-session@any.service").CombinedOutput()
		if err != nil {
			t.Fatalf("systemctl cat: %v\n%s", err, out)
		}
		return string(out)
	}
	isOn := func() {
		t.Helper()
		if state, _ := u.trySystemctl("is-active", targetUnit); state != "active" {
			t.Errorf("the schedule is %s", state)
		}
	}
	before := unit()

	// The update waits for the run that is going, and the shift goes on with the new version.
	const nicer = "\n[Service]\nNice=1\n"
	u.publish(release{Version: "0.2.0", Added: nicer})
	u.hub.addIssue(12, "Export the list", "")
	u.hub.addIssue(13, "Another", "")
	reached, goOn := u.gated()
	u.startTime()
	<-reached
	over := u.waitsFor("the run of the schedule of issue 12", nil)
	if now := unit(); now != before {
		t.Errorf("the unit changed during a run:\n%s", now)
	}
	goOn()
	end := <-over
	if end.err != nil {
		t.Fatalf("cook update: %v\n%s", end.err, end.out)
	}
	inOrder(t, end.out, "No run is going.", "$ sudo ", jobunit.RulePath, "Version 0.2.0 tests the job unit", "out of reach", "cook is version 0.2.0 now.",
		"The schedule of the job build-issues is on.")
	eventually(t, "both issues get a pull request", func() bool { return len(u.hub.openPulls()) == 2 })
	u.quiet()
	if got := u.built(); !slices.Equal(got, []int{12, 13}) {
		t.Errorf("these were built: %v", got)
	}
	u.wantVersion("0.2.0")
	second := unit()
	contains(t, second, "Nice=1")
	isOn()

	u.publish(release{Version: "0.3.0", Added: "\n[Service]\nPrivatePIDs=no\n"})
	out, err := u.update("y")
	if err == nil {
		t.Errorf("cook update took a version whose job unit is open:\n%s", out)
	}
	inOrder(t, out, "REACHED        "+jobunit.Processes, "Putting the parts of version 0.2.0 back:", "cook is still version 0.2.0, and its own parts are back")
	if now := unit(); now != second {
		t.Errorf("the unit of version 0.2.0 isn't back:\n%s", now)
	}
	u.wantVersion("0.2.0")

	inOrder(t, u.mustUpdate("--undo"), "These commands put its own there:", "Version 0.1.0 tests the job unit", "cook is version 0.1.0 now.")
	if now := unit(); now != before {
		t.Errorf("the unit of version 0.1.0 isn't back:\n%s", now)
	}
	u.wantVersion("0.1.0")
	isOn()
	u.hub.addIssue(14, "A third", "")
	u.startTime()
	eventually(t, "issue 14 gets a pull request", func() bool { return len(u.hub.openPulls()) == 3 })
	u.quiet()

	program := u.systemctl("show", "--property=ExecStart", shiftUnit)
	if want := filepath.Join(u.madeUpServer.dir, "bin/cook"); !strings.Contains(program, fmt.Sprint("path=", want)) {
		t.Errorf("the shift starts %s, want %s", program, want)
	}
	if _, err := os.Stat(filepath.Join(u.serverState(), "previous")); !os.IsNotExist(err) {
		t.Errorf("the version that was kept is still there: %v", err)
	}
}
