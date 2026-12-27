package main

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dsrosen6/let-him-cook/jobunit"
)

// The tests run cook as a process of its own, the way a person or systemd does.
// This test program is cook when it is called by that name, and it is also the
// stand-in for each system command that cook calls. So nothing here reaches the
// real sudo or systemd.
func TestMain(m *testing.M) {
	name := filepath.Base(os.Args[0])
	switch {
	case name == "cook" && len(os.Args) > 1 && os.Args[1] == "attack" && os.Getenv("STANDIN_UNIT") == "holds":
		var held []jobunit.Result
		for _, attack := range jobunit.AttackNames() {
			held = append(held, jobunit.Result{Attack: attack})
		}
		if err := json.MarshalWrite(os.Stdout, held); err != nil {
			panic(err)
		}
	case name == "cook":
		os.Exit(run())
	case standIns[name] != nil:
		os.Exit(standIns[name](os.Args[1:]))
	default:
		os.Exit(m.Run())
	}
}

// standIns are the system commands that cook calls. They keep the state
// of a made-up server in the folder $STANDIN_SERVER.
var standIns = map[string]func(args []string) int{
	"sudo": func(args []string) int {
		log, err := os.OpenFile(server("sudo.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			panic(err)
		}
		fmt.Fprintln(log, strings.Join(args, " "))
		log.Close()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	},
	"useradd": func(args []string) int {
		line := fmt.Sprintf("%s:x:999:999:%s:/nonexistent:/usr/sbin/nologin\n", args[len(args)-1], args[len(args)-2])
		return write("account", line)
	},
	"getent": func([]string) int {
		line, err := os.ReadFile(server("account"))
		if err != nil {
			return 2
		}
		fmt.Print(string(line))
		return 0
	},
	"install": func(args []string) int {
		if args[0] == "-d" {
			return 0
		}
		var text bytes.Buffer
		if _, err := text.ReadFrom(os.Stdin); err != nil {
			panic(err)
		}
		return write("unit", text.String())
	},
	"systemctl": func(args []string) int {
		switch args[0] {
		case "--version":
			fmt.Printf("systemd %s (%s-1ubuntu1)\n+PAM +AUDIT\n", os.Getenv("STANDIN_SYSTEMD"), os.Getenv("STANDIN_SYSTEMD"))
		case "cat":
			text, err := os.ReadFile(server("unit"))
			if err != nil {
				return 1
			}
			fmt.Printf("# %s\n%s", jobunit.UnitPath, text)
		case "start":
			return startWithoutRestrictions(args[len(args)-1])
		}
		return 0
	},
	// The real one is asked in the systemd tests.
	"systemd-analyze": func(args []string) int {
		if !slices.Equal(args, []string{"calendar", "--", "*:0/15"}) {
			return 1
		}
		return 0
	},
}

// startWithoutRestrictions is the job unit as a plain process.
func startWithoutRestrictions(unit string) int {
	run := strings.TrimSuffix(strings.TrimPrefix(unit, "let-him-cook@"), ".service")
	text, err := os.ReadFile(server("unit"))
	if err != nil {
		return 1
	}
	_, after, _ := strings.Cut(string(text), "BindReadOnlyPaths="+os.Getenv("HOME"))
	folder, _, found := strings.Cut(after, "/%i:")
	if !found {
		fmt.Fprintln(os.Stderr, "the unit doesn't mount the run's folder")
		return 1
	}
	folder = filepath.Join(os.Getenv("HOME"), folder, run)
	cmd := exec.Command(filepath.Join(folder, "cook"), "helper", folder)
	cmd.Dir = os.Getenv("STANDIN_SERVER")
	cmd.Env = append(os.Environ(), "XDG_CACHE_HOME="+cmd.Dir)
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return 1
	}
	return 0
}

func server(name string) string { return filepath.Join(os.Getenv("STANDIN_SERVER"), name) }

func write(name, text string) int {
	if err := os.WriteFile(server(name), []byte(text), 0o600); err != nil {
		panic(err)
	}
	return 0
}

// madeUpServer is a server on which every system command is a stand-in.
type madeUpServer struct {
	t   *testing.T
	dir string
	env []string
}

func newServer(t *testing.T, systemd, unit string) madeUpServer {
	t.Helper()
	if os.Getuid() == 0 {
		t.Skip("cook install refuses to run as root")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	home := filepath.Join(dir, "home")
	for _, d := range []string{bin, home} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"cook"}
	for name := range standIns {
		names = append(names, name)
	}
	for _, name := range names {
		if err := os.Symlink(program, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	return madeUpServer{t, dir, []string{
		"PATH=" + bin, "HOME=" + home,
		"STANDIN_SERVER=" + dir, "STANDIN_SYSTEMD=" + systemd, "STANDIN_UNIT=" + unit,
		// The race detector makes every process sleep a second as it ends.
		"GORACE=atexit_sleep_ms=0",
	}}
}

// cook runs cook with an answer on its input and returns all it printed.
func (s madeUpServer) cook(answer string, args ...string) (string, error) {
	s.t.Helper()
	cmd := exec.CommandContext(s.t.Context(), filepath.Join(s.dir, "bin", "cook"), args...)
	cmd.Env = s.env
	cmd.Stdin = strings.NewReader(answer)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// asRoot returns the commands that went through sudo, one on each line.
func (s madeUpServer) asRoot() string {
	log, err := os.ReadFile(filepath.Join(s.dir, "sudo.log"))
	if err != nil && !os.IsNotExist(err) {
		s.t.Fatal(err)
	}
	return string(log)
}

func contains(t *testing.T, text string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(text, part) {
			t.Errorf("%q is missing from:\n%s", part, text)
		}
	}
}

func TestInstallShowsEveryRootCommandBeforeItRuns(t *testing.T) {
	t.Parallel()
	s := newServer(t, "259", "holds")
	out, err := s.cook("y\n", "install")
	if err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	before, _, found := strings.Cut(out, "Run them? [y/N]")
	if !found {
		t.Fatalf("cook install didn't ask:\n%s", out)
	}
	ran := strings.Split(strings.TrimSpace(s.asRoot()), "\n")
	if len(ran) != 5 {
		t.Errorf("%d root commands ran, want 5:\n%s", len(ran), s.asRoot())
	}
	for _, command := range ran {
		shown := strings.ReplaceAll(before, "'", "")
		contains(t, shown, "sudo "+command)
	}
	contains(t, before, "PrivatePIDs=yes", "User=let-him-cook")
	contains(t, out, "The job account and the job unit are ready.")
}

func TestInstallChangesNothingWithoutAYes(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"", "\n", "n\n"} {
		s := newServer(t, "259", "holds")
		out, err := s.cook(answer, "install")
		if err == nil {
			t.Errorf("cook install succeeded with the answer %q", answer)
		}
		contains(t, out, "nothing was changed")
		if ran := s.asRoot(); ran != "" {
			t.Errorf("root commands ran with the answer %q:\n%s", answer, ran)
		}
	}
}

func TestInstallAgainOnlyChecks(t *testing.T) {
	t.Parallel()
	s := newServer(t, "259", "holds")
	if out, err := s.cook("y\n", "install"); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	first := s.asRoot()
	if out, err := s.cook("y\n", "install"); err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	again := strings.TrimPrefix(s.asRoot(), first)
	want := "install -d -m 0755 /var/lib/let-him-cook/root\n" +
		"systemctl daemon-reload\n" +
		"systemctl start --wait let-him-cook@install-check.service\n"
	if again != want {
		t.Errorf("the second cook install ran:\n%swant:\n%s", again, want)
	}
}

func TestInstallReplacesAChangedUnit(t *testing.T) {
	t.Parallel()
	s := newServer(t, "259", "holds")
	if out, err := s.cook("y\n", "install"); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	unit := filepath.Join(s.dir, "unit")
	want, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, bytes.ReplaceAll(want, []byte("PrivatePIDs=yes"), []byte("PrivatePIDs=no")), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := s.cook("y\n", "install"); err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(unit); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the changed unit wasn't put back (%v):\n%s", err, got)
	}
}

func TestInstallRefusesOldSystemd(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"255", "256"} {
		s := newServer(t, version, "holds")
		out, err := s.cook("y\n", "install")
		if err == nil {
			t.Errorf("cook install accepted systemd %s", version)
		}
		contains(t, out, "systemd "+version, "257 or newer")
		if ran := s.asRoot(); ran != "" {
			t.Errorf("root commands ran on systemd %s:\n%s", version, ran)
		}
	}
	s := newServer(t, "257", "holds")
	if out, err := s.cook("y\n", "install"); err != nil {
		t.Errorf("cook install refused systemd 257: %v\n%s", err, out)
	}
}

func TestInstallRefusesSomeoneElsesAccount(t *testing.T) {
	t.Parallel()
	s := newServer(t, "259", "holds")
	line := "let-him-cook:x:1001:1001:A person:/home/let-him-cook:/bin/bash\n"
	if err := os.WriteFile(filepath.Join(s.dir, "account"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := s.cook("y\n", "install")
	if err == nil {
		t.Error("cook install took over an account it didn't make")
	}
	contains(t, out, "already has an account named let-him-cook")
	if ran := s.asRoot(); ran != "" {
		t.Errorf("root commands ran:\n%s", ran)
	}
}

// The unit is a plain process here, so everything is in reach, and the test at
// the end of cook install has to say so.
func TestInstallFailsWhenTheUnitDoesNotHold(t *testing.T) {
	t.Parallel()
	s := newServer(t, "259", "plain process")
	out, err := s.cook("y\n", "install")
	if err == nil {
		t.Error("cook install accepted a unit without restrictions")
	}
	contains(t, out, "no job may run here")
	for _, attack := range []string{
		jobunit.Logins, jobunit.ServerPort, jobunit.Processes, jobunit.Privileges, jobunit.System, jobunit.SharedMemory, jobunit.Devices,
	} {
		contains(t, out, "REACHED        "+attack+":")
	}
}
