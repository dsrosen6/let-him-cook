package run

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"uuid"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/jobunit"
	"github.com/dsrosen6/let-him-cook/prompt"
	"github.com/dsrosen6/let-him-cook/workspace"
)

// droppedFix is the name of the bundle with a fix that was dropped.
const droppedFix = "dropped-fix.bundle"

// Severity is how much a finding matters.
type Severity string

const (
	// MustFix sends the work back while a fix round is left.
	MustFix Severity = "must fix"
	// Minor is only listed.
	Minor Severity = "minor"
)

// Review is what a reviewer's session answers. It holds no verdict, because the
// runner decides what happens next.
type Review struct {
	Asked     []Asked    `json:"asked"`
	Findings  []Finding  `json:"findings"`
	Earlier   []Reply    `json:"earlier"` // each fixed, open or dropped
	Decisions []Decision `json:"decisions"`
	Skipped   []string   `json:"skipped"`
}

// Asked is a point of the request, with the place that does it or "missing".
type Asked struct {
	Point string `json:"point"`
	Where string `json:"where"`
}

// Finding is one thing that a reviewer says is wrong.
type Finding struct {
	Severity Severity `json:"severity"`
	Where    string   `json:"where"`
	Problem  string   `json:"problem"`
}

// Decision is a choice that a reviewer says the maintainer has to confirm.
type Decision struct {
	Text   string `json:"text"`
	Choice int    `json:"choice,omitzero"` // the number of the builder's choice, or 0
}

// The results in a Reply that decide what the runner does.
const (
	fixed   = "fixed"
	dropped = "dropped"
)

// Reply says what became of a finding. The builder's result is fixed, rejected or
// left, and a later reviewer's is fixed, open or dropped.
type Reply struct {
	Number int    `json:"number"`
	Result string `json:"result"`
	Note   string `json:"note"`
}

// finding is a finding that is still open. It keeps its number for the whole run.
type finding struct {
	Finding
	number     int
	builder    Reply
	reviewer   Reply // a later one's
	fixDropped bool
}

// text returns the finding with what both sides said about it since.
func (f finding) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %s", f.Where, f.Problem)
	if f.builder != (Reply{}) {
		fmt.Fprintf(&b, "\nThe builder's answer: %s. %s", f.builder.Result, f.builder.Note)
	}
	if f.fixDropped {
		b.WriteString("\nThe builder tried a fix, and the runner dropped it, because it couldn't be used.")
	}
	if f.reviewer != (Reply{}) {
		fmt.Fprintf(&b, "\nA later reviewer: %s. %s", f.reviewer.Result, f.reviewer.Note)
	}
	return b.String()
}

// reviews has fresh sessions review the work of one run, and the builder's session
// deal with what they find.
type reviews struct {
	checks  checks
	builder *builder
	request request
	job     job.Job

	open     []finding
	numbered int    // findings so far
	seen     string // the newest commit that was reviewed
	missing  bool   // the review of the newest work can't be read
}

// rounds has the work reviewed, and sends it back while a finding has to be fixed
// and a fix round is left. It returns the last version that passed the checks.
func (r *reviews) rounds(ctx context.Context, b built) (built, error) {
	out, checks := r.checks.runner.Out, r.checks.repo.Checks
	if err := r.review(ctx, b, checks); err != nil {
		return b, err
	}
	mustFix := func(f finding) bool { return f.Severity == MustFix }
	for round := 1; round <= r.job.FixRounds && !r.missing && slices.ContainsFunc(r.open, mustFix); round++ {
		fmt.Fprintf(out, "Fix round %d of %d.\n", round, r.job.FixRounds)
		next, err := r.build(ctx, task{message: prompt.FixRound(r.listed())})
		same := false
		if err == nil {
			same, err = r.checks.space.SameFiles(ctx, b.work.Commit, next.work.Commit)
		}
		if err == nil && !same {
			next, err = r.checks.checked(ctx, next, r)
		}
		if why := unusableFix(err); why != "" {
			return r.drop(ctx, b, why)
		}
		if errors.Is(err, workspace.ErrNotStarted) && next.work == (workspace.Work{}) {
			return b, err
		}
		if b = next; err != nil {
			return b, err
		}
		if same {
			fmt.Fprintln(out, "The fix changed nothing, so there are no more fix rounds.")
			return b, nil
		}
		if err := r.review(ctx, b, checks); err != nil {
			return b, err
		}
	}
	return b, nil
}

// unusableFix says why a fix is dropped, or nothing when the error isn't about the
// fix. A session that crashed twice ends the run, as it does anywhere else.
func unusableFix(err error) string {
	if e, ok := errors.AsType[neverPassedError](err); ok {
		return e.failure.String()
	}
	if e, ok := errors.AsType[unusableError](err); ok {
		return e.Error()
	}
	return ""
}

// drop goes back to the version before a fix. The findings stay open.
func (r *reviews) drop(ctx context.Context, b built, why string) (built, error) {
	space := r.checks.space
	kept := filepath.Join(space.Folder, droppedFix)
	fmt.Fprintf(r.checks.runner.Out, "The fix is dropped, and the last version that passed goes on: %s\n", why)
	switch err := os.Rename(filepath.Join(space.Folder, workspace.Bundle), kept); {
	case err == nil:
		fmt.Fprintf(r.checks.runner.Out, "What the session made is kept in %s\n", kept)
	case !errors.Is(err, fs.ErrNotExist):
		return b, fmt.Errorf("keeping the fix that was dropped: %w", err)
	}
	work, err := space.Reset(ctx, b.work.Commit)
	if err != nil {
		return b, fmt.Errorf("going back to the version before the fix: %w", err)
	}
	b.work = work
	r.builder.news = prompt.FixDropped(b.work.Commit) + "\n"
	for i := range r.open {
		if f := &r.open[i]; f.builder.Result == fixed {
			f.builder, f.fixDropped = Reply{}, true
		}
	}
	return b, nil
}

// last has the repair for full_checks reviewed. Nothing sends the work back after
// it.
func (r *reviews) last(ctx context.Context, b built, before string, passed []string) error {
	if same, err := r.checks.space.SameFiles(ctx, before, b.work.Commit); err != nil || same {
		return err
	}
	return r.review(ctx, b, passed)
}

// build has the builder's session do a task, and notes what it says about the open
// findings.
func (r *reviews) build(ctx context.Context, t task) (built, error) {
	b, err := r.builder.build(ctx, t)
	for _, reply := range b.answer.Findings {
		for i := range r.open {
			if r.open[i].number == reply.Number {
				r.open[i].builder = reply
			}
		}
	}
	return b, err
}

// review has a fresh session review the work. When its answer can't be read, another
// one gets a try, and after that the work goes on without a review. The commands
// passed on the work. A run that was cancelled ends here, before it spends more.
func (r *reviews) review(ctx context.Context, b built, passed []string) error {
	runner, repo := r.checks.runner, r.checks.repo
	if err := runner.look(ctx, r.checks.issue, repo.Labels); err != nil {
		return err
	}
	space := r.checks.space
	// One part more than any run's own name has.
	space.Run += "-review"
	space.Start, space.Also = b.work.Commit, r.seen
	s := Session{
		Workspace: space,
		Model:     r.job.Review,
		Prompt:    prompt.Reviewer(repo, r.job, passed),
		Message:   r.message(jobunit.Inside(space.Run), b.answer),
		Files:     r.request.files,
		USD:       r.job.SessionUSD,
	}
	for try := 1; try <= 2; try++ {
		fmt.Fprintln(runner.Out, "Having the work reviewed.")
		review, failed, err := r.ask(ctx, s)
		if err != nil {
			return err
		}
		if failed == nil {
			r.missing, r.seen = false, b.work.Commit
			r.settle(review)
			return nil
		}
		fmt.Fprintf(runner.Out, "Review %d of 2 can't be used: %v\n", try, failed)
	}
	fmt.Fprintln(runner.Out, "The work goes on without this review.")
	r.missing = true
	return nil
}

// ask has one session review, in a copy that is thrown away. An error about its
// answer is in failed, and any other one in err.
func (r *reviews) ask(ctx context.Context, s Session) (review Review, failed, err error) {
	defer func() {
		if deleteErr := s.Workspace.Delete(context.WithoutCancel(ctx)); deleteErr != nil {
			err = errors.Join(err, fmt.Errorf("deleting the reviewer's workspace: %w", deleteErr))
		}
	}()
	if err := s.Workspace.Make(ctx); err != nil {
		return Review{}, nil, fmt.Errorf("making the reviewer's workspace: %w", err)
	}
	s.ID = uuid.New().String()
	runner := r.checks.runner
	failed = runner.timed(ctx, r.job.SessionTime, s, func(ctx context.Context) (err error) {
		review, err = runner.Sessions.Review(ctx, s)
		return err
	})
	if ctx.Err() != nil || errors.Is(failed, workspace.ErrNotStarted) {
		return Review{}, nil, failed
	}
	return review, failed, nil
}

// message is what a reviewer is asked.
func (r *reviews) message(folder string, answer Answer) string {
	use := fmt.Sprintf("The change is for issue %d and nothing from them.", r.request.issue.Number)
	render := func(mark string) string {
		return prompt.Review(prompt.ReviewTask{
			What:    fmt.Sprint("issue ", r.request.issue.Number),
			Base:    r.checks.space.Start,
			Request: r.request.copied(folder, mark, use),
			Answer:  answer.text(),
			Seen:    r.seen,
			Earlier: r.listed(),
			Mark:    mark,
		})
	}
	return render(unused(render(""), rand.Text))
}

// settle takes over what a review says. A finding that it doesn't mention stays
// open.
func (r *reviews) settle(review Review) {
	for _, reply := range review.Earlier {
		for i := range r.open {
			if r.open[i].number == reply.Number {
				r.open[i].reviewer = reply
			}
		}
	}
	r.open = slices.DeleteFunc(r.open, func(f finding) bool {
		return f.reviewer.Result == fixed || f.reviewer.Result == dropped
	})
	for _, found := range review.Findings {
		r.numbered++
		r.open = append(r.open, finding{Finding: found, number: r.numbered})
	}
	mustFix := 0
	for _, f := range r.open {
		if f.Severity == MustFix {
			mustFix++
		}
	}
	fmt.Fprintf(r.checks.runner.Out, "Open findings after this review: %d that must be fixed, %d minor.\n", mustFix, len(r.open)-mustFix)
}

// listed returns the open findings with their numbers, for a session.
func (r *reviews) listed() string {
	var texts []string
	for _, f := range r.open {
		texts = append(texts, fmt.Sprintf("Finding %d, %s, %s", f.number, f.Severity, f.text()))
	}
	return strings.Join(texts, "\n\n")
}

// body returns what the pull request says about the reviews, or nothing.
func (r *reviews) body() string {
	var b strings.Builder
	if r.missing {
		what := "This was not reviewed"
		if r.seen != "" {
			what = "The last changes were not reviewed"
		}
		fmt.Fprintf(&b, "\n%s, because no reviewer gave an answer that can be read.\n", what)
	}
	if len(r.open) == 0 {
		return b.String()
	}
	b.WriteString("\n## Unresolved review findings\n")
	order := map[Severity]int{MustFix: 0, Minor: 1}
	inOrder := slices.SortedStableFunc(slices.Values(r.open), func(a, b finding) int {
		return cmp.Compare(order[a.Severity], order[b.Severity])
	})
	for _, f := range inOrder {
		name := map[Severity]string{MustFix: "Must fix", Minor: "Minor"}[f.Severity]
		text := f.text()
		// In a block of code, GitHub acts on no mention and no closing word that a
		// session wrote.
		fence := "```"
		for strings.Contains(text, fence) {
			fence += "`"
		}
		fmt.Fprintf(&b, "\n**%s:**\n\n%stext\n%s\n%s\n", name, fence, text, fence)
	}
	return b.String()
}

// text returns the answer the way the reviewer gets it. The choices have the numbers
// by which a reviewer names them.
func (a Answer) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Title: %s\n", a.Title)
	for _, part := range []struct {
		name  string
		items []string
	}{
		{"`decisions`, which it asks the maintainer to confirm", a.Decisions},
		{"`choices`", a.Choices},
		{"`missing`", a.Missing},
		{"`skipped`", a.Skipped},
	} {
		fmt.Fprintf(&b, "\n%s:\n", part.name)
		if len(part.items) == 0 {
			b.WriteString("\nNone.\n")
		}
		for i, item := range part.items {
			fmt.Fprintf(&b, "\n%d. %s\n", i+1, item)
		}
	}
	fmt.Fprintf(&b, "\n`how_to_try`:\n\n%s\n", cmp.Or(a.HowToTry, "Nothing."))
	return b.String()
}
