//go:build systemd

package e2e

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
)

// notCooks are folders that the system or the tests themselves write in at any time. The
// server's log is the only one that cook uninstall names.
var notCooks = []string{
	"/proc", "/sys", "/dev", "/run", "/tmp", "/var/tmp", "/snap", "/mnt",
	"/var/log",
	"/var/lib/apt", "/var/cache/apt", "/var/lib/dpkg", "/var/lib/snapd", "/var/cache/snapd", "/var/lib/docker", "/var/lib/containerd", "/var/lib/cloud",
	"/var/lib/waagent", // the agent of GitHub's machines
}

// machine describes every file on the machine by its path, with its kind, mode, owner and
// where a link leads. Of those in /etc, it has the content too.
func machine(t *testing.T) map[string]string {
	t.Helper()
	find := func(args ...string) string {
		cmd := exec.CommandContext(t.Context(), "sudo", append([]string{"find"}, args...)...)
		var problem strings.Builder
		cmd.Stderr = &problem
		out, err := cmd.Output()
		if err != nil && !strings.Contains(problem.String(), "No such file or directory") { // gone since it was listed
			t.Fatalf("looking through the machine: %v\n%s", err, &problem)
		}
		return string(out)
	}
	args := []string{"/", "("}
	for i, folder := range notCooks {
		if i > 0 {
			args = append(args, "-o")
		}
		args = append(args, "-path", folder)
	}
	files := map[string]string{}
	for line := range strings.SplitSeq(find(append(args, ")", "-prune", "-o", "-printf", `%p\t%y %m %U:%G %l\0`)...), "\x00") {
		if path, about, found := strings.Cut(line, "\t"); found {
			files[path] = about
		}
	}
	for line := range strings.Lines(find("/etc", "-type", "f", "-exec", "sha256sum", "{}", "+")) {
		sum, path, _ := strings.Cut(strings.TrimSpace(line), "  ")
		if !strings.HasSuffix(path, "-") { // useradd's copy of an account file from before its last change
			files[path] += " " + sum
		}
	}
	return files
}

// This has to be the first of these tests, because it compares with a machine that never
// had cook. Go takes them in the order of the files' names.
func TestSystemdUninstallLeavesNothing(t *testing.T) {
	thrownAway(t)
	if units.installed {
		t.Fatal("another test has installed cook before, so there is nothing to compare with")
	}
	// What else a first use of these tools makes, such as sudo's note about the account.
	sudo(t, "", "true")
	// The system's own timers would set off work that writes somewhere in the meantime.
	sudo(t, "", "systemctl", "stop", "*.timer")
	before := machine(t)

	r := newRealRunnable(t, "hangs", nil)
	// The program goes too, so it can't be that of the tests.
	cook := filepath.Join(r.madeUpServer.dir, "bin", "cook")
	program, err := os.ReadFile(cook)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(cook); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cook, program, 0o755); err != nil {
		t.Fatal(err)
	}
	r.setSchedule(farAway)
	r.mustResume()

	// One run is over, and one is killed, whose session goes on.
	r.hub.addIssue(12, "Export the list", "")
	r.hub.addIssue(13, "Another", "")
	r.hangingRun(13)
	r.must("stop", "13")
	r.hangingRun(12)
	r.signal(12, syscall.SIGKILL)
	eventually(t, "nobody has the claim", func() bool { return strings.Contains(r.must("status", "12"), "It was killed") })

	between := machine(t)
	for _, path := range []string{jobunit.State, jobunit.Cache, jobunit.RulePath, filepath.Join(jobunit.UnitFolder, "let-him-cook-session@.service"),
		filepath.Join(home(t), ".config/systemd/user", targetUnit), r.state("approved.json"), r.state("clone.git")} {
		if between[path] == "" {
			t.Errorf("%s isn't there, so that it is gone later shows nothing", path)
		}
	}
	units.installed = false // whatever happens now, the next test installs cook again
	out := r.mustRemove("uninstall", removal{})
	contains(t, out, "Issue 12, from the run of", "Issue 13, from the run of", "cook is removed from this server.", "https://claude.ai/settings/claude-code")
	if got := r.savedIn(r.dir); len(got) != 2 {
		t.Errorf("the branches are %q", got)
	}

	after := machine(t)
	for path, about := range after {
		if was, found := before[path]; !found {
			t.Errorf("%s is new: %s", path, about)
		} else if was != about {
			t.Errorf("%s was %s and is %s", path, was, about)
		}
	}
	for path := range before {
		if _, found := after[path]; !found {
			t.Errorf("%s is gone", path)
		}
	}
	if _, err := os.Lstat(cook); !os.IsNotExist(err) {
		t.Errorf("the program is still there: %v", err)
	}
	for _, manager := range []string{"--system", "--user"} {
		for _, list := range []string{"list-units", "list-unit-files"} {
			cmd := exec.CommandContext(t.Context(), "systemctl", manager, list, "--all", "--plain", "--no-legend", "let-him-cook-*")
			cmd.Env = r.env
			if said, _ := cmd.CombinedOutput(); len(said) > 0 { // without any, one of the two lists is an error
				t.Errorf("systemctl %s %s still knows:\n%s", manager, list, said)
			}
		}
	}
	lingers, err := exec.CommandContext(t.Context(), "loginctl", "show-user", "--property=Linger", "--value", fmt.Sprint(os.Getuid())).Output()
	if err != nil || strings.TrimSpace(string(lingers)) != "yes" {
		t.Errorf("lingering is %q (%v)", lingers, err)
	}
	if !slices.Contains(r.hub.issue().labels, "Ready-for-agent") {
		t.Errorf("issue 12 has the labels %q", r.hub.issue().labels)
	}
}

// hangingRun starts a run by hand whose session hangs, and returns once it does.
func (r runnable) hangingRun(issue int) {
	r.t.Helper()
	following := r.start("", fmt.Sprint(issue))
	if err := following.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = following.Wait() })
	eventually(r.t, "the session hangs", func() bool {
		said, _ := r.do("logs", fmt.Sprint(issue))
		return strings.Contains(said, "I hang.")
	})
}
