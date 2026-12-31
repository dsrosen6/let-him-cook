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

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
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
	Added     []Verdict  `json:"added"`   // on what earlier reviewers added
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

// Verdict says what became of a decision or skipped step that an earlier reviewer
// added: open, settled or repeated.
type Verdict struct {
	Number int    `json:"number"`
	Result string `json:"result"`
}

// The results in a Reply or a Verdict that decide what the runner does.
const (
	fixed    = "fixed"
	dropped  = "dropped"
	settled  = "settled"
	repeated = "repeated" // the builder's answer says the same in its own words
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
	// old says that the pull request listed it before this run. Then its problem is all
	// that was said there, and it doesn't send the work back.
	old bool
}

func (f finding) mustFix() bool { return f.Severity == MustFix && !f.old }

// text returns the finding with what both sides said about it since.
func (f finding) text() string {
	if f.old {
		return f.Problem
	}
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

// addition is a decision or a skipped step that a reviewer added to the builder's
// answer. It stays until a later reviewer says that it is settled.
type addition struct {
	text string
	step bool
	// repeatedIn is the builder's list that says the same, as a reviewer saw it. The
	// builder's next answer may leave it out again, so it stands in only for that list.
	repeatedIn []string
}

// in says whether the builder's list has the addition already.
func (a addition) in(list []string) bool {
	return slices.Contains(list, a.text) || len(a.repeatedIn) > 0 && slices.Equal(list, a.repeatedIn)
}

// reviews has fresh sessions review the work of one run, and the builder's session
// deal with what they find.
type reviews struct {
	checks  checks
	builder *builder
	request request
	job     job.Job
	from    string // the commit that the change starts from

	open     []finding
	unread   []finding // open ones that no session is shown, because of who edited them
	numbered int       // findings so far
	seen     string    // the newest commit that was reviewed
	missing  bool      // the review of the newest work can't be read

	count int        // reviews that could be read
	asked []Asked    // what the last of them says
	added []addition // what reviewers added and none has settled
	moved []string   // choices that they made decisions of

	twoTries []string // checks that failed on the work and passed at the second try
}

// merged returns the builder's answer with what the reviewers added to it.
func (r *reviews) merged(a Answer) Answer {
	more := func(list []string, step bool) []string {
		all := slices.Clone(list)
		for _, added := range r.added {
			if added.step == step && !added.in(list) {
				all = append(all, added.text)
			}
		}
		return all
	}
	a.Decisions = more(a.Decisions, false)
	a.Skipped = more(a.Skipped, true)
	a.Choices = slices.DeleteFunc(slices.Clone(a.Choices), func(s string) bool { return slices.Contains(r.moved, s) })
	return a
}

// notBuilt returns what is missing. When the builder names something, what else a
// reviewer misses is among the findings. A later fix that nobody could review may
// have added it, but an issue that stays open does less harm than one closed too
// early.
func (r *reviews) notBuilt(a Answer) []string {
	if len(a.Missing) > 0 {
		return a.Missing
	}
	var missing []string
	for _, asked := range r.asked {
		if strings.HasPrefix(strings.ToLower(strings.Trim(asked.Where, " `*")), "missing") {
			missing = append(missing, asked.Point)
		}
	}
	return missing
}

// rounds has the work reviewed, and sends it back while a finding has to be fixed
// and a fix round is left. It returns the last version that passed the checks.
func (r *reviews) rounds(ctx context.Context, b built) (built, error) {
	out, checks := r.checks.runner.Out, r.checks.repo.Checks
	if err := r.review(ctx, b, checks); err != nil {
		return b, err
	}
	for round := 1; round <= r.job.FixRounds && !r.missing && slices.ContainsFunc(r.open, finding.mustFix); round++ {
		r.checks.runner.step("Fix round %d of %d.", round, r.job.FixRounds)
		next, err := r.build(ctx, b.answer, task{message: prompt.FixRound(r.listed(false))})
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
// findings. What it doesn't say again about the maintainer's comments still counts.
func (r *reviews) build(ctx context.Context, before Answer, t task) (built, error) {
	b, err := r.builder.build(ctx, t)
	b.answer.Reply = cmp.Or(b.answer.Reply, before.Reply)
	if len(b.answer.Settled) == 0 {
		b.answer.Settled = before.Settled
	}
	for _, reply := range b.answer.Findings {
		for i := range r.open {
			if r.open[i].number == reply.Number {
				r.open[i].builder = reply
			}
		}
	}
	return b, err
}

// reviewPart ends the name of a reviewer's workspace.
const reviewPart = "-review"

// review has a fresh session review the work. When its answer can't be read, another
// one gets a try, and after that the work goes on without a review. The commands
// passed on the work. A run that was cancelled ends here, before it spends more.
func (r *reviews) review(ctx context.Context, b built, passed []string) error {
	runner, repo := r.checks.runner, r.checks.repo
	if err := runner.look(ctx, repo.Labels); err != nil {
		return err
	}
	space := r.checks.space
	// One part more than any run's own name has.
	space.Run += reviewPart
	space.Start, space.Also, space.Merge = b.work.Commit, r.seen, ""
	// It gets what earlier reviewers added in a list of its own.
	answer := r.merged(b.answer)
	answer.Decisions, answer.Skipped = b.answer.Decisions, b.answer.Skipped
	merge := ""
	if ours := r.checks.space; ours.Merge != "" && r.seen == ours.Start {
		var err error
		if merge, err = mergeCommit(ctx, ours, b.work.Commit); err != nil {
			return fmt.Errorf("finding the merge of the base branch: %w", err)
		}
	}
	s := Session{
		Workspace: space,
		Model:     r.job.Review,
		Prompt:    prompt.Reviewer(repo, r.job, passed),
		Message:   r.message(jobunit.Inside(space.Run), answer, merge),
		Files:     r.request.files,
		USD:       r.job.SessionUSD,
		Log:       runner.kept,
	}
	for try := 1; try <= 2; try++ {
		runner.step("Having the work reviewed.")
		review, failed, err := r.ask(ctx, s)
		if err != nil {
			return err
		}
		if failed == nil {
			r.missing, r.seen = false, b.work.Commit
			r.settle(review, answer)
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
		if deleteErr := r.checks.runner.deleteSpace(ctx, s.Workspace); deleteErr != nil {
			err = errors.Join(err, fmt.Errorf("deleting the reviewer's workspace: %w", deleteErr))
		}
	}()
	if err := s.Workspace.Make(ctx); err != nil {
		return Review{}, nil, fmt.Errorf("making the reviewer's workspace: %w", err)
	}
	s.ID = uuid.New().String()
	runner := r.checks.runner
	s.Report = runner.reporter()
	failed = runner.timed(ctx, r.job.SessionTime, s, func(ctx context.Context) (err error) {
		review, err = runner.Sessions.Review(ctx, s)
		return err
	})
	failed = runner.explain(ctx, s, failed)
	if ctx.Err() != nil || brokenBy(failed).Cause != "" {
		return Review{}, nil, failed
	}
	return review, failed, nil
}

// message is what a reviewer is asked. The merge is the commit that merged the base branch
// since the last review, if one did.
func (r *reviews) message(folder string, answer Answer, merge string) string {
	use := fmt.Sprintf("The change is for issue %d and nothing from them.", r.request.issue.Number)
	what := fmt.Sprint("issue ", r.request.issue.Number)
	if pull := r.request.pull; pull != nil {
		what = fmt.Sprintf("pull request %d, which was built for %s and continued %s", pull.Number, what, pull.reason(r.checks.repo.Base))
	}
	render := func(mark string) string {
		return prompt.Review(prompt.ReviewTask{
			What:    what,
			Base:    r.from,
			Request: r.request.copied(folder, mark, use),
			Answer:  answer.text(),
			Seen:    r.seen,
			Branch:  r.checks.repo.Base,
			Merge:   merge,
			Clean:   r.request.pull != nil && r.request.pull.failed != nil,
			Earlier: r.listed(true),
			Added:   r.additions(),
			Mark:    mark,
		})
	}
	return render(unused(render(""), rand.Text))
}

// settle takes over what a review says about the answer that it was shown. A finding
// that it doesn't mention stays open.
func (r *reviews) settle(review Review, shown Answer) {
	r.count++
	r.asked = review.Asked
	r.judge(review.Added, shown)
	for _, step := range review.Skipped {
		r.added = append(r.added, addition{text: step, step: true})
	}
	for _, d := range review.Decisions {
		r.added = append(r.added, addition{text: d.Text})
		if d.Choice >= 1 && d.Choice <= len(shown.Choices) {
			r.moved = append(r.moved, shown.Choices[d.Choice-1])
		}
	}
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

// judge takes over what a review says about what earlier ones added. What it doesn't
// mention stays.
func (r *reviews) judge(verdicts []Verdict, shown Answer) {
	done := map[int]bool{}
	for _, v := range verdicts {
		if v.Number < 1 || v.Number > len(r.added) {
			continue
		}
		a := &r.added[v.Number-1]
		done[v.Number] = v.Result == settled
		a.repeatedIn = nil
		if v.Result == repeated {
			a.repeatedIn = shown.Decisions
			if a.step {
				a.repeatedIn = shown.Skipped
			}
		}
	}
	var left []addition
	for i, a := range r.added {
		if !done[i+1] {
			left = append(left, a)
		}
	}
	r.added = left
}

// additions returns what earlier reviewers added, with the numbers by which the next
// one names it.
func (r *reviews) additions() string {
	var texts []string
	for i, a := range r.added {
		kind := "decision"
		if a.step {
			kind = "skipped step"
		}
		texts = append(texts, fmt.Sprintf("Addition %d, %s: %s", i+1, kind, a.text))
	}
	return strings.Join(texts, "\n\n")
}

// listed returns the open findings with their numbers, for a session.
func (r *reviews) listed(old bool) string {
	var texts []string
	for _, f := range r.open {
		if f.old && !old {
			continue
		}
		texts = append(texts, fmt.Sprintf("Finding %d, %s, %s", f.number, f.Severity, f.text()))
	}
	return strings.Join(texts, "\n\n")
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
	if a.Reply != "" {
		fmt.Fprintf(&b, "\n`reply` to the new comments:\n\n%s\n", a.Reply)
	}
	return b.String()
}
