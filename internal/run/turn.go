package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
)

// handover is what the ready label on a pull request says.
type handover struct {
	on     bool // the label is there
	own    bool // the runner put it on, for a conflict or a failed merge
	counts bool // a person with write access put it on
	by     Account
	at     time.Time
}

func (r reader) handover(ctx context.Context, p Pull, ready string) (h handover, err error) {
	if !hasLabel(p.State, ready) {
		return handover{}, nil
	}
	h.on = true
	h.by, h.at = LastLabeling(p.Labelings, ready)
	if h.own = h.by.Own; !h.own {
		h.counts, err = r.trusts(ctx, h.by)
	}
	return h, err
}

// covers says whether a comment, a conflict or a failed merge is open for the schedule: no
// follow-up was about it yet, or a person handed the pull request over since.
func (h handover) covers(s said, id string) bool {
	at, handled := s.handled[id]
	return !handled || h.counts && !at.After(h.at)
}

// coversComments says whether a person handed over comments that are still to be answered.
// Without that, a new comment starts nothing.
func (h handover) coversComments(s said) bool {
	return h.counts && slices.ContainsFunc(s.unanswered, func(c Comment) bool { return h.covers(s, c.ID) })
}

// handOver is how a person hands comments over. The runner's own label has to go first,
// because GitHub notes nobody who adds a label that is there.
func (h handover) handOver(ready string) string {
	if h.own {
		return fmt.Sprintf("take the label %s off and add it again", ready)
	}
	return fmt.Sprintf("add the label %s", ready)
}

// labels returns which of the two labels the pull request is to have. The ready label of a
// person stays until a run settled what was handed over, or there is nothing to do. That
// of an outsider stays beside the waiting label, as it stays on an issue.
func (a assessment) labels(h handover) (ready, waiting bool) {
	switch a.turn {
	case runners:
		return true, false
	case eithers:
		return h.on, !h.on
	}
	return h.on && !h.own && a.reason != NothingToDo, true
}

// correctTurns has the labels of pull requests say whose turn it is. What fails is tried
// again after the next choice.
func (r Runner) correctTurns(ctx context.Context, numbers ...int) {
	for _, number := range numbers {
		if err := r.correctTurn(ctx, number); err != nil {
			fmt.Fprintf(r.Out, "The labels of pull request %d don't show whose turn it is: %v\n", number, err)
		}
	}
}

func (r Runner) correctTurn(ctx context.Context, number int) error {
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	claim, err := takeClaim(r.Home, r.Repo, number)
	if errors.Is(err, errClaimed) {
		return nil // its run sets the labels at its end
	}
	if err != nil {
		return err
	}
	defer claim.Close()
	// Only now nobody else changes it, so what the choice saw can be old.
	pull, err := r.Tracker.Pull(ctx, number)
	if err != nil || !pull.Open || pull.Issue == 0 {
		return err
	}
	access := reader{r.Tracker, map[string]bool{}}
	said, err := access.said(ctx, pull)
	if err != nil {
		return err
	}
	h, err := access.handover(ctx, pull, repo.Labels.Ready)
	if err != nil {
		return err
	}
	a, err := (&conflicts{runner: r, repo: repo}).assess(ctx, pull, said, h, false)
	if err != nil {
		return err
	}
	ready, waiting := a.labels(h)
	if err := r.setTurn(ctx, pull, repo.Labels, ready, waiting); err != nil || a.reason != NothingToDo {
		return err
	}
	label := prompt.Code(repo.Labels.Ready)
	return r.comment(context.WithoutCancel(ctx), number, fmt.Sprintf("This pull request had the %s label, but there is nothing to do: "+
		"no new comment of a person with write access, no conflict with %s and no check that fails once the two are merged. So the label is off again.\n\n"+
		"To have something changed, say so in a comment, then add the %s label.", label, prompt.Code(repo.Base), label))
}

// setTurn changes only the labels that aren't right. If it ends halfway, the next choice
// goes on.
func (r Runner) setTurn(ctx context.Context, pull Pull, labels job.Labels, ready, waiting bool) error {
	for _, label := range []struct {
		name string
		on   bool
	}{{labels.Ready, ready}, {labels.Waiting, waiting}} {
		var err error
		switch has := hasLabel(pull.State, label.name); {
		case label.on && !has:
			err = r.Tracker.AddLabel(ctx, pull.Number, label.name)
		case !label.on && has:
			err = r.Tracker.RemoveLabel(ctx, pull.Number, label.name)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// endTurn sets the labels of a pull request once a run of it is over. After a run that
// settled nothing, the runner still has the turn if it had it before. Otherwise a person
// has it, unless somebody handed the pull request over again since the run read it.
func (r Runner) endTurn(ctx context.Context, record Record, labels job.Labels) error {
	pull, err := r.Tracker.Pull(ctx, record.Number)
	if err != nil {
		return err
	}
	h, err := reader{r.Tracker, map[string]bool{}}.handover(ctx, pull, labels.Ready)
	if err != nil {
		return err
	}
	stays := h.own && !record.settledIt() ||
		h.counts && (!record.settledIt() || record.End == EndCancelled || h.at.After(record.ReadyAt))
	stays = stays && pull.Issue != 0 // otherwise nothing looks at it any more
	return r.setTurn(ctx, pull, labels, stays, !stays && !pull.Merged)
}

// returnTurns gives the turn back to a person where the runner put its ready label on,
// because no runner will take care of the pull requests any more.
func (r Runner) returnTurns(ctx context.Context, labels job.Labels) {
	defer SayIfSlow(r.Out)()
	pulls, err := r.Tracker.OwnPulls(ctx)
	if err != nil {
		fmt.Fprintf(r.Out, "Whether a pull request still has the label %s from the runner couldn't be looked up. "+
			"If one does, take it off by hand and add %s: %v\n", labels.Ready, labels.Waiting, err)
	}
	for _, own := range pulls {
		pull, err := r.Tracker.Pull(ctx, own.Number)
		if by, _ := LastLabeling(pull.Labelings, labels.Ready); err == nil && by.Own && hasLabel(pull.State, labels.Ready) {
			err = r.setTurn(ctx, pull, labels, false, true)
		}
		if err != nil {
			fmt.Fprintf(r.Out, "If pull request %d has the label %s from the runner, take it off by hand and add %s: %v\n",
				own.Number, labels.Ready, labels.Waiting, err)
		}
	}
}
