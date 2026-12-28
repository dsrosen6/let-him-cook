package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/claude"
	"github.com/dsrosen6/let-him-cook/jobunit"
	"github.com/dsrosen6/let-him-cook/limit"
	"github.com/dsrosen6/let-him-cook/run"
	"github.com/dsrosen6/let-him-cook/token"
)

// scheduledRun is cook run 12 the way that a start time will set it off, and without
// the number what a start does before any run. No command does so yet.
func scheduledRun() int {
	program, err := claude.Program()
	if err != nil {
		panic(err)
	}
	check, err := limit.NewCheck(jobunit.TokenPath())
	if err != nil {
		panic(err)
	}
	r := run.Runner{
		Home:      os.Getenv("HOME"),
		Repo:      "owner/repo",
		Claude:    program,
		Tracker:   outside.GitHub.Repo("owner/repo", check, token.GitHubPath(os.Getenv("HOME"), "owner/repo")),
		Sessions:  claude.Code{},
		Clock:     outside.Clock,
		Out:       os.Stdout,
		Scheduled: true,
	}
	if len(os.Args) > 2 {
		err = r.Build(context.Background(), 12)
	} else {
		var choice run.Choice
		if choice, err = r.Pick(context.Background()); err == nil {
			err = r.HandBack(context.Background(), choice)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "cook:", err)
		return 1
	}
	return 0
}

// idOf is the id of an issue in GitHub's database, which isn't its number.
func idOf(number int) int { return 7_000_000_000 + number }

// handleHandover adds what the fake GitHub does with the state of issues. Its
// answers have the shape that GitHub's had on 2026-12-27.
func (g *fakeGitHub) handleHandover(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/user", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]any{"id": 4711, "login": "maintainer", "name": "The Maintainer"})
	})
	const path = "/api/repos/owner/repo/issues/{number}"
	// with calls f with an issue that exists, and stores what f changes.
	with := func(f func(w http.ResponseWriter, r *http.Request, number int, issue *fakeIssue)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && g.refuses(w, "Issues") {
				return
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			number, _ := strconv.Atoi(r.PathValue("number"))
			name := fmt.Sprintf("owner/repo#%d", number)
			issue, ok := g.issues[name]
			if i := number - 100; !ok && i >= 0 && i < len(g.pulls) {
				pull := fakeIssue{title: "PR ", labels: g.pulls[i].labels}
				f(w, r, number, &pull)
				g.pulls[i].labels = pull.labels
				return
			}
			if !ok {
				respond(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
				return
			}
			f(w, r, number, &issue)
			g.issues[name] = issue
		}
	}
	labels := func(issue *fakeIssue) []any {
		all := []any{}
		for _, name := range issue.labels {
			all = append(all, map[string]string{"name": name})
		}
		return all
	}
	mux.HandleFunc("GET "+path, with(func(w http.ResponseWriter, _ *http.Request, number int, issue *fakeIssue) {
		if number == 12 && g.looked != nil {
			g.looked(issue)
		}
		state := map[string]any{"id": idOf(number), "number": number, "state": "open", "labels": labels(issue)}
		if issue.closed {
			state["state"] = "closed"
		}
		if strings.HasPrefix(issue.title, "PR ") {
			state["pull_request"] = map[string]string{"url": "https://example.com"}
		}
		respond(w, http.StatusOK, state)
	}))
	mux.HandleFunc("POST "+path+"/labels", with(func(w http.ResponseWriter, r *http.Request, _ int, issue *fakeIssue) {
		var send struct {
			Labels []string `json:"labels"`
		}
		if err := json.UnmarshalRead(r.Body, &send); err != nil {
			panic(err)
		}
		g.changes = append(g.changes, "+"+strings.Join(send.Labels, ","))
		issue.labels = append(slices.Clone(issue.labels), send.Labels...)
		respond(w, http.StatusOK, labels(issue))
	}))
	mux.HandleFunc("DELETE "+path+"/labels/{name}", with(func(w http.ResponseWriter, r *http.Request, _ int, issue *fakeIssue) {
		i := slices.IndexFunc(issue.labels, func(l string) bool { return strings.EqualFold(l, r.PathValue("name")) })
		if i < 0 {
			respond(w, http.StatusNotFound, map[string]string{"message": "Label does not exist"})
			return
		}
		g.changes = append(g.changes, "-"+r.PathValue("name"))
		issue.labels = slices.Delete(slices.Clone(issue.labels), i, i+1)
		respond(w, http.StatusOK, labels(issue))
	}))
	mux.HandleFunc("GET "+path+"/dependencies/blocked_by", with(func(w http.ResponseWriter, _ *http.Request, _ int, issue *fakeIssue) {
		all := []any{}
		for _, number := range issue.blockedBy {
			all = append(all, map[string]any{"id": idOf(number), "number": number, "state": "open"})
		}
		respond(w, http.StatusOK, all)
	}))
	mux.HandleFunc("POST "+path+"/dependencies/blocked_by", with(func(w http.ResponseWriter, r *http.Request, number int, issue *fakeIssue) {
		body, _ := io.ReadAll(r.Body)
		var send struct {
			ID int `json:"issue_id"`
		}
		if err := json.Unmarshal(body, &send); err != nil {
			panic(err)
		}
		blocker := send.ID - idOf(0)
		other, ok := g.issues[fmt.Sprintf("owner/repo#%d", blocker)]
		if !ok || slices.Contains(issue.blockedBy, blocker) || slices.Contains(other.blockedBy, number) {
			respond(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
			return
		}
		g.changes = append(g.changes, fmt.Sprint("blocked by ", blocker))
		issue.blockedBy = append(slices.Clone(issue.blockedBy), blocker)
		respond(w, http.StatusCreated, map[string]any{"id": send.ID})
	}))
}

// issue returns issue 12 as it is on GitHub.
func (g *fakeGitHub) issue() fakeIssue {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.issues["owner/repo#12"]
}

// whenLooked has f called each time that cook looks at issue 12, with the number of
// that look and the issue, which f can change first.
func (g *fakeGitHub) whenLooked(f func(look int, issue *fakeIssue)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	look := 0
	g.looked = func(issue *fakeIssue) { look++; f(look, issue) }
}

// handedOver checks that issue 12 waits for a person, and returns its comment.
func (r runnable) handedOver(out string) string {
	r.t.Helper()
	r.nothingPublished()
	issue := r.hub.issue()
	if want := []string{"bug", "needs-maintainer"}; !slices.Equal(issue.labels, want) {
		r.t.Errorf("the issue has the labels %q, want %q\n%s", issue.labels, want, out)
	}
	return r.onlyComment(out)
}

func (r runnable) onlyComment(out string) string {
	r.t.Helper()
	comments := r.hub.commentsOn(12)
	if len(comments) != 1 {
		r.t.Fatalf("the issue has the comments %q, want one\n%s", comments, out)
	}
	comment := comments[0]
	if !strings.HasPrefix(comment, "<!-- let-him-cook: ") {
		r.t.Errorf("the comment has no hidden tag:\n%s", comment)
	}
	lacks(r.t, comment, r.madeUpServer.dir, "/workspace", "Segmentation", "is broken", "exit code 139", madeUpToken, "%!")
	return comment
}

func (r runnable) mustFail(claude string) string {
	r.t.Helper()
	out, err := r.run(claude, "12")
	if err == nil {
		r.t.Fatalf("cook run succeeded:\n%s", out)
	}
	return out
}

const addReady = "add the `ready-for-agent` label."

func TestRunHandsOverWorkThatNeverPasses(t *testing.T) {
	t.Parallel()
	r := newChecked(t, []string{fast}, []string{full})
	out := r.mustFail("leaves fast, fast, fast (left)")
	contains(t, r.handedOver(out), "gave up -->", "the check `echo \"fast on $(git log -1 --format=%s)\"", "never passed",
		"it ended with exit code 3", "The work so far is kept on the server", "To have it built again, "+addReady)
	contains(t, out, "Issue 12 now has the label needs-maintainer")
}

func TestRunNamesACheckWithoutTheHomeFolder(t *testing.T) {
	t.Parallel()
	r := newChecked(t, nil, nil)
	r.setChecks([]string{`test -z "$(cat state 2>/dev/null)" # ` + r.madeUpServer.dir + "/home/x"}, nil)
	contains(t, r.handedOver(r.mustFail("leaves good, good, good")), "the check `test -z \"$(cat state 2>/dev/null)\" # ~/x` never passed")
}

func TestRunHandsOverAfterASecondFailure(t *testing.T) {
	t.Parallel()
	for claude, wants := range map[string][]string{
		"crashes":            {"crashed or left no usable answer", "is kept on the server", "To have it built again, " + addReady},
		"commits nothing":    {"crashed or left no usable answer", "To have it built again, " + addReady},
		"asks too much":      {"crashed or left no usable answer"},
		"runs out of budget": {"used up its budget", "raise `session_limit`", "Then " + addReady},
	} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			comment := r.handedOver(r.mustFail(claude))
			contains(t, comment, append(wants, "gave up -->", "failed twice")...)
			if claude == "commits nothing" {
				lacks(t, comment, "is kept")
			}
		})
	}
}

func TestRunHandsOverAfterACrashInALaterSession(t *testing.T) {
	t.Parallel()
	r := newChecked(t, []string{fast}, nil)
	contains(t, r.handedOver(r.mustFail("leaves fast, crash, fast, crash")), "failed twice")
}

func TestRunHandsOverRewrittenHistory(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	contains(t, r.handedOver(r.mustFail("rewrites history")), "rewrote commits", addReady)
}

func TestRunAsksOnTheIssue(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	out := r.mustFail("asks and names much")
	comment := r.handedOver(out)
	contains(t, comment, "<!-- let-him-cook: question -->\n",
		"> Which of @\u200balice's lists in docs/a.md\n> and ~/x?\n> \n> ```\n> &lt;!-- never closed\n",
		"\n\nAnswer in a new comment, then "+addReady)

	// The next session reads the question and the answer.
	issue := r.hub.issue()
	issue.comments = append(issue.comments, fakeText{body: "The first."})
	issue.labels = append(issue.labels, "ready-for-agent")
	r.hub.set(map[string]fakeIssue{"owner/repo#12": issue})
	r.setClock(startOfTests.Add(time.Hour))
	r.mustRun("builds", "12")
	contains(t, r.message(), "a question from an earlier session\">", "never closed", "The first.")
}

func TestRunDoesNotAskWithTheToken(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	contains(t, r.handedOver(r.mustFail("asks with the token")), "refused -->", "the Claude token was found in it", addReady)
}

func TestRunHandsOverWhatBreaksAHardLimit(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	contains(t, r.handedOver(r.mustFail("changes a CI workflow")), "refused -->", "To have it built again, "+addReady)
}

func TestRunMarksAnIssueAsBlocked(t *testing.T) {
	t.Parallel()
	for name, before := range map[string][]int{"new": nil, "already marked": {4, 5}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			r.hub.addIssue(4, "Another", "")
			r.hub.addIssue(5, "Lists", "")
			issue := r.hub.issue()
			issue.blockedBy = before
			r.answer = "y\n"                                        // it is built all the same
			issue.labels = append(issue.labels, "needs-maintainer") // from an earlier question
			r.hub.set(map[string]fakeIssue{"owner/repo#12": issue})
			out := r.mustFail("waits for 5")
			r.nothingPublished()
			issue = r.hub.issue()
			if want := []string{"bug", "Ready-for-agent"}; !slices.Equal(issue.labels, want) {
				t.Errorf("the issue has the labels %q, want %q", issue.labels, want)
			}
			if want := append(slices.Clone(before), 5); !slices.Equal(slices.Compact(want), issue.blockedBy) {
				t.Errorf("the issue is blocked by %v", issue.blockedBy)
			}
			contains(t, r.onlyComment(out), "blocked -->", "#5 has to be done first", "Finish and close #5.")
			if got := r.left("claude.sessions"); got != "stand-in\nreal\n" {
				t.Errorf("the sessions were:\n%s", got)
			}
		})
	}
}

func TestRunDoesNotAcceptEveryBlocker(t *testing.T) {
	t.Parallel()
	for name, number := range map[string]int{"closed": 5, "missing": 99, "a pull request": 6, "itself": 12, "waits for this one": 7} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			r.hub.set(map[string]fakeIssue{
				"owner/repo#5": {title: "Lists", closed: true},
				"owner/repo#6": {title: "PR for lists"},
				"owner/repo#7": {title: "Later", blockedBy: []int{12}},
			})
			comment := r.handedOver(r.mustFail(fmt.Sprint("waits for ", number)))
			contains(t, comment, "gave up -->", fmt.Sprintf("#%d has to be done first", number), "isn't another open issue", "then "+addReady)
			if got := r.hub.issue().blockedBy; len(got) > 0 {
				t.Errorf("the issue is blocked by %v", got)
			}
		})
	}
}

func TestRunIsCancelled(t *testing.T) {
	t.Parallel()
	closes := func(i *fakeIssue) { i.closed = true }
	unready := func(i *fakeIssue) { i.labels = []string{"bug"} }
	const base, built = "fast on base is good", "leaves good"
	beforeReview := []string{base, "session, turn 1", "fast on build 1"}
	beforePublishing := append(slices.Clone(beforeReview), "review of build 1", "full on build 1")
	fixed := append(slices.Clone(beforeReview), "review of build 1", "session, turn 2", "fast on build 2")
	repaired := append(slices.Clone(beforePublishing), "full on base is good", "session, turn 2", "fast on build 2", "full on build 2")
	tests := []struct {
		name, claude string
		scheduled    bool
		change       func(*fakeIssue)
		look         int // at which it finds the change
		says         string
		order        []string
	}{
		{"closed before the review of a fix", "leaves good, better", false, closes, 2, "issue 12 was closed", fixed},
		{"closed before the last review", "leaves full, good", false, closes, 2, "issue 12 was closed", repaired},
		{"closed before the review", built, false, closes, 1, "issue 12 was closed", beforeReview},
		{"closed before publishing", built, false, closes, 2, "issue 12 was closed", beforePublishing},
		{"not ready before the review", built, true, unready, 1, "ready-for-agent was taken off issue 12", beforeReview},
		{"not ready before publishing", built, true, unready, 2, "ready-for-agent was taken off issue 12", beforePublishing},
		{"closed, on a schedule", built, true, closes, 1, "issue 12 was closed", beforeReview},
		{"closed before a comment", "leaves fast, fast, fast", false, closes, 1, "issue 12 was closed", nil},
		{"still ready, on a schedule", built, true, func(*fakeIssue) {}, 1, "", beforePublishing},
		{"not ready, by hand", built, false, unready, 1, "", beforePublishing},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			reviews := "nothing"
			if tt.claude == "leaves good, better" {
				reviews = "must fix"
			}
			r := newReviewed(t, 1, reviews)
			if tt.scheduled {
				r.env = append(r.env, "STANDIN_SCHEDULED=yes")
			}
			r.hub.whenLooked(func(look int, issue *fakeIssue) {
				if look == tt.look {
					tt.change(issue)
				}
			})
			out, err := r.run(tt.claude, "12")
			if tt.order != nil {
				r.wantOrder(tt.order...)
			}
			if tt.says == "" {
				if err != nil || len(r.hub.openPulls()) != 1 {
					t.Errorf("cook run: %v\n%s", err, out)
				}
				return
			}
			if err == nil {
				t.Error("cook run succeeded")
			}
			contains(t, out, "the run was cancelled, because", tt.says)
			r.nothingPublished()
			contains(t, r.kept(out), "build 1")
			contains(t, r.unfinished(), "Issue 12, from the run of ")
			if changed := r.hub.changed(); len(changed) > 0 {
				t.Errorf("cook changed the issue: %q", changed)
			}
		})
	}
}

// What ends a run in its first build only costs a fix round its fix.
func TestOnlyAFixIsDroppedInAFixRound(t *testing.T) {
	t.Parallel()
	for ends, says := range map[string]string{
		"fast, fast, fast": "never passed",
		"asks":             "Which list?",
		"blocked":          "#5 has to be done first",
		"rewrites":         "rewrote commits",
	} {
		t.Run(ends, func(t *testing.T) {
			t.Parallel()
			r := newReviewed(t, 1, "must fix")
			contains(t, r.handedOver(r.mustFail("leaves "+ends)), says, addReady)

			// No fix round follows the review of a repair for full_checks.
			r = newReviewed(t, 1, "nothing")
			contains(t, r.handedOver(r.mustFail("leaves full, "+ends)), says, addReady)

			r = newReviewed(t, 1, "must fix")
			contains(t, r.mustRun("leaves good, "+ends, "12"), "The fix is dropped")
			if got := r.hub.git(r.hub.repo, "log", "-1", "--format=%s", r.hub.openPulls()[0].Head); got != "build 1" {
				t.Errorf("the pull request ends with %q", got)
			}
			if got := r.hub.issue(); !slices.Equal(got.labels, []string{"bug"}) || len(got.blockedBy) > 0 {
				t.Errorf("the issue has the labels %q and is blocked by %v", got.labels, got.blockedBy)
			}
			if got := r.hub.commentsOn(12); len(got) > 0 {
				t.Errorf("the issue has the comments %q", got)
			}
			contains(t, r.unfinished(), "There is no unfinished work")
		})
	}
}

func TestRunHandsOverAfterTwoCrashesInAFixRound(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "must fix")
	out := r.mustFail("leaves good, crash, crash")
	contains(t, r.handedOver(out), "gave up -->", "failed twice", "is kept on the server", addReady)
	lacks(t, out, "The fix is dropped")
}

// What doesn't lie in the issue leaves it as it is.
func TestRunLeavesTheIssueAloneWhenTheJobIsBroken(t *testing.T) {
	t.Parallel()
	for name, prepare := range map[string]func(r runnable){
		"the base branch fails":     func(r runnable) { r.setChecks([]string{"false"}, nil) },
		"the unit is open":          func(r runnable) { r.env[slices.Index(r.env, "STANDIN_UNIT=holds")] = "STANDIN_UNIT=plain process" },
		"GitHub refuses the push":   func(r runnable) { r.hub.refusePushes() },
		"the stand-in session asks": func(r runnable) { r.env[slices.Index(r.env, "STANDIN_SYSTEMD=259")] = "STANDIN_CLAUDE_STANDIN=asks" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			prepare(r)
			out := r.mustFail("builds")
			r.nothingPublished()
			if changed := r.hub.changed(); len(changed) > 0 {
				t.Errorf("cook changed the issue: %q\n%s", changed, out)
			}
		})
	}
}

func (r runnable) unfinished() string {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), filepath.Join(r.madeUpServer.dir, "bin", "cook"), "unfinished")
	cmd.Dir, cmd.Env = r.dir, r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("cook unfinished: %v\n%s", err, out)
	}
	return string(out)
}

// unfinishedCommands returns the commands that cook unfinished prints.
func (r runnable) unfinishedCommands(want int) []string {
	r.t.Helper()
	list := r.unfinished()
	var commands []string
	for line := range strings.Lines(list) {
		if command, ok := strings.CutPrefix(line, "  git fetch "); ok {
			commands = append(commands, "git fetch "+command)
		}
	}
	if len(commands) != want {
		r.t.Fatalf("the list has %d commands, want %d:\n%s", len(commands), want, list)
	}
	return commands
}

// fetchUnfinished runs them in the clone.
func (r runnable) fetchUnfinished(want int) {
	r.t.Helper()
	for _, command := range r.unfinishedCommands(want) {
		cmd := exec.CommandContext(r.t.Context(), "sh", "-c", command)
		cmd.Dir, cmd.Env = r.dir, r.env
		if out, err := cmd.CombinedOutput(); err != nil {
			r.t.Errorf("%s: %v\n%s", command, err, out)
		}
	}
}

func TestUnfinishedWorkIsListed(t *testing.T) {
	t.Parallel()
	r := newChecked(t, []string{fast}, nil)
	contains(t, r.unfinished(), "There is no unfinished work of owner/repo.")
	r.mustRun("builds and leaves a change", "12") // it has a pull request
	contains(t, r.unfinished(), "There is no unfinished work of owner/repo.")

	r.hub.closePulls()
	r.setClock(startOfTests.Add(time.Hour))
	r.mustFail("leaves fast, fast, fast (left)")
	r.setClock(startOfTests.Add(2 * time.Hour))
	r.mustFail("crashes") // twice, so there are two bundles

	// A run that is going has work too, and isn't in the list until it is killed.
	r.setClock(startOfTests.Add(3 * time.Hour))
	going := r.start("leaves hang", "12")
	if err := going.Start(); err != nil {
		t.Fatal(err)
	}
	r.waitFor("hanging")
	r.unfinishedCommands(3)
	r.signal(12, syscall.SIGKILL)
	_ = going.Wait()
	r.fetchUnfinished(4)
	const first, second = "unfinished/12-20261227T130000Z", "unfinished/12-20261227T140000Z"
	got := strings.Fields(r.hub.git(r.dir, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/unfinished"))
	want := []string{first + "/unfinished", first + "/work", second + "-first-try/work", second + "/work", "unfinished/12-20261227T150000Z/work"}
	if !slices.Equal(got, want) {
		t.Errorf("the branches are %q, want %q", got, want)
	}
	if state := r.hub.git(r.dir, "show", first+"/unfinished:state"); state != "left" {
		t.Errorf("what was never committed is %q", state)
	}
}

func TestDroppedFixIsListed(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "must fix")
	r.hub.whenLooked(func(look int, issue *fakeIssue) { issue.closed = look == 2 }) // before it publishes
	contains(t, r.mustFail("leaves good, fast, fast, fast (left)"), "The fix is dropped", "issue 12 was closed")
	r.nothingPublished()
	r.fetchUnfinished(2)
	const name = "unfinished/12-20261227T120000Z"
	got := strings.Fields(r.hub.git(r.dir, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads/unfinished"))
	if want := []string{name + "-dropped-fix/unfinished", name + "-dropped-fix/work", name + "/work"}; !slices.Equal(got, want) {
		t.Errorf("the branches are %q, want %q", got, want)
	}
	for branch, want := range map[string]string{name + "-dropped-fix/work": "build 4", name + "/work": "build 1"} {
		if got := r.hub.git(r.dir, "log", "-1", "--format=%s", branch); got != want {
			t.Errorf("%s ends with %q, want %q", branch, got, want)
		}
	}
}
