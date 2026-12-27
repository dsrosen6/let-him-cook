//go:build systemd

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/jobunit"
)

// asMaintainer runs a command as the account that the root rule is for.
func asMaintainer(t *testing.T, args ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin = strings.NewReader("[Service]\nNice=1\n")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// refused checks that a command failed because it isn't allowed. Any other error
// would prove nothing.
func refused(t *testing.T, args ...string) {
	t.Helper()
	out, err := asMaintainer(t, args...)
	if err == nil {
		t.Errorf("%s succeeded:\n%s", strings.Join(args, " "), out)
		return
	}
	for _, reason := range []string{"Access denied", "Permission denied", "nteractive authentication"} {
		if strings.Contains(out, reason) {
			return
		}
	}
	t.Errorf("%s failed, but not because it isn't allowed:\n%s", strings.Join(args, " "), out)
}

// withoutFile takes a file away until the end of the test.
func withoutFile(t *testing.T, path string, reload ...string) {
	t.Helper()
	sudo(t, "", "mv", path, path+".away")
	sudo(t, "", reload...)
	t.Cleanup(func() {
		for _, args := range [][]string{{"mv", path + ".away", path}, reload} {
			if out, err := exec.Command("sudo", args...).CombinedOutput(); err != nil {
				t.Errorf("sudo %s: %v\n%s", strings.Join(args, " "), err, out)
			}
		}
	})
}

// goingRun starts a run that goes on until the returned function ends it.
func goingRun(t *testing.T, kind jobunit.Kind, run string) (end func()) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	started := make(chan struct{})
	out := writerFunc(func(p []byte) (int, error) { close(started); return len(p), nil })
	ended := make(chan error, 1)
	go func() {
		_, err := jobunit.Systemd{}.Run(ctx, kind, run, []string{"sh", "-c", "echo here; sleep 600"}, out)
		ended <- err
	}()
	select {
	case <-started:
	case err := <-ended:
		cancel()
		t.Fatalf("the run ended before it began: %v", err)
	}
	return func() {
		t.Helper()
		cancel()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Errorf("the cancelled run ended with: %v", err)
		}
	}
}

func TestSystemdRuleAllowsNothingElse(t *testing.T) {
	installed(t)
	const own = "let-him-cook-check@rule.service"
	const folder = "let-him-cook-folder@rule.service"

	// systemd asks the rule about some actions only when the unit is loaded, so a
	// run is going all the while.
	end := goingRun(t, jobunit.Check, "rule")

	others := []string{
		"let-him-cook.service",
		"let-him-cook@rule.service",
		"let-him-cook-check.service",
		"let-him-cook-checks@rule.service",
		"let-him-cook-check-more@rule.service",
		"my-let-him-cook-check@rule.service",
		"Let-him-cook-check@rule.service",
		"let-him-cook-check@rule.target",
	}
	for _, name := range others {
		text := "[Service]\nType=oneshot\nRemainAfterExit=yes\nExecStart=/bin/true\nExecReload=/bin/true\n"
		if strings.HasSuffix(name, ".target") {
			text = "[Unit]\nDescription=Looks like a job unit\n"
		}
		text += "[Install]\nWantedBy=multi-user.target\n"
		sudo(t, text, "install", "-m", "0644", "/dev/stdin", filepath.Join(jobunit.UnitFolder, name))
	}
	sudo(t, "", "systemctl", "daemon-reload")
	others = append(others, folder, "cron.service", "systemd-journald.service")

	verbs := []string{"restart", "try-restart", "reload", "reload-or-restart", "enable", "disable", "mask", "revert",
		"kill", "clean", "freeze", "reset-failed"}
	for _, name := range others {
		t.Run(name, func(t *testing.T) {
			// Both have to be possible, or the refusals would prove nothing.
			if name != folder { // which would wait for the runner
				sudo(t, "", "systemctl", "start", name)
			}
			for _, verb := range append([]string{"start", "stop"}, verbs...) {
				refused(t, "systemctl", "--no-ask-password", verb, name)
			}
			refused(t, "systemctl", "--no-ask-password", "set-property", name, "Description=x")
			refused(t, "systemctl", "--no-ask-password", "edit", "--stdin", name)
		})
	}

	// A job unit can be started and stopped, and nothing more.
	for _, verb := range verbs {
		refused(t, "systemctl", "--no-ask-password", verb, own)
	}
	refused(t, "systemctl", "--no-ask-password", "set-property", own, "Description=x")
	refused(t, "systemctl", "--no-ask-password", "edit", "--stdin", own)
	for _, dots := range []string{"let-him-cook-check@..service", "let-him-cook-check@...service"} {
		refused(t, "systemctl", "--no-ask-password", "start", dots)
	}

	if out, err := asMaintainer(t, "systemctl", "is-active", own); err != nil {
		t.Errorf("the run didn't go on through all of that (%v): %s", err, out)
	}
	end()

	// Nor is there anything to do to systemd itself.
	refused(t, "systemctl", "--no-ask-password", "daemon-reload")
	refused(t, "systemctl", "--no-ask-password", "set-environment", "LD_PRELOAD=/tmp/x")
	refused(t, "systemctl", "--no-ask-password", "set-default", "rescue.target")

	// The rule names one account.
	refused(t, "sudo", "-u", "nobody", "systemctl", "--no-ask-password", "start", own)

	// What the tests here start is allowed by the rule and by nothing else.
	withoutFile(t, jobunit.RulePath, "systemctl", "reload-or-restart", "polkit.service")
	refused(t, "systemctl", "--no-ask-password", "start", own)
	refused(t, "systemctl", "--no-ask-password", "stop", own)
}

// systemd can also start a unit that the caller describes, as root and under any
// name that isn't taken. For that it asks the rule about a start like any other.
func TestSystemdRuleRefusesAUnitOfYourOwn(t *testing.T) {
	installed(t)
	marker := "/run/let-him-cook-transient"
	start := func(name string) []string {
		return []string{
			"busctl", "call", "--system", "--", "org.freedesktop.systemd1", "/org/freedesktop/systemd1",
			"org.freedesktop.systemd1.Manager", "StartTransientUnit", "ssa(sv)a(sa(sv))", name, "replace",
			"1", "ExecStart", "a(sasb)", "1", "/usr/bin/touch", "2", "touch", marker, "false", "0",
		}
	}
	const name = "let-him-cook-session@transient.service"

	if out, err := asMaintainer(t, start(name)...); err == nil {
		t.Errorf("a unit of one's own took the place of a job unit:\n%s", out)
	}
	refused(t, start("let-him-cook-session@transient.scope")...)
	refused(t, start("let-him-cook-other@transient.service")...)

	// An installation that lost its units must not leave this open.
	withoutFile(t, filepath.Join(jobunit.UnitFolder, "let-him-cook-session@.service"), "systemctl", "daemon-reload")
	refused(t, start(name)...)
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a command of the maintainer's own ran as root (%v)", err)
	}

	// The same call works for root, so it was refused for the right reason.
	sudo(t, "", start(name)...)
	for range 100 {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Error("the call does nothing for root either, so it tests nothing")
}

// systemd follows a link in the path of a mount as root, also into a folder that
// only root can enter.
func TestSystemdLinkGetsNothingMounted(t *testing.T) {
	installed(t)
	const closed = "/srv/let-him-cook-closed"
	sudo(t, "", "install", "-d", "-m", "0700", closed)
	sudo(t, "", "install", "-d", "-m", "0755", closed+"/run")
	sudo(t, "planted-secret\n", "install", "-m", "0644", "/dev/stdin", closed+"/run/secret")
	if _, err := os.ReadFile(closed + "/run/secret"); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("the maintainer's account can read the file anyway (%v)", err)
	}

	// The attack works where the maintainer's account can put a link.
	link := filepath.Join(home(t), "link")
	if err := os.Symlink(closed+"/run", link); err != nil && !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	override(t, "link-control", "BindReadOnlyPaths="+link+":/run/planted")
	sudo(t, "", "systemctl", "daemon-reload")
	if _, out := inUnit(t, jobunit.Session, "link-control", "cat", "/run/planted/secret"); out != "planted-secret\n" {
		t.Errorf("systemd didn't follow a link in the home folder, so this tests nothing:\n%s", out)
	}

	// A folder that a run has used stays, and is the maintainer's own.
	inUnit(t, jobunit.Session, "linked", "true")
	folder := filepath.Join(jobunit.Handover(), "linked")
	for _, path := range []string{jobunit.State, jobunit.Handover(), folder, jobunit.TokenPath()} {
		if err := os.Rename(path, path+".moved"); !errors.Is(err, os.ErrPermission) {
			t.Errorf("moving %s away: %v, want a refusal", path, err)
		}
		if err := os.Remove(path); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("deleting %s: %v, want a refusal", path, err)
		}
	}
	if err := os.Symlink(closed+"/run", filepath.Join(jobunit.Handover(), "new")); !errors.Is(err, os.ErrPermission) {
		t.Errorf("putting a link where a run's folder goes: %v, want a refusal", err)
	}

	// Links inside the folder lead nowhere, because the unit follows them itself.
	planted := make(chan error, 1)
	go func() {
		for range 400 {
			if _, err := os.Stat(filepath.Join(folder, "command.json")); err == nil {
				planted <- errors.Join(
					os.Symlink(closed+"/run/secret", filepath.Join(folder, "secret")),
					os.Symlink(closed+"/run", filepath.Join(folder, "run")))
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		planted <- errors.New("the run's folder was never filled")
	}()
	_, out := inUnit(t, jobunit.Session, "linked", "sh", "-c", `
		for i in $(seq 200); do [ -L /run/let-him-cook/run ] && break; sleep 0.05; done
		ls /run/let-him-cook; cat /run/let-him-cook/secret /run/let-him-cook/run/secret`)
	if err := <-planted; err != nil {
		t.Fatal(err)
	}
	contains(t, out, "secret\n", "No such file or directory")
	if strings.Contains(out, "planted-secret") {
		t.Errorf("a link in the run's folder led out of the unit:\n%s", out)
	}
}

func TestSystemdTwoRunsAtOnce(t *testing.T) {
	installed(t)
	// Without escaping, both would be own-er-re-po-job-1.
	first, err := jobunit.RunName("own-er", "re-po", "job", "1")
	if err != nil {
		t.Fatal(err)
	}
	second, err := jobunit.RunName("own", "er-re-po", "job", "1")
	if err != nil {
		t.Fatal(err)
	}
	// Each waits until the other is there, looks around, and stays until the
	// other has looked too. The cache is the one thing they share.
	const script = `
		meet() { : > "$XDG_CACHE_HOME/$1-$me"
			for i in $(seq 300); do [ -e "$XDG_CACHE_HOME/$1-$other" ] && return; sleep 0.05; done
			echo "the other run never came"; exit 1; }
		me=$0 other=$1
		: > "$HOME/work-of-$me"
		meet here
		find /workspace /run /var /tmp /home /root /srv -name 'work-of-*' 2>/dev/null
		ls /run/let-him-cook
		meet done`
	type result struct {
		exit int
		out  string
		err  error
	}
	start := func(kind jobunit.Kind, run, me, other string) <-chan result {
		done := make(chan result, 1)
		go func() {
			var out bytes.Buffer
			exit, err := jobunit.Systemd{}.Run(t.Context(), kind, run, []string{"sh", "-c", script, me, other}, &out)
			done <- result{exit, out.String(), err}
		}()
		return done
	}
	for _, kinds := range [][2]jobunit.Kind{{jobunit.Session, jobunit.Session}, {jobunit.Session, jobunit.Check}} {
		a := start(kinds[0], first, "a", "b")
		b := start(kinds[1], second, "b", "a")
		for me, got := range map[string]result{"a": <-a, "b": <-b} {
			other := map[string]string{"a": "b", "b": "a"}[me]
			if got.err != nil || got.exit != 0 || strings.Contains(got.out, "work-of-"+other) {
				t.Errorf("%v: run %s ended with %d, %v and saw:\n%s", kinds, me, got.exit, got.err, got.out)
			}
			contains(t, got.out, "/workspace/work-of-"+me+"\n", "\ncommand.json\ncook\nproxy\nsocket\n")
		}
		inUnit(t, jobunit.Session, first, "sh", "-c", "rm $XDG_CACHE_HOME/here-* $XDG_CACHE_HOME/done-*")
	}
}

func TestSystemdStopsARun(t *testing.T) {
	installed(t)
	const unit = "let-him-cook-session@stops.service"
	// Nothing stays that only root could clear away, such as a failed unit.
	gone := func(how string) {
		said, err := asMaintainer(t, "systemctl", "show", "--property=ActiveState", unit)
		if err != nil || said != "ActiveState=inactive\n" {
			t.Errorf("the %s unit is still there (%v): %s", how, err, said)
		}
	}
	goingRun(t, jobunit.Session, "stops")()
	gone("cancelled")

	started := make(chan struct{})
	out := writerFunc(func(p []byte) (int, error) { close(started); return len(p), nil })
	ended := make(chan bool, 1)
	go func() {
		exit, err := jobunit.Systemd{}.Run(t.Context(), jobunit.Session, "stops", []string{"sh", "-c", "echo here; sleep 60"}, out)
		ended <- err == nil && exit == 0
	}()
	<-started
	if said, err := asMaintainer(t, "systemctl", "--no-ask-password", "stop", unit); err != nil {
		t.Fatalf("stopping a job unit: %v\n%s", err, said)
	}
	if <-ended {
		t.Error("a run that was stopped looks like one that succeeded")
	}
	gone("stopped")
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestSystemdOnlySessionsGetTheToken(t *testing.T) {
	installed(t)
	token := rand.Text()
	if err := os.WriteFile(jobunit.TokenPath(), []byte(token), 0o600); err != nil {
		t.Fatalf("the maintainer's account can't save the token: %v", err)
	}
	defer os.Truncate(jobunit.TokenPath(), 0)

	const read = `cat "$CREDENTIALS_DIRECTORY/claude-token"`
	if exit, out := inUnit(t, jobunit.Session, "token", "sh", "-c", read); exit != 0 || out != token {
		t.Errorf("a session got exit code %d and:\n%s", exit, out)
	}
	exit, out := inUnit(t, jobunit.Check, "token", "sh", "-c",
		// The pattern doesn't find itself in the command that the runner handed in.
		read+`; echo "[$CREDENTIALS_DIRECTORY]"; grep -rs "[`+token[:1]+`]`+token[1:]+`" /run /var /workspace /tmp`)
	if exit != 1 || strings.Contains(out, token) || !strings.Contains(out, "[]\n") {
		t.Errorf("a check got exit code %d and:\n%s", exit, out)
	}
}

func TestSystemdEscapesLikeSystemd(t *testing.T) {
	installed(t)
	for _, text := range []string{
		"plain", "let-him-cook", ".github", "a.b", "a_b:c", `back\slash`, "sp ace", "ü", "-", "--x", "a@b", "100%", "$HOME",
	} {
		said, err := exec.CommandContext(t.Context(), "systemd-escape", "--", text).Output()
		if err != nil {
			t.Fatal(err)
		}
		want := strings.TrimSuffix(string(said), "\n") + "-r-j-1"
		if got, err := jobunit.RunName(text, "r", "j", "1"); err != nil || got != want {
			t.Errorf("%q became %s (%v), want %s", text, got, err, want)
		}
	}
}
