//go:build systemd

package e2e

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
	"strings"
	"sync"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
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

// realServer has the machine's own system commands, and a fake claude and GitHub.
func realServer(t *testing.T) madeUpServer {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cook", "claude"} {
		if err := os.Symlink(program, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	s := madeUpServer{t, dir, append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "STANDIN_CLOCK="+filepath.Join(dir, "clock"),
		fmt.Sprint("XDG_RUNTIME_DIR=/run/user/", os.Getuid()))}
	s.setClock(startOfTests)
	return s
}

// cookInstall types a yes, and each token that isn't there yet.
func cookInstall(t *testing.T) (string, error) {
	t.Helper()
	c := cloneOn(realServer(t))
	i := installation{c, newHub(c)}
	i.env = append(i.env, "STANDIN_GITHUB="+i.hub.url)
	return i.install("y\n")
}

func sudo(t *testing.T, input string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "sudo", args...)
	cmd.Stdin = strings.NewReader(input)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("sudo %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

var units struct {
	sync.Mutex
	installed bool
}

// thrownAway makes sure that the machine is one to throw away, and that the account has a
// systemd of its own there.
func thrownAway(t *testing.T) {
	t.Helper()
	if os.Getenv("COOK_THROWAWAY_MACHINE") != "yes" {
		t.Fatal("these tests change the machine they run on; use scripts/systemd-tests.sh, which makes one to throw away")
	}
	// Without it, an account that isn't logged in has no systemd of its own.
	sudo(t, "", "loginctl", "enable-linger", fmt.Sprint(os.Getuid()))
	eventually(t, "the account's own systemd is there", func() bool {
		_, err := os.Stat(fmt.Sprintf("/run/user/%d/systemd/private", os.Getuid()))
		return err == nil
	})
}

// installed makes sure that the machine is one to throw away and has the units.
func installed(t *testing.T) {
	t.Helper()
	units.Lock()
	defer units.Unlock()
	if units.installed {
		return
	}
	thrownAway(t)
	if out, err := cookInstall(t); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	units.installed = true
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
	if err := os.MkdirAll(filepath.Join(home(t), ".local/state/let-him-cook"), 0o700); err != nil {
		t.Fatal(err)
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
		"orphans are collected":      testOrphansAreCollected,
		"an exit code among orphans": testExitCodeAmongOrphans,
		"a process that is left":     testLeftProcessEndsWithTheUnit,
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

// What cook install lists is in reach of a session, and its command closes that off.
func TestSystemdInstallListsWhatASessionCanRead(t *testing.T) {
	installed(t)
	const folder = "/opt/an app"
	sudo(t, "", "mkdir", "-p", folder+"/closed")
	defer sudo(t, "", "rm", "-r", folder)
	open, closed := folder+"/.env", folder+"/closed/.env"
	for _, path := range []string{open, closed} {
		sudo(t, "planted-secret\n", "install", "-m", "0644", "/dev/stdin", path)
	}
	sudo(t, "", "chmod", "0750", folder+"/closed")
	read := func(run, path string) string {
		_, said := inUnit(t, jobunit.Session, run, "cat", path)
		return said
	}
	list := func() map[string]string {
		out, err := cookInstall(t)
		if err != nil {
			t.Fatalf("cook install: %v\n%s", err, out)
		}
		return listed(strings.ReplaceAll(out, "\r", ""))
	}

	if said := read("secret-open", open); said != "planted-secret\n" {
		t.Errorf("a session couldn't read %s, so listing it means nothing: %s", open, said)
	}
	if said := read("secret-closed", closed); !strings.Contains(said, "Permission denied") {
		t.Errorf("a session got to %s: %s", closed, said)
	}
	found := list()
	if found[closed] != "" {
		t.Errorf("%s is listed, and no session can read it", closed)
	}
	if found[open] == "" {
		t.Fatalf("%s isn't listed: %v", open, found)
	}
	sudo(t, "", "sh", "-c", found[open])
	if said := read("secret-after", open); !strings.Contains(said, "Permission denied") {
		t.Errorf("a session still got to %s: %s", open, said)
	}
	if found := list(); found[open] != "" {
		t.Errorf("%s is still listed", open)
	}
}
