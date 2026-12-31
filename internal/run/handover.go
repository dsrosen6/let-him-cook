package run

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/limit"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
)

// ErrCannotBlock means that an issue can't wait for the one that a session named.
var ErrCannotBlock = errors.New("it isn't another open issue of this repo that this one can wait for")

// State is what a person can change about an issue while it is being built.
type State struct {
	Open   bool
	Labels []string
}

// ending is the error of a run that ended for a reason that lies in the issue or
// in the work. An error of any other kind, such as a lost network, says nothing
// about the issue, so the issue stays as it is.
type ending struct {
	err error // for whoever started the run; it can hold output and paths
	// The rest is for the comment on the issue or pull request, which anyone may be
	// able to read.
	why      string // goes on after "because"
	question bool   // why is a session's question
	refused  bool   // why is that of a limit.Refusal, and whole sentences
	raise    bool   // a higher session_limit would help
	// blockedBy is the open issue that has to be built first, if that is the reason.
	blockedBy int
}

func (e ending) Error() string { return e.err.Error() }
func (e ending) Unwrap() error { return e.err }

const (
	raiseLimit   = "raise `session_limit` in the job's `job.toml`, commit it and run `cook apply`"
	keptOnServer = "\n\nThe work so far is kept on the server, where `cook unfinished` lists it."
)

// neverPassed is the ending of work that still fails a check after its repairs.
func neverPassed(f failure) error {
	return ending{
		err: neverPassedError{f},
		why: fmt.Sprintf("the check %s never passed. The last time, it %s.", prompt.Code(firstLine(f.command)), f.how),
	}
}

// firstLine names a command that can have several lines.
func firstLine(command string) string {
	first, rest, _ := strings.Cut(strings.TrimSpace(command), "\n")
	if rest != "" {
		first += " …"
	}
	return first
}

// failedTwice is the ending of a run whose one more try is used up.
func failedTwice(err error) error {
	e := ending{err: err, why: "it failed twice. The last session crashed or left no usable answer."}
	switch {
	case errors.Is(err, errTime):
		e.raise, e.why = true, "it failed twice. The last session reached the time in `session_limit`."
	case errors.Is(err, ErrBudget):
		e.raise, e.why = true, "it failed twice. The last session used up its budget, the `usd` in `session_limit`."
	}
	return e
}

// notBuilt is the ending of a session that answered with something other than
// built.
func notBuilt(a Answer) error {
	e := ending{err: unusableError{fmt.Errorf("the session built nothing, and its answer is %q", a.Outcome)}}
	if a.Outcome == Blocked {
		e.blockedBy = a.BlockedBy
		return e
	}
	e.question, e.why = true, "a session has a question first:\n\n"+quote(a.Question)
	return e
}

var mention = regexp.MustCompile(`@(\w)`)

// quote returns a session's text as a quote in Markdown, so that nothing in it
// runs on into what follows. It mentions nobody, and nothing in it is hidden.
func quote(text string) string {
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n", "<!", "&lt;!", "<?", "&lt;?").Replace(strings.TrimSpace(text))
	text = mention.ReplaceAllString(text, "@\u200b$1")
	return "> " + strings.ReplaceAll(text, "\n", "\n> ")
}

// look returns an error when a person cancelled the run since it started, or pushed to
// the pull request that it continues.
func (r Runner) look(ctx context.Context, labels job.Labels) error {
	if r.kept.FollowUp {
		_, err := r.openPull(ctx)
		return err
	}
	number := r.kept.Number
	state, err := r.Tracker.State(ctx, number)
	if err != nil {
		return fmt.Errorf("looking whether issue %d is still to be built: %w", number, err)
	}
	if err := r.stillWanted(state, labels.Ready); err != nil {
		return err
	}
	if !hasLabel(state, labels.InProgress) {
		r.kept.InProgress = true
		r.save()
		if err := r.Tracker.AddLabel(ctx, number, labels.InProgress); err != nil {
			fmt.Fprintf(r.Out, "Issue %d doesn't show that it is being built: %v\n", number, err)
		}
	}
	return nil
}

// hasLabel ignores case, as GitHub does.
func hasLabel(s State, name string) bool {
	return slices.ContainsFunc(s.Labels, func(l string) bool { return strings.EqualFold(l, name) })
}

// handOver tells the issue or pull request why the run ended and what to do, if the
// reason lies there or in the work, and sets its labels. It returns the error with
// whatever went wrong on the way.
func (r Runner) handOver(ctx context.Context, labels job.Labels, kept bool, err error) error {
	number := r.kept.Number
	e, ok := errors.AsType[ending](err)
	if refusal, refused := errors.AsType[limit.Refusal](err); refused {
		// Its comment says itself that the work is kept.
		e, ok, kept = ending{refused: true, why: refusal.Comment()}, true, false
	}
	if !ok {
		return err
	}
	if r.kept.FollowUp {
		return r.giveUp(ctx, e, kept, err)
	}
	if lookErr := r.look(ctx, labels); lookErr != nil {
		return errors.Join(lookErr, err)
	}
	// Labels without the comment that explains them would be no use.
	ctx = context.WithoutCancel(ctx)

	const buildAgain = "To have it built again,"
	before := buildAgain // adding the ready label
	switch {
	case e.question:
		before = "Answer in a new comment, then"
	case e.raise:
		before = "Split this issue into smaller ones, or " + raiseLimit + ". Then"
	}
	if e.blockedBy != 0 {
		switch blockErr := r.Tracker.AddBlocker(ctx, number, e.blockedBy); {
		case blockErr == nil:
			r.settled(fmt.Sprintf("Finish and close issue %d, then run: cook run %d", e.blockedBy, number))
			return errors.Join(err, r.saidBlocked(ctx, number, e.blockedBy, labels))
		case !errors.Is(blockErr, ErrCannotBlock):
			return errors.Join(err, fmt.Errorf("marking issue %d as blocked by %d: %w", number, e.blockedBy, blockErr))
		default:
			err = fmt.Errorf("%w by issue %d, and %w", err, e.blockedBy, blockErr)
			before = "Say in a new comment how to go on without it, then"
			e.why = fmt.Sprintf("a session says that #%d has to be done first. "+
				"But that isn't another open issue of this repo that this one can wait for.", e.blockedBy)
		}
	}

	// While ready is on, a later start builds the issue again, and would comment again.
	if labelErr := insist(func(bool) error { return r.Tracker.RemoveLabel(ctx, number, labels.Ready) }); labelErr != nil {
		return errors.Join(err, fmt.Errorf("handing issue %d to a person: %w", number, labelErr))
	}
	r.settled(fmt.Sprintf("%s add the %s label, or run: cook run %d", before, labels.Ready, number))
	r.tellHandedOver(ctx, e)
	text := e.why
	if !e.refused {
		text = "No pull request was opened, because " + text
	}
	if kept {
		text += keptOnServer
	}
	if e.question {
		text = questionTag + "\n" + text
	}
	next := fmt.Sprintf("\n\n%s add the %s label.", before, prompt.Code(labels.Ready))
	labelErr := r.Tracker.AddLabel(ctx, number, labels.Waiting)
	commentErr := r.comment(ctx, number, text+next)
	if refusal, refused := errors.AsType[limit.Refusal](commentErr); refused {
		err = errors.Join(err, commentErr)
		commentErr = r.comment(ctx, number, refusal.Comment()+fmt.Sprintf("\n\n%s add the %s label.", buildAgain, prompt.Code(labels.Ready)))
	}
	if failed := errors.Join(labelErr, commentErr); failed != nil {
		return errors.Join(err, fmt.Errorf("handing issue %d to a person: %w", number, failed))
	}
	fmt.Fprintf(r.Out, "Issue %d now has the label %s, and a comment that says what to do.\n", number, labels.Waiting)
	return err
}

// saidBlocked tells an issue that it waits for another one. It goes on by itself
// after that, so it keeps the ready mark and doesn't wait for a person.
func (r Runner) saidBlocked(ctx context.Context, number, blocker int, labels job.Labels) error {
	err := errors.Join(
		r.Tracker.RemoveLabel(ctx, number, labels.Waiting),
		r.comment(ctx, number, fmt.Sprintf("Nothing was built, because a session found that #%d has to be done first. "+
			"This issue is now marked as blocked by it.\n\n"+
			"Finish and close #%d. After that this one can be built, as long as it has the %s label.",
			blocker, blocker, prompt.Code(labels.Ready))),
	)
	if err != nil {
		return fmt.Errorf("saying on issue %d that it is blocked: %w", number, err)
	}
	fmt.Fprintf(r.Out, "Issue %d is now marked as blocked by issue %d, and a comment says so.\n", number, blocker)
	return nil
}

// comment posts a comment of the runner's. A session can quote where it worked, and
// a check can name a place on the server.
func (r Runner) comment(ctx context.Context, number int, text string) error {
	text = strings.NewReplacer("/workspace/repo/", "", r.Home+"/", "~/", r.Home, "~").Replace(text)
	return r.Tracker.Comment(ctx, number, text)
}
