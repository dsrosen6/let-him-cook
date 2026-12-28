package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

const inProgress = "in-progress"

// eventually waits until something is so.
func eventually(t *testing.T, what string, so func() bool) {
	t.Helper()
	for range 2000 {
		if so() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("it never happened: %s", what)
}

// hanging starts a run in the background whose session hangs, and returns when it does.
func (r runnable) hanging(claude, issue string) *exec.Cmd {
	r.t.Helper()
	cmd := r.start(claude, issue)
	if err := cmd.Start(); err != nil {
		r.t.Fatal(err)
	}
	r.waitFor("hanging")
	return cmd
}

func TestRunGoesOnWithoutItsTerminal(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]string{"Ctrl-C": "\x03", "a closed terminal": hangUp} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			gone, reached := make(chan struct{}), make(chan struct{})
			var once sync.Once
			r.hub.whenAsked(func() { once.Do(func() { close(reached) }); <-gone })
			said, err := converse(t, r.start("builds", "12"), func(said string) string {
				if !strings.Contains(said, "cook stop 12") {
					return ""
				}
				<-reached
				return end
			})
			contains(t, said, "The run goes on in the background, also after Ctrl-C or when this terminal is closed.", "cook status 12")
			if name == "Ctrl-C" {
				if err != nil {
					t.Errorf("cook run: %v", err)
				}
				contains(t, said, "The run of issue 12 goes on in the background.")
			}
			contains(t, r.must("status", "12"), "Going for ", "Its step, for 0s: Reading the issue.", "To end it, run: cook stop 12")
			close(gone)
			eventually(t, "the run opens its pull request", func() bool { return len(r.hub.openPulls()) == 1 })
			eventually(t, "the run ends", func() bool { return strings.Contains(r.must("status", "12"), "It opened a pull request") })
			r.noWorkspace()
		})
	}
}

func TestOnlyOneRunHasAnIssue(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.addIssue(13, "Another", "")
	first := r.hanging("hangs", "12")
	out, err := r.run("builds", "12")
	if err == nil {
		t.Error("a second run started")
	}
	contains(t, out, "issue 12 is being built already", "cook status 12", "cook stop 12")
	// Asking about the first run doesn't get in its way, and another issue is free.
	r.mustRun("builds", "13")
	r.must("stop", "12")
	_ = first.Wait()
	r.setClock(startOfTests.Add(time.Hour))
	r.mustRun("builds", "12")
}

func TestOneOfManyStartsAtOnceGetsTheIssue(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	var starts sync.WaitGroup
	outs := make([]string, 6)
	for i := range outs {
		starts.Go(func() { outs[i], _ = r.run("builds", "12") })
	}
	starts.Wait()
	if pulls := r.hub.openPulls(); len(pulls) != 1 {
		t.Errorf("GitHub has %d pull requests:\n%s", len(pulls), strings.Join(outs, "\n"))
	}
	for _, out := range outs {
		if !strings.Contains(out, "Opened ") && !strings.Contains(out, "being built already") && !strings.Contains(out, "has an open pull request") {
			t.Errorf("a start ended with:\n%s", out)
		}
	}
}

func TestRunByHandRefuses(t *testing.T) {
	t.Parallel()
	const tag = "Part of #12\n<!-- let-him-cook: issue 12 -->\n"
	open := func(pulls ...fakePull) func(r runnable) {
		return func(r runnable) {
			r.hub.mu.Lock()
			defer r.hub.mu.Unlock()
			for i, p := range pulls {
				p.Address = fmt.Sprint("https://example.com/pull/", i)
				r.hub.pulls = append(r.hub.pulls, p)
			}
		}
	}
	for name, tt := range map[string]struct {
		prepare func(r runnable)
		want    string // or none, when it starts
	}{
		"a closed issue": {func(r runnable) { r.hub.set(map[string]fakeIssue{"owner/repo#12": {title: "Old", closed: true}}) }, "issue 12 is closed; reopen it"},
		"one with a pull request that closes it": {open(fakePull{Body: "Closes #12\n", by: "colleague"}),
			"already has an open pull request; merge or close it first: https://example.com/pull/0"},
		"one with a pull request for a part of it": {open(fakePull{}, fakePull{}, fakePull{Body: tag}), "https://example.com/pull/2"},
		"not for a stranger's tag":                 {open(fakePull{Body: tag, by: "stranger"}), ""},
		"not for a tag from a fork":                {open(fakePull{Body: tag, fork: true}), ""},
		"not for a closed pull request":            {open(fakePull{Body: tag, closed: true}), ""},
		"not without the ready label": {func(r runnable) {
			r.hub.set(map[string]fakeIssue{"owner/repo#12": {title: "Export the list"}})
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			tt.prepare(r)
			out, err := r.run("builds", "12")
			if tt.want == "" {
				if err != nil {
					t.Errorf("cook run: %v\n%s", err, out)
				}
				return
			}
			if err == nil {
				t.Error("cook run succeeded")
			}
			contains(t, out, tt.want)
			lacks(t, out, "goes on in the background")
			if r.hub.mu.Lock(); len(r.hub.changes) > 0 {
				t.Errorf("cook changed the issue: %q", r.hub.changes)
			}
			r.hub.mu.Unlock()
			contains(t, r.must("status", "12"), "There is no run of 12")
		})
	}
}

func TestRunByHandAsksFirst(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change func(*fakeIssue)
		says   []string // or none, when it doesn't ask
	}{
		"blocked":             {func(i *fakeIssue) { i.blockedBy = []int{4, 5} }, []string{"Issue 12 is blocked by #4, which is still open."}},
		"split":               {func(i *fakeIssue) { i.subIssues = 3 }, []string{"split into sub-issues (3)"}},
		"both":                {func(i *fakeIssue) { i.subIssues, i.blockedBy = 1, []int{4} }, []string{"blocked by #4", "split into sub-issues (1)"}},
		"a blocker is closed": {func(i *fakeIssue) { i.blockedBy = []int{5} }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			issue := r.hub.issue()
			tt.change(&issue)
			r.hub.set(map[string]fakeIssue{"owner/repo#12": issue, "owner/repo#4": {title: "Lists"}, "owner/repo#5": {title: "Done", closed: true}})
			if tt.says == nil {
				lacks(t, r.mustRun("builds", "12"), "[y/N]")
				return
			}
			for _, no := range []string{"", "\n", "n\n"} {
				r.answer = no
				out, err := r.run("builds", "12")
				if err == nil {
					t.Errorf("cook run succeeded after %q", no)
				}
				contains(t, out, append(tt.says, "Build it anyway? [y/N]", "nothing was started")...)
			}
			if changed := r.hub.issue().labels; !slices.Equal(changed, issue.labels) {
				t.Errorf("the issue has the labels %q", changed)
			}
			r.answer = "y\n"
			contains(t, r.mustRun("builds", "12"), "Opened ")
		})
	}
}

func TestStopHandsTheWorkToAPerson(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		claude, review string
		checks         []string
		kept           bool
		step           string
	}{
		"while it builds":       {"hangs", "", nil, true, "Having a session build it."},
		"during a check":        {"leaves hang", "", []string{fast}, true, "Checking the work, for 30m0s at most."},
		"during a review":       {"leaves good", "hangs", nil, true, "Having the work reviewed."},
		"before any session is": {"builds", "", []string{`touch "$STANDIN_SERVER/hanging"; sleep 3600`}, false, "Checking the base branch main, for 30m0s at most."},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newChecked(t, tt.checks, nil)
			r.env = append(r.env, "STANDIN_REVIEW="+tt.review)
			going := r.hanging(tt.claude, "12")
			if labels := r.hub.issue().labels; !slices.Contains(labels, inProgress) {
				t.Errorf("while it is built, the issue has the labels %q", labels)
			}
			contains(t, r.must("status", "12"), "Its step, for 0s: "+tt.step)
			out := r.must("stop", "12")
			contains(t, out, "Stopping the run of issue 12", "It was stopped, after 0s.", "What to do: To have it built again, add the ready-for-agent label, or run: cook run 12")
			if err := going.Wait(); err == nil {
				t.Error("cook run, which followed it, succeeded")
			}
			comment := r.handedOver(out)
			contains(t, comment, "gave up -->", "this run was stopped by hand", addReady)
			list := r.unfinished()
			if tt.kept {
				contains(t, out, "cook unfinished lists it")
				contains(t, comment, "is kept on the server")
				contains(t, list, "Issue 12, from the run of ")
			} else {
				lacks(t, out+comment, "kept, and", "is kept")
				contains(t, list, "There is no unfinished work")
			}
			contains(t, r.must("status", "12"), "It was stopped, after 0s.")
			// Nothing of it is left going.
			if out, err := r.do("stop", "12"); err == nil {
				t.Errorf("a second cook stop succeeded:\n%s", out)
			} else {
				contains(t, out, "no run of 12 is going", "cook status 12")
			}
		})
	}
}

func TestStopOfAClosedIssueOnlyEndsTheRun(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	going := r.hanging("hangs", "12")
	r.hub.whenLooked(func(_ int, issue *fakeIssue) { issue.closed = true })
	contains(t, r.must("stop", "12"), "It was cancelled", "issue 12 was closed")
	_ = going.Wait()
	if changed := r.hub.changed(); len(changed) > 0 {
		t.Errorf("cook changed the issue: %q", changed)
	}
}

func TestLabelsOfARunThatWasKilledAreCorrected(t *testing.T) {
	t.Parallel()
	for name, correct := range map[string]func(r runnable){
		"by a run of another issue": func(r runnable) { r.mustRun("builds", "13") },
		"by cook stop": func(r runnable) {
			if out, err := r.do("stop", "12"); err == nil {
				r.t.Errorf("cook stop succeeded:\n%s", out)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			r.hub.addIssue(13, "Another", "")
			issue := r.hub.issue()
			issue.labels = []string{"needs-maintainer"}
			r.hub.set(map[string]fakeIssue{"owner/repo#12": issue})
			going := r.hanging("hangs", "12")
			if labels := r.hub.issue().labels; !slices.Equal(labels, []string{inProgress}) {
				t.Errorf("while it is built, the issue has the labels %q", labels)
			}
			r.signal(12, syscall.SIGKILL)
			if err := going.Wait(); err == nil {
				t.Error("cook run succeeded")
			}
			contains(t, r.must("status", "12"), "It was killed.", "Its last step was: Having a session build it.", "Start it again with: cook run 12")
			if err := os.Remove(filepath.Join(r.madeUpServer.dir, "hanging")); err != nil {
				t.Fatal(err)
			}
			correct(r)
			if labels := r.hub.issue().labels; !slices.Equal(labels, []string{"needs-maintainer"}) {
				t.Errorf("after the correction, the issue has the labels %q", labels)
			}
			contains(t, r.must("status", "12"), "It was killed.")

			// One that a person puts on afterwards is theirs.
			issue = r.hub.issue()
			issue.labels = []string{inProgress}
			r.hub.set(map[string]fakeIssue{"owner/repo#12": issue})
			if out, err := r.do("stop", "12"); err == nil {
				t.Errorf("cook stop succeeded:\n%s", out)
			}
			if labels := r.hub.issue().labels; !slices.Equal(labels, []string{inProgress}) {
				t.Errorf("without a run, the issue has the labels %q", labels)
			}
		})
	}
}

func TestTwoRunsInOneSecondAreKeptApart(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.mustRun("builds", "12")
	r.hub.closePulls()
	r.mustRun("builds", "12")
	if out := r.must("status", "12"); strings.Count(out, "It opened a pull request") != 2 {
		t.Errorf("cook status doesn't show two runs:\n%s", out)
	}
	if out := r.must("logs", "12"); strings.Count(out, "Having a session build it.") != 2 {
		t.Errorf("cook logs doesn't show two runs:\n%s", out)
	}
}

// A person took the label off, or someone else's tool did.
func TestInProgressLabelComesBack(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	var before, after []string
	r.hub.whenLooked(func(look int, issue *fakeIssue) {
		if look == 1 {
			issue.labels = []string{"bug"}
		} else if after == nil {
			after = issue.labels
		}
		before = issue.labels
	})
	r.mustRun("builds", "12")
	if !slices.Contains(after, inProgress) {
		t.Errorf("at the second look, the issue has the labels %q", after)
	}
	if labels := r.hub.issue().labels; slices.Contains(labels, inProgress) {
		t.Errorf("after the run, the issue has the labels %q (%q)", labels, before)
	}
}

// Somebody has to answer or start it by hand, so it waits for nobody while it is
// built. Afterwards it does again, unless the run changed that.
func TestWaitingMarkComesOffWhileItIsBuilt(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		claude  string
		prepare func(r runnable)
		want    []string
	}{
		"and a pull request opens": {"builds", func(runnable) {}, []string{"bug"}},
		"and the job is broken":    {"builds", func(r runnable) { r.hub.refusePushes() }, []string{"bug", "needs-maintainer"}},
		"and it has a question":    {"asks", func(runnable) {}, []string{"bug", "needs-maintainer"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			tt.prepare(r)
			r.hub.set(map[string]fakeIssue{"owner/repo#12": {title: "Export the list", labels: []string{"bug", "needs-maintainer"}}})
			var during []string
			r.hub.whenAsked(func() { during = r.hub.issue().labels })
			_, _ = r.run(tt.claude, "12")
			if want := []string{"bug", inProgress}; !slices.Equal(during, want) {
				t.Errorf("during the run, the issue has the labels %q, want %q", during, want)
			}
			if got := r.hub.issue().labels; !slices.Equal(got, tt.want) {
				t.Errorf("after the run, the issue has the labels %q, want %q", got, tt.want)
			}
		})
	}
}

// The labels only show what is going on.
func TestRunGoesOnWithoutTheInProgressLabel(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.mu.Lock()
	r.hub.lacks = []string{"Issues"}
	r.hub.mu.Unlock()
	out, _ := r.run("builds", "12")
	contains(t, out, "Issue 12 doesn't show that it is being built", "Opened ", "The next cook run or cook stop corrects that")
}

func TestStatusShowsHowEachRunEnded(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	contains(t, r.must("status", "12"), "There is no run of 12 in owner/repo. Start one with: cook run 12")
	hour := 0
	next := func() { hour++; r.hub.closePulls(); r.setClock(startOfTests.Add(time.Duration(hour) * time.Hour)) }

	_, _ = r.run("asks", "12")
	next()
	r.setChecks([]string{"false"}, nil)
	_, _ = r.run("builds", "12")
	next()
	r.setChecks(nil, nil)
	r.hub.addIssue(5, "Lists", "")
	_, _ = r.run("waits for 5", "12")
	issue := r.hub.issue()
	issue.blockedBy = nil
	r.hub.set(map[string]fakeIssue{"owner/repo#12": issue})
	next()
	going := r.hanging("hangs", "12")
	r.setClock(startOfTests.Add(3*time.Hour + 5*time.Minute))
	r.signal(12, syscall.SIGTERM)
	_ = going.Wait()
	next()
	r.mustRun("builds", "12")

	out := r.must("status", "12")
	rest := out
	for _, want := range [][]string{
		{"12 of owner/repo: Export the list"},
		{"It ended without a pull request, and the issue says why, after 0s.", `its answer is "question"`,
			"What to do: Answer in a new comment, then add the ready-for-agent label, or run: cook run 12"},
		{"It failed, after 0s.", "the job is broken until the checks pass", "What to do: The issue is as it was. Once the cause is fixed, start it again with: cook run 12"},
		{"the issue says why", "What to do: Finish and close issue 5, then run: cook run 12"},
		{"It was interrupted, after 5m0s.", "What to do: The issue is as it was. To have it built, start it again with: cook run 12"},
		{"It opened a pull request, after 0s.", r.hub.url + "/owner/repo/pull/100", "What to do: Read the pull request, then merge or close it."},
	} {
		var part string
		part, rest, _ = strings.Cut(rest, "\n\n")
		contains(t, part, want...)
		if len(want) > 1 {
			contains(t, part, "Run of 2026-12-2", "started by hand")
		}
	}
	if rest != "" {
		t.Errorf("there is more:\n%s", rest)
	}

	// Another repo on this server has its own.
	r.git("remote", "set-url", "origin", "https://github.com/owner/other.git")
	contains(t, r.must("status", "12"), "There is no run of 12 in owner/other")
	contains(t, r.must("logs", "12"), "There is no run of 12 in owner/other")
}

func TestLogsHoldAllOfARun(t *testing.T) {
	t.Parallel()
	r := newChecked(t, []string{"printf 'pass%s\\n' ed", fast}, nil)
	r.mustFail("leaves fast, fast, fast")
	r.setClock(startOfTests.Add(time.Hour))
	r.mustRun("leaves good", "12")
	out := r.must("logs", "12")
	lacks(t, out, "\x00")
	first, second, found := strings.Cut(out, "started by hand ===\n\n")
	if !found || first == "" {
		t.Fatalf("there is no first run:\n%s", out)
	}
	first, second, found = strings.Cut(second, "started by hand ===\n\n")
	if !found {
		t.Fatalf("there is no second run:\n%s", out)
	}
	contains(t, first,
		"Building issue 12 of owner/repo", "Having a session build it.", // what the run said
		"# Export the list", "Build issue 12", // what the session was told
		`{"type":"assistant","message":"I am at work."}`, `"structured_output":{"outcome":"built"`, // its messages
		"$ echo \"fast on", `fast is broken\x00?`, // the checks, safe for a terminal
		"the checks never passed", // how it ended
	)
	contains(t, second, "Having the work reviewed.", `"asked":[`, "Opened ",
		"\npassed\n") // no session is told what a check that passes prints
	lacks(t, second, `fast is broken\x00?`)

	if err := os.RemoveAll(r.state("logs/12-20261227T120000Z")); err != nil {
		t.Fatal(err)
	}
	contains(t, r.must("logs", "12"), "The log of this run was deleted.", "Opened ")
	contains(t, r.must("status", "12"), "the issue says why", "It opened a pull request")
}

// An update can be undone, so an older program reads what a newer one wrote.
func TestRecordsOfOtherVersionsCanBeRead(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	if err := os.MkdirAll(r.state("records"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"12-20250101T000000Z": `{"run":"12-20250101T000000Z","number":12,"started":"2025-01-01T00:00:00Z","end":"opened"}`,
		"12-20270101T000000Z": `{"run":"12-20270101T000000Z","number":12,"title":"Later","started":"2027-01-01T00:00:00Z","ended":"2027-01-01T01:00:00Z",` +
			`"end":"postponed","cost":{"usd":1.5},"next":"Wait."}`,
	} {
		if err := os.WriteFile(r.state("records/"+name+".json"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	contains(t, r.must("status", "12"), "12 of owner/repo: Later", "It opened a pull request.\n", "It ended: postponed, after 1h0m0s.", "What to do: Wait.")
	r.mustRun("builds", "12")
}

func TestOnlyTheMaintainerCanReadLogsAndRecords(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	// As on a server where new files are for everyone.
	cmd := r.start("builds", "12")
	cmd.Args = append([]string{"sh", "-c", `umask 0; exec "$@"`, "sh", cmd.Path}, cmd.Args[1:]...)
	cmd.Path = filepath.Join(r.madeUpServer.dir, "bin/sh")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cook run: %v\n%s", err, out)
	}
	found := map[string]int{}
	for _, folder := range []string{"logs", "records", "claims"} {
		if err := filepath.WalkDir(r.state(folder), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			if info.Mode().Perm()&0o077 != 0 {
				t.Errorf("%s has the mode %o", path, info.Mode().Perm())
			}
			if !entry.IsDir() {
				found[folder]++
			}
			return nil
		}); err != nil {
			t.Error(err)
		}
	}
	if found["logs"] != 2 || found["records"] != 1 || found["claims"] != 1 {
		t.Errorf("the server keeps %v", found)
	}
}
