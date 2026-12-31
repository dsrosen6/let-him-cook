package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"golang.org/x/sys/unix"
)

// newUpdatable has version 0.1.0 installed as cook install leaves it, and the schedule on.
func newUpdatable(t *testing.T, now release) updatable {
	t.Helper()
	r := newScheduled(t)
	for _, folder := range []string{"state/root", "state/handover"} {
		if err := os.MkdirAll(filepath.Join(r.madeUpServer.dir, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Here, unlike in cook, the units name the real folder.
	for _, unit := range jobunit.UnitFiles(os.Getuid()) {
		text := strings.ReplaceAll(unit.Text, jobunit.State, filepath.Join(r.madeUpServer.dir, "state"))
		if err := os.WriteFile(filepath.Join(r.madeUpServer.dir, unit.Name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	account := "let-him-cook:x:999:999:let-him-cook job account:/nonexistent:/usr/sbin/nologin\n"
	if err := os.WriteFile(filepath.Join(r.madeUpServer.dir, "account"), []byte(account), 0o600); err != nil {
		t.Fatal(err)
	}
	return updatableAt(r, now)
}

var first = release{Version: "0.1.0"}

// otherUnits is a version whose job units are different.
var otherUnits = release{Version: "0.2.0", Added: "\n# of version 0.2.0\n"}

// update runs cook update in a terminal, outside any clone, and answers its question.
func (u updatable) update(answer string, args ...string) (string, error) {
	u.t.Helper()
	return converse(u.t, u.updating(args...), func(said string) string {
		if strings.HasSuffix(said, "? [y/N] ") {
			return answer + "\n"
		}
		return ""
	})
}

func (u updatable) updating(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(u.t.Context(), filepath.Join(u.madeUpServer.dir, "bin/cook"), append([]string{"update"}, args...)...)
	cmd.Dir, cmd.Env = u.madeUpServer.dir, u.env
	return cmd
}

func (u updatable) mustUpdate(args ...string) string {
	u.t.Helper()
	out, err := u.update("y", args...)
	if err != nil {
		u.t.Fatalf("cook update %q: %v\n%s", args, err, out)
	}
	return out
}

// mustNotUpdate wants cook update to fail and to leave cook, the job units and the timers
// as they are.
func (u updatable) mustNotUpdate(answer string, args ...string) string {
	u.t.Helper()
	before := u.installation()
	out, err := u.update(answer, args...)
	if err == nil {
		u.t.Errorf("cook update %q succeeded:\n%s", args, out)
	}
	if after := u.installation(); after != before {
		u.t.Errorf("cook update %q changed the installation from\n%s\nto\n%s\nand said:\n%s", args, before, after, out)
	}
	if _, err := os.Stat(filepath.Join(u.serverState(), "download")); !os.IsNotExist(err) {
		u.t.Errorf("the download is still there: %v", err)
	}
	return out
}

func (u updatable) serverState() string { return filepath.Join(u.home(), ".local/state/let-him-cook") }

func (u updatable) version() string {
	u.t.Helper()
	return strings.TrimSpace(strings.TrimPrefix(u.must("--version"), "cook version "))
}

func (u updatable) wantVersion(want string) {
	u.t.Helper()
	if got := u.version(); got != want {
		u.t.Errorf("cook is version %s, want %s", got, want)
	}
}

// installation is what an update can change, beside the plugin.
func (u updatable) installation() string {
	u.t.Helper()
	all := "version " + u.version() + "\n"
	for _, name := range []string{"let-him-cook-session@.service", "let-him-cook-check@.service", "let-him-cook-folder@.service"} {
		all += u.left(name)
	}
	folder := filepath.Join(u.home(), ".config/systemd/user")
	for _, name := range u.userUnits() {
		text, err := os.ReadFile(filepath.Join(folder, name))
		if err != nil {
			u.t.Fatal(err)
		}
		all += name + "\n" + string(text)
	}
	return all + fmt.Sprint(u.isOn(), namesIn(u.t, filepath.Join(u.madeUpServer.dir, "active")))
}

func TestUpdateAndBack(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, release{Version: "0.1.0", Unknown: "locked"})
	lacks(t, u.status(0), "is waiting")
	u.publish(release{Version: "0.2.0", Unknown: "locked"})
	u.publish(release{Version: "0.10.0"})

	// Claude Code can update the plugin by itself, and that changes no scheduled work.
	before := u.installation()
	u.updatePlugin()
	if after := u.installation(); after != before {
		t.Errorf("a plugin update alone changed\n%s\nto\n%s", before, after)
	}
	contains(t, u.status(0), "Version 0.10.0 of cook is waiting.", "goes on with version 0.1.0", "To see what is new and take it, run: cook update")
	contains(t, u.shift("builds"), "Nothing is left to do.")
	u.wantVersion("0.1.0")

	// Whatever else is in the server's state folder stays as it is, there and back.
	others := map[string]string{"notify.json": `{"to":"a phone"}`, "messages/1.json": `{"text":"waits"}`}
	for name, text := range others {
		path := filepath.Join(u.serverState(), name)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	othersStay := func() {
		t.Helper()
		for name, want := range others {
			if got, err := os.ReadFile(filepath.Join(u.serverState(), name)); err != nil || string(got) != want {
				t.Errorf("%s has %q (%v), want %q", name, got, err, want)
			}
		}
	}

	out := u.mustNotUpdate("n")
	inOrder(t, out, "What is new from version 0.1.0 to 0.10.0:", "Version 0.10.0\n", "feat: all of 0.10.0", "Version 0.2.0\n", "feat: all of 0.2.0",
		"These settings are new for the job files:\n  - job.toml: locked\n", "Nothing in it needs root.",
		"Update cook from version 0.1.0 to 0.10.0? [y/N]", "cook wasn't changed, because the answer wasn't yes")
	lacks(t, out, "a draft", "99.0.0", "sudo")

	inOrder(t, u.mustUpdate(), "Version 0.10.0 tests the job unit", "out of reach", "cook is version 0.10.0 now.",
		"The schedule of the job build-issues is on.", "cook update --undo")
	u.wantVersion("0.10.0")
	othersStay()
	if ran := u.asRoot(); ran != "" {
		t.Errorf("these ran as root:\n%s", ran)
	}
	lacks(t, u.status(0), "is waiting")
	contains(t, u.mustUpdate(), "cook is up to date, with version 0.10.0.")

	// The older version doesn't know the setting.
	jobFile := "jobs/build-issues/job.toml"
	u.write(jobFile, "locked = [\"scripts\"]\n"+jobToml)
	u.commit()
	u.mustApply()
	contains(t, u.mustNotUpdate("y", "--undo"), "version 0.1.0 can't read every approved copy", "owner/repo", "locked isn't a setting that cook knows",
		"then cook update --undo again")
	u.write(jobFile, jobToml)
	u.commit()
	u.mustApply()

	// What a newer version wrote can have more in it.
	u.hub.addIssue(13, "Another", "")
	u.shift("builds")
	for _, folder := range []string{"records", "starts", "ends"} {
		for _, name := range namesIn(t, u.state(folder)) {
			if filepath.Ext(name) != ".json" {
				continue
			}
			path := filepath.Join(u.state(folder), name)
			text, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(strings.Replace(string(text), "{", `{"of_a_newer_version":{"a":1},`, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	out = u.mustUpdate("--undo")
	inOrder(t, out, "goes back from version 0.10.0 of cook to version 0.1.0", "These settings don't exist in that version:\n  - job.toml: locked\n",
		"Version 0.1.0 tests the job unit", "cook is version 0.1.0 now.", "The schedule of the job build-issues is on.")
	u.wantVersion("0.1.0")
	othersStay()
	contains(t, u.must("status", "13"), "It opened a pull request")
	contains(t, u.status(0), "Last start: 2026-12-27 12:00. It ended", "Version 0.10.0 of cook is waiting.")
	contains(t, u.must("status", "12"), "It opened a pull request")
	u.hub.addIssue(14, "A third", "")
	u.shift("builds")
	if got := u.built(); !slices.Equal(got, []int{12, 13, 14}) {
		t.Errorf("these were built: %v", got)
	}

	contains(t, u.mustNotUpdate("y", "--undo"), "keeps no older version of cook")
}

func TestUpdateRefuses(t *testing.T) {
	t.Parallel()
	next := release{Version: "0.2.0"}
	for name, tt := range map[string]struct {
		prepare func(u *updatable)
		says    []string
	}{
		"a download with another checksum": {func(u *updatable) {
			u.publish(next)
			u.offer("0.2.0", strings.Repeat("a", 64))
		}, []string{"has the checksum", "it isn't what was released"}},
		"a release without the download": {func(u *updatable) { u.offer("0.2.0", strings.Repeat("a", 64)) },
			[]string{"downloading cook-linux-", "404"}},
		"a version that doesn't pass the test": {func(u *updatable) { u.publish(release{Version: "0.2.0", Open: true}) },
			[]string{"REACHED", "nothing was changed: version 0.2.0 doesn't pass the test of the job unit"}},
		"an approved copy that the version can't read": {func(u *updatable) {
			u.write("jobs/build-issues/job.toml", "locked = [\"scripts\"]\n"+jobToml)
			u.commit()
			u.mustApply()
			u.publish(release{Version: "0.2.0", Unknown: "locked"})
		}, []string{"version 0.2.0 can't read every approved copy", "locked isn't a setting"}},
		"a plugin that isn't there": {func(u *updatable) { u.env = append(u.env, "STANDIN_PLUGIN=") },
			[]string{"the plugin let-him-cook isn't installed", "claude plugin marketplace add dsrosen6/skills"}},
		"a marketplace that can't be reached": {func(u *updatable) {
			u.publish(next)
			u.env = append(u.env, "STANDIN_MARKETPLACE=offline")
		}, []string{"updating the plugin: Failed to refresh marketplace", "claude plugin update let-him-cook@dsrosen6"}},
		"a plugin without checksums": {func(u *updatable) {
			if err := os.Remove(filepath.Join(u.plugin, "0.1.0/checksums.txt")); err != nil {
				u.t.Fatal(err)
			}
		}, []string{"has no checksums.txt"}},
		"an older plugin": {func(u *updatable) { u.offer("0.0.9", strings.Repeat("a", 64)) },
			[]string{"this cook is newer with 0.1.0"}},
		"timers that start another cook": {func(u *updatable) {
			unit := filepath.Join(u.home(), ".config/systemd/user", shiftUnit)
			text, err := os.ReadFile(unit)
			if err == nil {
				err = os.WriteFile(unit, []byte(strings.ReplaceAll(string(text), "/bin/cook", "/other/cook")), 0o600)
			}
			if err != nil {
				u.t.Fatal(err)
			}
		}, []string{"the timers start ", "/other/cook"}},
		"a folder that belongs to root": {func(u *updatable) {
			bin := filepath.Join(u.madeUpServer.dir, "bin")
			if err := os.Chmod(bin, 0o555); err != nil {
				u.t.Fatal(err)
			}
			u.t.Cleanup(func() { _ = os.Chmod(bin, 0o755) })
		}, []string{"this account can't replace", "~/.local/bin"}},
		"a missing unit": {func(u *updatable) {
			unit := filepath.Join(u.madeUpServer.dir, "let-him-cook-check@.service")
			if err := os.Remove(unit); err != nil {
				u.t.Fatal(err)
			}
		}, []string{"cook isn't installed on this server as a whole", "cook install"}},
		"an undo without an older version": {nil, []string{"keeps no older version"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUpdatable(t, first)
			var args []string
			if tt.prepare == nil {
				args = []string{"--undo"}
			} else {
				tt.prepare(&u)
			}
			if name == "a missing unit" { // which installation would miss
				out, err := u.update("y", args...)
				if err == nil {
					t.Error("cook update succeeded")
				}
				contains(t, out, tt.says...)
				return
			}
			contains(t, u.mustNotUpdate("y", args...), tt.says...)
			if ran := u.asRoot(); ran != "" {
				t.Errorf("these ran as root:\n%s", ran)
			}
		})
	}
}

// A cook of the same version from elsewhere is offered the published one.
func TestUpdateReplacesASelfBuiltCook(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.publish(release{Version: "0.1.0", Added: ""})
	contains(t, u.mustUpdate(), "cook is up to date")
	u.publish(release{Version: "0.1.0", Unknown: "locked"})
	contains(t, u.mustUpdate(), "isn't the program that was published as version 0.1.0", "cook is version 0.1.0 now.")
}

func TestUpdateWithoutReleaseNotes(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.publish(release{Version: "0.2.0"})
	u.hub.fail("releases", 1)
	contains(t, u.mustUpdate(), "The release notes can't be shown", "Read them at "+u.hub.url+"/dsrosen6/let-him-cook/releases", "cook is version 0.2.0 now.")
}

// programOf is the file that a process runs.
func programOf(t *testing.T, p *os.Process) string {
	t.Helper()
	path, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", p.Pid))
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// gated has issue 12 wait in its run until the returned function is called.
func (r runnable) gated() (reached <-chan struct{}, goOn func()) {
	in, out := make(chan struct{}, 10), make(chan struct{})
	r.hub.whenAsked(func() { in <- struct{}{}; <-out })
	return in, func() { close(out) }
}

func TestAShiftGoesOnWithTheNewVersionFromItsNextRun(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.hub.addIssue(13, "Another", "")
	u.publish(release{Version: "0.2.0"})
	reached, goOn := u.gated()
	u.elapse("builds", 1)
	<-reached
	contains(t, u.mustUpdate(), "A run that is going keeps the version that it started with", "cook is version 0.2.0 now.")
	if program := programOf(t, u.process(12)); !strings.HasSuffix(program, " (deleted)") {
		t.Errorf("the run goes on with %s", program)
	}
	goOn()
	out := u.shiftEnds()
	inOrder(t, out, "Building issue 12", "Opened ", "cook was updated, so the shift goes on with the new version.",
		"Start time 1", "Building issue 13", "Opened ", "Nothing is left to do.")
	if got := u.built(); !slices.Equal(got, []int{12, 13}) {
		t.Errorf("these were built: %v", got)
	}
	if n := strings.Count(out, "cook was updated"); n != 1 {
		t.Errorf("the shift changed its version %d times", n)
	}
	contains(t, u.status(0), "It ended at 2026-12-27 12:00: Nothing is left to do.")
}

// A new file that can't be started leaves the shift with the version that it has.
func TestAShiftGoesOnWithoutAUsableNewVersion(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.hub.addIssue(13, "Another", "")
	reached, goOn := u.gated()
	u.elapse("builds", 1)
	<-reached
	cook := filepath.Join(u.madeUpServer.dir, "bin/cook")
	if err := os.Rename(cook, cook+".kept"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cook, []byte("not a program"), 0o755); err != nil {
		t.Fatal(err)
	}
	goOn()
	inOrder(t, u.shiftEnds(), "Building issue 12", "That can't be started, so it goes on with this one", "Building issue 13", "Nothing is left to do.")
	if got := u.built(); !slices.Equal(got, []int{12, 13}) {
		t.Errorf("these were built: %v", got)
	}
}

func TestAListGoesOnWithTheNewVersionFromItsNextRun(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.hub.addIssue(13, "Another", "")
	u.publish(release{Version: "0.2.0"})
	reached, goOn := u.gated()
	cmd := u.start("builds", "12", "13")
	var said strings.Builder
	cmd.Stdout, cmd.Stderr = &said, &said
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	<-reached
	u.mustUpdate()
	goOn()
	if err := cmd.Wait(); err != nil {
		t.Errorf("cook run: %v", err)
	}
	inOrder(t, said.String(), "Building issue 12", "cook was updated, so the list goes on with the new version.", "=== 13, number 2 of 2 in the list ===",
		"Building issue 13", "The list is over:", "12 opened", "13 opened")
	u.wantBuilt(12, 13)
}

// waitsFor starts cook update, says yes, and returns once it waits for something. The
// channel has how it ended.
func (u updatable) waitsFor(what string, stop <-chan struct{}) <-chan ended {
	u.t.Helper()
	waits, over := make(chan struct{}), make(chan ended, 1)
	cmd := u.updating()
	go func() {
		seen, answered := false, false
		out, err := converse(u.t, cmd, func(said string) string {
			if strings.HasSuffix(said, "? [y/N] ") {
				answered = true
				return "y\n"
			}
			if answered && !seen && strings.Contains(said, what) {
				seen = true
				close(waits)
				if stop != nil {
					<-stop
					return "\x03"
				}
			}
			return ""
		})
		over <- ended{out, err}
	}()
	select {
	case <-waits:
	case e := <-over:
		u.t.Fatalf("cook update didn't wait for %q: %v\n%s", what, e.err, e.out)
	}
	return over
}

type ended struct {
	out string
	err error
}

func TestUpdateOfRootPartsWaitsForRuns(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.hub.addIssue(13, "Another", "")
	u.hub.addIssue(14, "A third", "")
	u.publish(otherUnits)
	reached, goOn := u.gated()
	u.elapse("builds", 1)
	<-reached
	before := u.installation()

	// No run starts while it waits, also none by hand.
	stop := make(chan struct{})
	over := u.waitsFor("cook stop 12", stop)
	contains(t, u.mustFailToStart("14"), "nothing was started, because cook update is changing the parts of cook that need root")
	if out, err := u.do("rehearse"); err == nil || !strings.Contains(out, "nothing was started, because cook update") {
		t.Errorf("cook rehearse while an update waits: %v\n%s", err, out)
	}
	if out, err := u.do("update"); err == nil || !strings.Contains(out, "another cook update is going") {
		t.Errorf("a second cook update: %v\n%s", err, out)
	}
	if out, err := u.do("uninstall"); err == nil || !strings.Contains(out, "a cook update is going") {
		t.Errorf("cook uninstall during an update: %v\n%s", err, out)
	}
	close(stop)
	end := <-over
	if end.err == nil {
		t.Errorf("Ctrl-C didn't call the update off:\n%s", end.out)
	}
	inOrder(t, end.out, "Parts that need root are different", "sudo rm -f", "# of version 0.2.0", "Update cook from", "No new run starts from now on. Waiting for the end of:",
		"owner/repo: the run of the schedule of issue 12, now at: ", "it was called off, so nothing was changed")
	if after := u.installation(); after != before || u.asRoot() != "" {
		t.Errorf("an update that was called off changed the installation, or ran as root:\n%s", u.asRoot())
	}

	// The shift has no next run until the update is made, and then has it with the new version.
	over = u.waitsFor("cook stop 12", nil)
	goOn()
	end = <-over
	if end.err != nil {
		t.Fatalf("cook update: %v\n%s", end.err, end.out)
	}
	inOrder(t, end.out, "No run is going.", "$ sudo ", "Version 0.2.0 tests the job unit", "cook is version 0.2.0 now.")
	contains(t, u.asRoot(), "let-him-cook-session@.service", "systemctl daemon-reload")
	contains(t, u.left("let-him-cook-session@.service"), "# of version 0.2.0")
	u.wantVersion("0.2.0")
	inOrder(t, u.shiftEnds(), "Building issue 12", "Opened ", "Waiting, because cook update is changing the parts", "goes on with the new version", "Building issue 13")
	if got := u.built(); !slices.Equal(got, []int{12, 13, 14}) {
		t.Errorf("these were built: %v", got)
	}

	contains(t, u.mustUpdate("--undo"), "Parts that need root are different", "cook is version 0.1.0 now.")
	if after := u.installation(); after != before {
		t.Errorf("the undo made\n%s\nof\n%s", after, before)
	}
}

func TestUpdateOfRootPartsWaitsForARehearsal(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.publish(otherUnits)
	rehearsal, wait := u.rehearsing()
	over := u.waitsFor("owner/repo: a rehearsal", nil)
	if err := rehearsal.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	if out, err := wait(); err == nil {
		t.Errorf("cook rehearse passed:\n%s", out)
	}
	if end := <-over; end.err != nil {
		t.Fatalf("cook update: %v\n%s", end.err, end.out)
	}
	u.wantVersion("0.2.0")
	u.shiftEnds()
	u.mustRehearse()
}

// The session of a runner that was killed goes on, and has the old job unit.
func TestUpdateOfRootPartsWaitsForAStrayUnit(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	u.publish(otherUnits)
	cmd := u.hanging("hangs", "12")
	u.signal(12, syscall.SIGKILL)
	_ = cmd.Wait()
	over := u.waitsFor("which no run has any more", nil)
	units, err := filepath.Glob(filepath.Join(u.madeUpServer.dir, "let-him-cook-session@*.pid"))
	if err != nil || len(units) != 1 {
		t.Fatalf("the units are %q (%v)", units, err)
	}
	var group int
	if _, err := fmt.Sscan(u.left(filepath.Base(units[0])), &group); err != nil {
		t.Fatal(err)
	}
	if err := unix.Kill(-group, unix.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if end := <-over; end.err != nil {
		t.Fatalf("cook update: %v\n%s", end.err, end.out)
	}
	u.wantVersion("0.2.0")
}

func TestUpdatePutsTheRootPartsBack(t *testing.T) {
	t.Parallel()
	u := newUpdatable(t, first)
	bad := otherUnits
	bad.Open = true
	u.publish(bad)
	out := u.mustNotUpdate("y")
	inOrder(t, out, "$ sudo ", "REACHED", "That didn't work", "Putting the parts of version 0.1.0 back:", "$ sudo ", "out of reach", "cook is still version 0.1.0, and its own parts are back")
	contains(t, u.shift("builds"), "Opened ")
}

func TestSettingsAreThoseOfTheJobFiles(t *testing.T) {
	t.Parallel()
	known := job.Settings()
	contains(t, strings.Join(known, "\n"), "repo.toml: base", "repo.toml: ready in [labels]", "job.toml: locked", "job.toml: max_5h in [[schedule]]", "job.toml: usd in session_limit")
	for _, line := range regexp.MustCompile(`(?m)^(\w+) = `).FindAllStringSubmatch(repoToml+jobToml, -1) {
		if name := line[1]; name != "format" && !slices.ContainsFunc(known, func(s string) bool { return strings.Contains(s, ": "+name) }) {
			t.Errorf("the setting %s isn't in %q", name, known)
		}
	}
}
