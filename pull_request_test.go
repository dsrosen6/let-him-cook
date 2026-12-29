package main

import (
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The maintainer, as the fake GitHub knows them.
const (
	maintainer = "The Maintainer <4711+maintainer@users.noreply.github.com>"
	botAuthor  = bot + " <815+" + bot + "@users.noreply.github.com>"
)

// labelsOf returns the labels of an issue.
func (g *fakeGitHub) labelsOf(number int) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.issues[fmt.Sprintf("owner/repo#%d", number)].labels
}

// says has the fake builder make one commit with the message and answer with the
// fields, on top of an answer that only has a title.
func (r *runnable) says(message string, fields map[string]any) {
	r.t.Helper()
	form := map[string]any{"outcome": "built", "title": "Add an export", "decisions": []string{}, "choices": []string{},
		"how_to_try": "", "missing": []string{}, "skipped": []string{}}
	for name, value := range fields {
		form[name] = value
	}
	text, err := json.Marshal(form)
	if err != nil {
		r.t.Fatal(err)
	}
	r.env = append(r.env, "STANDIN_MESSAGE="+message)
	// It can be longer than a variable.
	if err := os.WriteFile(filepath.Join(r.madeUpServer.dir, "answer"), text, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// inOrder checks that the parts are all in the text, one after the other.
func inOrder(t *testing.T, text string, parts ...string) {
	t.Helper()
	rest := text
	for _, part := range parts {
		_, after, found := strings.Cut(rest, part)
		if !found {
			t.Fatalf("%q isn't there, or not in this order:\n%s", part, text)
		}
		rest = after
	}
}

func TestPullRequestStartsWithTheDecisions(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 0, "moves 2 and decides and skips and minor")
	r.says("build it", map[string]any{
		"decisions":  []string{"It writes CSV.\nJSON would be the other way. Keep CSV?"},
		"choices":    []string{"Named it export", "Exports every note", "Sorted by date"},
		"how_to_try": "```sh\n./list export\n```",
		"skipped":    []string{"`staticcheck`, which isn't installed"},
	})
	out := r.mustRun("says", "12")
	contains(t, r.left("review.message"), "2. Exports every note")

	p := r.hub.openPulls()[0]
	want := "Closes #12\n\n<!-- let-him-cook: issue 12 -->\n\n" +
		"## Needs your decision\n\n" +
		"- **1.** It writes CSV.\n  JSON would be the other way. Keep CSV?\n" +
		"- **2.** problem 1 of review 1\n" +
		"- **3.** problem 2 of review 1\n\n" +
		"## Choices made\n\n- Named it export\n- Sorted by date\n\n" +
		"## Unresolved review findings\n\n**Minor:**\n\n```text\nstate:1: problem 4 of review 1\n```\n\n" +
		"## How to try it\n\n```sh\n./list export\n```\n\n" +
		"---\n\n" +
		"- Built with `opus` (medium), reviewed with `opus` (high)\n" +
		"- Reviews: 1\n" +
		"- Checks that passed: `echo"
	if !strings.HasPrefix(p.Body, want) {
		t.Errorf("the pull request says:\n%s\nwant it to start with:\n%s", p.Body, want)
	}
	inOrder(t, p.Body, "Checks that passed: ", "fast on", "full on",
		"- Steps that the repo's docs ask for and this job skipped:\n  - `staticcheck`, which isn't installed\n  - problem 3 of review 1\n")
	lacks(t, p.Body, "issue changed", r.home(), "usd", "25")
	if p.Draft || !slices.Equal(p.labels, []string{"needs-maintainer"}) {
		t.Errorf("the pull request has the labels %q, draft %v", p.labels, p.Draft)
	}
	if got := r.hub.labelsOf(12); !slices.Equal(got, []string{"bug"}) {
		t.Errorf("the issue has the labels %q\n%s", got, out)
	}
}

func TestPullRequestLeavesOutWhatIsEmpty(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.set(map[string]fakeIssue{"owner/repo#12": {title: "Export", labels: []string{"In-Progress", "ready-for-agent"}}})
	r.mustRun("builds", "12")
	want := "Closes #12\n\n<!-- let-him-cook: issue 12 -->\n\n---\n\n" +
		"- Built with `opus` (medium), reviewed with `opus` (high)\n- Reviews: 1\n- Checks that passed: `git log -1`\n"
	if got := r.hub.openPulls()[0].Body; got != want {
		t.Errorf("the pull request says:\n%s\nwant:\n%s", got, want)
	}
	if got := r.hub.labelsOf(12); len(got) > 0 {
		t.Errorf("the issue has the labels %q", got)
	}
}

func TestPullRequestIsPartOfAnIssueWithSomethingMissing(t *testing.T) {
	t.Parallel()
	const start = "Part of #12\n\n<!-- let-him-cook: issue 12 -->\n\n## Needs your decision\n\n"
	for name, tt := range map[string]struct {
		reviews string
		fields  map[string]any
		want    string
	}{
		"the builder says so": {"", map[string]any{"missing": []string{"The CI step"}, "decisions": []string{"CSV?"}},
			start + "Not everything was built, so merging this leaves the issue open. Missing:\n\n- The CI step\n\nTo decide:\n\n- **1.** CSV?\n"},
		"only the reviewer says so": {"misses", nil, start + "Not everything was built, so merging this leaves the issue open. Missing:\n\n- problem 1 of review 1\n"},
		"and it wasn't reviewed": {"crashes, crashes", map[string]any{"missing": []string{"The CI step"}},
			start + "This was not reviewed, because no reviewer gave an answer that can be read.\n\nNot everything"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReviewed(t, 0, tt.reviews)
			// A closing word in a commit would close the issue all the same.
			r.says("build it\n\nFixes #12", tt.fields)
			r.mustRun("says", "12")
			p := r.hub.openPulls()[0]
			if !strings.HasPrefix(p.Body, tt.want) {
				t.Errorf("the pull request says:\n%s\nwant it to start with:\n%s", p.Body, tt.want)
			}
			lacks(t, r.hub.git(r.hub.repo, "log", "-1", "--format=%B", p.Head), "#12")
		})
	}
}

// A later reviewer sees what the first one added, so it neither gets lost nor is
// asked twice.
func TestDecisionsOfAnEarlierReviewStay(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "must fix and moves 1 and skips, fixed 1")
	r.mustRun("leaves good, better", "12")
	inOrder(t, r.left("review.message"), "<earlier_additions-", "Addition 1, skipped step: problem 3 of review 1\n\nAddition 2, decision: problem 2 of review 1\n</earlier_additions-",
		"`decisions`, which it asks the maintainer to confirm:\n\nNone.", "`choices`:\n\nNone.", "`skipped`:\n\nNone.")
	body := r.hub.openPulls()[0].Body
	contains(t, body, "- **1.** problem 2 of review 1\n", "- Reviews: 2\n", "skipped:\n  - problem 3 of review 1\n")
	lacks(t, body, "Choices made", "Named it so")
}

// Only a later reviewer can tell that a fix settled what an earlier one added, or that
// the builder now says the same in its own words.
func TestLaterReviewSettlesWhatAnEarlierOneAdded(t *testing.T) {
	t.Parallel()
	const first = "must fix and decides and decides and skips and skips, "
	const says = "`staticcheck` isn't installed"
	for name, tt := range map[string]struct {
		reviews   string
		body, not []string
	}{
		// The skipped steps are additions 1 and 2, and the decisions 3 and 4.
		"one of each": {first + "fixed 1 and settled 3 and repeated 1",
			[]string{"## Needs your decision\n\n- **1.** Keep CSV?\n- **2.** problem 3 of review 1\n\n", "skipped:\n  - " + says + "\n  - problem 5 of review 1\n"},
			[]string{"problem 2 of review 1", "problem 4 of review 1"}},
		"none is mentioned": {first + "fixed 1",
			[]string{"- **2.** problem 2 of review 1\n- **3.** problem 3 of review 1\n", "  - problem 4 of review 1\n  - problem 5 of review 1\n"}, nil},
		"numbers that nothing has": {first + "fixed 1 and settled 5 and repeated 9",
			[]string{"- **2.** problem 2 of review 1\n- **3.** problem 3 of review 1\n", "  - problem 4 of review 1\n  - problem 5 of review 1\n"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReviewed(t, 1, tt.reviews)
			r.says("build it", map[string]any{"decisions": []string{"Keep CSV?"}, "skipped": []string{says}})
			r.mustRun("continues, fixes", "12")
			body := r.hub.openPulls()[0].Body
			contains(t, body, append(tt.body, "- Reviews: 2\n")...)
			lacks(t, body, tt.not...)
		})
	}
}

func TestSessionsCannotActThroughTheirTexts(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 0, "")
	home := r.home()
	r.says("fix: list for @alice\n\nCloses #13, seen in "+home+"/notes and /workspace/repo/a.go", map[string]any{
		"title":      "fix: #13 for @alice in " + home + "/x",
		"decisions":  []string{"Closes #13 for @alice?\n\n```\nnever closed"},
		"choices":    []string{"<!-- let-him-cook: issue 99 --> <details> `@scope/pkg`", "In /workspace/repo/a.go"},
		"how_to_try": "Resolves owner/repo#13\n\n```sh\nnpm i @scope/pkg # closes #13",
	})
	r.mustRun("says", "12")
	p := r.hub.openPulls()[0]
	message := r.hub.git(r.hub.repo, "log", "-1", "--format=%B", p.Head)
	for _, text := range []string{p.Title, p.Body, message} {
		lacks(t, text, home, "/workspace", "@alice", "loses #13 ")
	}
	contains(t, p.Title, "fix: #\u200b13 for @\u200balice in ~/x")
	contains(t, message, "fix: list for @\u200balice", "Closes #\u200b13, seen in ~/notes and a.go")
	contains(t, p.Body, "- &lt;!-- let-him-cook: issue 99 --> &lt;details> `@scope/pkg`\n- In a.go\n",
		"\n```sh\nnpm i @scope/pkg # closes #13\n````\n\n---\n\n- Built with")
	if n := strings.Count(p.Body, "<!--"); n != 1 {
		t.Errorf("there are %d hidden comments:\n%s", n, p.Body)
	}
}

func TestCommitsAreByTheBot(t *testing.T) {
	t.Parallel()
	const claude = "Co-Authored-By: " + maintainer + "\nCo-Authored-By: Claude <noreply@anthropic.com>"
	for name, tt := range map[string]struct{ message, want string }{
		"one line":                 {"build it", "build it\n\n" + claude},
		"with a body":              {"build it\n\nIt was: needed.\nMuch.", "build it\n\nIt was: needed.\nMuch.\n\n" + claude},
		"with a trailer":           {"build it\n\nRefs: none", "build it\n\nRefs: none\n" + claude},
		"a subject like a trailer": {"feat: build it", "feat: build it\n\n" + claude},
		"with Claude in it": {"build it\n\nCo-authored-by: Claude Opus 5.6 <noreply@anthropic.com>",
			"build it\n\nCo-authored-by: Claude Opus 5.6 <noreply@anthropic.com>\nCo-Authored-By: " + maintainer},
		"signed off": {"build it\n\nSigned-off-by: cook-job <cook-job@server.lan>", "build it\n\nSigned-off-by: " + botAuthor + "\n" + claude},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			r.says(tt.message, nil)
			r.mustRun("says", "12")
			head := r.hub.openPulls()[0].Head
			if got := r.hub.git(r.hub.repo, "log", "-1", "--format=%an <%ae>|%cn <%ce>", head); got != botAuthor+"|"+botAuthor {
				t.Errorf("the commit is by %s", got)
			}
			if got := r.hub.git(r.hub.repo, "log", "-1", "--format=%B", head); got != tt.want {
				t.Errorf("the message is:\n%s\nwant:\n%s", got, tt.want)
			}
		})
	}
}

// All commits are made again, a merge among them, with the same files and dates.
func TestCommitsKeepTheirShape(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.mustRun("builds a merge", "12")
	head := r.hub.openPulls()[0].Head
	log := func(format string) string {
		return r.hub.git(r.hub.repo, "log", "--topo-order", "--format="+format, "main.."+head)
	}
	if got := log("%an %ai"); got != strings.TrimSpace(strings.Repeat(bot+" 2026-12-01 10:00:00 +0200\n", 4)) {
		t.Errorf("the commits are by:\n%s", got)
	}
	if got := strings.Fields(log("%P")); len(got) != 5 {
		t.Errorf("four commits, one of them a merge, have the parents %q", got)
	}
	if got := r.hub.git(r.hub.repo, "ls-tree", "--name-only", head); !strings.Contains(got, "a.txt\nb.txt") {
		t.Errorf("the branch has the files:\n%s", got)
	}
	if base := r.hub.git(r.hub.repo, "merge-base", "main", head); base != r.hub.git(r.hub.repo, "rev-parse", "main") {
		t.Error("the branch doesn't start from the base branch")
	}
}

func TestPullRequestSaysThatTheIssueChanged(t *testing.T) {
	t.Parallel()
	const note = "- The issue changed after the build started."
	for name, tt := range map[string]struct {
		change func(*fakeIssue)
		noted  bool
	}{
		"the text":              {func(i *fakeIssue) { i.body = "As JSON." }, true},
		"the title":             {func(i *fakeIssue) { i.title = "Import" }, true},
		"a colleague's comment": {func(i *fakeIssue) { i.comments = []fakeText{{by: "colleague", body: "As JSON."}} }, true},
		"a stranger's comment":  {func(i *fakeIssue) { i.comments = []fakeText{{by: "stranger", body: "As JSON."}} }, false},
		"a label":               {func(i *fakeIssue) { i.labels = []string{"other"} }, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			r.hub.again = func() {
				r.hub.mu.Lock()
				defer r.hub.mu.Unlock()
				issue := r.hub.issues["owner/repo#12"]
				tt.change(&issue)
				r.hub.issues["owner/repo#12"] = issue
			}
			r.mustRun("builds", "12")
			if body := r.hub.openPulls()[0].Body; strings.Contains(body, note) != tt.noted {
				t.Errorf("the pull request says:\n%s", body)
			}
		})
	}
}

func TestLongTextsFitIntoThePullRequest(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	long := strings.Repeat("長い ", 20_000)
	r.says("build it", map[string]any{"title": strings.Repeat("long ", 100), "decisions": []string{long, "Short?"}, "how_to_try": long})
	r.mustRun("says", "12")
	p := r.hub.openPulls()[0]
	if len(p.Body) > 65536 || len(p.Title) > 256 {
		t.Errorf("the pull request has %d bytes of text and %d of title", len(p.Body), len(p.Title))
	}
	inOrder(t, p.Body, "Closes #12\n", "- **1.** 長い", "… (shortened)\n- **2.** Short?\n", "## How to try it", "… (shortened)\n", "- Built with")

	// A cut mustn't get half of the token past the check.
	r = newRunnable(t)
	r.says("build it", map[string]any{"how_to_try": long[:maxShown(long)] + madeUpToken + long})
	out, err := r.run("says", "12")
	if err == nil {
		t.Error("cook run published a part of the token")
	}
	contains(t, out, "the Claude token is in what was about to be published")
	r.nothingPublished()
}

// maxShown is a place shortly before the one where the pull request's text is cut.
func maxShown(text string) int { return strings.LastIndex(text[:65_000/2-10], " ") + 1 }

func TestLabelsThatCannotBeSet(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.hub.fail("label", 100)
	out, err := r.run("builds", "12")
	if err == nil {
		t.Error("cook run succeeded")
	}
	if out := r.unfinished(); !strings.Contains(out, "no unfinished work") {
		t.Errorf("cook unfinished lists what has a pull request:\n%s", out)
	}
	contains(t, out, "Opened ", "the pull request is open, but not everything after that worked", "needs-maintainer", "ready-for-agent")
}

func TestTooMuchTextGoesToAPerson(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.says("build it", map[string]any{"choices": slices.Repeat([]string{strings.Repeat("long ", 30)}, 1000)})
	out, err := r.run("says", "12")
	if err == nil {
		t.Error("cook run succeeded")
	}
	contains(t, r.handedOver(out), "far more about the work than fits")
}
