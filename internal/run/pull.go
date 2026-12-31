package run

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

const (
	// GitHub takes 65536 characters of text and 256 of title.
	maxBody  = 65_000
	maxTitle = 240
	// leastShown is how short a session's texts are cut before the run gives up on
	// making them fit.
	leastShown = 100
)

// pullText is what a pull request says. The texts of sessions are as they wrote them.
type pullText struct {
	issue       int
	answer      Answer
	decisions   []decision // the answer's too
	last        int        // the highest number that a decision ever had, if a tag has to say it
	missing     []string
	notReviewed string    // why, if the newest work wasn't
	open        []Finding // each problem is all that was said about it
	notes       []string  // the runner's own, below the line
}

// summary is what a pull request is to say about finished work, whatever else its text
// has already.
type summary struct {
	Issue       int       `json:"issue"`
	Answer      Answer    `json:"answer"` // with what the reviewers added
	Missing     []string  `json:"missing"`
	NotReviewed string    `json:"not_reviewed"`
	Open        []Finding `json:"open"` // each with all that was said about it as its problem
	Notes       []string  `json:"notes"`
	// Unread says that no session was shown the text that the pull request has.
	Unread bool `json:"unread"`
}

// summary puts together what the sessions said about the work.
func (r *reviews) summary(a Answer) summary {
	repo, reviewed := r.checks.repo, "none that can be read"
	if r.count > 0 {
		reviewed = strconv.Itoa(r.count)
	}
	model := func(m job.Model) string { return fmt.Sprintf("%s (%s)", prompt.Code(m.Name), m.Effort) }
	s := summary{
		Issue: r.request.issue.Number, Answer: r.merged(a), Missing: r.notBuilt(a),
		Notes: []string{
			fmt.Sprintf("Built with %s, reviewed with %s", model(r.job.Build), model(r.job.Review)),
			"Reviews: " + reviewed,
		},
		Unread: r.request.pull != nil && r.request.pull.textLeftOut,
	}
	for _, f := range slices.Concat(r.unread, r.open) {
		s.Open = append(s.Open, Finding{Severity: f.Severity, Problem: f.text()})
	}
	if r.missing {
		s.NotReviewed = "This was not reviewed"
		if r.seen != "" {
			s.NotReviewed = "The last changes were not reviewed"
		}
		s.NotReviewed += ", because no reviewer gave an answer that can be read."
	}
	if passed := slices.Concat(repo.Checks, repo.FullChecks); len(passed) > 0 {
		s.Notes = append(s.Notes, "Checks that passed: "+checkNames(passed))
	} else {
		s.Notes = append(s.Notes, noChecks)
	}
	if len(r.twoTries) > 0 {
		s.Notes = append(s.Notes, "Checks that needed two tries: "+checkNames(r.twoTries))
	}
	return s
}

// checkNames lists commands by their first lines.
func checkNames(commands []string) string {
	var names []string
	for _, command := range commands {
		first, rest, _ := strings.Cut(strings.TrimSpace(command), "\n")
		if rest != "" {
			first += " …"
		}
		names = append(names, prompt.Code(first))
	}
	return strings.Join(names, ", ")
}

// with adds what stays of the text that the pull request has now, and whether the issue
// changed.
func (s summary) with(was written, changed bool) pullText {
	p := pullText{issue: s.Issue, answer: s.Answer, missing: s.Missing, notReviewed: s.NotReviewed, open: s.Open, notes: s.Notes}
	if s.Unread {
		p.missing = slices.Concat(was.missing, p.missing)
		p.answer.Choices = slices.Concat(was.choices, p.answer.Choices)
	}
	p.decisions, p.last = was.left(s.Answer.Settled), was.last
	for i, text := range p.answer.Decisions {
		p.decisions = append(p.decisions, decision{number: was.last + i + 1, text: text})
		if p.last > 0 {
			p.last++
		}
	}
	if changed {
		p.notes = append(slices.Clone(p.notes), "The issue changed after the build started. This was built from the text before that.")
	}
	return p
}

const noChecks = "No checks ran, because the job has none."

// render writes the text, with each part from a session cut to so many bytes.
func (p pullText) render(most int) string {
	var b strings.Builder
	say := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }
	// The lines after the first are indented, so that they stay in the item.
	item := func(text string) string {
		return indented(shortened(strings.TrimSpace(text), most))
	}
	list := func(items []string) {
		for _, text := range items {
			say("- %s\n", item(text))
		}
	}

	if p.notReviewed != "" || len(p.missing)+len(p.decisions) > 0 {
		say(toDecide + "\n\n")
	}
	if p.notReviewed != "" {
		say("%s\n\n", p.notReviewed)
	}
	if len(p.missing) > 0 {
		say(someMissing + ", so merging this leaves the issue open. Missing:\n\n")
		list(p.missing)
		say("\n")
	}
	if len(p.decisions) > 0 {
		if len(p.missing) > 0 {
			say(andDecide + "\n\n") // or the two lists would be one
		}
		for _, d := range p.decisions {
			// GitHub would number a numbered list again once one is gone.
			say("- **%d.** %s\n", d.number, item(d.text))
		}
		say("\n")
	}
	if len(p.answer.Choices) > 0 {
		say(choices + "\n\n")
		list(p.answer.Choices)
		say("\n")
	}
	if len(p.open) > 0 {
		say(unresolved + "\n\n")
	}
	order := map[Severity]int{MustFix: 0, Minor: 1}
	for _, f := range slices.SortedStableFunc(slices.Values(p.open), func(a, b Finding) int {
		return cmp.Compare(order[a.Severity], order[b.Severity])
	}) {
		name := map[Severity]string{MustFix: "Must fix", Minor: "Minor"}[f.Severity]
		say("**%s:**\n\n%s\n\n", name, fenced(shortened(f.Problem, most)))
	}
	if try := strings.TrimSpace(p.answer.HowToTry); try != "" {
		say(howToTry+"\n\n%s\n\n", contained(shortened(try, most)))
	}
	say("---\n\n")
	for _, note := range p.notes {
		say("- %s\n", note)
	}
	if len(p.answer.Skipped) > 0 {
		say("- Steps that the repo's docs ask for and this job skipped:\n")
		for _, text := range p.answer.Skipped {
			say("  - %s\n", indented(item(text)))
		}
	}
	return b.String()
}

var lineBreak = regexp.MustCompile(`\n([^\n])`)

// indented moves all lines but the first to the right.
func indented(text string) string { return lineBreak.ReplaceAllString(text, "\n  $1") }

// body returns the text of the pull request, and the same with nothing cut. Only
// the runner writes the first line and the tag under it.
func (r Runner) body(p pullText, run string) (body, whole string, err error) {
	word := "Closes"
	if len(p.missing) > 0 {
		word = "Part of"
	}
	top := fmt.Sprintf("%s #%d\n\n%s\n\n", word, p.issue, builtForTag(p.issue))
	whole = r.withoutPaths(p.render(math.MaxInt), run)
	top = withLast(top, p.last)
	body, ok := fitted(func(most int) string { return harmless(r.withoutPaths(p.render(most), run)) }, maxBody-len(top))
	if !ok {
		return "", whole, tooLong()
	}
	return top + body, whole, nil
}

// fitted cuts the parts of a text until all of it fits into so many bytes.
func fitted(render func(most int) string, size int) (text string, ok bool) {
	for most := maxBody; most >= leastShown; most /= 2 {
		if text := render(most); len(text) <= size {
			return text, true
		}
	}
	return "", false
}

func tooLong() error {
	return ending{
		err: errors.New("the sessions said far more than fits into a pull request"),
		why: "the sessions said far more about the work than fits into a pull request.",
	}
}

func (r Runner) title(a Answer, run string) string {
	return shortened(plain(r.withoutPaths(a.Title, run)), maxTitle)
}

// withoutPaths takes out where things are on the server, as far as the runner knows
// it. A session can quote where it worked.
func (r Runner) withoutPaths(text, run string) string {
	return strings.NewReplacer("/workspace/repo/", "", jobunit.Inside(run)+"/", "", r.Home+"/", "~/", r.Home, "~").Replace(text)
}

func builtForTag(issue int) string { return fmt.Sprintf("%s issue %d -->", hiddenTag, issue) }

var builtFor = regexp.MustCompile(`^[^\n]*\n\s*` + hiddenTag + ` issue (\d+) -->`)

// BuiltFor returns the issue that the runner opened a pull request for, or 0 when it
// isn't one of the runner's. Anyone can write the tag, so it counts only under the
// first line, from the runner's account, and with the branch in the repo itself.
func BuiltFor(body string, author Account, headRepo, repo string) int {
	found := builtFor.FindStringSubmatch(body)
	if found == nil || !author.Own || !strings.EqualFold(headRepo, repo) {
		return 0
	}
	number, err := strconv.Atoi(found[1])
	if err != nil {
		return 0
	}
	return number
}

var (
	signedOff    = regexp.MustCompile(`(?mi)^signed-off-by:.*$`)
	withClaude   = regexp.MustCompile(`(?mi)^co-authored-by:.*<noreply@anthropic\.com>\s*$`)
	onlyTrailers = regexp.MustCompile(`^(?:[A-Za-z0-9-]+: .*(?:\n|$))+$`)
)

// commitMessage returns a session's commit message as it is published, with the
// maintainer and Claude as co-authors. Git signs off with the job account's automatic
// name, which holds the server's host name, so the bot's takes its place. It isn't the
// maintainer's, because that would be a promise that they never made.
func (r Runner) commitMessage(message, run string, authors Authors) string {
	message = plain(r.withoutPaths(strings.TrimSpace(message), run))
	message = signedOff.ReplaceAllLiteralString(message, fmt.Sprintf("Signed-off-by: %s <%s>", authors.Bot.Name, authors.Bot.Email))
	var more []string
	if m := authors.Maintainer; m != (workspace.Author{}) {
		more = append(more, fmt.Sprintf("Co-Authored-By: %s <%s>\n", m.Name, m.Email))
	}
	if !withClaude.MatchString(message) {
		more = append(more, "Co-Authored-By: Claude <noreply@anthropic.com>\n")
	}
	gap := "\n\n"
	if before, last, found := strings.CutLast(message, "\n\n"); len(more) == 0 ||
		found && before != "" && onlyTrailers.MatchString(last) {
		gap = "\n"
	}
	return message + gap + strings.Join(more, "")
}

// changed says whether an issue has another text or other comments that count than
// the copy that the run started with.
func (r Runner) changed(ctx context.Context, was []string) (bool, error) {
	now, err := reader{r.Tracker, map[string]bool{}}.part(ctx, Ref{r.Repo, r.kept.Number})
	if err != nil {
		return false, fmt.Errorf("looking whether issue %d changed: %w", r.kept.Number, err)
	}
	return !slices.Equal(now.words(), was), nil
}
