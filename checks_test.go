package main

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The checks here look at the word in the file state, and fail on their own name.
// Each writes down the commit that it runs on. The odd bytes could stop the
// message to the session.
const (
	fast = `echo "fast on $(git log -1 --format=%s)" >> "$STANDIN_SERVER/order"
case "$(cat state 2> /dev/null)" in
*fast*) printf 'fast is broken\000\377\n'; exit 3 ;;
hang) echo "about to hang"; touch "$STANDIN_SERVER/hanging"; sleep 3600 ;;
esac`
	full = `echo "full on $(git log -1 --format=%s)" >> "$STANDIN_SERVER/order"
case "$(cat state 2> /dev/null)" in *full*) echo "full is broken"; exit 4 ;; esac`
)

// leaveStates is a fake session that leaves the first state when it is new, and the
// next one each time it goes on. A state in brackets is never committed. It
// crashes after it left the state crash, and commits nothing when it asks or is
// blocked. It returns the state that it committed.
func leaveStates(args, states []string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}
	option := func(name string) string {
		if i := slices.Index(args, name); i >= 0 {
			return args[i+1]
		}
		return ""
	}
	memory := filepath.Join(home, "session-"+option("--session-id"))
	turn := 1
	if id := option("--resume"); id != "" {
		memory = filepath.Join(home, "session-"+id)
		before, err := os.ReadFile(memory)
		if err != nil {
			panic("No conversation found with session ID: " + id)
		}
		turn = len(before) + 1
	}
	if err := os.WriteFile(memory, []byte(strings.Repeat("x", turn)), 0o600); err != nil {
		panic(err)
	}
	log, err := os.OpenFile(server("order"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer log.Close()
	fmt.Fprintf(log, "session, turn %d\n", turn)

	committed, uncommitted, _ := strings.Cut(states[turn-1], " (")
	leave := func(state string) {
		if err := os.WriteFile("state", []byte(state), 0o600); err != nil {
			panic(err)
		}
	}
	if committed == "asks" || committed == "blocked" {
		return committed
	}
	if committed == "rewrites" {
		fakeClaudeGit("checkout", "-q", "--orphan", "other")
	}
	leave(committed)
	fakeClaudeGit("add", "state")
	commit := []string{"commit", "-q", "--allow-empty", "-m", fmt.Sprintf("build %d", turn)}
	if committed == "amends" {
		commit = append(commit, "--amend")
	}
	fakeClaudeGit(commit...)
	if uncommitted != "" {
		leave(strings.TrimSuffix(uncommitted, ")"))
		if err := os.WriteFile("new.txt", nil, 0o600); err != nil {
			panic(err)
		}
	}
	if committed == "crash" {
		os.Exit(139)
	}
	return committed
}

// setChecks approves other checks. The base branch on GitHub doesn't get them.
func (r runnable) setChecks(checks, fullChecks []string) {
	r.t.Helper()
	r.setChecksIn(repoToml, checks, fullChecks)
}

// setChecksIn is setChecks with other settings in repo.toml.
func (r runnable) setChecksIn(settings string, checks, fullChecks []string) {
	r.t.Helper()
	list := func(commands []string) string {
		text, err := json.Marshal(append([]string{}, commands...))
		if err != nil {
			r.t.Fatal(err)
		}
		return string(text)
	}
	r.write("repo.toml", strings.NewReplacer(`checks = ["git log -1"]`, "checks = "+list(checks),
		"full_checks = []", "full_checks = "+list(fullChecks)).Replace(settings))
	r.commit()
	r.mustApply()
}

func newChecked(t *testing.T, checks, fullChecks []string) runnable {
	t.Helper()
	r := newRunnable(t)
	r.link("cat", "sleep", "touch")
	r.setChecks(checks, fullChecks)
	return r
}

// setBase puts a commit with a state on the base branch on GitHub.
func (r runnable) setBase(state string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.dir, "state"), []byte(state), 0o600); err != nil {
		r.t.Fatal(err)
	}
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", "base is "+state)
	r.hub.git(r.hub.repo, "fetch", "-q", r.dir, "main:main")
}

// order returns what ran since the last call, and forgets it.
func (r runnable) order() []string {
	r.t.Helper()
	path := filepath.Join(r.madeUpServer.dir, "order")
	text, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	os.Remove(path)
	return strings.Split(strings.TrimSuffix(string(text), "\n"), "\n")
}

func (r runnable) wantOrder(want ...string) {
	r.t.Helper()
	if got := r.order(); !slices.Equal(got, want) {
		r.t.Errorf("this ran:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestRunChecksTheWorkAndHasItRepaired(t *testing.T) {
	t.Parallel()
	const base = "fast on base is good"
	tests := []struct {
		name, claude string
		passes       bool
		says         string
		order        []string
	}{
		{"passes at once", "leaves good", true, "Opened ", []string{
			base, "session, turn 1", "fast on build 1", "review of build 1", "full on build 1",
		}},
		{"the second try repairs it", "leaves fast, fast, good", true, "try 2 of 2", []string{
			base, "session, turn 1", "fast on build 1", "fast on build 1", "session, turn 2", "fast on build 2", "fast on build 2",
			"session, turn 3", "fast on build 3", "review of build 3", "full on build 3",
		}},
		{"never passes", "leaves fast, fast, fast", false, "the checks never passed", []string{
			base, "session, turn 1", "fast on build 1", "fast on build 1", "session, turn 2", "fast on build 2", "fast on build 2",
			"session, turn 3", "fast on build 3", "fast on build 3",
		}},
		// A crash gives the run one more try, and doesn't cost a repair.
		{"crashes in a repair", "leaves fast, crash, fast, good", true, "The first try failed: ", []string{
			base, "session, turn 1", "fast on build 1", "fast on build 1", "session, turn 2", "session, turn 3", "fast on build 3", "fast on build 3",
			"session, turn 4", "fast on build 4", "review of build 4", "full on build 4",
		}},
		{"full_checks repaired at the second try", "leaves full, full, good", true, "Opened ", []string{
			base, "session, turn 1", "fast on build 1", "review of build 1", "full on build 1", "full on build 1", "full on base is good",
			"session, turn 2", "fast on build 2", "full on build 2", "fast on build 2", "full on build 2", "session, turn 3", "fast on build 3", "full on build 3", "review of build 3",
		}},
		{"full_checks have tries of their own", "leaves fast, fast, full, full, full", false, "the checks never passed", []string{
			base, "session, turn 1", "fast on build 1", "fast on build 1", "session, turn 2", "fast on build 2", "fast on build 2",
			"session, turn 3", "fast on build 3", "review of build 3", "full on build 3", "full on build 3", "full on base is good",
			"session, turn 4", "fast on build 4", "full on build 4", "fast on build 4", "full on build 4", "session, turn 5", "fast on build 5", "full on build 5", "fast on build 5", "full on build 5",
		}},
		{"a repair for full_checks breaks checks", "leaves full, fast, fast", false, "the checks never passed", []string{
			base, "session, turn 1", "fast on build 1", "review of build 1", "full on build 1", "full on build 1", "full on base is good",
			"session, turn 2", "fast on build 2", "fast on build 2", "session, turn 3", "fast on build 3", "fast on build 3",
		}},
		{"only a change in no commit would pass", "leaves fast, fast (good), fast (good)", false, "the checks never passed", []string{
			base, "session, turn 1", "fast on build 1", "fast on build 1", "session, turn 2", "fast on build 2", "fast on build 2",
			"session, turn 3", "fast on build 3", "fast on build 3",
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newChecked(t, []string{fast}, []string{full})
			r.setBase("good")
			out, err := r.run(tt.claude, "12")
			contains(t, out, tt.says)
			r.wantOrder(tt.order...)
			if (err == nil) != tt.passes {
				t.Fatalf("cook run: %v\n%s", err, out)
			}
			if tt.passes {
				r.noWorkspace()
				last := fmt.Sprintf("build %d", strings.Count(tt.claude, ",")+1)
				if got := r.hub.git(r.hub.repo, "log", "-1", "--format=%s", r.hub.openPulls()[0].Head); got != last {
					t.Errorf("the pull request ends with %q, want %q", got, last)
				}
				lacks(t, r.hub.openPulls()[0].Body, "two tries")
				return
			}
			r.nothingPublished()
			broken := "fast"
			if strings.HasSuffix(tt.claude, "full") {
				broken = "full"
			}
			_, end, _ := strings.Cut(out, "the checks never passed")
			contains(t, end, `the check "echo \"`+broken+" on", broken+" is broken")
			contains(t, r.kept(out), "build 1")
		})
	}
}

func TestRunTriesAFailedCheckOnceMore(t *testing.T) {
	t.Parallel()
	// flaky fails the first time that it runs on a build.
	flaky := func(name string) string {
		return `echo "` + name + ` on $(git log -1 --format=%s)" >> "$STANDIN_SERVER/order"
case "$(git log -1 --format=%s)" in build*) ;; *) exit 0 ;; esac
test -e "$STANDIN_SERVER/` + name + `" || { touch "$STANDIN_SERVER/` + name + `"; echo "` + name + ` flaked"; exit 1; }`
	}
	steady := []string{"one on base is good", "two on base is good", "session, turn 1"}
	tests := []struct {
		name         string
		checks, full []string
		order        []string
		noted        []string // the checks that needed two tries
	}{
		{"one of checks", []string{"true", flaky("one")}, nil, []string{
			steady[0], steady[2], "one on build 1", "one on build 1", "review of build 1",
		}, []string{"one"}},
		{"one of full_checks", nil, []string{flaky("one")}, []string{
			steady[2], "review of build 1", "one on build 1", "one on build 1",
		}, []string{"one"}},
		{"each of two checks", []string{flaky("one"), flaky("two")}, nil, []string{
			steady[0], steady[1], steady[2], "one on build 1", "one on build 1", "two on build 1",
			"one on build 1", "two on build 1", "review of build 1",
		}, []string{"one", "two"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newChecked(t, tt.checks, tt.full)
			r.setBase("good")
			out := r.mustRun("leaves good", "12")
			r.wantOrder(tt.order...)
			contains(t, out, "Trying the checks once more.")
			lacks(t, out, "to repair it")
			_, below, _ := strings.Cut(r.hub.openPulls()[0].Body, "\n---\n")
			_, note, found := strings.Cut(below, "\n- Checks that needed two tries: ")
			if !found {
				t.Fatalf("below the line, the pull request says:\n%s", below)
			}
			note, _, _ = strings.Cut(note, "\n")
			var want []string
			for _, name := range tt.noted {
				want = append(want, "`echo \""+name+" on $(git log -1 --format=%s)\" >> \"$STANDIN_SERVER/order\" …`")
			}
			if note != strings.Join(want, ", ") {
				t.Errorf("the pull request names %s, want %s", note, strings.Join(want, ", "))
			}
		})
	}
}

func TestRunGetsOneMoreTryAndNotOneForEachSession(t *testing.T) {
	t.Parallel()
	for claude, says := range map[string]string{
		"leaves fast, crash, crash":             "the second try failed too: ",
		"leaves fast, crash, fast, crash, good": "exit code 139",
	} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			r := newChecked(t, []string{fast}, nil)
			out, err := r.run(claude, "12")
			if err == nil {
				t.Errorf("cook run succeeded:\n%s", out)
			}
			contains(t, out, says)
			if got := strings.Count(out, "Trying once more."); got != 1 {
				t.Errorf("cook tried once more %d times:\n%s", got, out)
			}
			contains(t, r.kept(out), "build 1", "build 3")
			r.nothingPublished()
		})
	}
}

func TestRunTellsTheSessionWhatFailed(t *testing.T) {
	t.Parallel()
	r := newChecked(t, []string{"true", fast}, nil)
	r.mustRun("leaves fast, good", "12")
	var asked []string
	if err := json.Unmarshal([]byte(r.left("claude.json")), &asked); err != nil {
		t.Fatal(err)
	}
	contains(t, r.left("claude.message"), "ended with exit code 3", "    "+fast[:20], `fast is broken\x00?`)
	contains(t, strings.Join(asked, " "), "--model opus --effort medium --resume ")
	lacks(t, strings.Join(asked, " "), "ended with exit code 3")
}

func TestRunChecksTheBaseBranchFirst(t *testing.T) {
	t.Parallel()
	r := newChecked(t, []string{fast}, []string{full})
	r.setBase("fast")
	out, err := r.run("leaves good", "12")
	if err == nil {
		t.Error("cook run succeeded on a base branch whose checks fail")
	}
	contains(t, out, "Trying once more", "the job is broken", "the base branch main", "fast is broken")
	r.wantOrder("fast on base is fast", "fast on base is fast")
	r.nothingPublished()
	if _, err := os.Stat(filepath.Join(r.madeUpServer.dir, "claude.json")); !os.IsNotExist(err) {
		t.Errorf("a session started: %v", err)
	}

	// full_checks run there only after they failed on the work.
	r.setBase("full")
	out, err = r.run("leaves full, good", "12")
	if err == nil {
		t.Error("cook run succeeded on a base branch whose full_checks fail")
	}
	contains(t, out, "the job is broken", "full is broken")
	r.wantOrder("fast on base is full", "session, turn 1", "fast on build 1", "review of build 1", "full on build 1", "full on build 1",
		"full on base is full", "full on base is full")
	contains(t, r.kept(out), "build 1")
	r.nothingPublished()
}

// A command can go on after a failure, so the end of its output may not show it. The
// log has the same command also from an earlier run, the base branch and each repair.
func TestAFailureBeforeALotOfOutputCanBeFound(t *testing.T) {
	t.Parallel()
	const failure = "--- FAIL: TestSetConfigKeyHidesToken"
	command := `
echo "on $(git log -1 --format=%s)"
case "$(cat state 2> /dev/null)" in *fast*) echo "` + failure + `" ;; *) exit 0 ;; esac
for i in 1 2 3 4 5 6 7 8; do echo "ok ` + strings.Repeat("x", 200) + `"; done; echo FAIL; exit 1`
	r := newChecked(t, []string{command}, nil)
	// found returns what the log has from the place that a message names.
	found := func(message string) string {
		t.Helper()
		_, name, named := strings.Cut(message, "only the end of what it printed is below. To see all of it, run cook logs 12 and look for: ")
		if !named {
			t.Fatalf("this doesn't say where all of the output is:\n%s", message)
		}
		name, _, _ = strings.Cut(name, "\n")
		_, log, _ := strings.Cut(r.must("logs", "12"), name)
		return log
	}

	r.mustRun("leaves good", "12")
	r.hub.closePulls()
	r.setClock(startOfTests.Add(time.Hour))
	_, message, _ := strings.Cut(r.mustFail("leaves fast, fast, fast"), "the checks never passed")
	contains(t, message, "\nFAIL\n")
	_, status, _ := strings.Cut(r.must("status", "12"), "the checks never passed")
	for _, text := range []string{message, status} {
		if log, want := found(text), " ===\n$ "+command+"\non build 3\n"+failure+"\nok "; !strings.HasPrefix(log, want) {
			t.Errorf("the message leads to:\n%.1500s\nwant:\n%s", log, want)
		}
	}

	r.setBase("fast")
	r.setClock(startOfTests.Add(2 * time.Hour))
	_, message, _ = strings.Cut(r.mustFail("leaves good"), "the job is broken")
	contains(t, found(message), "\non base is fast\n"+failure+"\nok ")

	// All of a short output is shown, so nothing says that it was cut.
	r.setChecks([]string{failingCheck}, nil)
	r.setClock(startOfTests.Add(3 * time.Hour))
	out := r.mustFail("leaves good")
	contains(t, out, "what it printed:\n"+secrets)
	lacks(t, out, "only the end", "cook logs")
}

// The schedule tries a broken job again without a run, so there is no log to name.
func TestATryWithoutARunNamesNoLog(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.setChecks([]string{"echo " + strings.Repeat("x", 2000) + "; exit 1"}, nil)
	contains(t, r.at(0, "builds"), "To see all of it, run cook logs 12 and look for: check 2 of 12-")
	again := r.at(time.Hour, "builds")
	contains(t, again, "the job is still broken", "The rest wasn't kept")
	lacks(t, again, "cook logs")
}

func TestRunRemembersAPassOnTheBaseBranch(t *testing.T) {
	t.Parallel()
	// It fails the first time that it ever runs.
	flaky := fast + `
test -e "$STANDIN_SERVER/flaked" || { touch "$STANDIN_SERVER/flaked"; exit 1; }`
	r := newChecked(t, []string{flaky}, nil)
	r.setBase("good")
	minute := 0
	run := func(want ...string) {
		t.Helper()
		minute++
		r.hub.closePulls()
		r.setClock(startOfTests.Add(time.Duration(minute) * time.Minute))
		r.mustRun("leaves good", "12")
		r.wantOrder(append(want, "session, turn 1", "fast on build 1", "review of build 1")...)
	}
	run("fast on base is good", "fast on base is good")
	run()
	r.setBase("better")
	run("fast on base is better")
	r.setChecks([]string{flaky, "true"}, nil)
	run("fast on base is better")
	run()
}

func TestRunEndsChecksThatHang(t *testing.T) {
	t.Parallel()
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupted %v", interrupt), func(t *testing.T) {
			t.Parallel()
			r := newChecked(t, []string{fast}, nil)
			cmd := r.start("leaves hang, good", "12")
			var said strings.Builder
			cmd.Stdout, cmd.Stderr = &said, &said
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			r.waitFor("hanging")
			ended := make(chan error, 1)
			go func() { ended <- cmd.Wait() }()
			if interrupt {
				r.signal(12, syscall.SIGTERM)
				if err := <-ended; err == nil {
					t.Error("cook run succeeded")
				}
				contains(t, said.String(), "the checks were interrupted")
				contains(t, r.kept(said.String()), "build 1")
				r.nothingPublished()
				return
			}
			r.setClock(startOfTests.Add(30*time.Minute - time.Second))
			time.Sleep(300 * time.Millisecond)
			if order := r.order(); len(order) != 3 {
				t.Errorf("a second before the limit, this ran: %q", order)
			}
			r.setClock(startOfTests.Add(30 * time.Minute))
			if err := <-ended; err != nil {
				t.Fatalf("cook run: %v\n%s", err, &said)
			}
			contains(t, said.String(), "took longer than 30m0s, the time in checks_limit", "Opened ")
			contains(t, r.left("claude.message"), "took longer than 30m0s", "about to hang")
			r.wantOrder("session, turn 2", "fast on build 2", "review of build 2") // and no second try before
			r.noWorkspace()
		})
	}
}

func TestRunWithoutChecksSaysSo(t *testing.T) {
	t.Parallel()
	r := newChecked(t, nil, nil)
	contains(t, r.mustRun("builds", "12"), "No checks ran")
	contains(t, r.hub.openPulls()[0].Body, "\n---\n", "\n- No checks ran")

	r.wantOrder("review of build it")

	r.setChecks(nil, []string{full})
	r.hub.closePulls()
	r.setClock(startOfTests.Add(time.Hour))
	if out := r.mustRun("builds", "12"); strings.Contains(out, "No checks ran") {
		t.Errorf("full_checks ran, and cook says that none did:\n%s", out)
	}
	r.wantOrder("review of build it", "full on build it")
}

func TestOnlyTheApprovedCopyChoosesTheChecks(t *testing.T) {
	t.Parallel()
	r := newChecked(t, []string{fast}, nil)
	// The base branch has other checks, which nobody approved.
	r.write("repo.toml", strings.Replace(repoToml, "git log -1", "false", 1))
	r.setBase("good")
	r.mustRun("leaves fast, good", "12")
	r.wantOrder("fast on base is good", "session, turn 1", "fast on build 1", "fast on build 1", "session, turn 2", "fast on build 2", "review of build 2")

	// A session turns them off in its commits, in its folder and at home.
	r.hub.closePulls()
	r.setClock(startOfTests.Add(time.Hour))
	out, err := r.run("turns the checks off", "12")
	if err == nil {
		t.Errorf("cook run succeeded:\n%s", out)
	}
	r.wantOrder("fast on change the job", "review of change the job")
	if pulls := r.hub.openPulls(); len(pulls) != 1 {
		t.Errorf("GitHub has the pull requests %+v, want only that of the first run", pulls)
	}
}
