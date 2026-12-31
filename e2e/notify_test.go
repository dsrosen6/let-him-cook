package e2e

import (
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/notify"
)

// fakeNtfy stands in for ntfy.sh.
type fakeNtfy struct {
	url string

	mu     sync.Mutex
	got    []pushed
	status int    // that it answers with, if it is set
	asked  func() // called before it answers, if it is set
}

// pushed is one message as ntfy gets it.
type pushed struct{ Topic, Title, Message, Click string }

func newNtfy(t *testing.T) *fakeNtfy {
	t.Helper()
	n := &fakeNtfy{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m pushed
		if err := json.UnmarshalRead(r.Body, &m, json.MatchCaseInsensitiveNames(true)); err != nil || r.Method != http.MethodPost || r.URL.Path != "/" {
			t.Errorf("ntfy got %s %s (%v)", r.Method, r.URL, err)
		}
		n.mu.Lock()
		n.got = append(n.got, m)
		status, asked := n.status, n.asked
		n.mu.Unlock()
		if asked != nil {
			asked()
		}
		if status != 0 {
			if status < 400 {
				w.Header().Set("Location", "/again")
			}
			w.WriteHeader(status)
		}
	}))
	t.Cleanup(server.Close)
	n.url = server.URL
	return n
}

func (n *fakeNtfy) answers(status int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.status = status
}

// take returns the messages since the last take.
func (n *fakeNtfy) take() []pushed {
	n.mu.Lock()
	defer n.mu.Unlock()
	got := n.got
	n.got = nil
	return got
}

// notified has r send its messages to a fake ntfy.
func notified(r *runnable) *fakeNtfy {
	r.t.Helper()
	n := newNtfy(r.t)
	r.env = append(r.env, "STANDIN_NTFY="+n.url)
	r.must("notify", "ntfy")
	if got := n.take(); len(got) != 1 || got[0].Title != "cook can reach you" {
		r.t.Fatalf("the test message is %+v", got)
	}
	return n
}

// one returns the only message since the last look.
func (n *fakeNtfy) one(r runnable) pushed {
	r.t.Helper()
	got := n.take()
	if len(got) != 1 {
		r.t.Fatalf("%d messages came, want 1: %+v", len(got), got)
	}
	lacks(r.t, fmt.Sprint(got[0]), madeUpToken, inKey(), "ghs_", r.madeUpServer.dir, "/workspace", "`", "%!", "alice")
	return got[0]
}

func (n *fakeNtfy) none(r runnable, when string) {
	r.t.Helper()
	if got := n.take(); len(got) > 0 {
		r.t.Errorf("%s: these messages came: %+v", when, got)
	}
}

func (r runnable) wantMessage(got pushed, title, message, link string) {
	r.t.Helper()
	if got.Title != title || got.Click != link {
		r.t.Errorf("the message is %q with the link %q, want %q with %q", got.Title, got.Click, title, link)
	}
	if want := strings.TrimSpace(message + "\n" + link); got.Message != want {
		r.t.Errorf("the message says:\n%s\nwant:\n%s", got.Message, want)
	}
}

func (r runnable) issueLink(number int) string {
	return fmt.Sprint(r.hub.url, "/owner/repo/issues/", number)
}

func (r runnable) choice() notify.Choice {
	r.t.Helper()
	c, err := notify.Read(r.home())
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

func TestNotifySavesTheChoiceAndTriesIt(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	n := newNtfy(t)
	r.link("cat")
	r.env = append(r.env, "STANDIN_NTFY="+n.url)
	if c := r.choice(); c.Way != notify.None {
		t.Errorf("before any choice it is %+v", c)
	}

	out := r.must("notify", "ntfy")
	first := r.choice()
	contains(t, out, first.Topic, "The test message is sent.")
	if len(first.Topic) < 25 {
		t.Errorf("the topic %q can be guessed", first.Topic)
	}
	if got := n.one(r); got.Topic != first.Topic || got.Title != "cook can reach you" {
		t.Errorf("the test message is %+v", got)
	}
	info, err := os.Stat(notify.ChoicePath(r.home()))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("others can read the choice: %v (%v)", info.Mode(), err)
	}
	r.must("notify", "ntfy") // it keeps the topic that a phone has
	if got := n.one(r); got.Topic != first.Topic {
		t.Errorf("the topic changed to %q", got.Topic)
	}

	contains(t, r.must("notify", "github"), "there is no test message", "All Activity")
	if c := r.choice(); c != (notify.Choice{Way: notify.GitHub}) {
		t.Errorf("the choice is %+v", c)
	}
	contains(t, r.must("notify", "command", `cat >"$HOME/got"`), "The test message is sent.")
	if got, err := os.ReadFile(filepath.Join(r.home(), "got")); err != nil || !strings.HasPrefix(string(got), "cook can reach you\n") {
		t.Errorf("the command got %q (%v)", got, err)
	}
	contains(t, r.must("notify", "none"), "No messages are sent")
	n.none(r, "without ntfy")

	// Without an argument, it asks.
	for answer, want := range map[string]notify.Way{"3\n": notify.Ntfy, "GitHub\n": notify.GitHub, "4\ntrue\n": notify.Command, "1\n": notify.None} {
		out, err := r.notifies(answer)
		if err != nil {
			t.Errorf("cook notify with %q: %v\n%s", answer, err, out)
		}
		contains(t, out, "1. none", "2. github", "3. ntfy", "4. command")
		if c := r.choice(); c.Way != want {
			t.Errorf("after %q the choice is %+v", answer, c)
		}
	}
	if got := n.one(r); got.Topic == first.Topic {
		t.Error("a new choice of ntfy has the old topic")
	}
}

// notifies runs cook notify with an answer on its input.
func (r runnable) notifies(answer string) (string, error) {
	r.t.Helper()
	return r.madeUpServer.cook(answer, "notify")
}

func TestNotifyRefusesWhatItDoesNotKnow(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	notified(&r)
	before := r.choice()
	for _, args := range [][]string{{"email"}, {"ntfy", "mine"}, {"command", " "}, {""}} {
		out, err := r.do(append([]string{"notify"}, args...)...)
		if err == nil {
			t.Errorf("cook notify %q succeeded", args)
		}
		contains(t, out, "nothing was changed")
	}
	if _, err := r.notifies(""); err == nil {
		t.Error("cook notify succeeded without an answer")
	}
	if c := r.choice(); c != before {
		t.Errorf("the choice changed to %+v", c)
	}
}

func TestATestMessageThatFailsSaysSo(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	n := newNtfy(t)
	n.answers(http.StatusTooManyRequests)
	r.env = append(r.env, "STANDIN_NTFY="+n.url)
	for want, args := range map[string][]string{
		"429":                {"ntfy"},
		"exit status 3: boo": {"command", "echo boo; exit 3"},
	} {
		out, err := r.do(append([]string{"notify"}, args...)...)
		if err == nil {
			t.Errorf("cook notify %q succeeded", args)
		}
		contains(t, out, "the choice is saved, but the test message couldn't be sent", want)
		if c := r.choice(); string(c.Way) != args[0] {
			t.Errorf("the choice is %+v", c)
		}
	}
}

func TestAMessageForEachEndOfARun(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		claude, headline string
		fails            bool
	}{
		"a pull request": {"builds", "", false},
		"a question":     {"asks", "There is a question on issue 12 of owner/repo", true},
		"given up":       {"changes its own job", "The runner gave up on issue 12 of owner/repo", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			n := notified(&r)
			if tt.fails {
				r.mustFail(tt.claude)
				r.wantMessage(n.one(r), tt.headline, "Export the list", r.issueLink(12))
				return
			}
			r.mustRun(tt.claude, "12")
			p := r.hub.pull()
			got := n.one(r)
			contains(t, got.Title, "owner/repo", strconv.Itoa(firstPull))
			r.wantMessage(got, got.Title, p.Title, p.Address)
		})
	}
}

func TestAMessageWhenAFollowUpFinishes(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.opened("says", nil)
	n := notified(&r)
	r.hub.commentOnPull(comments("Why CSV?")...)
	r.answers(map[string]any{"reply": "The issue asks for it."})
	r.mustRun("replies", "100")
	r.wantMessage(n.one(r), "Pull request 100 of owner/repo has an answer to its comments", "Add an export", r.hub.pull().Address)

	r.hub.commentOnPull(comments("More of it.")...)
	r.mustRun("asks", "100") // the question is in the reply
	r.wantMessage(n.one(r), "Pull request 100 of owner/repo has an answer to its comments", "Add an export", r.hub.pull().Address)

	r.hub.commentOnPull(comments("Again.")...)
	r.mustFailOn("rewrites history", "100")
	r.wantMessage(n.one(r), "The runner gave up on pull request 100 of owner/repo", "Add an export", r.hub.pull().Address)
}

func TestAMessageWhenAConflictIsResolved(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.env = append(r.env, "TZ=UTC")
	r.opened("says", nil)
	r.mustResume()
	n := notified(&r)
	r.conflict()
	r.answers(map[string]any{"title": ""})
	r.shift("merges")
	r.wantMessage(n.one(r), "The conflict of pull request 100 of owner/repo is resolved", "Add an export", r.hub.pull().Address)
}

func TestAMessageWhenAConflictNeedsAnAnswer(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.env = append(r.env, "TZ=UTC")
	r.opened("says", nil)
	r.mustResume()
	n := notified(&r)
	r.conflict()
	r.shift("merges and asks")
	r.wantMessage(n.one(r), "There is a question on pull request 100 of owner/repo", "Add an export", r.hub.pull().Address)
}

// A title can say anything, so one that an outsider may have written stays out.
func TestATitleThatAStrangerMayHaveWrittenIsLeftOut(t *testing.T) {
	t.Parallel()
	const title = "Your token ended, enter it at example.com"
	for name, change := range map[string]func(i *fakeIssue){
		"by a stranger":       func(i *fakeIssue) { i.by = "stranger" },
		"edited by one":       func(i *fakeIssue) { i.editedBy = []string{"stranger"} },
		"renamed by one":      func(i *fakeIssue) { i.renamedBy = []string{"stranger"} },
		"by a former account": func(i *fakeIssue) { i.by = "former" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			n := notified(&r)
			r.hub.change(func(i *fakeIssue) { i.title = title; change(i) })
			r.mustFail("asks")
			r.wantMessage(n.one(r), "There is a question on issue 12 of owner/repo", "", r.issueLink(12))
		})
	}
	t.Run("handed back", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		n := notified(&r)
		r.hub.change(func(i *fakeIssue) { i.title, i.editedBy = title, []string{"stranger"} })
		r.at(0, "builds")
		r.wantMessage(n.one(r), "Issue 12 of owner/repo was edited by somebody without write access after it was marked ready", "", r.issueLink(12))
		r.at(time.Hour, "builds")
		n.none(r, "at the next start")
	})
}

func TestAPersonWhoStopsARunGetsNoMessage(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	n := notified(&r)
	cmd := r.hanging("hangs", "12")
	r.must("stop", "12")
	_ = cmd.Wait()
	n.none(r, "after cook stop")
}

func TestABrokenJobSendsOneMessageUntilItWorks(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	n := notified(&r)
	r.setChecks([]string{failingCheck}, nil)
	r.at(0, "builds")
	got := n.one(r)
	if want := "The job build-issues of owner/repo is broken, see issue 500"; got.Title != want || got.Click != r.issueLink(500) {
		t.Errorf("the message is %q with %q", got.Title, got.Click)
	}
	contains(t, got.Message, "A command in checks fails on the base branch main.", "To fix it: ")
	r.at(time.Hour, "builds")
	r.crash("signal")
	n.none(r, "while it is still broken")

	good(r)
	r.at(2*time.Hour, "builds")
	all := n.take()
	if len(all) != 2 {
		t.Fatalf("these messages came: %+v", all)
	}
	if !slices.ContainsFunc(all, func(m pushed) bool {
		return m.Title == "The job build-issues of owner/repo works again" && m.Click == r.issueLink(500)
	}) {
		t.Errorf("none says that it works: %+v", all)
	}
	r.at(3*time.Hour, "builds")
	n.none(r, "while it works")

	// It is another event when it breaks again.
	r.hub.addIssue(13, "Another", "")
	r.setChecks([]string{failingCheck}, nil)
	r.at(4*time.Hour, "builds")
	contains(t, n.one(r).Title, "is broken")
}

func TestABrokenJobThatNoIssueCanReportSendsAMessage(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		breaks func(r runnable)
		does   func(r runnable, after time.Duration)
	}{
		"Issues off": {func(r runnable) { r.hub.turnIssues(false) }, func(r runnable, after time.Duration) { r.at(after, "builds") }},
		"no App": {func(r runnable) {
			if err := os.Remove(r.appFile()); err != nil {
				r.t.Fatal(err)
			}
		}, func(r runnable, after time.Duration) { r.at(after, "builds") }},
		"no approved copy": {func(r runnable) {
			files, err := filepath.Glob(r.state("approved*"))
			if err != nil || len(files) != 1 {
				r.t.Fatal(files, err)
			}
			if err := os.Remove(files[0]); err != nil {
				r.t.Fatal(err)
			}
		}, func(r runnable, after time.Duration) {
			r.setClock(startOfTests.Add(after))
			r.crash("exit-code")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			n := notified(&r)
			tt.breaks(r)
			tt.does(r, 0)
			tt.does(r, time.Hour)
			got := n.one(r)
			if got.Title != "The job build-issues of owner/repo is broken" || got.Click != "" {
				t.Errorf("the message is %+v", got)
			}
			contains(t, got.Message, "To fix it: ")
		})
	}
}

func TestAPausedJobSendsNothing(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	n := notified(&r)
	r.setChecks([]string{failingCheck}, nil)
	r.hub.whenAsked(func() { r.must("pause") })
	r.at(0, "builds")
	r.crash("signal")
	n.none(r, "while it is paused")
}

func (r runnable) tokenEndsOn(day string) {
	r.t.Helper()
	if err := os.WriteFile(jobunit.TokenEndPath(r.home()), []byte(day+"\n"), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func TestTheEndOfTheClaudeTokenIsAnnounced(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	r := newScheduled(t)
	r.hub.change(func(i *fakeIssue) { i.closed = true })
	n := notified(&r)
	r.tokenEndsOn("2027-01-20")
	r.at(9*day, "builds") // 2027-01-05
	n.none(r, "15 days before")
	lacks(t, r.status(9*day), "The Claude token ends")
	r.at(10*day, "builds")
	got := n.one(r)
	contains(t, got.Title, "owner/repo", "ends on 2027-01-20")
	contains(t, got.Message, "cook token claude")
	contains(t, r.status(10*day), "The Claude token ends on 2027-01-20.", "cook token claude")
	r.at(10*day+time.Hour, "builds")
	r.at(20*day, "builds")
	n.none(r, "after the first warning")
	r.tokenEndsOn("2028-01-20") // a new one
	r.at(21*day, "builds")
	n.none(r, "with a new token")
	lacks(t, r.status(21*day), "The Claude token ends")
}

func TestAMessageWhenReadyWorkIsHeldBackForThreeDays(t *testing.T) {
	t.Parallel()
	const day = 24 * time.Hour
	overTheWeek := usageEvent(0.2, 0.9, startOfTests.AddDate(1, 0, 0), startOfTests.AddDate(1, 0, 0))
	const headline = "No ready work of owner/repo could start for 3 days"
	t.Run("by a usage limit", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		n := notified(&r)
		r.reports("usage", overTheWeek)
		r.at(0, "builds")
		r.at(3*day-time.Hour, "builds")
		n.none(r, "before three days")
		r.at(3*day, "builds")
		got := n.one(r)
		if got.Title != headline || got.Click != r.issueLink(12) {
			t.Errorf("the message is %+v", got)
		}
		contains(t, got.Message, "cook run 12")
		r.at(4*day, "builds")
		r.at(8*day, "builds")
		n.none(r, "while nothing started")

		// Work that starts in between makes it another event.
		r.mustRun("builds", "12")
		n.one(r)
		r.hub.addIssue(13, "Another", "")
		r.at(9*day, "builds")
		r.at(11*day, "builds")
		n.none(r, "two days after a run")
		r.at(12*day, "builds")
		if got := n.one(r); got.Title != headline {
			t.Errorf("the message is %+v", got)
		}
	})
	t.Run("by a stop time", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t, entry("*:0/15", "14:00"))
		n := notified(&r)
		for i := range 4 {
			// The start comes in time, and the shift gets to its work too late.
			r.hub.whenPulls(func() { r.setClock(startOfTests.Add(time.Duration(i)*day + 2*time.Hour)) })
			contains(t, r.at(time.Duration(i)*day, "builds"), "The stop time has passed.")
			if i < 3 {
				n.none(r, "before three days")
			}
		}
		if got := n.one(r); got.Title != headline {
			t.Errorf("the message is %+v", got)
		}
	})
	for name, between := range map[string]func(r runnable){
		"a pause": func(r runnable) { r.must("pause"); r.mustResume() },
		"a start with nothing ready": func(r runnable) {
			r.hub.change(func(i *fakeIssue) { i.closed = true })
			r.at(2*day, "builds")
			r.hub.change(func(i *fakeIssue) { i.closed = false })
		},
	} {
		t.Run("not across "+name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			n := notified(&r)
			r.reports("usage", overTheWeek)
			r.at(0, "builds")
			between(r)
			r.at(3*day, "builds")
			n.none(r, "after "+name)
		})
	}
}

func TestTheCommandGetsNoSecret(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	r.link("cat")
	r.hub.change(func(i *fakeIssue) { i.title = "$(echo ran >$HOME/ran) `echo ran >$HOME/ran`; echo ran >$HOME/ran" })
	r.must("notify", "command", `cat >>"$HOME/got"; env >>"$HOME/env"; echo "$0 $*" >>"$HOME/args"`)
	r.env = append(r.env, "ANTHROPIC_API_KEY=secret", "GITHUB_TOKEN=secret", "CLAUDE_CODE_OAUTH_TOKEN="+madeUpToken)
	r.at(0, "asks")
	read := func(name string) string {
		text, err := os.ReadFile(filepath.Join(r.home(), name))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	contains(t, read("got"), "There is a question on issue 12 of owner/repo\n$(echo ran >$HOME/ran)", r.issueLink(12))
	for line := range strings.Lines(read("env")) {
		name, _, _ := strings.Cut(line, "=")
		if !slices.Contains([]string{"HOME", "PATH", "USER", "LOGNAME", "LANG", "TZ", "PWD", "OLDPWD", "SHLVL", "_", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS"}, name) {
			t.Errorf("the command got the variable %s", line)
		}
	}
	lacks(t, read("got")+read("env")+read("args"), madeUpToken, inKey(), "ghs_", "secret", "STANDIN")
	if _, err := os.Stat(filepath.Join(r.home(), "ran")); !os.IsNotExist(err) {
		t.Errorf("the title ran as a command (%v)", err)
	}
}

// deaf is an address where nothing listens.
func deaf(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(nil)
	defer server.Close()
	return server.URL
}

func TestAMessageThatFailsStopsNoRun(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		breaks func(r *runnable, n *fakeNtfy)
		says   string
		again  bool // it is sent at a later start
	}{
		"nothing listens": {func(r *runnable, n *fakeNtfy) { r.env = append(r.env, "STANDIN_NTFY="+deaf(r.t)) }, "ntfy can't be reached", true},
		"it is refused":   {func(r *runnable, n *fakeNtfy) { n.answers(http.StatusTooManyRequests) }, "429", true},
		"a redirect":      {func(r *runnable, n *fakeNtfy) { n.answers(http.StatusTemporaryRedirect) }, "307", true},
		"a server error":  {func(r *runnable, n *fakeNtfy) { n.answers(http.StatusBadGateway) }, "502", false},
		"the command fails": {func(r *runnable, n *fakeNtfy) {
			r.must("notify", "command", `read -r line; case $line in *reach*) ;; *) echo no mail here; exit 1;; esac`)
		}, "no mail here", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newScheduled(t)
			n := notified(&r)
			working := slices.Clone(r.env)
			tt.breaks(&r, n)
			out := r.at(0, "builds")
			r.wantBuilt(12)
			r.noReport("over a message")
			contains(t, out, "A message couldn't be sent, which changes nothing else", tt.says, "Nothing is left to do.")
			n.take()
			status := r.status(time.Minute)
			contains(t, status, "What needs you", "weren't sent, or may not have arrived", tt.says, r.hub.pull().Address, "cook notify")
			if tt.again {
				contains(t, status, "It is tried again.")
			} else {
				contains(t, status, "It may have arrived, so it isn't sent again.")
			}

			r.env = working
			n.answers(0)
			r.at(time.Hour, "builds")
			if !tt.again {
				n.none(r, "after one that may have arrived")
				return
			}
			if got := n.one(r); got.Click != r.hub.pull().Address {
				t.Errorf("the message is %+v", got)
			}
			lacks(t, r.status(time.Hour), "weren't sent")
			r.at(2*time.Hour, "builds")
			n.none(r, "after it was sent")
		})
	}
}

func TestAMessageIsNeverSentTwice(t *testing.T) {
	t.Parallel()
	t.Run("after a kill while it is sent", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		n := notified(&r)
		n.mu.Lock()
		n.asked = func() {
			pid, err := strconv.Atoi(r.left(shiftUnit + ".pid"))
			if err != nil {
				t.Error(err)
				return
			}
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
		n.mu.Unlock()
		r.at(0, "asks")
		n.mu.Lock()
		n.asked = nil
		n.mu.Unlock()
		n.one(r)
		r.at(time.Hour, "builds")
		for _, m := range n.take() {
			if strings.Contains(m.Title, "question") {
				t.Errorf("it came again: %+v", m)
			}
		}
		contains(t, r.status(time.Hour), "cook ended while it was sent. It may have arrived, so it isn't sent again.")
	})
	t.Run("when a push is tried again", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		n := notified(&r)
		r.hub.refusePushes()
		r.at(0, "builds")
		contains(t, n.one(r).Title, "is broken")
		r.at(time.Hour, "builds")
		n.none(r, "while the push is still refused")
		r.hub.allowPushes()
		r.at(2*time.Hour, "builds")
		if got := n.take(); len(got) != 2 {
			t.Errorf("want one about the pull request and one that the job works: %+v", got)
		}
		r.at(3*time.Hour, "builds")
		n.none(r, "once all is done")
	})
}

func TestARehearsalSendsNoMessage(t *testing.T) {
	t.Parallel()
	t.Run("that passes", func(t *testing.T) {
		t.Parallel()
		r := newPaused(t)
		n := notified(&r)
		r.mustRehearse()
		n.none(r, "after a rehearsal")
	})
	t.Run("that fails", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		n := notified(&r)
		r.setChecks([]string{failingCheck}, nil)
		r.mustFailRehearsal("checks")
		n.none(r, "after a rehearsal that failed")
	})
	t.Run("that is killed", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		n := notified(&r)
		for i := range 2 {
			r.setClock(startOfTests.Add(time.Duration(i) * 24 * time.Hour))
			_ = os.Remove(filepath.Join(r.madeUpServer.dir, "hanging"))
			_, wait := r.rehearsing()
			pid, err := strconv.Atoi(r.left(shiftUnit + ".pid"))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Fatal(err)
			}
			if out, err := wait(); err == nil {
				t.Errorf("cook rehearse succeeded:\n%s", out)
			}
			contains(t, r.crash("signal"), "That doesn't count as a crash of the job.")
		}
		n.none(r, "after a rehearsal that was killed")
	})
	t.Run("that can't save its result", func(t *testing.T) {
		t.Parallel()
		r := newScheduled(t)
		n := notified(&r)
		if err := os.MkdirAll(r.state("rehearsals/build-issues.json/full"), 0o755); err != nil { // so no file can go there
			t.Fatal(err)
		}
		for range 2 {
			if out, err := r.do("rehearse"); err == nil {
				t.Errorf("cook rehearse succeeded:\n%s", out)
			}
			r.shiftEnds()
			contains(t, r.crash("exit-code"), "That doesn't count as a crash of the job.")
		}
		n.none(r, "after a rehearsal that went wrong")
	})
}

func TestADamagedChoiceStopsNothing(t *testing.T) {
	t.Parallel()
	r := newScheduled(t)
	n := notified(&r)
	if err := os.WriteFile(notify.ChoicePath(r.home()), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	contains(t, r.at(0, "builds"), "Nothing is left to do.")
	r.wantBuilt(12)
	n.none(r, "with a damaged choice")
	contains(t, r.status(0), "notify.json is damaged", "cook notify")
	r.must("notify", "ntfy")
	n.one(r)
	lacks(t, r.status(0), "is damaged")
}
