package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// patience is how long a test waits for something before it fails. No test takes nearly
// as long, also on a busy machine, so only what never happens reaches it.
const patience = 5 * time.Minute

// comes waits until something is so, and says whether it came to that.
func comes(so func() bool) bool {
	for end := time.Now().Add(patience); ; time.Sleep(10 * time.Millisecond) {
		if so() {
			return true
		}
		if time.Now().After(end) {
			return false
		}
	}
}

// process is one that a test started, or that one of those started.
type process struct {
	pid     int
	command string
}

// processesIn returns the processes that have to do with a folder: it is in their
// command, their environment or their working directory.
func processesIn(folder string) []process {
	all, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		panic(err)
	}
	var found []process
	inside := []byte(folder + "/")
	for _, path := range all {
		pid, err := strconv.Atoi(filepath.Base(path))
		if err != nil || pid == os.Getpid() {
			continue
		}
		// Any of these fails when the process ends meanwhile, or is another account's.
		command, _ := os.ReadFile(path + "/cmdline")
		env, _ := os.ReadFile(path + "/environ")
		dir, _ := os.Readlink(path + "/cwd")
		if bytes.Contains(command, inside) || bytes.Contains(env, inside) || strings.HasPrefix(dir+"/", folder+"/") {
			found = append(found, process{pid, strings.TrimSpace(string(bytes.ReplaceAll(command, []byte{0}, []byte(" "))))})
		}
	}
	return found
}

// groupRuns says whether a process of a group still runs. A signal to the group can't tell,
// because it also reaches those that have ended and that nobody has collected yet.
func groupRuns(group int) bool {
	all, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		panic(err)
	}
	return slices.ContainsFunc(all, func(path string) bool {
		text, _ := os.ReadFile(path) // which fails when the process is gone meanwhile
		// The name before these is in brackets, and can have spaces and brackets itself.
		fields := strings.Fields(string(text[bytes.LastIndexByte(text, ')')+1:])) // state, parent, group
		return len(fields) > 2 && fields[0] != "Z" && fields[0] != "X" && fields[2] == strconv.Itoa(group)
	})
}

// testFolder is t.TempDir for a test that starts processes. When the test has ended,
// it waits until none of them is left, so that nothing writes to the folder while it is
// deleted. One that stays fails the test.
func testFolder(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() {
		all := filepath.Dir(dir) // also those that the test gets later
		var left []process
		gone := func() bool {
			left = processesIn(all)
			if _, err := os.Stat(filepath.Join(dir, killedFile)); err == nil || t.Failed() {
				kill(left)
			}
			return len(left) == 0
		}
		if comes(gone) {
			return
		}
		for _, p := range left {
			line, _, _ := strings.Cut(p.command, "\n") // a prompt has many
			t.Errorf("the test has ended, and this is still running: %.200s", line)
		}
		kill(left)
	})
	return dir
}

func kill(all []process) {
	for _, p := range all {
		_ = syscall.Kill(p.pid, syscall.SIGKILL)
	}
}

// killedFile is there once a test killed a runner.
const killedFile = "killed"

// leavesUnits says that the test kills a runner. With systemd, the job unit of its run
// then goes on. So here the test's end is that of the server too, and ends the unit.
func (s madeUpServer) leavesUnits() {
	s.t.Helper()
	if err := os.WriteFile(filepath.Join(s.dir, killedFile), nil, 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func TestAProcessThatStaysIsFound(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(cmd *exec.Cmd, dir string){
		"by its command":           func(cmd *exec.Cmd, dir string) { cmd.Args = append(cmd.Args, dir+"/x") },
		"by its environment":       func(cmd *exec.Cmd, dir string) { cmd.Env = []string{"STANDIN_SERVER=" + dir + "/x"} },
		"by its working directory": func(cmd *exec.Cmd, dir string) { cmd.Dir = dir },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			cmd := exec.Command("sh", "-c", "read -r end", "sh")
			prepare(cmd, dir)
			end, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			found := processesIn(dir)
			if len(found) != 1 || found[0].pid != cmd.Process.Pid || !strings.HasPrefix(found[0].command, "sh -c read") {
				t.Errorf("while it runs, these are found: %v", found)
			}
			end.Close()
			_ = cmd.Wait()
			if found := processesIn(dir); len(found) > 0 {
				t.Errorf("after its end, these are found: %v", found)
			}
		})
	}
}

func TestAGroupThatNobodyCollectedDoesNotRun(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sh", "-c", "read -r end")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	group := cmd.Process.Pid
	if !groupRuns(group) {
		t.Error("a group that runs isn't found")
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the group counts as ended", func() bool { return !groupRuns(group) })
	if err := syscall.Kill(-group, 0); err != nil {
		t.Errorf("the group was collected, so this shows nothing: %v", err)
	}
	_ = cmd.Wait()
}
