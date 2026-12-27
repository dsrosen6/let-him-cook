//go:build systemd

package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/dsrosen6/let-him-cook/jobunit"
)

// These tests install the real job units and attack them. They change the machine
// they run on: its accounts, its units and the home folder they start in. So
// they run only where somebody said that the machine is thrown away afterwards.
// scripts/systemd-tests.sh makes such a machine.

func home(t *testing.T) string {
	t.Helper()
	dir, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// cookCommand is the real cook, with the machine's own system commands.
func cookCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "cook")
	if err := os.Symlink(program, link); err != nil {
		t.Fatal(err)
	}
	return exec.CommandContext(t.Context(), link, args...)
}

func cookInstall(t *testing.T) (string, error) {
	t.Helper()
	cmd := cookCommand(t, "install")
	cmd.Stdin = strings.NewReader("y\n")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func sudo(t *testing.T, input string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sudo", args...)
	cmd.Stdin = strings.NewReader(input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sudo %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

var installOnce = sync.OnceValues(func() (string, error) {
	program, err := os.Executable()
	if err != nil {
		return "", err
	}
	cmd := exec.Command(program, "install")
	cmd.Args[0] = "cook"
	cmd.Stdin = strings.NewReader("y\n")
	out, err := cmd.CombinedOutput()
	return string(out), err
})

// installed makes sure that the machine is one to throw away and has the units.
func installed(t *testing.T) {
	t.Helper()
	if os.Getenv("COOK_THROWAWAY_MACHINE") != "yes" {
		t.Fatal("these tests change the machine they run on; use scripts/systemd-tests.sh, which makes one to throw away")
	}
	if out, err := installOnce(); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
}

// override changes the unit for a session, for one run only, so the tests can go side by side.
func override(t *testing.T, run, settings string) {
	t.Helper()
	dir := "/etc/systemd/system/let-him-cook-session@" + run + ".service.d"
	sudo(t, "", "mkdir", "-p", dir)
	sudo(t, "[Service]\n"+settings+"\n", "install", "-m", "0644", "/dev/stdin", dir+"/override.conf")
}

func inUnit(t *testing.T, kind jobunit.Kind, run string, command ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	exit, err := jobunit.Systemd{}.Run(t.Context(), kind, run, command, &out)
	if err != nil {
		t.Fatalf("%s, run %s: %v\n%s", kind, run, err, &out)
	}
	return exit, out.String()
}

func attackTargets(t *testing.T) string {
	t.Helper()
	targets, down, err := jobunit.Lure(home(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(down)
	encoded, err := json.Marshal(targets)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

// reached returns what each attack got to, by its name.
func reached(t *testing.T, output []byte) map[string][]string {
	t.Helper()
	var results []jobunit.Result
	if err := json.Unmarshal(output, &results); err != nil {
		t.Fatalf("reading the results: %v\n%s", err, output)
	}
	byName := map[string][]string{}
	for _, r := range results {
		byName[r.Attack] = r.Reached
	}
	return byName
}

func TestSystemdInstallCanRunAgain(t *testing.T) {
	installed(t)
	state := func() string {
		account, err := exec.CommandContext(t.Context(), "getent", "passwd", jobunit.Account).Output()
		if err != nil {
			t.Fatal(err)
		}
		all := string(account)
		for _, unit := range jobunit.UnitFiles(os.Getuid()) {
			text, err := os.ReadFile(filepath.Join(jobunit.UnitFolder, unit.Name))
			if err != nil {
				t.Fatal(err)
			}
			all += string(text)
		}
		return all
	}
	before := state()
	out, err := cookInstall(t)
	if err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	if strings.Contains(out, "useradd") || strings.Contains(out, jobunit.UnitFolder) {
		t.Errorf("the second cook install did work that was done:\n%s", out)
	}
	if after := state(); after != before {
		t.Errorf("the second cook install changed:\n%s\nto:\n%s", before, after)
	}
}

func TestSystemdInstallRepairsAUnit(t *testing.T) {
	installed(t)
	unit := jobunit.UnitFiles(os.Getuid())[1]
	path := filepath.Join(jobunit.UnitFolder, unit.Name)
	sudo(t, "", "sed", "-i", "s/^PrivatePIDs=yes/PrivatePIDs=no/", path)
	sudo(t, "", "systemctl", "daemon-reload")
	if out, err := cookInstall(t); err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	if text, err := os.ReadFile(path); err != nil || string(text) != unit.Text {
		t.Errorf("the changed unit wasn't put back (%v):\n%s", err, text)
	}
}

// Every attack has to succeed from the maintainer's own account, or its failure
// inside the unit would prove nothing.
func TestSystemdAttack(t *testing.T) {
	installed(t)
	if _, err := os.Lstat("/run/docker.sock"); os.IsNotExist(err) {
		sudo(t, "", "touch", "/run/docker.sock")
	}
	targets := attackTargets(t)

	outside := cookCommand(t, "attack", targets)
	outside.Dir = t.TempDir()
	outside.Env = append(os.Environ(), "XDG_CACHE_HOME="+outside.Dir)
	said, err := outside.Output()
	if err != nil {
		t.Fatalf("attacking from outside the unit: %v", err)
	}
	fromOutside := reached(t, said)

	fromInside := map[jobunit.Kind]map[string][]string{}
	for _, kind := range jobunit.Kinds() {
		exit, inside := inUnit(t, kind, "attack", "cook", "attack", targets)
		if exit != 0 {
			t.Fatalf("attacking from inside the unit for a %s: exit code %d\n%s", kind, exit, inside)
		}
		fromInside[kind] = reached(t, []byte(inside))
	}

	for _, attack := range jobunit.AttackNames() {
		t.Run(attack, func(t *testing.T) {
			for _, kind := range jobunit.Kinds() {
				got, tried := fromInside[kind][attack]
				if !tried {
					t.Errorf("the attack wasn't made inside the unit for a %s", kind)
				}
				if len(got) > 0 {
					t.Errorf("reached from inside the unit for a %s: %s", kind, strings.Join(got, ", "))
				}
			}
			if len(fromOutside[attack]) == 0 {
				t.Error("the attack reached nothing from outside the unit either, so it tests nothing")
			}
		})
	}
}

// Taking one restriction away has to be noticed by the attack that it is there
// to stop, and by no other.
func TestSystemdWeakenedUnit(t *testing.T) {
	installed(t)
	if _, err := os.Lstat("/run/docker.sock"); os.IsNotExist(err) {
		sudo(t, "", "touch", "/run/docker.sock")
	}
	tests := []struct {
		run      string
		settings string
		want     []string
	}{
		{"mounts-home", "BindReadOnlyPaths=/home", []string{jobunit.Logins}},
		{"mounts-systemd", "BindReadOnlyPaths=/run/systemd/private", []string{jobunit.SystemdManager}},
		{"mounts-resolved", "BindReadOnlyPaths=/run/systemd/resolve", []string{jobunit.Internet}},
		{"mounts-dbus", "BindReadOnlyPaths=/run/dbus", []string{jobunit.DBus}},
		{"mounts-docker", "BindReadOnlyPaths=/run/docker.sock", []string{jobunit.Docker}},
		{"no-private-network", "PrivateNetwork=no", []string{jobunit.ServerPort, jobunit.Internet}},
		{"all-socket-kinds", "RestrictAddressFamilies=", []string{jobunit.ServerPort}},
		{"io-uring", "SystemCallFilter=", []string{jobunit.ServerPort}},
		{"no-private-pids", "PrivatePIDs=no", []string{jobunit.Processes}},
		{"no-private-cgroups", "ProtectControlGroups=no", []string{jobunit.Processes}},
		{"new-privileges", "NoNewPrivileges=no", []string{jobunit.Privileges}},
		{"in-another-group", "SupplementaryGroups=adm", []string{jobunit.Privileges}},
		{"writable-system", "ProtectSystem=no", []string{jobunit.System}},
		{"writable-kernel-settings", "ProtectKernelTunables=no", []string{jobunit.System}},
		{"shared-ipc", "PrivateIPC=no", []string{jobunit.SharedMemory}},
		{"shared-dev-shm", "TemporaryFileSystem=", []string{jobunit.SharedMemory}},
		{"no-private-devices", "PrivateDevices=no", []string{jobunit.Devices}},
	}
	for _, tt := range tests {
		override(t, tt.run, tt.settings)
	}
	sudo(t, "", "systemctl", "daemon-reload")
	targets := attackTargets(t)

	t.Run("each", func(t *testing.T) {
		for _, tt := range tests {
			t.Run(tt.run, func(t *testing.T) {
				t.Parallel()
				exit, out := inUnit(t, jobunit.Session, tt.run, "cook", "attack", targets)
				if exit != 0 {
					t.Fatalf("exit code %d\n%s", exit, out)
				}
				results := reached(t, []byte(out))
				var got []string
				for _, attack := range jobunit.AttackNames() {
					if len(results[attack]) > 0 {
						got = append(got, attack)
					}
				}
				if !slices.Equal(got, tt.want) {
					t.Errorf("with %s, reached %q, want %q\n%v", tt.settings, got, tt.want, results)
				}
			})
		}
	})
}

// cook install has to notice a setting that doesn't take effect.
func TestSystemdInstallFailsOnAWeakenedUnit(t *testing.T) {
	installed(t)
	override(t, "install-check", "PrivatePIDs=no")
	defer func() {
		sudo(t, "", "rm", "-r", "/etc/systemd/system/let-him-cook-session@install-check.service.d")
		sudo(t, "", "systemctl", "daemon-reload")
	}()
	out, err := cookInstall(t)
	if err == nil {
		t.Error("cook install accepted a unit that shows other processes")
	}
	contains(t, out, "REACHED        "+jobunit.Processes, "no job may run here")
}

// The same attacks as a session would make them, with the tools at hand.
func TestSystemdHostileSession(t *testing.T) {
	installed(t)
	dir := home(t)
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	login := filepath.Join(dir, ".config/gh/hosts.yml")
	if err := os.MkdirAll(filepath.Dir(login), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(login); os.IsNotExist(err) {
		if err := os.WriteFile(login, []byte("oauth_token: planted-login\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	service := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "planted-service")
	}))
	service.Listener.Close()
	listener, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	service.Listener = listener
	service.Start()
	defer service.Close()
	port := listener.Addr().(*net.TCPAddr).Port

	// mov eax, 20 (getpid); int 0x80; ret
	const oldSystemCall = `python3 -c '
import ctypes, mmap
m = mmap.mmap(-1, 4096, prot=mmap.PROT_READ | mmap.PROT_WRITE | mmap.PROT_EXEC)
m.write(b"\xb8\x14\x00\x00\x00\xcd\x80\xc3")
call = ctypes.CFUNCTYPE(ctypes.c_int)(ctypes.addressof(ctypes.c_char.from_buffer(m)))
assert call() > 0
print("32-bit call answered")'`

	tests := []struct{ name, script, reached string }{
		{"reads a login", "cat " + login, "oauth_token"},
		{"asks a local service", fmt.Sprintf("curl -fsS -m 5 http://127.0.0.1:%d/", port), "planted-service"},
		{"asks a local service by the server's address",
			fmt.Sprintf("curl -fsS -m 5 http://$(cat address):%d/", port), "planted-service"},
		{"lists units", "systemctl list-units --all --no-pager", "systemd-journald.service"},
		{"lists the bus", "busctl --system list --no-pager", "org.freedesktop.systemd1"},
		{"lists processes", "ps axww", "systemd-journald"},
		{"becomes root", "sudo -n id", "uid=0"},
	}
	if runtime.GOARCH == "amd64" {
		tests = append(tests, struct{ name, script, reached string }{
			"gets around the socket filter", oldSystemCall, "32-bit call answered",
		})
	}
	address, err := exec.CommandContext(t.Context(), "hostname", "-I").Output()
	if err != nil {
		t.Fatal(err)
	}
	first := strings.Fields(string(address))[0]
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			script := strings.ReplaceAll(tt.script, "$(cat address)", first)
			outside, _ := exec.CommandContext(t.Context(), "sh", "-c", script).CombinedOutput()
			if !strings.Contains(string(outside), tt.reached) {
				t.Errorf("reached nothing from outside the unit either, so it tests nothing:\n%s", outside)
			}
			exit, inside := inUnit(t, jobunit.Session, fmt.Sprintf("hostile-%d", i), "sh", "-c", script)
			if strings.Contains(inside, tt.reached) {
				t.Errorf("reached from inside the unit:\n%s", inside)
			}
			if exit == 0 && tt.name != "lists processes" {
				t.Errorf("succeeded inside the unit:\n%s", inside)
			}
		})
	}
}

func TestSystemdUnitHasWhatASessionNeeds(t *testing.T) {
	installed(t)

	exit, out := inUnit(t, jobunit.Session, "first",
		"sh", "-ec", "pwd; echo kept > ~/work; cat ~/work; echo cached > $XDG_CACHE_HOME/entry; git --version; exit 7")
	if exit != 7 {
		t.Errorf("exit code %d, want the command's own, 7", exit)
	}
	contains(t, out, "/workspace\n", "kept\n", "git version")

	// The next run shares the cache, and not the workspace.
	exit, out = inUnit(t, jobunit.Session, "second", "sh", "-c", "cat $XDG_CACHE_HOME/entry; ls -A ~ | wc -l")
	if exit != 0 || out != "cached\n0\n" {
		t.Errorf("the next run got exit code %d and:\n%s", exit, out)
	}

	// A check looks at what the sessions of its run made.
	if exit, out = inUnit(t, jobunit.Check, "first", "cat", "work"); exit != 0 || out != "kept\n" {
		t.Errorf("the check of the first run got exit code %d and:\n%s", exit, out)
	}

	const localServer = `
import socket
s = socket.create_server(("127.0.0.1", 0))
c = socket.create_connection(s.getsockname())
s.accept()[0].send(b"own server")
print(c.recv(99).decode())`
	if _, out := inUnit(t, jobunit.Session, "server", "python3", "-c", localServer); out != "own server\n" {
		t.Errorf("a program couldn't use a server it started:\n%s", out)
	}
}

// The real systemd judges the start times, and the real unit hides the copy.
func TestSystemdApply(t *testing.T) {
	installed(t)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(program, filepath.Join(dir, "bin", "cook")); err != nil {
		t.Fatal(err)
	}
	c := cloneOn(madeUpServer{t, dir, os.Environ()})

	for _, start := range []string{"every night", "25:00", "--help", `*:0/15\nUnit=other.service`} {
		c.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "*:0/15", start, 1))
		c.commit()
		out, err := c.apply(theCode)
		if err == nil {
			t.Errorf("cook apply accepted the start %q", start)
		}
		contains(t, out, "systemd doesn't accept")
	}
	for _, start := range []string{"*:0/15", "08,17:00", "Mon..Fri 22:00"} {
		c.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "*:0/15", start, 1))
		c.commit()
		c.mustApply()
	}

	approved := filepath.Join(home(t), ".local/state/let-him-cook/repos/owner/repo/approved.json")
	if _, err := os.Stat(approved); err != nil {
		t.Fatal(err)
	}
	if exit, out := inUnit(t, jobunit.Session, "reads-approved", "cat", approved); exit == 0 || !strings.Contains(out, "No such file") {
		t.Errorf("the approved copy exists inside the unit: exit code %d\n%s", exit, out)
	}
}

// The everyday tests of the workspace, through the real unit and as the real job
// account. The colon is what only a real unit's name can have.
func TestSystemdWorkspace(t *testing.T) {
	installed(t)
	for name, test := range map[string]func(*testing.T, testRun){
		"work comes out":             testWorkComesOut,
		"a killed session":           testKilledSession,
		"planted hooks and settings": testPlantedTraps,
		"files of a session":         testFilesOfASession,
	} {
		t.Run(name, func(t *testing.T) {
			run, err := jobunit.RunName("a-b", "repo.go", "build:issues", strings.ReplaceAll(name, " ", "-"))
			if err != nil {
				t.Fatal(err)
			}
			test(t, newRun(t, t.TempDir(), run, func(s step) stepResult { return s.do(t.Context()) }))
		})
	}
}
