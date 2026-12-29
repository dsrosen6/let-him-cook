package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// usageEvent is how Claude Code 2.1.358 reports the usage, in shares of 1. Without a
// share for the model, it has no limit to itself.
func usageEvent(fiveHour, week float64, fiveReset, weekReset time.Time, model ...float64) string {
	scopes := ""
	if len(model) > 0 {
		scopes = fmt.Sprintf(`,"usageScopes":{"claimed":{"usage_scope":"abc","utilization":%v,"resets_at":%d,"at_limit":false},"others":{}}`,
			model[0], weekReset.Unix())
	}
	return fmt.Sprintf(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":%[2]d,"rateLimitType":"five_hour",`+
		`"unifiedWindows":{"five_hour":{"utilization":%[1]v,"resetsAt":%[2]d,"status":"allowed"},"seven_day":{"utilization":%[3]v,"resetsAt":%[4]d,"status":"allowed"}}%[5]s}}`,
		fiveHour, fiveReset.Unix(), week, weekReset.Unix(), scopes)
}

// fakeReading stands in for the very short session that reads the usage. The first one
// says what is in the file usage of the made-up server, and later ones what is in
// usage.later, if a test left them there.
func fakeReading(args []string) int {
	message, err := io.ReadAll(os.Stdin)
	if err != nil || len(message) == 0 {
		panic(fmt.Sprint("Input must be provided ", err))
	}
	said := usageEvent(0.1, 0.2, time.Now().AddDate(10, 0, 0), time.Now().AddDate(10, 0, 0))
	if os.Getenv("ANTHROPIC_BASE_URL") != "" {
		panic("a stand-in session reads the usage")
	}
	if os.Getenv("STANDIN_SERVER") != "" { // in the real job unit, it knows of none
		asked, err := json.Marshal(args)
		if err != nil {
			panic(err)
		}
		write("reading.json", string(asked))
		folder, err := os.Getwd()
		if err != nil {
			panic(err)
		}
		write("reading.folder", strings.Join(namesHere(folder), " "))
		objects, err := exec.Command("git", "-C", "repo", "cat-file", "--batch-all-objects", "--batch-check").Output()
		if err != nil {
			panic(err)
		}
		write("reading.objects", string(objects))
		appendTo("claude.readings", "reading\n")
		names := []string{"usage"}
		if strings.Count(readServer("claude.readings"), "reading") > 1 {
			names = []string{"usage.later", "usage"}
		}
		for _, name := range names {
			if text, err := os.ReadFile(server(name)); err == nil {
				said = string(text)
				break
			}
		}
		if strings.HasSuffix(os.Getenv("CLAUDE_CODE_OAUTH_TOKEN"), "oat01-ended") {
			return fakeTokenCheck(args)
		}
	}
	switch said {
	case "silent":
		return 0
	case "offline":
		return offline("null", "Connection refused")
	case "refused":
		return atTheLimit()
	case "refused without figures":
		return refusal()
	}
	fmt.Println(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":false}}`)
	if said != "missing" {
		fmt.Println(said)
	}
	fmt.Println(`{"type":"result","subtype":"success","is_error":false,"result":"yes"}`)
	return 0
}

func namesHere(folder string) []string {
	entries, err := os.ReadDir(folder)
	if err != nil {
		panic(err)
	}
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// atTheLimit ends a session the way Claude Code 2.1.358 did when a made-up API answered 429
// with the limit headers.
func atTheLimit() int {
	reset := startOfTests.Add(2 * time.Hour).Unix()
	fmt.Printf(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":%[1]d,"rateLimitType":"five_hour",`+
		`"unifiedWindows":{"five_hour":{"utilization":1,"resetsAt":%[1]d,"status":"rejected"},"seven_day":{"utilization":0.4,"resetsAt":%[2]d,"status":"allowed"}}}}`+"\n",
		reset, startOfTests.AddDate(0, 0, 3).Unix())
	return refusal()
}

func refusal() int {
	fmt.Println(`{"type":"assistant","error":"rate_limit","is_api_error_message":true,"api_error_status":429,"api_error":"usage_limit_reached"}`)
	fmt.Println(`{"type":"result","subtype":"success","is_error":true,"api_error_status":429,"api_error_type":"rate_limit_error",` +
		`"api_error":"usage_limit_reached","terminal_reason":"api_error","result":"You've hit your 5-hour limit"}`)
	return 1
}

// reports has a file say what Claude Code reports.
func (r runnable) reports(file, said string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.madeUpServer.dir, file), []byte(said), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// uses is usageEvent with a 5-hour window that resets after two hours and a week that
// does after three days, as seen from the start of the tests.
func uses(fiveHour, week float64, model ...float64) string {
	return usageEvent(fiveHour, week, startOfTests.Add(2*time.Hour), startOfTests.AddDate(0, 0, 3), model...)
}

func (r runnable) wantReadings(want int) {
	r.t.Helper()
	text, err := os.ReadFile(filepath.Join(r.madeUpServer.dir, "claude.readings"))
	if err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	if got := strings.Count(string(text), "reading"); got != want {
		r.t.Errorf("%d readings were made, want %d\n%s", got, want, r.left("shift.log"))
	}
}

const hour = time.Hour

func TestUsageLimitsHoldBackAShift(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		usage string
		says  string // or it builds
	}{
		"the 5-hour window at max_5h":        {uses(0.6, 0.1), "60% of the 5-hour window is used, and max_5h is 60, so no run starts. It resets at 2026-12-27 14:00."},
		"the week at max_week":               {uses(0.1, 0.75), "75% of the week is used, and max_week is 75, so no run starts. It resets at 2026-12-30 12:00."},
		"the week for the job's model":       {uses(0.1, 0.1, 0.8), "80% of the week for the model opus is used, and max_week is 75"},
		"the 5-hour window, all of it":       {"refused", "100% of the 5-hour window is used"},
		"a limit without any figures":        {"refused without figures", "a usage limit of Claude is reached"},
		"just below each of them":            {uses(0.59, 0.74, 0.74), ""},
		"no limit that the model has itself": {uses(0.1, 0.1), ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			r.reports("usage", tt.usage)
			out := r.at(0, "builds")
			r.wantReadings(1)
			r.noWorkspace()
			r.noReport(name)
			if tt.says == "" {
				r.wantBuilt(12)
				return
			}
			contains(t, out, tt.says)
			r.wantBuilt()
			if r.sessions() > 0 || len(r.hub.changed()) > 0 {
				t.Errorf("%d sessions started, and the issues changed: %q", r.sessions(), r.hub.changed())
			}
		})
	}
}

func TestTheReadingIsAVeryShortSessionOutsideTheRepo(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.at(0, "builds")
	for name, want := range map[string]string{"--model": "opus", "--effort": "low", "--tools": "", "--max-budget-usd": "1"} {
		if got := r.option("reading.json", name); got != want {
			t.Errorf("it has %s %q, want %q", name, got, want)
		}
	}
	if seen := strings.Fields(r.left("reading.folder")); !slices.Contains(seen, "repo") {
		t.Errorf("it works in a folder with %q, want the one that the repo is in", seen)
	}
	r.at(hour, "builds") // nothing is left, so it needs no figures
	r.wantReadings(1)
	if refs := r.hub.git(r.state("clone.git"), "for-each-ref", "--format=%(refname)"); strings.Contains(refs, "again") {
		t.Errorf("the reading left refs in the runner's clone:\n%s", refs)
	}
}

func TestSessionsUpdateTheUsageOfAShift(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	r.reports("usage.session", uses(0.65, 0.2))
	out := r.at(0, "builds")
	r.wantBuilt(12)
	r.wantReadings(1)
	contains(t, out, "65% of the 5-hour window is used")
}

func TestAReadingAtALimitHoldsUntilTheReset(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.reports("usage", uses(0.2, 0.9))
	r.reports("usage.later", uses(0.2, 0.1))
	for _, after := range []time.Duration{0, hour, 24 * hour, 3*24*hour - time.Minute} {
		contains(t, r.at(after, "builds"), "90% of the week is used")
	}
	r.wantReadings(1)
	r.wantBuilt()
	r.noReport("while a limit holds work back")
	r.reports("usage.later", usageEvent(0.2, 0.1, startOfTests.AddDate(0, 0, 4), startOfTests.AddDate(0, 0, 9)))
	r.at(3*24*hour, "builds")
	r.wantReadings(2)
	r.wantBuilt(12)
}

func TestAStartWithHigherLimitsMakesAReading(t *testing.T) {
	t.Parallel()
	higher := strings.Replace(entry("20:00", "none"), "max_5h = 60", "max_5h = 80", 1)
	r := newScheduled(t, entry("*:0/15", "none"), higher)
	r.reports("usage", uses(0.7, 0.2))
	r.at(0, "builds")
	r.wantBuilt()
	r.setClock(startOfTests.Add(time.Minute))
	r.elapse("builds", 2)
	r.shiftEnds()
	r.wantReadings(2)
	r.wantBuilt(12)
}

func TestNoRunStartsWithoutAReading(t *testing.T) {
	t.Parallel()
	const day = 24 * hour
	for _, said := range []string{"missing", "silent", "offline"} {
		t.Run(said, func(t *testing.T) {
			t.Parallel()
			higher := strings.Replace(entry("20:00", "none"), "max_5h = 60", "max_5h = 80", 1)
			r := newScheduled(t, entry("*:0/15", "none"), higher)
			// The lower limit still holds by this one, which doesn't hide that no other works.
			r.reports("usage", usageEvent(0.7, 0.2, startOfTests.Add(5*hour), startOfTests.AddDate(0, 0, 3)))
			r.at(0, "builds")
			r.reports("usage.later", said)
			r.setClock(startOfTests.Add(hour))
			r.elapse("builds", 2)
			contains(t, r.shiftEnds(), "the usage couldn't be read, so no run starts", "That may pass by itself.")
			r.at(2*hour, "builds")
			r.wantReadings(2)
			r.at(day, "builds")
			r.noReport("in the first day")
			r.at(day+hour, "builds")
			contains(t, r.report().body, "couldn't read how much of the Claude usage limits is used", "since 2026-12-27 at 13:00 UTC")
			if n := r.sessions(); n > 0 {
				t.Errorf("%d runs had a session", n)
			}
			r.mustRun("builds", "12") // by hand it still works

			r.hub.addIssue(13, "Another", "")
			if err := os.Remove(filepath.Join(r.madeUpServer.dir, "usage.later")); err != nil {
				t.Fatal(err)
			}
			r.reports("usage", usageEvent(0.1, 0.2, startOfTests.AddDate(0, 0, 2), startOfTests.AddDate(0, 0, 3)))
			r.at(day+2*hour, "builds")
			r.closed()
			r.wantBuilt(12, 13)
		})
	}
}

func TestAUsageLimitDuringARunIsNoTry(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	before := r.hub.issue()
	out := r.at(0, "reaches the limit")
	contains(t, out, "a usage limit of Claude is reached", "You've hit your 5-hour limit")
	if got := r.sessions(); got != 1 {
		t.Errorf("%d sessions started, want 1\n%s", got, out)
	}
	if issue := r.hub.issue(); !slices.Equal(issue.labels, before.labels) || len(issue.comments) > 0 {
		t.Errorf("the issue is now %+v", issue)
	}
	contains(t, r.must("status", "12"), "It ended at a usage limit of Claude", "This doesn't count as a try.")
	contains(t, r.at(hour, "builds"), "100% of the 5-hour window is used")
	r.wantReadings(1)

	r.at(2*hour, "reaches the limit")
	contains(t, r.handedOver(r.left("shift.log")), "a usage limit of Claude was reached during this run, and during the one before it", addReady)
	r.noReport("after two usage limits")
	r.at(4*hour, "builds")
	r.wantBuilt(13)
}

func TestARunBetweenTwoUsageLimitsStartsTheCountAnew(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	for i, does := range []string{"reaches the limit", "loses the network", "reaches the limit"} {
		r.at(time.Duration(i)*3*hour, does)
	}
	if issue := r.hub.issue(); len(issue.comments) > 0 {
		t.Errorf("the issue has the comments %+v", issue.comments)
	}
}

func TestASilentEndIsReadBeforeItIsACrash(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		later              string
		sessions, readings int
		says, status       string
	}{
		"at a limit":        {"refused", 1, 2, "all of the 5-hour window is used", "It ended at a usage limit of Claude"},
		"without a reading": {"silent", 1, 2, "the usage couldn't be read to see whether that was at a limit", "It failed"},
		"below the limits":  {uses(0.9, 0.9), 2, 3, "the second try failed too", "the issue says why"},
	} {
		for _, claude := range []string{"gives no answer", "crashes"} {
			t.Run(name+", "+claude, func(t *testing.T) {
				t.Parallel()
				r := newScheduled(t)
				r.reports("usage.later", tt.later)
				out := r.at(0, claude)
				contains(t, out, "The session ended without a word.", tt.says)
				contains(t, r.must("status", "12"), tt.status)
				r.wantReadings(tt.readings)
				if got := r.sessions(); got != tt.sessions {
					t.Errorf("%d sessions started, want %d\n%s", got, tt.sessions, out)
				}
				if n := len(r.hub.commentsOn(12)); n != tt.sessions-1 {
					t.Errorf("the issue has %d comments", n)
				}
				r.noReport(name)
				r.noWorkspace()
			})
		}
	}
}

func TestASilentReviewerAtALimitEndsTheRun(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "crashes")
	r.reports("usage", "refused")
	contains(t, r.mustFail("leaves good"), "all of the 5-hour window is used", "The issue is as it was.")
	r.nothingPublished()
	contains(t, r.must("status", "12"), "It ended at a usage limit of Claude")
}

func TestFinishedWorkIsPushedAtALimit(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	r.reports("usage.session", uses(0.9, 0.2))
	r.hub.fail("open pull", 100)
	r.at(0, "builds")
	r.wantBuilt()
	r.hub.fail("open pull", 0)
	contains(t, r.at(hour, "builds"), "90% of the 5-hour window is used")
	r.wantBuilt(12)
	r.wantReadings(1)
}

func TestARunByHandShowsTheUsageAndIgnoresIt(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.hub.addIssue(13, "Another", "")
	r.reports("usage", uses(0.7, 0.95, 0.8))
	contains(t, r.mustRun("builds", "13"), "Usage: no session has reported it yet.")
	r.at(0, "builds")
	r.setClock(startOfTests.Add(150 * time.Minute))
	contains(t, r.mustRun("builds", "12"),
		"5-hour window: not known since it reset at 2026-12-27 14:00. Before that, 70% was used, as reported 2h30m ago.",
		"week: 95% used, as reported 2h30m ago. It resets at 2026-12-30 12:00.",
		"week for the model opus: 80% used")
	r.wantReadings(1)
	r.wantBuilt(13, 12)
}

// What a session prints could be made up by what it runs.
func TestNoReportHoldsForLongerThanItsWindow(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	never := startOfTests.AddDate(50, 0, 0)
	r.reports("usage", usageEvent(1, 1, never, never))
	contains(t, r.at(0, "builds"), "It resets at 2027-01-03 12:00.")
}
