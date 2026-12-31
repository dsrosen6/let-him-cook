package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/schedule"
)

func everyRun(int) bool { return true }

// Paused is what still went on when the schedule was turned off.
type Paused struct {
	// Runs are the scheduled run and those by hand, which go on.
	Runs []Record
	// Other says that the shift did something else than a run, which Pause has told.
	Other bool
}

// SayIfSlow says after a few seconds that GitHub is still asked. What waits for the end of
// a run says that itself. Call done before anything else is printed.
func SayIfSlow(out io.Writer) (done func()) {
	timer := time.AfterFunc(5*time.Second, func() { fmt.Fprintln(out, "Still asking GitHub, which can take a few minutes.") })
	return func() { timer.Stop() }
}

// GoingLists names the lists of a repo that are going, which no pause touches.
func GoingLists(ctx context.Context, home, repo string) (first []int, names []string, err error) {
	all, err := goingLists(ctx, home, repo)
	for _, l := range all {
		if len(l.waiting()) > 0 {
			first, names = append(first, l.waiting()[0]), append(names, l.String())
		}
	}
	return first, names, err
}

// Pause turns the schedule of a repo off. The scheduled run that is going finishes, or
// with now it ends at once and leaves its issue as it was. So does what else the shift
// does, such as the test of a merge, after which it starts no run.
func Pause(ctx context.Context, home, repo string, now bool, out io.Writer) (Paused, error) {
	if err := schedule.TurnOff(ctx, home, repo); err != nil {
		return Paused{}, fmt.Errorf("turning the schedule off: %w", err)
	}
	Runner{Home: home, Repo: repo, Out: out}.notHeld() // the time in which it is paused doesn't count
	fmt.Fprintf(out, "The schedule of %s is off, so no more scheduled runs start. Turn it on again with: cook resume\n", repo)
	if now {
		return endScheduled(ctx, home, repo, out)
	}
	const silent = 2 * time.Second
	for from, told := time.Now(), false; ; {
		// In this order, because a shift can start a run after it was looked for.
		shift, err := schedule.ShiftIsGoing(ctx, repo)
		if err != nil {
			return Paused{}, err
		}
		runs, err := runsOf(home, repo, everyRun)
		if err != nil {
			return Paused{}, err
		}
		runs = slices.DeleteFunc(runs, func(r Record) bool { return r.End != "" })
		if !shift || slices.ContainsFunc(runs, func(r Record) bool { return r.Scheduled }) {
			return Paused{Runs: runs}, nil
		}
		if goes, err := isLockedAt(rehearsalGoesPath(home, repo)); err != nil {
			return Paused{}, err
		} else if goes {
			fmt.Fprintln(out, "A rehearsal is going, which starts no run. To end it, press Ctrl-C in its terminal, or run: cook pause --now")
			return Paused{runs, true}, nil
		}
		// The schedule was off before this look, and the shift sees that before its next run.
		if a, err := apartOf(home, repo); err != nil {
			return Paused{}, err
		} else if a.What != "" {
			fmt.Fprintf(out, "The shift is %s. That ends by itself, and no run starts after it. To end it at once, run: cook pause --now\n", a.What)
			return Paused{runs, true}, nil
		}
		// It is between two runs, and either has just started one or ends.
		if !told && time.Since(from) > silent {
			told = true
			fmt.Fprintln(out, "Waiting to see whether the shift has just started a last run or ends. To end it at once, press Ctrl-C and run: cook pause --now")
		}
		select {
		case <-ctx.Done():
			return Paused{}, errors.New("the schedule is off, but it isn't known whether a last run is just starting")
		case <-time.After(lookAgain):
		}
	}
}

func endScheduled(ctx context.Context, home, repo string, out io.Writer) (Paused, error) {
	rehearsal, err := isLockedAt(rehearsalGoesPath(home, repo))
	if err != nil {
		return Paused{}, err
	}
	apart, err := apartOf(home, repo)
	if err != nil {
		return Paused{}, err
	}
	shift, err := schedule.ShiftIsGoing(ctx, repo)
	if err != nil {
		return Paused{}, err
	}
	before, err := runsOf(home, repo, everyRun)
	over, between := map[string]bool{}, shift && !rehearsal && apart.What == ""
	for _, r := range before {
		if over[r.Run] = r.End != ""; r.Scheduled && r.End == "" {
			between = false
			fmt.Fprintf(out, "Ending the run of %d.\n", r.Number)
		}
	}
	switch {
	case rehearsal:
		fmt.Fprintln(out, "Ending the rehearsal.")
	case apart.What != "":
		fmt.Fprintf(out, "Ending the shift, which is %s.\n", apart.What)
	case between:
		fmt.Fprintln(out, "Ending the shift, which is between two runs.")
	}
	if endErr := schedule.EndShift(ctx, repo); endErr != nil {
		err = errors.Join(err, fmt.Errorf("ending the shift: %w", endErr))
	}
	if err != nil {
		return Paused{}, err
	}
	switch {
	case rehearsal:
		fmt.Fprintln(out, "The rehearsal has ended.")
	case apart.Pull != 0:
		fmt.Fprintln(out, "The test has ended. Unless it had a result by then, the next start after cook resume makes it again.")
	case apart.What != "", between:
		fmt.Fprintln(out, "The shift has ended.")
	}
	runs, err := runsOf(home, repo, everyRun)
	runs = slices.DeleteFunc(runs, func(r Record) bool { return r.End != "" && (over[r.Run] || !r.Scheduled) })
	return Paused{runs, rehearsal || apart.What != "" || between}, err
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
		if !tried(all) {
			if err := confirm(ctx, in, out, fmt.Sprintf("No run has opened a reviewed pull request in %s yet, so nothing shows that the job works.\n"+
				"To see one first, start a run of a small issue by hand, such as: cook run 12\n"+
				"Turn the schedule on anyway? [y/N] ", repo)); err != nil {
				return time.Time{}, fmt.Errorf("%w, and the schedule stays off", err)
			}
		}
	}
	return schedule.TurnOn(ctx, home, repo, theJob.Name, out)
}

// tried says whether a run has shown that the job works, by opening a reviewed pull request.
func tried(all []Record) bool {
	return slices.ContainsFunc(all, func(r Record) bool { return r.Reviewed })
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
