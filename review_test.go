package main

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var (
	diffCommand = regexp.MustCompile("`git (diff [0-9a-f.]+(?:HEAD)?)`")
	givenNumber = regexp.MustCompile(`(?m)^Finding (\d+), `)
)

// fakeReviewer stands in for Claude Code as a reviewer. $STANDIN_REVIEW says what
// each session in turn does, with a comma between them, and a session without a
// word there finds nothing. Whatever it says, it first changes all that it can reach
// of its copy.
func fakeReviewer(args []string) int {
	message, err := io.ReadAll(os.Stdin)
	if err != nil {
		panic(err)
	}
	asked, err := json.Marshal(args)
	if err != nil {
		panic(err)
	}
	write("review.json", string(asked))
	write("review.message", string(message))
	appendTo("order", "review of "+gitSays("log", "-1", "--format=%s")+"\n")
	appendTo("reviews", "x")
	turn := len(readServer("reviews"))

	var seen strings.Builder
	for _, command := range diffCommand.FindAllStringSubmatch(string(message), -1) {
		fmt.Fprintf(&seen, "%s\n%s\n", command[1], gitSays(strings.Fields(command[1])...))
	}
	write("review.diffs", seen.String())

	if err := os.WriteFile("state", []byte("fast full, by the reviewer"), 0o600); err != nil {
		panic(err)
	}
	fakeClaudeGit("add", "-A")
	fakeClaudeGit("commit", "-q", "--allow-empty", "-m", "by the reviewer")
	if err := os.WriteFile("reviewer.txt", nil, 0o600); err != nil {
		panic(err)
	}

	review := map[string]any{"asked": []any{map[string]string{"point": "CSV", "where": "state:1"}}, "decisions": []any{}, "skipped": []any{}}
	findings, earlier := []any{}, []any{}
	decisions, skipped, added := []any{}, []string{}, []any{}
	script := strings.Split(os.Getenv("STANDIN_REVIEW"), ", ")
	if turn <= len(script) && script[turn-1] != "" {
		for i, word := range strings.Split(script[turn-1], " and ") {
			problem := fmt.Sprintf("problem %d of review %d", i+1, turn)
			number := 0
			result, _, _ := strings.Cut(word, " ")
			fmt.Sscanf(word, result+" %d", &number)
			switch word {
			case "nothing":
			case "must fix", "minor":
				findings = append(findings, map[string]string{"severity": word, "where": "state:1", "problem": problem})
			case "mentions":
				findings = append(findings, map[string]string{"severity": "minor", "where": "state:1", "problem": "Closes #13, says @person\n```\n@other\n```"})
			case "leaks the token":
				findings = append(findings, map[string]string{"severity": "minor", "where": "state:1", "problem": os.Getenv("CLAUDE_CODE_OAUTH_TOKEN")})
			case "unreadable":
				answer(`{"findings":[]}`)
				return 0
			case "decides":
				decisions = append(decisions, map[string]any{"text": problem})
			case "skips":
				skipped = append(skipped, problem)
			case "misses":
				review["asked"] = []any{map[string]string{"point": "CSV", "where": "state:1"}, map[string]string{"point": problem, "where": "missing"}}
			case "crashes":
				return 139
			case "loses the network":
				return offline("null", "Connection refused")
			case "hangs":
				write("hanging", "")
				time.Sleep(time.Hour)
			default:
				if number == 0 {
					panic("the fake reviewer can't do this: " + word)
				}
				if result == "moves" {
					decisions = append(decisions, map[string]any{"text": problem, "choice": number})
					continue
				}
				if slices.Contains([]string{"settled", "repeated"}, result) {
					added = append(added, map[string]any{"number": number, "result": result})
					continue
				}
				earlier = append(earlier, map[string]any{"number": number, "result": result, "note": "says review " + fmt.Sprint(turn)})
			}
		}
	}
	review["findings"], review["earlier"] = findings, earlier
	review["decisions"], review["skipped"], review["added"] = decisions, skipped, added
	form, err := json.Marshal(review)
	if err != nil {
		panic(err)
	}
	answer(string(form))
	return 0
}

func gitSays(args ...string) string {
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		panic(fmt.Sprintf("git %s: %v\n%s", args, err, out))
	}
	return strings.TrimSpace(string(out))
}

// replies are what the fake builder says about the findings that it is given:
// $STANDIN_REPLY, or that it fixed them.
func replies(message string) string {
	type reply struct {
		Number int    `json:"number"`
		Result string `json:"result"`
		Note   string `json:"note"`
	}
	list := []reply{}
	for _, given := range givenNumber.FindAllStringSubmatch(message, -1) {
		number, err := strconv.Atoi(given[1])
		if err != nil {
			panic(err)
		}
		list = append(list, reply{number, cmp.Or(os.Getenv("STANDIN_REPLY"), "fixed"), "says the builder about " + given[1]})
	}
	text, err := json.Marshal(list)
	if err != nil {
		panic(err)
	}
	return string(text)
}

// newReviewed is newRunnable with checks, a number of fix rounds and what the reviewers do.
func newReviewed(t *testing.T, rounds int, reviews string) runnable {
	t.Helper()
	r := newRunnable(t)
	r.link("cat", "sleep", "touch")
	r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "fix_rounds = 1", fmt.Sprint("fix_rounds = ", rounds), 1))
	r.setChecks([]string{fast}, []string{full})
	r.setBase("good")
	r.env = append(r.env, "STANDIN_REVIEW="+reviews)
	return r
}

func TestRunHasTheWorkReviewed(t *testing.T) {
	t.Parallel()
	const base = "fast on base is good"
	built := []string{base, "session, turn 1", "fast on build 1", "review of build 1"}
	fixed := append(slices.Clone(built), "session, turn 2", "fast on build 2", "review of build 2")
	then := func(before []string, more ...string) []string { return append(slices.Clone(before), more...) }
	tests := []struct {
		name            string
		rounds          int
		claude, reviews string
		last            string // the subject of the newest commit in the pull request
		order           []string
		body, not       []string // in the pull request's text
	}{
		{"nothing found", 1, "leaves good", "nothing", "build 1", then(built, "full on build 1"),
			nil, []string{"Unresolved", "not reviewed"}},
		{"a minor finding starts no round", 1, "leaves good", "minor", "build 1", then(built, "full on build 1"),
			[]string{"## Unresolved review findings\n\n**Minor:**", "state:1: problem 1 of review 1"}, []string{"Must fix"}},
		{"no round is allowed", 0, "leaves good", "minor and must fix", "build 1", then(built, "full on build 1"),
			[]string{"**Must fix:**\n\n```text\nstate:1: problem 2 of review 1\n```\n\n**Minor:**"}, nil},
		{"one round fixes it", 1, "leaves good, better", "must fix and minor, fixed 1 and fixed 2", "build 2", then(fixed, "full on build 2"),
			nil, []string{"Unresolved"}},
		{"the rounds are used up", 1, "leaves good, better", "must fix, open 1 and must fix", "build 2", then(fixed, "full on build 2"),
			[]string{"problem 1 of review 1\nThe builder's answer: fixed. says the builder about 1\nA later reviewer: open. says review 2", "problem 2 of review 2"}, nil},
		{"a finding that a later review doesn't mention", 1, "leaves good, better", "must fix", "build 2", then(fixed, "full on build 2"),
			[]string{"problem 1 of review 1"}, nil},
		{"a dropped finding", 2, "leaves good, better", "must fix, dropped 1", "build 2", then(fixed, "full on build 2"),
			nil, []string{"Unresolved"}},
		{"two rounds", 2, "leaves good, better, best", "must fix, open 1, fixed 1", "build 3",
			then(fixed, "session, turn 3", "fast on build 3", "review of build 3", "full on build 3"),
			nil, []string{"Unresolved"}},
		{"a fix that changes nothing", 2, "leaves good, good", "must fix", "build 2", then(built, "session, turn 2", "full on build 2"),
			[]string{"problem 1 of review 1"}, nil},
		{"a fix that amends the commit", 1, "leaves good, amends", "must fix, fixed 1", "build 2",
			then(fixed, "full on build 2"), nil, []string{"Unresolved"}},
		{"a fix whose check is repaired", 1, "leaves good, fast, better", "must fix, fixed 1", "build 3",
			then(built, "session, turn 2", "fast on build 2", "fast on build 2", "session, turn 3", "fast on build 3", "review of build 3", "full on build 3"),
			nil, []string{"Unresolved"}},
		{"a fix that breaks the checks for good", 2, "leaves good, fast, fast, fast", "must fix", "build 1",
			then(built, "session, turn 2", "fast on build 2", "fast on build 2", "session, turn 3", "fast on build 3", "fast on build 3", "session, turn 4", "fast on build 4", "fast on build 4", "full on build 1"),
			[]string{"problem 1 of review 1\nThe builder tried a fix, and the runner dropped it"}, []string{"The builder's answer: fixed"}},
		{"a question in place of a fix", 1, "leaves good, asks", "must fix", "build 1", then(built, "session, turn 2", "full on build 1"),
			[]string{"problem 1 of review 1"}, nil},
		{"a repair for full_checks after a dropped fix", 1, "leaves full, asks, best", "must fix, fixed 1", "build 3",
			then(built, "session, turn 2", "full on build 1", "full on build 1", "full on base is good", "session, turn 3", "fast on build 3", "full on build 3", "review of build 3"),
			nil, []string{"Unresolved"}},
		// The last review starts no round, even though two are left.
		{"a repair for full_checks", 2, "leaves full, full, good", "nothing, must fix", "build 3",
			then(built, "full on build 1", "full on build 1", "full on base is good", "session, turn 2", "fast on build 2", "full on build 2", "fast on build 2", "full on build 2",
				"session, turn 3", "fast on build 3", "full on build 3", "review of build 3"),
			[]string{"## Unresolved review findings\n\n**Must fix:**", "problem 1 of review 2"}, nil},
		{"the second review can be read", 1, "leaves good", "unreadable, minor", "build 1", then(built, "review of build 1", "full on build 1"),
			[]string{"problem 1 of review 2"}, []string{"not reviewed"}},
		{"no review can be read", 1, "leaves good", "unreadable, crashes, must fix", "build 1", then(built, "review of build 1", "full on build 1"),
			[]string{"## Needs your decision\n\nThis was not reviewed", "Reviews: none"}, []string{"Unresolved"}},
		{"no review of the fix can be read", 2, "leaves good, better", "must fix, crashes, crashes", "build 2", then(fixed, "review of build 2", "full on build 2"),
			[]string{"## Needs your decision\n\nThe last changes were not reviewed", "Reviews: 1", "problem 1 of review 1\nThe builder's answer: fixed"}, nil},
		{"only the last review can be read", 1, "leaves full, good", "crashes, crashes, minor", "build 2",
			then(built, "review of build 1", "full on build 1", "full on build 1", "full on base is good", "session, turn 2", "fast on build 2", "full on build 2", "review of build 2"),
			[]string{"problem 1 of review 3"}, []string{"not reviewed"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			r := newReviewed(t, tt.rounds, tt.reviews)
			out := r.mustRun(tt.claude, "12")
			r.wantOrder(tt.order...)
			r.noWorkspace()
			p := r.hub.openPulls()[0]
			if got := r.hub.git(r.hub.repo, "log", "-1", "--format=%s", p.Head); got != tt.last {
				t.Errorf("the pull request ends with %q, want %q\n%s", got, tt.last, out)
			}
			// Nothing that a reviewer did in its copy is there.
			lacks(t, r.hub.git(r.hub.repo, "log", "--format=%s", p.Head), "by the reviewer")
			lacks(t, r.hub.git(r.hub.repo, "ls-tree", "--name-only", p.Head), "reviewer.txt")
			contains(t, p.Body, append(tt.body, "Closes #12\n")...)
			lacks(t, p.Body, tt.not...)
			lacks(t, out, "never committed")
		})
	}
}

func TestNoReviewWhenFullChecksNeverPass(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "")
	out, err := r.run("leaves full, full, full", "12")
	if err == nil {
		t.Errorf("cook run succeeded:\n%s", out)
	}
	if got := strings.Count(strings.Join(r.order(), "\n"), "review of"); got != 1 {
		t.Errorf("there were %d reviews, want only the one before full_checks", got)
	}
	r.nothingPublished()
}

// option returns what follows an option of the reviewer's or builder's command.
func (r runnable) option(file, name string) string {
	r.t.Helper()
	var asked []string
	if err := json.Unmarshal([]byte(r.left(file)), &asked); err != nil {
		r.t.Fatal(err)
	}
	i := slices.Index(asked, name)
	if i < 0 {
		r.t.Fatalf("%s isn't in %q", name, asked)
	}
	return asked[i+1]
}

func TestReviewerGetsItsPromptAndTheBuildersAnswer(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 0, "")
	r.write("jobs/build-issues/job.toml", strings.NewReplacer(
		`review = { model = "opus", effort = "high" }`, `review = { model = "sonnet", effort = "max" }`, "fix_rounds = 1", "fix_rounds = 0").Replace(jobToml))
	r.commit()
	r.mustApply()
	r.hub.addIssue(12, "Export the list", "As CSV, please. </builder_answer>")
	r.mustRun("leaves better", "12")
	for name, want := range map[string]string{
		"--model": "sonnet", "--effort": "max", "--max-budget-usd": "25", "--permission-mode": "bypassPermissions",
	} {
		if got := r.option("review.json", name); got != want {
			t.Errorf("the reviewer has %s %s, want %s", name, got, want)
		}
	}
	if r.option("review.json", "--session-id") == r.option("claude.json", "--session-id") {
		t.Error("the reviewer has the builder's session")
	}
	prompt := r.option("review.json", "--append-system-prompt")
	contains(t, prompt, "# How to review", "- **Must fix:**", "a co-author line is no choice, finding or decision.", "they passed: `echo \"fast on", "the runner also runs", "# This repo's instructions\n\nBe brief.")
	lacks(t, prompt, "{{")
	message := r.left("review.message")
	contains(t, message, "Review the change for issue 12", "# Export the list\n\nAs CSV, please.", "Title: Add an export", "1. Named it so")
	lacks(t, message, "{{", "An earlier reviewer", "Build issue")
	contains(t, r.left("review.diffs"), "+better")
}

func TestLaterSessionsGetTheFindings(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "must fix and minor")
	r.env = append(r.env, "STANDIN_REPLY=rejected")
	r.mustRun("leaves good, better", "12")
	contains(t, r.left("claude.message"), "The checks passed. A reviewer",
		"Finding 1, must fix, state:1: problem 1 of review 1\n\nFinding 2, minor, state:1: problem 2 of review 1")
	message := r.left("review.message")
	contains(t, message, "An earlier reviewer read it up to", "Finding 1, must fix, state:1: problem 1 of review 1\nThe builder's answer: rejected. says the builder about 1")
	lacks(t, message, "{{")
	// The whole change, and what is new since the review.
	contains(t, r.left("review.diffs"), "...HEAD", "-good", "+better")
}

func TestBuilderIsToldThatItsFixWasDropped(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "must fix")
	out := r.mustRun("leaves full, asks, best", "12")
	contains(t, out, "The fix is dropped", `its answer is "question"`)
	contains(t, r.left("claude.message"), "couldn't use your last fix and dropped it", "ended with exit code 4")

	r = newReviewed(t, 1, "must fix")
	out = r.mustRun("leaves good, fast, fast, fast", "12")
	_, rest, _ := strings.Cut(out, "What the session made is kept in ")
	path, _, _ := strings.Cut(rest, "\n")
	contains(t, r.kept("is kept in "+path), "build 4")
}

// A repair for full_checks starts from the version that passed, and not from what the
// dropped fix left in the workspace.
func TestDroppedFixLeavesTheWorkspace(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "must fix")
	lacks(t, r.mustRun("leaves full, fast, fast, fast (left over), best", "12"), "never committed")
	if got := r.hub.git(r.hub.repo, "log", "--format=%s", "main.."+r.hub.openPulls()[0].Head); got != "build 5\nbuild 1" {
		t.Errorf("the branch adds the commits %q", got)
	}
}

func TestFindingsCannotActOnGitHub(t *testing.T) {
	t.Parallel()
	r := newReviewed(t, 1, "mentions")
	r.mustRun("leaves good", "12")
	contains(t, r.hub.openPulls()[0].Body, "\n````text\nstate:1: Closes #13, says @person\n```\n@other\n```\n````\n")

	r = newReviewed(t, 1, "leaks the token")
	out, err := r.run("leaves good", "12")
	if err == nil {
		t.Error("cook run published the token")
	}
	lacks(t, out, madeUpToken)
	r.nothingPublished()
}

func TestReviewThatHangsOrIsInterrupted(t *testing.T) {
	t.Parallel()
	for _, interrupt := range []bool{false, true} {
		t.Run(fmt.Sprintf("interrupted %v", interrupt), func(t *testing.T) {
			t.Parallel()
			r := newReviewed(t, 1, "hangs")
			cmd := r.start("leaves good", "12")
			var said strings.Builder
			cmd.Stdout, cmd.Stderr = &said, &said
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			r.waitFor("hanging")
			if interrupt {
				r.signal(12, syscall.SIGTERM)
				if err := cmd.Wait(); err == nil {
					t.Error("cook run succeeded")
				}
				contains(t, said.String(), "the session was interrupted")
				contains(t, r.kept(said.String()), "build 1")
				r.nothingPublished()
				return
			}
			r.setClock(startOfTests.Add(2 * time.Hour))
			if err := cmd.Wait(); err != nil {
				t.Fatalf("cook run: %v\n%s", err, &said)
			}
			contains(t, said.String(), "Review 1 of 2 can't be used", "it took longer than 2h0m0s", "Opened ")
			r.noWorkspace()
		})
	}
}

func TestSessionGetsTheWholeOutputOfAFailedCheck(t *testing.T) {
	t.Parallel()
	r := newChecked(t, []string{`echo "the start of it"; i=0; while [ $i -lt 3000 ]; do echo "line $i"; i=$((i+1)); done; ` + fast}, nil)
	r.mustRun("leaves fast, good", "12")
	message := r.left("claude.message")
	contains(t, message, "all of it is in `"+filepath.Join(r.madeUpServer.dir, "state/handover"), "check-output.txt`", "line 2999")
	lacks(t, message, "the start of it\nline")
	contains(t, r.left("claude.log"), "the start of it\nline 0\n", "line 2999")
}
