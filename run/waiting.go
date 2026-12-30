package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/dsrosen6/let-him-cook/job"
)

// keptOffPath is there while the runner keeps the waiting label off a pull request that
// has work for it. So the runner puts back only what it took off itself, and a label that
// a person took off stays off.
func keptOffPath(home, repo string, number int) string {
	return filepath.Join(job.StateFolder(home, repo), "kept-off", strconv.Itoa(number))
}

func (r Runner) isKeptOff(number int) bool {
	_, err := os.Stat(keptOffPath(r.Home, r.Repo, number))
	return err == nil
}

// allKeptOff returns the pull requests that the runner keeps the waiting label off.
func allKeptOff(home, repo string) ([]int, error) {
	entries, err := os.ReadDir(filepath.Dir(keptOffPath(home, repo, 0)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var numbers []int
	for _, entry := range entries {
		if number, err := strconv.Atoi(entry.Name()); err == nil {
			numbers = append(numbers, number)
		}
	}
	slices.Sort(numbers)
	return numbers, nil
}

// takeWaitingOff has a pull request wait for the runner and not for a person.
func (r Runner) takeWaitingOff(ctx context.Context, number int, labels job.Labels) error {
	// First, because nobody would put the label back if this process ended in between.
	if err := job.Keep(keptOffPath(r.Home, r.Repo, number), nil); err != nil {
		return err
	}
	return r.Tracker.RemoveLabel(ctx, number, labels.Waiting)
}

// putWaitingBack has a pull request wait for a person again.
func (r Runner) putWaitingBack(ctx context.Context, number int, labels job.Labels) error {
	if err := r.Tracker.AddLabel(ctx, number, labels.Waiting); err != nil {
		return err
	}
	return r.forgetKeptOff(number)
}

func (r Runner) forgetKeptOff(number int) error {
	if err := os.Remove(keptOffPath(r.Home, r.Repo, number)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// correctWaiting puts the waiting labels of pull requests right: off while the runner has
// a conflict or a failed merge to take care of, and back on once it hasn't. What fails is
// tried again after the next choice.
func (r Runner) correctWaiting(ctx context.Context, numbers ...int) {
	for _, number := range numbers {
		if err := r.correctOneWaiting(ctx, number); err != nil {
			fmt.Fprintf(r.Out, "Whether pull request %d waits for a person couldn't be shown by its label: %v\n", number, err)
		}
	}
}

func (r Runner) correctOneWaiting(ctx context.Context, number int) error {
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	claim, err := takeClaim(r.Home, r.Repo, number)
	if errors.Is(err, errClaimed) {
		return nil // its run sets the label at its end
	}
	if err != nil {
		return err
	}
	defer claim.Close()
	// Only now nobody else changes it, so what the choice saw can be old.
	pull, err := r.Tracker.Pull(ctx, number)
	if err != nil {
		return err
	}
	if pull.Merged {
		return r.forgetKeptOff(number)
	}
	a := assessment{waits: true}
	if pull.Open && pull.Issue != 0 {
		said, err := reader{r.Tracker, map[string]bool{}}.said(ctx, pull)
		if err != nil {
			return err
		}
		if a, err = (&conflicts{runner: r, repo: repo}).assess(ctx, pull, said, false); err != nil {
			return err
		}
	}
	labelled := hasLabel(pull.State, repo.Labels.Waiting)
	switch {
	case a.repairs && labelled:
		return r.takeWaitingOff(ctx, number, repo.Labels)
	case a.waits && labelled:
		return r.forgetKeptOff(number)
	case a.waits && r.isKeptOff(number):
		return r.putWaitingBack(ctx, number, repo.Labels)
	}
	return nil
}

// returnWaiting puts back every waiting label that the runner keeps off, because no runner
// will take care of the pull requests any more.
func (r Runner) returnWaiting(ctx context.Context, labels job.Labels) {
	numbers, err := allKeptOff(r.Home, r.Repo)
	if err != nil {
		fmt.Fprintf(r.Out, "The pull requests without the label %s couldn't be listed: %v\n", labels.Waiting, err)
	}
	for _, number := range numbers {
		pull, err := r.Tracker.Pull(ctx, number)
		if err == nil && pull.Merged {
			err = r.forgetKeptOff(number)
		} else if err == nil {
			err = r.putWaitingBack(ctx, number, labels)
		}
		if err != nil {
			fmt.Fprintf(r.Out, "Pull request %d doesn't have the label %s back: %v\n", number, labels.Waiting, err)
		}
	}
}
