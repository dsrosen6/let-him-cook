// Package e2e runs cook as a person or systemd does, with stand-ins for what is outside it.
package e2e

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/cmd"
	"github.com/dsrosen6/let-him-cook/internal/github"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/notify"
	"github.com/dsrosen6/let-him-cook/internal/prompttest"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"golang.org/x/sys/unix"
)

// version is that of the cook in these tests, unless it is a stand-in for a release. It is
// newer than every real release, so that cook can be updated from one to this.
var version = "99.0.0"

// outside has the real services until a test sets stand-ins for them.
var outside = cmd.Outside{GitHub: github.Public, Clock: run.SystemClock{}, Ntfy: notify.Public}

// The tests run cook as a process of its own, the way a person or systemd does.
// This test program is cook when it is called by that name, and it is also the
// stand-in for each system command that cook calls. So nothing here reaches the
// real sudo or systemd.
func TestMain(m *testing.M) {
	name := filepath.Base(os.Args[0])
	if dir := os.Getenv("STANDIN_SERVER"); dir != "" {
		jobunit.State, jobunit.Cache, jobunit.UnitFolder = filepath.Join(dir, "state"), filepath.Join(dir, "cache"), dir
		for i, folder := range jobunit.SystemFolders {
			jobunit.SystemFolders[i] = filepath.Join(dir, folder)
		}
		jobunit.Inside = func(run string) string { return filepath.Join(jobunit.Handover(), run) }
		outside = cmd.Outside{GitHub: gitHubAt(os.Getenv("STANDIN_GITHUB")), Clock: setClock{filepath.Join(dir, "clock")}, Ntfy: os.Getenv("STANDIN_NTFY")}
	}
	// On the scratch repo, GitHub and the time are the real ones. ntfy has no address there,
	// so that no message goes out.
	if os.Getenv("STANDIN_GITHUB") == github.Public.Git {
		outside = cmd.Outside{GitHub: github.Public, Clock: run.SystemClock{}}
	}
	// With the real job units, only GitHub, ntfy and the clock are made up.
	if hub := os.Getenv("STANDIN_GITHUB"); hub != "" && hub != github.Public.Git && os.Getenv("STANDIN_SERVER") == "" {
		outside = cmd.Outside{GitHub: gitHubAt(hub), Clock: setClock{os.Getenv("STANDIN_CLOCK")}, Ntfy: os.Getenv("STANDIN_NTFY")}
	}
	var this release
	if name == "cook" {
		this = thisRelease()
	}
	// In the real unit, the helper is the first process, and gets every process that loses
	// its parent. This has the same effect.
	if name == "cook" && len(os.Args) > 1 && os.Args[1] == "helper" && os.Getenv("STANDIN_SERVER") != "" {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			panic(err)
		}
	}
	switch {
	case name == "cook" && len(os.Args) > 2 && os.Args[2] == "pack" && os.Getenv("STANDIN_BUNDLE") != "":
		copyOut(os.Stdout, os.Getenv("STANDIN_BUNDLE"))
	case name == "cook" && len(os.Args) > 2 && os.Args[1] == "helper" && os.Getenv("STANDIN_MESSAGES") != "":
		conn, err := net.Dial("unix", filepath.Join(os.Args[2], "socket"))
		if err != nil {
			panic(err)
		}
		copyOut(conn, os.Getenv("STANDIN_MESSAGES"))
		conn.Close()
	case name == "runner":
		os.Exit(runWorkspaceStep(os.Stdin))
	case name == "cook" && len(os.Args) > 1 && os.Args[1] == "attack" && os.Getenv("STANDIN_UNIT") == "holds" && !this.Open:
		var held []jobunit.Result
		for _, attack := range jobunit.AttackNames() {
			held = append(held, jobunit.Result{Attack: attack})
		}
		if err := json.MarshalWrite(os.Stdout, held); err != nil {
			panic(err)
		}
	case name == "cook":
		os.Exit(cmd.Main(version, outside))
	case name == "prompt-test":
		if err := prompttest.Run(context.Background(), os.Stdin, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	case standIns[name] != nil:
		os.Exit(standIns[name](os.Args[1:]))
	default:
		code := m.Run()
		if standInFolder != "" {
			_ = os.RemoveAll(standInFolder)
		}
		os.Exit(code)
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
		return write("account", line) + write("group", args[len(args)-1]+":x:999:\n")
	},
	"userdel": func([]string) int {
		if err := os.Remove(server("account")); err != nil {
			panic(err)
		}
		if os.Getenv("STANDIN_USERDEL") != "leaves the group" {
			_ = os.Remove(server("group"))
		}
		return 0
	},
	"groupdel": func([]string) int {
		if err := os.Remove(server("group")); err != nil {
			panic(err)
		}
		return 0
	},
	"getent": func(args []string) int {
		line, err := os.ReadFile(server(map[string]string{"passwd": "account", "group": "group"}[args[0]]))
		if err != nil {
			return 2
		}
		fmt.Print(string(line))
		return 0
	},
	"install": func(args []string) int {
		if args[0] == "-d" {
			for _, dir := range args[3:] {
				if err := os.MkdirAll(dir, 0o755); err != nil {
					panic(err)
				}
			}
			return 0
		}
		text, err := os.ReadFile(args[len(args)-2])
		if err != nil {
			panic(err)
		}
		path := args[len(args)-1]
		if path == jobunit.TokenPath() {
			return write("state/claude-token", string(text))
		}
		if _, err := os.Stat(server(filepath.Base(path))); err == nil {
			fmt.Fprintln(os.Stderr, "install: No such file or directory") // as Ubuntu 26.04 does
			return 1
		}
		return write(filepath.Base(path), string(text))
	},
	// Whatever the path is, only what has its name in the folder of the made-up server goes.
	"rm": func(args []string) int {
		if os.Getenv("STANDIN_RM") != "" && slices.Contains(args, server(os.Getenv("STANDIN_RM"))) {
			fmt.Fprintln(os.Stderr, "rm: Device or resource busy")
			return 1
		}
		for _, path := range args {
			if strings.HasPrefix(path, "-") {
				continue
			}
			if err := os.RemoveAll(server(filepath.Base(path))); err != nil {
				panic(err)
			}
		}
		return 0
	},
	"pkaction": func([]string) int {
		if os.Getenv("STANDIN_POLKIT") == "missing" {
			return 1
		}
		fmt.Println("pkaction version 127")
		return 0
	},
	"systemctl": func(args []string) int {
		switch args[0] {
		case "--no-ask-password":
			args = args[1:]
		case "--user":
			return userSystemctl(args[1:])
		}
		switch args[0] {
		case "--version":
			fmt.Printf("systemd %s (%s-1ubuntu1)\n+PAM +AUDIT\n", os.Getenv("STANDIN_SYSTEMD"), os.Getenv("STANDIN_SYSTEMD"))
		case "cat":
			text, err := os.ReadFile(server(args[1]))
			if err != nil {
				return 1
			}
			fmt.Printf("# %s\n%s", filepath.Join(jobunit.UnitFolder, args[1]), text)
		case "list-units":
			pids, err := filepath.Glob(server("let-him-cook-*@*.service.pid"))
			if err != nil {
				panic(err)
			}
			for _, path := range pids {
				unit := strings.TrimSuffix(filepath.Base(path), ".pid")
				if group, err := strconv.Atoi(readServer(unit + ".pid")); err == nil && groupRuns(group) {
					fmt.Println(unit, "loaded active running let-him-cook session")
				}
			}
		case "start":
			return startWithoutRestrictions(args[len(args)-1])
		case "stop":
			pid, err := os.ReadFile(server(args[1] + ".pid"))
			if os.IsNotExist(err) {
				return 0 // as for any unit that isn't going
			}
			group, err := strconv.Atoi(string(pid))
			if err != nil {
				panic(err)
			}
			syscall.Kill(-group, syscall.SIGKILL)
		}
		return 0
	},
	"claude": fakeClaude,
	// The real one is asked in the systemd tests.
	"systemd-analyze": func(args []string) int {
		if after, found := strings.CutPrefix(args[1], "--base-time=@"); found {
			seconds, err := strconv.ParseInt(after, 10, 64)
			if err != nil {
				panic(err)
			}
			at := calendar(args[3], time.Unix(seconds, 0).UTC())
			fmt.Printf("Normalized form: %s\n    Next elapse: %s\n       From now: 1h left\n", args[3], at.Format("Mon 2006-01-02 15:04:05 MST"))
			return 0
		}
		if len(args) != 3 || !slices.Equal(args[:2], []string{"calendar", "--"}) || args[2] == "every night" {
			return 1
		}
		return 0
	},
	"loginctl": func(args []string) int {
		if want := fmt.Sprintf("show-user --property=Linger --value %d", os.Getuid()); strings.Join(args, " ") != want {
			panic("loginctl doesn't get " + want)
		}
		lingers := cmp.Or(os.Getenv("STANDIN_LINGER"), "yes")
		if lingers == "unknown" {
			fmt.Fprintf(os.Stderr, "User ID %d is not logged in or lingering\n", os.Getuid())
			return 1
		}
		fmt.Println(lingers)
		return 0
	},
}

// calendar returns the first time after another that a start names, in UTC and only for
// what the tests have in a schedule: a time of day, or every quarter of an hour.
func calendar(start string, after time.Time) time.Time {
	for at := after.Truncate(time.Minute).Add(time.Minute); ; at = at.Add(time.Minute) {
		quarter := at.Minute()%15 == 0
		switch start {
		case "*:0/15":
			if quarter {
				return at
			}
		case "*-*-* 08..21:00/15":
			if quarter && at.Hour() >= 8 && at.Hour() <= 21 {
				return at
			}
		default:
			if _, err := time.Parse("15:04", start); err != nil {
				panic("no test has the start " + start)
			}
			if at.Format("15:04") == start {
				return at
			}
		}
	}
}

// startWithoutRestrictions is the job unit as a plain process, with the unit
// that makes the run's folder and waits for the runner to fill it.
func startWithoutRestrictions(unit string) int {
	name, run, _ := strings.Cut(strings.TrimSuffix(unit, ".service"), "@")
	if _, err := os.Stat(server(name + "@.service")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// As systemd 259.5 does with a backslash in StateDirectory=.
	if strings.Contains(run, `\`) {
		fmt.Fprintln(os.Stderr, "Failed to deserialize: Invalid argument")
		return 1
	}
	folder := filepath.Join(jobunit.Handover(), run)
	if err := os.MkdirAll(jobunit.Handover(), 0o755); err != nil {
		panic(err)
	}
	// Root makes the folder first and hands it to the maintainer's account after.
	if err := os.Mkdir(folder, 0o500); err == nil {
		time.Sleep(100 * time.Millisecond)
	} else if !errors.Is(err, fs.ErrExist) {
		panic(err)
	}
	if err := os.Chmod(folder, 0o750); err != nil {
		panic(err)
	}
	comes(func() bool {
		_, err := os.Stat(filepath.Join(folder, "command.json"))
		return err == nil
	})
	cmd := exec.Command(filepath.Join(folder, "cook"), "helper", folder)
	cmd.Dir = server("workspaces/" + run)
	if err := os.MkdirAll(cmd.Dir, 0o700); err != nil {
		panic(err)
	}
	cmd.Env = append(os.Environ(), "HOME="+cmd.Dir, "XDG_CACHE_HOME="+cmd.Dir)
	if text, err := os.ReadFile(server(name + "@.service")); err != nil {
		panic(err)
	} else if bytes.Contains(text, []byte("\nLoadCredential=claude-token:")) {
		token, err := os.ReadFile(jobunit.TokenPath())
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		credentials := server("credentials/" + unit)
		if err := os.MkdirAll(credentials, 0o700); err != nil {
			panic(err)
		}
		write("credentials/"+unit+"/claude-token", string(token))
		defer os.RemoveAll(credentials)
		cmd.Env = append(cmd.Env, "CREDENTIALS_DIRECTORY="+credentials)
	}
	cmd.Stderr = os.Stderr
	unix.CloseOnExec(3) // the lock of a shift, see startShift: the unit outlives a killed one
	// As systemd does, end everything that the unit started when it ends.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		panic(err)
	}
	write(unit+".pid", strconv.Itoa(cmd.Process.Pid))
	err := cmd.Wait()
	syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	if err != nil {
		return 1
	}
	return 0
}

func copyOut(out io.Writer, path string) {
	file, err := os.Open(path)
	if err != nil {
		panic(err)
	}
	defer file.Close()
	// The runner may hang up before the end.
	_, _ = io.Copy(out, file)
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
	dir := testFolder(t)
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
	standIn, err := standInProgram()
	if err != nil {
		t.Fatal(err)
	}
	// Not a link to it, because cook uninstall deletes the file that it runs from.
	if err := os.Link(program, filepath.Join(bin, "cook")); err != nil {
		text, err := os.ReadFile(program) // it is on another file system
		if err == nil {
			err = os.WriteFile(filepath.Join(bin, "cook"), text, 0o755)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	programs := map[string]string{"prompt-test": program}
	for name := range standIns {
		programs[name] = standIn
	}
	for name, program := range programs {
		if err := os.Symlink(program, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	s := madeUpServer{t, dir, []string{
		"PATH=" + bin, "HOME=" + home,
		"STANDIN_SERVER=" + dir, "STANDIN_SYSTEMD=" + systemd, "STANDIN_UNIT=" + unit,
		// The race detector makes every process sleep a second as it ends.
		"GORACE=atexit_sleep_ms=0",
	}}
	s.setClock(startOfTests)
	return s
}

// link gives the server a real program of this machine.
func (s madeUpServer) link(names ...string) {
	s.t.Helper()
	for _, name := range names {
		path, err := exec.LookPath(name)
		if err != nil {
			s.t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(s.dir, "bin", name)); err != nil {
			s.t.Fatal(err)
		}
	}
}

// installUnits is short for cook install. The stand-in for systemd starts only
// what was installed. The Claude token is entered as well.
func (s madeUpServer) installUnits() {
	s.t.Helper()
	if err := os.MkdirAll(filepath.Join(s.dir, "state"), 0o755); err != nil {
		s.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.dir, "state/claude-token"), []byte(madeUpToken+"\n"), 0o600); err != nil {
		s.t.Fatal(err)
	}
	for _, unit := range jobunit.UnitFiles(os.Getuid()) {
		if err := os.WriteFile(filepath.Join(s.dir, unit.Name), []byte(unit.Text), 0o600); err != nil {
			s.t.Fatal(err)
		}
	}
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
	s := newInstall(t, "259", "holds")
	out, err := s.install("y\n")
	if err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	before, _, found := strings.Cut(out, "Run them? [y/N]")
	if !found {
		t.Fatalf("cook install didn't ask:\n%s", out)
	}
	ran := strings.Split(strings.TrimSpace(s.asRoot()), "\n")
	if len(ran) != 13 {
		t.Errorf("%d root commands ran, want 13:\n%s", len(ran), s.asRoot())
	}
	for _, command := range ran {
		shown := strings.ReplaceAll(before, "'", "")
		contains(t, shown, "sudo "+command)
	}
	contains(t, before, "PrivatePIDs=yes", "User=let-him-cook", "polkit.addRule(", jobunit.RulePath)
	contains(t, out, "The job account, the job units and the root rule are ready.")

	// With the rule and without the units, any command could be started as root.
	first := func(part string) int {
		return slices.IndexFunc(ran, func(command string) bool { return strings.Contains(command, part) })
	}
	if first(jobunit.RulePath) < first("daemon-reload") {
		t.Errorf("the rule was installed before the units it names:\n%s", s.asRoot())
	}
}

func TestInstallChangesNothingWithoutAYes(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"\x04", "\n", "n\n"} {
		s := newInstall(t, "259", "holds")
		out, err := s.install(answer)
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
	s := newInstall(t, "259", "holds")
	if out, err := s.install("y\n"); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	first := s.asRoot()
	if out, err := s.install("y\n"); err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	again := strings.TrimPrefix(s.asRoot(), first)
	state := filepath.Join(s.madeUpServer.dir, "state")
	want := "install -d -m 0755 " + state + " " + state + "/root " + state + "/handover\n" +
		"systemctl daemon-reload\n" +
		"rm -f " + jobunit.RulePath + "\n" +
		"install -m 0644 /dev/stdin " + jobunit.RulePath + "\n" +
		"systemctl reload-or-restart polkit.service\n"
	if again != want {
		t.Errorf("the second cook install ran:\n%swant:\n%s", again, want)
	}
}

func TestInstallReplacesAChangedUnit(t *testing.T) {
	t.Parallel()
	s := newInstall(t, "259", "holds")
	if out, err := s.install("y\n"); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	unit := filepath.Join(s.madeUpServer.dir, "let-him-cook-check@.service")
	want, err := os.ReadFile(unit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, bytes.ReplaceAll(want, []byte("PrivatePIDs=yes"), []byte("PrivatePIDs=no")), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := s.install("y\n"); err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(unit); err != nil || !bytes.Equal(got, want) {
		t.Errorf("the changed unit wasn't put back (%v):\n%s", err, got)
	}
}

func TestInstallRefusesOldSystemd(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"255", "256"} {
		s := newInstall(t, version, "holds")
		out, err := s.install("y\n")
		if err == nil {
			t.Errorf("cook install accepted systemd %s", version)
		}
		contains(t, out, "systemd "+version, "257 or newer")
		if ran := s.asRoot(); ran != "" {
			t.Errorf("root commands ran on systemd %s:\n%s", version, ran)
		}
	}
	s := newInstall(t, "257", "holds")
	if out, err := s.install("y\n"); err != nil {
		t.Errorf("cook install refused systemd 257: %v\n%s", err, out)
	}
}

func TestInstallNeedsPolkit(t *testing.T) {
	t.Parallel()
	s := newInstall(t, "259", "holds")
	s.env = append(s.env, "STANDIN_POLKIT=missing")
	out, err := s.install("y\n")
	if err == nil {
		t.Error("cook install went on without polkit")
	}
	contains(t, out, "sudo apt install polkitd")
	if ran := s.asRoot(); ran != "" {
		t.Errorf("root commands ran:\n%s", ran)
	}
}

func TestInstallKeepsTheToken(t *testing.T) {
	t.Parallel()
	s := newInstall(t, "259", "holds")
	if out, err := s.install("y\n"); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	token := filepath.Join(s.madeUpServer.dir, "state", "claude-token")
	if err := os.WriteFile(token, []byte("made-up-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := s.install("y\n"); err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(token); err != nil || string(got) != "made-up-token" {
		t.Errorf("the token is now %q (%v)", got, err)
	}
}

func TestInstallRefusesSomeoneElsesAccount(t *testing.T) {
	t.Parallel()
	s := newInstall(t, "259", "holds")
	line := "let-him-cook:x:1001:1001:A person:/home/let-him-cook:/bin/bash\n"
	if err := os.WriteFile(filepath.Join(s.madeUpServer.dir, "account"), []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := s.install("y\n")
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
	s := newInstall(t, "259", "plain process")
	out, err := s.install("y\n")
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
