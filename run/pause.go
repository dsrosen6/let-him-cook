package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/dsrosen6/let-him-cook/schedule"
)

func everyRun(int) bool { return true }

// Pause turns the schedule of a repo off. The scheduled run that is going finishes, or
// with now it ends at once and leaves its issue as it was. The runs that are returned
// are that one and those by hand, which go on.
func Pause(ctx context.Context, home, repo string, now bool, out io.Writer) ([]Record, error) {
	if err := schedule.TurnOff(ctx, home, repo); err != nil {
		return nil, fmt.Errorf("turning the schedule off: %w", err)
	}
	Runner{Home: home, Repo: repo, Out: out}.notHeld() // the time in which it is paused doesn't count
	fmt.Fprintf(out, "The schedule of %s is off, so no more scheduled runs start. Turn it on again with: cook resume\n", repo)
	if now {
		return endScheduled(ctx, home, repo, out)
	}
	for {
		// In this order, because a shift can start a run after it was looked for.
		shift, err := schedule.ShiftIsGoing(ctx, repo)
		if err != nil {
			return nil, err
		}
		runs, err := runsOf(home, repo, everyRun)
		if err != nil {
			return nil, err
		}
		runs = slices.DeleteFunc(runs, func(r Record) bool { return r.End != "" })
		if !shift || slices.ContainsFunc(runs, func(r Record) bool { return r.Scheduled }) {
			return runs, nil
		}
		if goes, err := isLockedAt(rehearsalGoesPath(home, repo)); err != nil {
			return nil, err
		} else if goes {
			fmt.Fprintln(out, "A rehearsal is going, which starts no run. To end it, press Ctrl-C in its terminal, or run: cook pause --now")
			return runs, nil
		}
		// It is between two runs, and either has just started one or ends.
		select {
		case <-ctx.Done():
			return nil, errors.New("the schedule is off, but it isn't known whether a last run is just starting")
		case <-time.After(lookAgain):
		}
	}
}

func endScheduled(ctx context.Context, home, repo string, out io.Writer) ([]Record, error) {
	before, err := runsOf(home, repo, everyRun)
	over := map[string]bool{}
	for _, r := range before {
		if over[r.Run] = r.End != ""; r.Scheduled && r.End == "" {
			fmt.Fprintf(out, "Ending the run of %d.\n", r.Number)
		}
	}
	if endErr := schedule.EndShift(ctx, repo); endErr != nil {
		err = errors.Join(err, fmt.Errorf("ending the scheduled run: %w", endErr))
	}
	if err != nil {
		return nil, err
	}
	runs, err := runsOf(home, repo, everyRun)
	return slices.DeleteFunc(runs, func(r Record) bool { return r.End != "" && (over[r.Run] || !r.Scheduled) }), err
}

// Resume turns the schedule of a repo's job on, and returns its next start, or zero when
// none lies ahead. The person is asked, through in, as long as no run has shown that the
// job works.
func Resume(ctx context.Context, home, repo string, in io.Reader, out io.Writer) (next time.Time, err error) {
	_, theJob, err := Runner{Home: home, Repo: repo}.approved()
	if err != nil {
		return time.Time{}, err
	}
	on, err := schedule.IsOn(ctx, home, repo, theJob.Name)
	if err != nil {
		return time.Time{}, fmt.Errorf("looking whether the schedule is on: %w", err)
	}
	if !on {
		all, err := records(home, repo, everyRun)
		if err != nil {
			return time.Time{}, fmt.Errorf("reading the records of %s: %w", repo, err)
		}
		if !slices.ContainsFunc(all, func(r Record) bool { return r.Reviewed }) {
			if err := confirm(ctx, in, out, fmt.Sprintf("No run has opened a reviewed pull request in %s yet, so nothing shows that the job works.\n"+
				"To see one first, start a run of a small issue by hand, such as: cook run 12\n"+
				"Turn the schedule on anyway? [y/N] ", repo)); err != nil {
				return time.Time{}, fmt.Errorf("%w, and the schedule stays off", err)
			}
		}
	}
	return schedule.TurnOn(ctx, home, repo, theJob.Name, out)
}

// paused says whether a person turned the schedule of a job off.
func (r Runner) paused(ctx context.Context, jobName string) (bool, error) {
	on, err := schedule.IsOn(ctx, r.Home, r.Repo, jobName)
	if err != nil {
		return false, fmt.Errorf("looking whether the job is paused: %w", err)
	}
	if !on {
		fmt.Fprintln(r.Out, isPaused)
	}
	return !on, nil
}
