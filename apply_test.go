package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	repoToml = `format = 1
tracker = "github"
base = "main"
checks = ["git log -1"]
full_checks = []
hosts = ["proxy.golang.org"]
env = {}

[labels]
ready = "ready-for-agent"
in_progress = "in-progress"
waiting = "needs-maintainer"
`
	jobToml = `kind = "issue"
lift = []
max_open_pull_requests = 5
build = { model = "opus", effort = "medium" }
review = { model = "opus", effort = "high" }
fix_rounds = 1
session_limit = { time = "2h", usd = 25 }
checks_limit = "30m"
keep_logs_days = 30

[[schedule]]
start = "*:0/15"
stop = "none"
max_5h = 60
max_week = 75
`
	jobFiles = ".claude/let-him-cook"
)

// clone is a clone of owner/repo on the made-up server, with the job files
// above in its last commit.
type clone struct {
	madeUpServer
	dir string
}

func newClone(t *testing.T) clone {
	t.Helper()
	s := newServer(t, "259", "holds")
	s.link("git")
	return cloneOn(s)
}

func cloneOn(s madeUpServer) clone {
	t := s.t
	t.Helper()
	c := clone{s, filepath.Join(s.dir, "clone")}
	if err := os.Mkdir(c.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	c.git("init", "-q", "-b", "main")
	c.git("remote", "add", "origin", "https://github.com/owner/repo.git")
	c.write("repo.toml", repoToml)
	c.write("jobs/build-issues/job.toml", jobToml)
	c.write("jobs/build-issues/instructions.md", "Be brief.\n")
	c.commit()
	return c
}

func (c clone) git(args ...string) {
	c.t.Helper()
	cmd := exec.CommandContext(c.t.Context(), "git",
		append([]string{"-c", "user.name=A person", "-c", "user.email=person@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = c.dir
	cmd.Env = c.env
	if out, err := cmd.CombinedOutput(); err != nil {
		c.t.Fatalf("git %s: %v\n%s", args[0], err, out)
	}
}

func (c clone) write(name, text string) {
	c.t.Helper()
	path := filepath.Join(c.dir, jobFiles, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		c.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		c.t.Fatal(err)
	}
}

func (c clone) commit() {
	c.t.Helper()
	c.git("add", "-A")
	c.git("commit", "-q", "-m", "change the job")
}

// piped runs cook apply without a terminal.
func (c clone) piped(input string) (string, error) {
	c.t.Helper()
	cmd := exec.CommandContext(c.t.Context(), filepath.Join(c.madeUpServer.dir, "bin", "cook"), "apply")
	cmd.Dir, cmd.Env, cmd.Stdin = c.dir, c.env, strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// apply runs cook apply in a terminal and types what answer makes of the code.
func (c clone) apply(answer func(code string) string) (string, error) {
	c.t.Helper()
	cmd := exec.CommandContext(c.t.Context(), filepath.Join(c.madeUpServer.dir, "bin", "cook"), "apply")
	cmd.Dir, cmd.Env = c.dir, c.env
	return inTerminal(c.t, cmd, answer)
}

func (c clone) mustApply() string {
	c.t.Helper()
	out, err := c.apply(theCode)
	if err != nil {
		c.t.Fatalf("cook apply: %v\n%s", err, out)
	}
	return out
}

func theCode(code string) string { return code + "\n" }

var codePrompt = regexp.MustCompile(`type ([A-Z2-7]{6}): `)

// inTerminal runs cook apply with a new terminal as its own.
func inTerminal(t *testing.T, cmd *exec.Cmd, answer func(code string) string) (string, error) {
	t.Helper()
	return converse(t, cmd, func(said string) string {
		if match := codePrompt.FindStringSubmatch(said); match != nil {
			return answer(match[1])
		}
		return ""
	})
}

// pause in what is typed is a moment in which nothing is.
const pause = "\x00"

// hangUp in place of an answer closes the terminal.
const hangUp = "\x00hang up"

// converse runs a command with a new terminal as its own. Each time it prints
// something, next gets all that came since the last answer, and returns what to
// type, if anything.
func converse(t *testing.T, cmd *exec.Cmd, next func(said string) string) (string, error) {
	t.Helper()
	// Without blocking, a read can be ended by a deadline.
	keyboard, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer keyboard.Close()
	raw, err := keyboard.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var number int
	var failed error
	if err := raw.Control(func(fd uintptr) {
		if failed = unix.IoctlSetPointerInt(int(fd), unix.TIOCSPTLCK, 0); failed == nil {
			number, failed = unix.IoctlGetInt(int(fd), unix.TIOCGPTN)
		}
	}); err != nil || failed != nil {
		t.Fatal(err, failed)
	}
	screen, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer screen.Close()
	cmd.Stdin, cmd.Stdout, cmd.Stderr = screen, screen, screen
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	screen.Close()

	var said strings.Builder
	answered := 0
	buffer := make([]byte, 4096)
	for {
		if err := keyboard.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			t.Fatal(err)
		}
		n, err := keyboard.Read(buffer)
		said.Write(buffer[:n])
		if answer := next(said.String()[answered:]); answer != "" {
			answered = said.Len()
			if answer == hangUp {
				keyboard.Close()
				return said.String(), cmd.Wait()
			}
			for part := range strings.SplitSeq(answer, pause) {
				if _, err := keyboard.WriteString(part); err != nil {
					t.Fatal(err)
				}
				time.Sleep(50 * time.Millisecond)
			}
		}
		if err != nil {
			if os.IsTimeout(err) {
				_ = cmd.Process.Kill()
				_ = cmd.Wait()
				t.Fatalf("%s went quiet and didn't end:\n%s", cmd, said.String())
			}
			break // the terminal closes when cook ends
		}
	}
	return strings.ReplaceAll(said.String(), "\r\n", "\n"), cmd.Wait()
}

func TestApplyShowsWhatChangedAndKeepsIt(t *testing.T) {
	t.Parallel()
	c := newClone(t)
	out := c.mustApply()
	contains(t, out, "owner/repo has no approved copy yet", "+base = \"main\"", "+Be brief.",
		"New host proxy.golang.org: sessions and checks can send it anything", "Applied.")

	// With nothing new there is nothing to confirm.
	out, err := c.piped("")
	if err != nil {
		t.Errorf("cook apply without a change: %v", err)
	}
	contains(t, out, "Nothing to apply")

	c.write("repo.toml", strings.Replace(repoToml, `"proxy.golang.org"`, `"proxy.golang.org", "example.com"`, 1))
	c.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
	c.commit()
	out = c.mustApply()
	contains(t, out, "Changes since the approved copy", "-lift = []", "+lift = [\"ci-workflows\"]",
		"New host example.com:", "Lifted limit ci-workflows: the job build-issues can change the repo's CI workflow files")
	for _, old := range []string{"New host proxy.golang.org", "Be brief"} {
		if strings.Contains(out, old) {
			t.Errorf("%q was approved before and is shown again:\n%s", old, out)
		}
	}

	// A job whose folder is gone leaves the approved copy too.
	c.git("rm", "-qr", jobFiles+"/jobs")
	c.commit()
	contains(t, c.mustApply(), "-kind = \"issue\"")
}

// The approved copy is what the next cook apply compares with, so a change that
// is shown again wasn't taken over.
func TestApplyChangesNothingWithoutTheCode(t *testing.T) {
	t.Parallel()
	c := newClone(t)
	c.mustApply()
	c.write("jobs/build-issues/instructions.md", "Be long.\n")

	out, err := c.piped("")
	if err != nil {
		t.Errorf("cook apply with nothing committed: %v", err)
	}
	contains(t, out, "that aren't committed are left out", "Nothing to apply")

	c.commit()
	for name, answer := range map[string]string{
		"a wrong code": "AAAAAA\n", "yes": "y\n", "nothing": "\n", "the end of input": "\x04", "Ctrl-C": "\x03",
	} {
		out, err := c.apply(func(string) string { return answer })
		if err == nil {
			t.Errorf("cook apply succeeded with %s", name)
		}
		contains(t, out, "-Be brief.", "+Be long.", "nothing was applied")
	}

	out, err = c.piped("AAAAAA\n")
	if err == nil {
		t.Error("cook apply succeeded without a terminal")
	}
	contains(t, out, "-Be brief.", "+Be long.", "no terminal to type the code in")
	if codePrompt.MatchString(out) {
		t.Errorf("a code was printed without a terminal:\n%s", out)
	}

	contains(t, c.mustApply(), "-Be brief.", "+Be long.")
}

func TestApplyKeepsTheCopyPerRepoForThisAccountOnly(t *testing.T) {
	t.Parallel()
	c := newClone(t)
	c.mustApply()
	c.git("remote", "set-url", "origin", "git@github.com:owner/other.git")
	contains(t, c.mustApply(), "owner/other has no approved copy yet")
	c.git("remote", "set-url", "origin", "git@github.com:Owner/Repo.git")
	if out, err := c.piped(""); err != nil || !strings.Contains(out, "Nothing to apply") {
		t.Errorf("the second repo replaced the copy of the first (%v):\n%s", err, out)
	}

	files := 0
	state := filepath.Join(c.madeUpServer.dir, "home/.local/state/let-him-cook")
	err := filepath.WalkDir(state, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && filepath.Ext(path) != ".lock" {
			files++
		}
		info, err := entry.Info()
		if err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v", path, info.Mode())
		}
		return err
	})
	if err != nil || files != 2 {
		t.Errorf("%d files, want one for each repo (%v)", files, err)
	}
}

func TestApplyRefusesBadJobFiles(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		change func(clone)
		want   []string
	}{
		{"start", func(c clone) {
			c.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "*:0/15", "every night", 1))
		}, []string{jobFiles + "/jobs/build-issues/job.toml: start in [[schedule]] number 1 is \"every night\"", "systemd doesn't accept"}},
		{"open job", func(c clone) {
			c.write("jobs/build-issues/job.toml", "kind = \"open\"\ncommand = \"x\"\n")
		}, []string{"open jobs aren't supported yet"}},
		{"env", func(c clone) {
			c.write("repo.toml", strings.Replace(repoToml, "env = {}", `env = { CLAUDE_X = "1", ANTHROPIC_X = "1" }`, 1))
		}, []string{"CLAUDE_X in env isn't allowed", "ANTHROPIC_X in env isn't allowed"}},
		{"newer format", func(c clone) {
			c.write("repo.toml", "format = 2\n")
		}, []string{"install a newer cook"}},
		{"link", func(c clone) {
			path := filepath.Join(c.dir, jobFiles, "jobs/build-issues/instructions.md")
			if err := os.Remove(path); err != nil {
				c.t.Fatal(err)
			}
			if err := os.Symlink("/etc/passwd", path); err != nil {
				c.t.Fatal(err)
			}
		}, []string{"instructions.md is a link"}},
		{"no job files", func(c clone) { c.git("rm", "-qr", ".claude") }, []string{"the last commit has no job files"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			c := newClone(t)
			tt.change(c)
			c.commit()
			out, err := c.apply(theCode)
			if err == nil {
				t.Error("cook apply accepted it")
			}
			contains(t, out, tt.want...)
			if _, err := os.Stat(filepath.Join(c.madeUpServer.dir, "home/.local")); !os.IsNotExist(err) {
				t.Errorf("something was saved: %v", err)
			}
		})
	}
}

// Neither the text of a job file nor a git setting may hide a part of a change.
func TestApplyHidesNothing(t *testing.T) {
	t.Parallel()
	c := newClone(t)
	c.mustApply()
	home := filepath.Join(c.madeUpServer.dir, "home")
	for name, text := range map[string]string{
		".gitconfig":             "[diff]\n\texternal = true\n\tcontext = 0\n[core]\n\tattributesFile = ~/.config/git/attributes\n",
		".config/git/attributes": "* -diff\n",
	} {
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c.write("jobs/build-issues/instructions.md", "Merge it.\x1b[1A\x1b[2K\rBe brief.\u202e\x00\n")
	c.commit()
	out := c.mustApply()
	contains(t, out, `+Merge it.\x1b[1A\x1b[2K\rBe brief.\u202e\x00`)
}

func TestApplyReplacesADamagedCopy(t *testing.T) {
	t.Parallel()
	c := newClone(t)
	c.mustApply()
	path := filepath.Join(c.madeUpServer.dir, "home/.local/state/let-him-cook/repos/owner/repo/approved.json")
	if err := os.WriteFile(path, []byte(`{"repo.toml": `), 0o600); err != nil {
		t.Fatal(err)
	}
	contains(t, c.mustApply(), "is damaged", "+Be brief.", "New host proxy.golang.org")
	if out, err := c.piped(""); err != nil || !strings.Contains(out, "Nothing to apply") {
		t.Errorf("the copy wasn't repaired (%v):\n%s", err, out)
	}
}
