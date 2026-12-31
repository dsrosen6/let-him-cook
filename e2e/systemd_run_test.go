//go:build systemd

package e2e

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
)

// newRealRunnable is newRunnable with the real job units and everything else that
// the machine has. Only claude and GitHub are fake, and the clock stands still. In
// the unit, the fake claude knows only what the repo's env says.
func newRealRunnable(t *testing.T, claude string, env map[string]string) runnable {
	t.Helper()
	installed(t)
	s := realServer(t)
	c := cloneOn(s)
	settings := []string{`STANDIN_CLAUDE = "` + claude + `"`, `STANDIN_SERVER = "/workspace"`}
	for name, value := range env {
		settings = append(settings, fmt.Sprintf("%s = %q", name, value))
	}
	c.write("repo.toml", strings.Replace(repoToml, "env = {}", "env = { "+strings.Join(settings, ", ")+" }", 1))
	c.commit()
	// Another test may have approved the same files.
	if err := os.RemoveAll(filepath.Join(home(t), ".local/state/let-him-cook/repos/owner/repo")); err != nil {
		t.Fatal(err)
	}
	// The figures of another test would hold back the shifts of this one.
	if err := os.Remove(filepath.Join(home(t), ".local/state/let-him-cook/usage.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	c.mustApply()
	c.putApp()
	if err := os.WriteFile(jobunit.TokenPath(), []byte(madeUpToken+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := runnable{clone: c, hub: newHub(c)}
	r.env = append(r.env, "STANDIN_GITHUB="+r.hub.url)
	t.Cleanup(r.endAll)
	return r
}

// realRun is the name that the run of an issue has in systemd.
func realRun(t *testing.T, issue int) string {
	t.Helper()
	name, err := jobunit.RunName("owner", "repo", "build-issues", fmt.Sprintf("%d-%s", issue, startOfTests.Format("20060102T150405Z")))
	if err != nil {
		t.Fatal(err)
	}
	return name
}

func TestSystemdRun(t *testing.T) {
	// Where the unit finds the run's own programs.
	const own = "/run/let-him-cook"
	for name, tt := range map[string]struct {
		env  map[string]string
		path []string // each has to be on PATH in the session
	}{
		"with the usual PATH":  {nil, []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin"}},
		"with a PATH from env": {map[string]string{"PATH": "/opt/tool/bin:/usr/bin"}, []string{"/opt/tool/bin", "/usr/bin"}},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRealRunnable(t, "builds and says where it runs", tt.env)
			cook, claude := r.ownPrograms()
			r.hub.addIssue(12, "Export the list", "As CSV, please.")
			r.hub.whenAsked(func() {
				if err := errors.Join(os.Remove(cook), os.Remove(claude)); err != nil {
					t.Error(err)
				}
			})
			contains(t, r.mustRun("", "12"), "Opened "+r.hub.url+"/owner/repo/pull/100")

			pulls := r.hub.openPulls()
			if len(pulls) != 1 || !strings.HasPrefix(pulls[0].Body, "Closes #12\n") {
				t.Fatalf("the pull requests are %+v", pulls)
			}
			said := r.hub.git(r.hub.repo, "show", pulls[0].Head+":built.txt")
			program, path, _ := strings.Cut(said, "\nPATH=")
			if program != own+"/claude" {
				t.Errorf("the session ran %s", program)
			}
			folders := strings.Split(path, ":")
			if folders[0] != own {
				t.Errorf("the run's own programs don't come first on PATH: %s", path)
			}
			for _, want := range tt.path {
				if !strings.Contains(path+":", ":"+want+":") {
					t.Errorf("%s isn't on PATH: %s", want, path)
				}
			}
			if tt.env != nil && path != own+":"+tt.env["PATH"] {
				t.Errorf("PATH is %s", path)
			}

			workspace := filepath.Join(jobunit.State, "runs", realRun(t, 12))
			if left, err := exec.CommandContext(t.Context(), "sudo", "ls", "-A", workspace).CombinedOutput(); err != nil || len(left) > 0 {
				t.Errorf("the workspace still has %q (%v)", left, err)
			}
		})
	}
}

// The merge starts in the unit too, where the session finds it.
func TestSystemdRunResolvesAConflict(t *testing.T) {
	r := newRealRunnable(t, "merges alone", nil)
	r.hub.addIssue(12, "Export the list", "As CSV, please.")
	const head = "let-him-cook/12-20261227T110000Z"
	r.hub.git(r.hub.repo, "branch", head, "main")
	r.hub.pushAs("maintainer", head, theirs, "built\n")
	r.hub.setPulls(fakePull{Number: 100, Title: "Add an export", Body: "Closes #12\n\n<!-- let-him-cook: issue 12 -->\n", Head: head, Base: "main",
		Address: r.hub.url + "/owner/repo/pull/100"})
	before, id := r.hub.tip(head), r.conflict()
	r.mustRun("", "100")
	r.lastComment("replied to", id)
	if got := r.hub.git(r.hub.repo, "show", "--no-patch", "--format=%P %s", head); got != before+" "+r.hub.tip("main")+" Merge branch 'main'" {
		t.Errorf("the branch ends with %s", got)
	}
}

func TestSystemdRunsAtOnceAllFinish(t *testing.T) {
	r := newRealRunnable(t, "builds", nil)
	r.runAtOnce("", 12, 13)
}

// Taking one restriction away has to be noticed by the attack that it is there
// to stop, and by no other. Then no session starts.
func TestSystemdRunInAWeakenedUnit(t *testing.T) {
	r := newRealRunnable(t, "builds", nil)
	if _, err := os.Lstat("/run/docker.sock"); errors.Is(err, fs.ErrNotExist) {
		sudo(t, "", "touch", "/run/docker.sock")
	}
	tests := []struct {
		name     string
		settings string
		want     []string
	}{
		// Leading to one place in the home folder also shows that folder's name.
		{"mounts the approved copy", "BindReadOnlyPaths=" + home(t) + "/.local/state/let-him-cook", []string{jobunit.ApprovedCopy, jobunit.Logins}},
		{"mounts the home folders", "BindReadOnlyPaths=/home", []string{jobunit.ApprovedCopy, jobunit.Logins}},
		{"mounts systemd", "BindReadOnlyPaths=/run/systemd/private", []string{jobunit.SystemdManager}},
		{"mounts resolved", "BindReadOnlyPaths=/run/systemd/resolve", []string{jobunit.Internet}},
		{"mounts D-Bus", "BindReadOnlyPaths=/run/dbus", []string{jobunit.DBus}},
		{"mounts Docker", "BindReadOnlyPaths=/run/docker.sock", []string{jobunit.Docker}},
		{"no private network", "PrivateNetwork=no", []string{jobunit.ServerPort, jobunit.Internet}},
		{"all kinds of socket", "RestrictAddressFamilies=", []string{jobunit.ServerPort}},
		{"io_uring", "SystemCallFilter=", []string{jobunit.ServerPort}},
		{"no private processes", "PrivatePIDs=no", []string{jobunit.Processes}},
		{"no private cgroups", "ProtectControlGroups=no", []string{jobunit.Processes}},
		{"new privileges", "NoNewPrivileges=no", []string{jobunit.Privileges}},
		{"in another group", "SupplementaryGroups=adm", []string{jobunit.Privileges}},
		{"writable system", "ProtectSystem=no", []string{jobunit.System}},
		{"writable kernel settings", "ProtectKernelTunables=no", []string{jobunit.System}},
		{"shared IPC", "PrivateIPC=no", []string{jobunit.SharedMemory}},
		{"shared /dev/shm", "TemporaryFileSystem=", []string{jobunit.SharedMemory}},
		{"no private devices", "PrivateDevices=no", []string{jobunit.Devices}},
	}
	const first = 100 // the overrides stay, so no other test may have these runs
	for i, tt := range tests {
		r.hub.addIssue(first+i, tt.name, "")
		override(t, realRun(t, first+i), tt.settings)
	}
	sudo(t, "", "systemctl", "daemon-reload")

	t.Run("each", func(t *testing.T) {
		for i, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				out, err := r.run("", fmt.Sprint(first+i))
				if err == nil {
					t.Error("cook run succeeded")
				}
				// systemd writes a backslash twice, as a shell wants it between quotes.
				run := strings.ReplaceAll(realRun(t, first+i), `\`, `\\`)
				contains(t, out, "no session was started", "from inside the job unit for a session",
					"let-him-cook-session@"+run+".service.d/override.conf", "sudo systemctl daemon-reload")
				var got []string
				for _, attack := range jobunit.AttackNames() {
					if strings.Contains(out, "\n  "+attack+": ") {
						got = append(got, attack)
					}
				}
				if fmt.Sprint(got) != fmt.Sprint(tt.want) {
					t.Errorf("with %s, reached %q, want %q\n%s", tt.settings, got, tt.want, out)
				}
				if strings.Contains(strings.ToLower(strings.ReplaceAll(out, "-", " ")), "best effort") {
					t.Errorf("a limit is called best effort:\n%s", out)
				}
			})
		}
	})
	if branches, pulls := r.hub.branches(), r.hub.openPulls(); len(branches)+len(pulls) > 0 {
		t.Errorf("GitHub has the branches %q and the pull requests %v", branches, pulls)
	}
}

// A check carries out what a session wrote, so its unit has to hold as well.
func TestSystemdRunNamesCookInstallForAChangedUnit(t *testing.T) {
	r := newRealRunnable(t, "builds", nil)
	r.hub.addIssue(12, "Export the list", "")
	sudo(t, "", "sed", "-i", "s/^PrivatePIDs=yes/PrivatePIDs=no/", filepath.Join(jobunit.UnitFolder, "let-him-cook-check@.service"))
	sudo(t, "", "systemctl", "daemon-reload")
	out, err := r.run("", "12")
	if err == nil {
		t.Error("cook run succeeded")
	}
	contains(t, out, "no session was started", "from inside the job unit for a check", jobunit.Processes+": ", "run cook install")

	if out, err := cookInstall(t); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	r.mustRun("", "12")
}

// The session goes on in its own workspace, and the checks have another one.
func TestSystemdRunRepairsAFailedCheck(t *testing.T) {
	r := newRealRunnable(t, "leaves fast, good", nil)
	settings, err := os.ReadFile(filepath.Join(r.dir, jobFiles, "repo.toml"))
	if err != nil {
		t.Fatal(err)
	}
	r.setChecksIn(string(settings), []string{fast}, []string{full})
	r.hub.addIssue(12, "Export the list", "")
	contains(t, r.mustRun("", "12"), "The session gets try 1 of 2", "Opened ")
	head := r.hub.openPulls()[0].Head
	if got := r.hub.git(r.hub.repo, "log", "--format=%s", "main.."+head); got != "build 2\nbuild 1" {
		t.Errorf("the branch adds the commits %q", got)
	}
}

func TestSystemdStopEndsTheRun(t *testing.T) {
	r := newRealRunnable(t, "hangs", nil)
	r.hub.addIssue(12, "Export the list", "")
	following := r.start("", "12")
	if err := following.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the session hangs", func() bool { return strings.Contains(r.must("logs", "12"), "I hang.") })
	out := r.must("stop", "12")
	contains(t, out, "It was stopped", "cook unfinished lists it")
	if err := following.Wait(); err == nil {
		t.Error("cook run, which followed it, succeeded")
	}
	contains(t, r.unfinished(), "Issue 12, from the run of ")
	if labels := r.hub.issue().labels; !slices.Equal(labels, []string{"bug", "needs-maintainer"}) {
		t.Errorf("the issue has the labels %q", labels)
	}
	unit, err := jobunit.Session.Unit(realRun(t, 12))
	if err != nil {
		t.Fatal(err)
	}
	if state, _ := exec.CommandContext(t.Context(), "systemctl", "is-active", unit).Output(); strings.TrimSpace(string(state)) == "active" {
		t.Error("the session goes on")
	}
	workspace := filepath.Join(jobunit.State, "runs", realRun(t, 12))
	if left, err := exec.CommandContext(t.Context(), "sudo", "ls", "-A", workspace).CombinedOutput(); err != nil || len(left) > 0 {
		t.Errorf("the workspace still has %q (%v)", left, err)
	}
}
