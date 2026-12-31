package run

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
)

// Marked is an open issue with the ready label, and what decides whether it is picked.
type Marked struct {
	Number int
	// Standing names only a pull request that would close the issue. Those that the
	// runner opened come from OwnPulls.
	Standing
	Assignees []string
	ReadyBy   Account // who last added the label
	ReadyAt   time.Time
	Edits     []Edit // of the title and the body, in any order
}

// Labeling is an event in which somebody added a label.
type Labeling struct {
	Label string
	By    Account
	At    time.Time
}

// LastLabeling returns who added a label last, and when, from the events in their order.
// Without one, such as after more than a hundred others, nothing is known of that.
func LastLabeling(events []Labeling, label string) (by Account, at time.Time) {
	for _, event := range slices.Backward(events) {
		if strings.EqualFold(event.Label, label) {
			return event.By, event.At
		}
	}
	return Account{}, time.Time{}
}

// Edit is one change of a text.
type Edit struct {
	By Account
	At time.Time
}

// OwnPull is an open pull request that the runner opened.
type OwnPull struct {
	Number  int
	Issue   int // that it was opened for
	Address string
}

// Kind is what a run would do. The kinds are in the order in which work is picked.
type Kind int

const (
	// FollowUp continues a pull request that the runner opened, because a person handed
	// its new comments over with the ready label.
	FollowUp Kind = iota
	// Conflict continues one because it has a conflict with the base branch, or because the
	// checks fail once the two are merged.
	Conflict
	// Build builds a ready issue.
	Build
)

// Work is something that a run could take.
type Work struct {
	Kind   Kind
	Number int
	Title  string
	// about has the ids of the comments that a follow-up would answer, or of the conflict or
	// the failed merge.
	about string
	// reason says why a pull request needs a run. It goes on after "because".
	reason string
}

// titled is the title, with the reason if there is one.
func (w Work) titled() string {
	if w.reason == "" {
		return w.Title
	}
	return w.Title + ", because " + w.reason
}

// same is true for the same issue, or for the same comments on a pull request, or the
// same conflict. With a new comment, a pull request is other work.
func (w Work) same(other Work) bool {
	return w.Kind == other.Kind && w.Number == other.Number && w.about == other.about
}

func (w Work) String() string {
	if w.Kind != Build {
		return fmt.Sprintf("pull request %d", w.Number)
	}
	return fmt.Sprintf("issue %d", w.Number)
}

// Choice is what would be picked next, and why nothing else is.
type Choice struct {
	Next    Work      // its number is 0 when there is nothing to pick
	Skipped []Skipped // lowest number first
	// untested are the pull requests that may be work too, once the checks ran on them
	// merged with the base branch.
	untested []untestedMerge
	// testLater are those for which something was merged too recently, and calmAt is when
	// that no longer keeps them or a conflict from their turn.
	testLater []untestedMerge
	calmAt    time.Time
	// mislabelled are the pull requests whose labels don't say whose turn it is, and
	// unlabelled are those of them that wait for a person without the waiting label.
	mislabelled []int
	unlabelled  []Labelled
}

// takes says whether the runner takes a number by itself, now or later.
func (c Choice) takes(number int) bool {
	return number == c.Next.Number || slices.ContainsFunc(c.Skipped, func(s Skipped) bool { return s.Number == number && s.Later })
}

// Reason is why work isn't picked. Each has a row in docs/states.md and in the table of
// the tests.
type Reason string

const (
	HasRun       Reason = "a run has it"
	MarkedBy     Reason = "marked ready by an outsider"
	Edited       Reason = "edited by an outsider"
	HasPull      Reason = "has a pull request"
	IsBlocked    Reason = "blocked"
	IsSplit      Reason = "split"
	Assigned     Reason = "assigned"
	TooManyPulls Reason = "too many pull requests"
	ComesAfter   Reason = "comes after other work"
	Untested     Reason = "merge untested"
	NotCalm      Reason = "something was just merged"
	NotHanded    Reason = "comments not handed over"
	NothingToDo  Reason = "ready with nothing to do"
)

// Skipped is work that isn't picked.
type Skipped struct {
	Work
	Reason Reason
	Why    string // a sentence with the smallest fix, but for what follows from Wish
	// Wish is there when the runner takes the work by itself once its turn comes, and says
	// what cook run does before that, such as "start it".
	Wish string
	// Edit is there when somebody without write access changed the issue after it was
	// marked ready.
	Edit *Edit
	// Later says that the runner takes it by itself later, or has it already, so that it
	// doesn't wait on a person.
	Later bool
	// Itself says which start tests an untested merge, and Mergeable that a person can also
	// merge it without the test, so that it does wait on one.
	Itself    string
	Mergeable bool
	// afterRun says that the next start tests the merge only after a run, which a usage
	// limit can hold back.
	afterRun bool
	// persons says that it is the turn of a person with a pull request, as with one that only
	// has to be merged.
	persons bool
}

// Write says what would be picked next, and why nothing else is, as cook status does.
func (c Choice) Write(out io.Writer, o Overview) {
	next, repo := c.Next, o.repoName
	switch {
	case next.Number > 0:
		now := o.holdFor(next.Number)
		if now == "" {
			now = startNow(next.Number)
		}
		fmt.Fprintf(out, "Next in %s is %s: %s\nNothing was started. %s\n", repo, next, job.Printable(next.titled()), job.Printable(now))
	case len(c.Skipped) > 0:
		fmt.Fprintf(out, "Nothing in %s would be picked now.\n", repo)
	default:
		fmt.Fprintf(out, "Nothing in %s would be picked now, because no open issue and no pull request of cook's has the ready label, and none of those pull requests has a conflict or checks that fail once it is merged.\n", repo)
	}
	if len(c.Skipped) > 0 {
		fmt.Fprintln(out, "\nPassed over:")
	}
	for _, skipped := range c.Skipped {
		fmt.Fprintf(out, "  %d: %s\n     %s\n", skipped.Number, job.Printable(skipped.Title), job.Printable(o.why(skipped)))
	}
}

// candidates is all that a choice depends on.
type candidates struct {
	followUps []Work
	held      []Skipped // pull requests that can't be continued now, or still have to be tested
	issues    []Marked
	building  map[int]bool    // issues that a run has
	writers   map[string]bool // whether an account has write access
	pulls     []OwnPull
	mostPulls int // 0 when there is no limit
	ready     string
}

// Pick chooses the next work. It only reads, beside fetching branches into the runner's
// own clone.
func (r Runner) Pick(ctx context.Context) (Choice, error) {
	repo, theJob, err := r.approved()
	if err != nil {
		return Choice{}, err
	}
	issues, err := r.Tracker.Marked(ctx, repo.Labels.Ready)
	if err != nil {
		return Choice{}, fmt.Errorf("reading the issues with the label %s: %w", repo.Labels.Ready, err)
	}
	c := candidates{
		issues: issues, building: map[int]bool{}, writers: map[string]bool{},
		mostPulls: theJob.MaxOpenPullRequests, ready: repo.Labels.Ready,
	}
	access := reader{r.Tracker, c.writers}
	for _, issue := range issues {
		if _, c.building[issue.Number], err = holderOf(r.Home, r.Repo, issue.Number); err != nil {
			return Choice{}, fmt.Errorf("looking whether issue %d is being built: %w", issue.Number, err)
		}
		if err := access.know(ctx, issue); err != nil {
			return Choice{}, err
		}
	}
	// Only now, because a run that just ended opened its pull request before that.
	if c.pulls, err = r.Tracker.OwnPulls(ctx); err != nil {
		return Choice{}, fmt.Errorf("reading the open pull requests: %w", err)
	}
	just, err := r.justOpened(ctx, func(number int) bool {
		return !slices.ContainsFunc(c.pulls, func(p OwnPull) bool { return p.Issue == number })
	})
	if err != nil {
		return Choice{}, err
	}
	c.pulls = append(c.pulls, just...)
	found, err := r.followUps(ctx, &c, access, repo)
	if err != nil {
		return Choice{}, err
	}
	choice := c.choose(r.Repo)
	choice.untested, choice.testLater, choice.calmAt = found.untested, found.testLater, found.calmAt
	for i, s := range choice.Skipped {
		choice.Skipped[i].afterRun = choice.Next.Number != 0 && choice.Next.Kind != Build &&
			slices.ContainsFunc(found.untested, func(m untestedMerge) bool { return m.number == s.Number })
	}
	choice.mislabelled, choice.unlabelled = found.mislabelled, found.unlabelled
	return choice, nil
}

// listsCatchUp is how long a list of GitHub's may lack what is new. The slowest one was up
// to 8 seconds behind on 2026-12-30.
const listsCatchUp = 5 * time.Minute

// justOpened returns the open pull requests that runs of this server opened a moment ago
// for the issues that are wanted. A list that lacks one yet would have its issue built
// twice, so it reads each by its number.
func (r Runner) justOpened(ctx context.Context, want func(issue int) bool) ([]OwnPull, error) {
	all, err := records(r.Home, r.Repo, want)
	if err != nil {
		return nil, fmt.Errorf("looking for pull requests that were just opened: %w", err)
	}
	var just []OwnPull
	for _, record := range all {
		number := record.pull()
		if number == 0 || record.FollowUp || r.Clock.Now().Sub(record.over()) > listsCatchUp {
			continue
		}
		pull, err := r.Tracker.Pull(ctx, number)
		if err != nil {
			return nil, fmt.Errorf("reading pull request %d: %w", number, err)
		}
		if pull.Open && pull.Issue != 0 {
			just = append(just, OwnPull{Number: number, Issue: pull.Issue, Address: pull.Address})
		}
	}
	return just, nil
}

// know finds out who has write access of those that an objection to an issue asks about.
func (r reader) know(ctx context.Context, issue Marked) error {
	accounts := []Account{issue.ReadyBy}
	for _, edit := range issue.laterEdits() {
		accounts = append(accounts, edit.By)
	}
	for _, account := range accounts {
		if _, err := r.trusts(ctx, account); err != nil {
			return err
		}
	}
	return nil
}

func (c candidates) choose(repo string) Choice {
	choice := Choice{Skipped: slices.Clone(c.held)}
	order := slices.Clone(c.followUps)
	for _, issue := range c.issues {
		work := Work{Kind: Build, Number: issue.Number, Title: issue.Title}
		if reason, why, edit := c.objection(issue, repo); why != "" {
			choice.Skipped = append(choice.Skipped, Skipped{Work: work, Reason: reason, Why: why, Edit: edit, Later: c.building[issue.Number]})
			continue
		}
		order = append(order, work)
	}
	slices.SortFunc(order, func(a, b Work) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Number, b.Number))
	})
	for _, work := range order {
		skipped := Skipped{Work: work, Later: true}
		switch {
		case work.Kind == Build && c.mostPulls > 0 && len(c.pulls) >= c.mostPulls:
			skipped.Reason, skipped.Why = TooManyPulls, fmt.Sprintf("The number of open pull requests that the runner opened is %d, and max_open_pull_requests is %d, so merge or close one.",
				len(c.pulls), c.mostPulls)
		case choice.Next.Number == 0:
			choice.Next = work
			continue
		default:
			skipped.Reason, skipped.Why, skipped.Wish = ComesAfter, fmt.Sprintf("It comes after %s", choice.Next), "start it"
		}
		choice.Skipped = append(choice.Skipped, skipped)
	}
	slices.SortFunc(choice.Skipped, func(a, b Skipped) int { return cmp.Compare(a.Number, b.Number) })
	return choice
}

// objection says why an issue can't be picked whatever the others are, or nothing. The
// edit is there when it is the reason.
func (c candidates) objection(issue Marked, repo string) (reason Reason, why string, edit *Edit) {
	if c.building[issue.Number] {
		return HasRun, fmt.Sprintf("A run has it already, so follow that with: cook status %d", issue.Number), nil
	}
	if !c.trusts(issue.ReadyBy) {
		return MarkedBy, markedBy(c.ready, issue.ReadyBy), nil
	}
	for _, e := range issue.laterEdits() {
		if !c.trusts(e.By) && (edit == nil || e.At.After(edit.At)) {
			edit = &e
		}
	}
	if edit != nil {
		return Edited, fmt.Sprintf("Its title or text was edited after it was marked ready, by %s, so read it, then take the label %s off and add it again.",
			outsider(edit.By), c.ready), edit
	}
	pull := issue.PullRequest
	if i := slices.IndexFunc(c.pulls, func(p OwnPull) bool { return p.Issue == issue.Number }); pull == "" && i >= 0 {
		pull = c.pulls[i].Address
	}
	switch {
	case pull != "":
		return HasPull, "It already has an open pull request, so merge or close that first: " + pull, nil
	case len(issue.BlockedBy) == 1:
		return IsBlocked, fmt.Sprintf("It is blocked by %s, which is still open, so finish and close that one first.", issue.blockers(repo)), nil
	case len(issue.BlockedBy) > 1:
		return IsBlocked, fmt.Sprintf("It is blocked by %s, which are still open, so finish and close those first.", issue.blockers(repo)), nil
	case issue.SubIssues > 0:
		return IsSplit, fmt.Sprintf("It is split into sub-issues (%d), so mark those ready instead, or build it as a whole with: cook run %d",
			issue.SubIssues, issue.Number), nil
	case len(issue.Assignees) > 0:
		return Assigned, fmt.Sprintf("It is assigned to %s, so unassign it to have it built.", strings.Join(issue.Assignees, ", ")), nil
	}
	return "", "", nil
}

func (c candidates) trusts(a Account) bool { return a.Person && c.writers[a.Name] }

func markedBy(ready string, by Account) string {
	return fmt.Sprintf("The label %s was last added by %s, so take it off and add it again.", ready, outsider(by))
}

// outsider names an account whose mark or edit doesn't count.
func outsider(a Account) string {
	switch {
	case a.Name == "":
		return "an account that GitHub doesn't name"
	case !a.Person:
		return "the bot " + a.Name
	default:
		return a.Name + ", who has no write access"
	}
}

// laterEdits returns those that the ready mark doesn't cover. GitHub's times are in
// whole seconds, so one in the same second may have come after the mark.
func (m Marked) laterEdits() []Edit {
	return slices.DeleteFunc(slices.Clone(m.Edits), func(e Edit) bool { return e.At.Before(m.ReadyAt) })
}

// HandBack has a person read each issue that somebody without write access edited after
// it was marked ready: ready comes off, the waiting mark goes on, and a comment says
// who and when. Only a start of the schedule does so.
func (r Runner) HandBack(ctx context.Context, choice Choice) error {
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	var failed []error
	for _, skipped := range choice.Skipped {
		if skipped.Edit == nil {
			continue
		}
		if err := r.handBack(ctx, skipped.Number, *skipped.Edit, repo.Labels); err != nil {
			failed = append(failed, fmt.Errorf("handing issue %d back after an edit: %w", skipped.Number, err))
		}
	}
	return errors.Join(failed...)
}

func (r Runner) handBack(ctx context.Context, number int, edit Edit, labels job.Labels) error {
	by := "an account that GitHub doesn't name"
	if edit.By.Name != "" {
		by = prompt.Code(edit.By.Name)
	}
	// While ready is on, the next start tries again, and it would comment again.
	if err := r.Tracker.RemoveLabel(ctx, number, labels.Ready); err != nil {
		return err
	}
	r.tellEdited(ctx, number, edit)
	defer r.sendMessages(ctx)
	ctx = context.WithoutCancel(ctx)
	return errors.Join(
		r.Tracker.AddLabel(ctx, number, labels.Waiting),
		r.comment(ctx, number, fmt.Sprintf("The title or text of this issue was edited after it was marked ready, "+
			"by %s on %s. That account isn't a person with write access to this repo, so the issue isn't built.\n\n"+
			"Read the issue as it is now. To accept it, add the %s label.",
			by, edit.At.UTC().Format("2006-01-02 at 15:04 UTC"), prompt.Code(labels.Ready))),
	)
}
