package main

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/github"
)

// secrets is what a check here prints, and what must stay on the server.
const secrets = "alice@db.internal in /srv/alice"

// at has a start time set off a shift so long after the start of the tests, and waits
// for its end. It returns what this shift said.
func (r runnable) at(after time.Duration, claude string) string {
	r.t.Helper()
	before := 0
	if log, err := os.ReadFile(filepath.Join(r.madeUpServer.dir, "shift.log")); err == nil {
		before = len(log)
	}
	r.setClock(startOfTests.Add(after))
	return r.shift(claude)[before:]
}

// report returns the only issue that cook opened, which has to be open.
func (r runnable) report() fakeIssue {
	r.t.Helper()
	all := r.hub.reports()
	if len(all) != 1 {
		r.t.Fatalf("cook opened %d issues, want 1\n%s", len(all), r.left("shift.log"))
	}
	if all[0].closed {
		r.t.Errorf("the issue about the broken job is closed\n%s", r.left("shift.log"))
	}
	if want := "The scheduled job `build-issues` needs attention"; all[0].title != want {
		r.t.Errorf("the title is %q, want %q", all[0].title, want)
	}
	contains(r.t, all[0].body, "<!-- let-him-cook: broken build-issues -->\n", "**What happened:** ", "**To fix it:** ")
	lacks(r.t, all[0].title+all[0].body, r.madeUpServer.dir, "/home", "/workspace", "alice", "internal", "is broken", "exit code",
		"127.0.0.1", madeUpToken, inKey(), "ghs_", "sk-ant", "%!")
	return all[0]
}

func (r runnable) noReport(why string) {
	r.t.Helper()
	if n := len(r.hub.reports()); n > 0 {
		r.t.Errorf("%s: cook opened %d issues\n%s", why, n, r.left("shift.log"))
	}
}

// closed checks that the only issue that cook opened says that the job works.
func (r runnable) closed() {
	r.t.Helper()
	all := r.hub.reports()
	if len(all) != 1 || !all[0].closed {
		r.t.Fatalf("the issues that cook opened are %+v, want one that is closed\n%s", all, r.left("shift.log"))
	}
	if c := all[0].comments; len(c) != 1 || c[0].body != "The job works again." || c[0].by != bot {
		r.t.Errorf("its comments are %+v", c)
	}
	if _, err := os.Stat(r.state("broken/build-issues.json")); !os.IsNotExist(err) {
		r.t.Errorf("the server still takes the job for broken (%v)", err)
	}
}

// crash does what systemd does when a unit failed.
func (r runnable) crash(result string) string {
	r.t.Helper()
	unit := func(name string) string {
		text, err := os.ReadFile(filepath.Join(r.home(), ".config/systemd/user", name))
		if err != nil {
			r.t.Fatal(err)
		}
		return string(text)
	}
	for name, reporter := range map[string]string{shiftUnit: "shift.service", startUnit + ".service": "%i.service"} {
		if got := linesOf(unit(name), "OnFailure"); !slices.Equal(got, []string{crashUnit + reporter}) {
			r.t.Errorf("when %s fails, systemd starts %q", name, got)
		}
	}
	cmd := execStart(linesOf(unit(crashUnit+".service"), "ExecStart")[0])
	cmd.Env = append(slices.Clone(r.env), "MONITOR_SERVICE_RESULT="+result)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("the crash reporter: %v\n%s", err, out)
	}
	return string(out)
}

const failingCheck = `echo "` + secrets + `"; exit 3`

// good has every check pass.
func good(r runnable) { r.setChecks([]string{"git log -1"}, nil) }

func TestABrokenJobReportsItselfOnce(t *testing.T) {
	t.Parallel()
	good := func(r *runnable) { good(*r) }
	apiLabel := func(name string) func(r *runnable) { return func(r *runnable) { r.hub.lack(name) } }
	allLabels := func(r *runnable) { r.hub.lack() }
	permission := func(name, level string) func(r *runnable) {
		return func(r *runnable) { r.hub.changeApp(func(app *fakeApp) { app.permissions[name] = level }) }
	}
	app := []string{"GitHub App", "lacks a permission that a person has to give it or accept", "`cook install` in a clone"}
	for name, tt := range map[string]struct {
		breakIt, fix func(r *runnable)
		sessions     int // that start before it is noticed
		unmarked     bool
		says         []string
	}{
		"checks on the base branch": {
			breakIt: func(r *runnable) { r.setChecks([]string{failingCheck}, nil) }, fix: good,
			says: []string{"A command in `checks` fails on the base branch `main`.", "Fix what fails on `main`."},
		},
		"full_checks on the base branch": {
			breakIt: func(r *runnable) { r.setChecks([]string{"true"}, []string{failingCheck}) }, fix: good, sessions: 1,
			says: []string{"A command in `full_checks` fails on the base branch `main`."},
		},
		"the job unit": {
			breakIt: func(r *runnable) { r.env = append(r.env, "STANDIN_UNIT=plain process") },
			fix:     func(r *runnable) { r.env = append(r.env, "STANDIN_UNIT=holds") },
			says:    []string{"The job unit, which closes sessions off from the server, failed its test.", "`cook install`"},
		},
		"the Claude token": {
			breakIt:  func(r *runnable) { r.putToken("sk-ant-oat01-ended\n") },
			fix:      func(r *runnable) { r.putToken(madeUpToken + "\n") },
			sessions: 1,
			says:     []string{"Claude doesn't accept the token", "`cook token claude`"},
		},
		"a permission of the App": {breakIt: permission("pull_requests", "read"), fix: permission("pull_requests", "write"), says: app},
		// Then the base branch can't be read either.
		"the permission for branches": {breakIt: permission("contents", "read"), fix: permission("contents", "write"), says: app},
		"a permission that is taken away during a run": {
			breakIt: func(r *runnable) {
				hub := r.hub
				hub.whenAsked(func() { hub.changeApp(func(app *fakeApp) { delete(app.permissions, "pull_requests") }) })
			},
			fix: permission("pull_requests", "write"), sessions: 1, says: app,
		},
		"a new Claude Code": {
			breakIt: func(r *runnable) { r.env = append(r.env, "STANDIN_CLAUDE_STANDIN=crashes") },
			fix:     func(r *runnable) { r.env = append(r.env, "STANDIN_CLAUDE_STANDIN=") },
			says:    []string{"`cook` doesn't work with the version of Claude Code on the server."},
		},
		"the ready label":       {breakIt: apiLabel("ready-for-agent"), fix: allLabels, says: []string{"needs as a label: `ready-for-agent`."}},
		"the in progress label": {breakIt: apiLabel("in-progress"), fix: allLabels, says: []string{"needs as a label: `in-progress`."}},
		"the waiting label": {breakIt: apiLabel("needs-maintainer"), fix: allLabels, unmarked: true,
			says: []string{"needs as a label: `needs-maintainer`."}},
		"the base branch": {
			breakIt: func(r *runnable) { r.hub.git(r.hub.repo, "branch", "-m", "main", "old") },
			fix:     func(r *runnable) { r.hub.git(r.hub.repo, "branch", "-m", "old", "main") },
			says:    []string{"The base branch `main` is gone."},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			before := r.hub.issue()
			tt.breakIt(&r)
			contains(t, r.at(0, "builds"), "The job is broken, and issue 500 says so.")
			report := r.report()
			contains(t, report.body, append(tt.says, "since 2026-12-27 at 12:00 UTC")...)
			want := []string{"needs-maintainer"}
			if tt.unmarked {
				want = nil // GitHub would make the label
			}
			if !slices.Equal(report.labels, want) {
				t.Errorf("the issue has the labels %q, want %q", report.labels, want)
			}

			// The next starts try again, without a session, and say nothing new.
			changes := r.hub.changed()
			for i := range 3 {
				contains(t, r.at(time.Duration(i+1)*15*time.Minute, "builds"), "The job is broken, and issue 500 says so.")
			}
			if after := r.report(); after.body != report.body || len(after.comments) > 0 {
				t.Errorf("the issue changed to %+v", after)
			}
			if got := r.sessions(); got != tt.sessions {
				t.Errorf("%d sessions started, want %d", got, tt.sessions)
			}
			if got := r.hub.changed(); !slices.Equal(got, changes) {
				t.Errorf("the next starts changed issues: %q, before %q", got, changes)
			}
			if issue := r.hub.issue(); !slices.Equal(issue.labels, before.labels) || len(issue.comments) > 0 {
				t.Errorf("the ready issue is now %+v", issue)
			}
			if pulls := r.hub.openPulls(); len(pulls) > 0 {
				t.Errorf("there are the pull requests %+v", pulls)
			}
			r.noWorkspace()

			tt.fix(&r)
			contains(t, r.at(time.Hour, "builds"), "The job works again, so issue 500 is closed.", "Nothing is left to do.")
			r.closed()
			r.wantBuilt(12)
			r.at(2*time.Hour, "builds")
			r.closed()
		})
	}
}

// The lift needs one more permission, and without it a push could fail after a whole run.
func TestALiftedLimitWithoutItsPermissionIsReported(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	const file = "jobs/build-issues/job.toml"
	text, err := os.ReadFile(filepath.Join(r.dir, jobFiles, file))
	if err != nil {
		t.Fatal(err)
	}
	r.write(file, strings.Replace(string(text), "lift = []", `lift = ["ci-workflows"]`, 1))
	r.commit()
	r.mustApply()
	for i := range 2 {
		contains(t, r.at(time.Duration(i)*time.Hour, "builds"), "no write access to: Workflows", "The job is broken, and issue 500 says so.")
		contains(t, r.report().body, "lacks a permission", "`cook install`")
	}
	if got := r.sessions(); got > 0 {
		t.Errorf("%d sessions started", got)
	}
	r.hub.changeApp(workflowsToo)
	r.at(2*time.Hour, "changes a CI workflow")
	r.closed()
	r.wantBuilt(12)
}

// The checks run on the base branch before a follow-up too.
func TestABrokenBaseBranchIsNoticedBeforeAFollowUp(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.opened("says", nil)
	r.hub.commentOnPull(comments("Do it.")...)
	tip := r.hub.tip(r.hub.pull().Head)
	r.setChecks([]string{failingCheck}, nil)
	contains(t, r.at(time.Hour, "continues"), "the run of pull request 100 ended", "The job is broken, and issue 500 says so.")
	contains(t, r.report().body, "A command in `checks` fails on the base branch `main`.")
	r.waits(tip)
	if n := len(r.hub.pull().comments); n != 1 {
		t.Errorf("the pull request has %d comments", n)
	}
	r.at(2*time.Hour, "continues")
	r.report()

	good(r)
	r.answers(map[string]any{"reply": "Done."})
	r.at(3*time.Hour, "continues")
	r.closed()
	r.lastComment("replied to", "C_0")
}

// What may pass by itself, such as the network, is reported after a full day.
func TestWhatMayPassIsReportedAfterADay(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	r := newScheduled(t)
	r.hub.fail("setup", 5)
	contains(t, r.at(0, "builds"), "That may pass by itself.")
	r.at(12*time.Hour, "builds")
	contains(t, r.at(day-time.Minute, "builds"), "That may pass by itself.")
	r.noReport("in the first day")
	// Now GitHub fails also at the report, which the next start makes up for.
	contains(t, r.at(day, "builds"), "no issue on GitHub could be made to say so")
	r.noReport("while GitHub fails")
	r.hub.fail("setup", 0)
	r.at(day+15*time.Minute, "builds")
	r.noReport("once it works")
	r.wantBuilt(12)

	// The day starts anew after a start that worked. A run that changes nothing counts
	// as one that failed, and a daily job as failing for a day at its second start.
	r.hub.addIssue(13, "Another", "")
	r.hub.refusePushes()
	contains(t, r.at(2*day, "builds"), "That may pass by itself.")
	r.at(3*day, "builds")
	contains(t, r.report().body, "No start has worked for a full day.", "since 2026-12-29 at 12:00 UTC")
	if err := os.Remove(r.hub.refused); err != nil {
		t.Fatal(err)
	}
	r.at(4*day, "builds")
	r.closed()
	r.wantBuilt(12, 13)
}

func TestAClearCauseIsNotHiddenByOneThatMayPass(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.setChecks([]string{failingCheck}, nil)
	r.at(0, "builds")
	before := r.report()
	r.hub.fail("setup", 1)
	r.at(time.Hour, "builds")
	if after := r.report(); after.body != before.body {
		t.Errorf("the issue now says:\n%s", after.body)
	}
	// Another clear one takes its place in the same issue.
	r.hub.lack("in-progress")
	r.at(2*time.Hour, "builds")
	contains(t, r.report().body, "needs as a label: `in-progress`.", "since 2026-12-27 at 12:00 UTC")
}

func TestThereIsNeverASecondReport(t *testing.T) {
	t.Parallel()
	t.Run("the answer is lost", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		for i := range 3 { // so that it is on a later page
			r.hub.addIssue(600+i, "Newer", "")
		}
		// Somebody else's issue with the same tag is not cook's, whoever that is.
		const copied = "<!-- let-him-cook: broken build-issues -->\n"
		r.hub.set(map[string]fakeIssue{"owner/repo#700": {title: "A copy", fakeText: fakeText{by: "stranger", body: copied}},
			"owner/repo#701": {title: "The maintainer's copy", fakeText: fakeText{by: "maintainer", body: copied}},
			"owner/repo#702": {title: "Another bot's copy", fakeText: fakeText{by: "helper[bot]", body: copied}}})
		r.setChecks([]string{failingCheck}, nil)
		r.hub.fail("open, only the answer", 1)
		contains(t, r.at(0, "builds"), "no issue on GitHub could be made to say so")
		r.report()
		contains(t, r.at(time.Hour, "builds"), "issue 500 says so")
		r.report()
	})
	t.Run("the answer is lost and the job works", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.setChecks([]string{failingCheck}, nil)
		r.hub.fail("open, only the answer", 1)
		r.at(0, "builds")
		good(r)
		r.at(time.Hour, "builds")
		r.closed()
	})
	t.Run("a person closed it", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.setChecks([]string{failingCheck}, nil)
		r.at(0, "builds")
		report := r.report()
		report.closed = true
		r.hub.set(map[string]fakeIssue{"owner/repo#500": report})
		r.at(time.Hour, "builds")
		r.report() // it is open again
	})
	t.Run("closing it fails", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.setChecks([]string{failingCheck}, nil)
		r.at(0, "builds")
		good(r)
		r.hub.fail("change", 10)
		contains(t, r.at(time.Hour, "builds"), "The job works again, but not everything after that did")
		r.report()
		r.hub.fail("change", 0)
		r.at(2*time.Hour, "builds")
		r.closed()
	})
}

// Then the job shows only by its setup that it works.
func TestTheReportIsClosedWithNothingToDo(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.setChecks([]string{failingCheck}, nil)
	r.at(0, "builds")
	r.report()
	r.hub.change(func(i *fakeIssue) { i.closed = true })
	r.at(time.Hour, "builds")
	r.report()
	good(r)
	r.at(2*time.Hour, "builds")
	r.closed()
	if got := r.sessions(); got > 0 {
		t.Errorf("%d sessions started", got)
	}
}

func TestABrokenJobThatIsPausedReportsNothing(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.setChecks([]string{failingCheck}, nil)
	r.hub.whenAsked(func() { r.must("pause") }) // during the run that finds it
	contains(t, r.at(0, "builds"), "The job is broken. No issue on GitHub says so while it is paused.")
	contains(t, r.at(time.Hour, "builds"), "The job is paused")
	contains(t, r.crash("signal"), "while it is paused")
	contains(t, r.crash("signal"), "while it is paused")
	r.noReport("while it is paused")

	// The first start after that still finds it broken.
	r.mustResume()
	r.at(2*time.Hour, "builds")
	contains(t, r.report().body, "A command in `checks` fails")
}

func TestWhatCannotBeReportedOnGitHub(t *testing.T) {
	t.Parallel()
	t.Run("GitHub Issues is off", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		r.hub.turnIssues(false)
		contains(t, r.at(0, "builds"), "GitHub Issues is off for owner/repo", "The job is broken, and no issue on GitHub can say so.")
		r.noReport("with Issues off")
		r.hub.turnIssues(true)
		r.at(time.Hour, "builds")
		r.noReport("once it works")
		r.wantBuilt(12)
	})
	t.Run("the approved copy can't be read", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		files, err := filepath.Glob(r.state("approved*"))
		if err != nil || len(files) != 1 {
			t.Fatalf("the approved copy is %q (%v)", files, err)
		}
		if err := os.Rename(files[0], files[0]+".gone"); err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			r.setClock(startOfTests.Add(time.Duration(i) * 24 * time.Hour))
			contains(t, r.crash("exit-code"), "The job is broken, and no issue on GitHub can say so.") // note-start failed
		}
		r.noReport("without an approved copy")
	})
	_, other := newKey()
	for name, tt := range map[string]struct {
		breakIt, fix func(r runnable)
		says         string
	}{
		"GitHub refuses the App's key": {
			func(r runnable) { r.saveApp(github.App{ClientID: clientID, Key: other}) }, func(r runnable) { r.putApp() }, "cook app"},
		"no App has the Client ID": {
			func(r runnable) { r.saveApp(github.App{ClientID: "Iv23another", Key: appsKey().text}) }, func(r runnable) { r.putApp() }, "cook app"},
		"the App is gone from the server": {func(r runnable) { os.Remove(r.appFile()) }, func(r runnable) { r.putApp() }, "cook app"},
		"the App isn't installed": {
			func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.missing = true }) },
			func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.missing = false }) }, "isn't installed on owner/repo"},
		"the App is suspended": {
			func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.suspended = true }) },
			func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.suspended = false }) }, "is suspended for owner/repo"},
		"the App can't write issues": {
			func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.permissions["issues"] = "read" }) },
			func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.permissions["issues"] = "write" }) }, "no write access to: Issues"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			tt.breakIt(r)
			out := r.at(0, "builds")
			contains(t, out, tt.says, "The job is broken, and no issue on GitHub could be made to say so")
			lacks(t, out, inKey(), strings.Split(other, "\n")[5], "ghs_")
			r.noReport("without the App")
			if got := r.sessions(); got > 0 {
				t.Errorf("%d sessions started", got)
			}
			tt.fix(r)
			r.at(time.Hour, "builds")
			r.wantBuilt(12)
			r.noReport("once it works")
		})
	}
}

// One crash alone isn't reported, but a day without a start that worked is.
func TestACrashAfterADayWithoutTheNetwork(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.fail("setup", 1)
	r.at(0, "builds")
	r.setClock(startOfTests.Add(24 * time.Hour))
	if err := os.Remove(r.state("starts/build-issues.json")); err != nil { // the start is now
		t.Fatal(err)
	}
	r.crash("signal")
	contains(t, r.report().body, "No start has worked for a full day.")
}

// The names in the report come from the job files, and one of them could hold a secret.
func TestTheReportGoesThroughTheTokenCheck(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.setChecksIn(strings.Replace(repoToml, `"in-progress"`, `"`+madeUpToken+`"`, 1), []string{"git log -1"}, nil)
	r.hub.lack(madeUpToken)
	for i := range 2 {
		contains(t, r.at(time.Duration(i)*24*time.Hour, "builds"), "the Claude token is in what was about to be published")
	}
	r.noReport("with a token in it")
}

func TestARunnerThatCrashesReportsItself(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	crashAt := func(after time.Duration) string {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(r.madeUpServer.dir, "hanging")); err != nil {
			t.Fatal(err)
		}
		r.setClock(startOfTests.Add(after))
		r.elapse("hangs", 1)
		r.waitFor("hanging")
		groups, err := filepath.Glob(filepath.Join(r.madeUpServer.dir, "*.pid")) // as systemd does with all of a unit
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range groups {
			group, err := strconv.Atoi(r.left(filepath.Base(path)))
			if err != nil {
				t.Fatal(err)
			}
			_ = syscall.Kill(-group, syscall.SIGKILL) // one from an earlier run is gone
		}
		r.shiftEnds()
		return r.crash("signal")
	}
	contains(t, crashAt(0), "to systemd, the result is signal", "That may pass by itself.")
	r.noReport("after one crash")
	contains(t, crashAt(time.Hour), "issue 500 says so")
	contains(t, r.report().body, "The runner crashed, was killed or ran out of time")

	r.at(2*time.Hour, "builds")
	r.closed()
	r.wantBuilt(12)
	// One start that works in between, and it counts from the start.
	contains(t, r.crash("timeout"), "to systemd, the result is timeout", "That may pass by itself.")
	if all := r.hub.reports(); len(all) != 1 || !all[0].closed {
		t.Errorf("the issues that cook opened are %+v", all)
	}
}

// A person at the terminal sees the error, so nothing is reported.
func TestARunByHandReportsNothing(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.setChecks([]string{failingCheck}, nil)
	if out, err := r.run("builds", "12"); err == nil {
		t.Errorf("cook run succeeded:\n%s", out)
	}
	r.noReport("by hand")
}
