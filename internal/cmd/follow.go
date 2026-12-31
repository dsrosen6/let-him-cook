package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
	"github.com/spf13/cobra"
)

// writeRuns shows the runs of one issue or pull request, and its place in a list.
func writeRuns(ctx context.Context, out io.Writer, home, repo string, number int, clock run.Clock) error {
	runs, err := run.Runs(home, repo, number)
	if err != nil {
		return fmt.Errorf("reading the records of %s: %w", repo, err)
	}
	place, listed, err := run.PlaceOf(home, repo, number)
	if err != nil {
		return fmt.Errorf("reading the lists of %s: %w", repo, err)
	}
	// Why it got no run in a list is old news once there was a later run.
	listed = listed && (place.Waits || place.Why != "" && (len(runs) == 0 || !runs[len(runs)-1].Started.After(place.Started)))
	testing, err := run.Testing(home, repo, number)
	if err != nil {
		return err
	}
	opener, err := run.OpenedBy(home, repo, number)
	if err != nil {
		return err
	}
	switch {
	case len(runs) > 0:
		fmt.Fprintf(out, "%d of %s: %s\n", number, repo, job.Printable(runs[len(runs)-1].Title))
	case listed:
		fmt.Fprintf(out, "%d of %s has no run yet.\n", number, repo)
	case testing != "":
		fmt.Fprintf(out, "There is no run of %d in %s.\n", number, repo)
	case opener != 0:
		fmt.Fprintf(out, "There is no run of %d in %s since the one of issue %d opened it. See that with: cook status %[3]d\nWhat happens to it next is in: cook status\n",
			number, repo, opener)
	default:
		fmt.Fprintf(out, "There is no run of %d in %s. Start one with: cook run %d\n", number, repo, number)
	}
	var s schedule.State
	var lookErr error // the runs come first
	if last := len(runs) - 1; last >= 0 && runs[last].IsLeft() {
		if s, lookErr = schedule.Look(ctx, home, repo); lookErr == nil && s.On {
			runs[last], lookErr = run.Runner{Home: home, Repo: repo, Clock: clock}.Taken(ctx, runs[last])
		}
	}
	for _, r := range runs {
		fmt.Fprintf(out, "\n%s\n", heading(r))
		writeState(out, r, clock.Now())
	}
	if lookErr != nil {
		return lookErr
	}
	if s.Starts > 0 && !s.On {
		fmt.Fprintln(out, "\nThe job is paused, so nothing takes it by itself before cook resume.")
	}
	if testing != "" {
		fmt.Fprintf(out, "\nThe shift is %s now. To end that, run: cook pause --now\n", testing)
	}
	if listed {
		writePlace(out, number, place)
	}
	return nil
}

func writePlace(out io.Writer, number int, p run.Place) {
	list := fmt.Sprintf("%s, started %s by hand", p.List, p.Started.Local().Format(dayAndTime))
	if !p.Waits {
		fmt.Fprintf(out, "\nIn %s:\n  %d %s\n  To start a run of it, run: cook run %d\n", list, number, job.Printable(p.Why), number)
		return
	}
	var before []string
	if p.Going > 0 {
		before = append(before, fmt.Sprintf("%d, which is going", p.Going))
	}
	for _, n := range p.Before {
		before = append(before, fmt.Sprint(n))
	}
	if len(before) == 0 {
		before = []string{"nothing"}
	}
	fmt.Fprintf(out, "\nIt waits in %s.\n  Before it: %s\n  To take it off the list, run: cook stop %d\n  To end the whole list, run: cook stop --list %d\n",
		list, strings.Join(before, ", then "), number, number)
}

const (
	dayAndTime = "2006-01-02 15:04:05"
	shortest   = time.Second // that is shown
)

func heading(r run.Record) string {
	by := "by hand"
	if r.Scheduled {
		by = "by the schedule"
	}
	return fmt.Sprintf("Run of %s, started %s", r.Started.Local().Format(dayAndTime), by)
}

func writeState(out io.Writer, r run.Record, now time.Time) {
	say := func(text string) {
		if text != "" {
			fmt.Fprintf(out, "  %s\n", strings.ReplaceAll(job.Printable(text), "\n", "\n  "))
		}
	}
	if r.End == "" {
		say(fmt.Sprintf("Going for %s. Its step, for %s: %s", now.Sub(r.Started).Round(shortest), now.Sub(r.StepSince).Round(shortest), r.Step))
		say(fmt.Sprintf("To end it, run: cook stop %d", r.Number))
		return
	}
	state := "It " + r.Outcome()
	if !r.Ended.IsZero() {
		state += fmt.Sprintf(", after %s", r.Ended.Sub(r.Started).Round(shortest))
	}
	say(state + ".")
	say(r.Link)
	say(r.Said)
	if todo := r.ToDo(); todo != "" {
		say("What to do: " + todo)
	}
}

func newLogsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logs NUMBER",
		Short: "Print the full logs of the runs of an issue or pull request",
		Long: `Print the full logs of the runs of an issue or pull request.

Run it in a clone of the repo. The logs hold what each run said, what its sessions
were asked, every message of theirs as Claude Code writes it (a line of JSON for
each), and what the checks printed.`,
		Example: "  cook logs 12 | less",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := numberOf(args[0], "cook logs")
			if err != nil {
				return err
			}
			home, repo, err := here(cmd.Context())
			if err != nil {
				return err
			}
			runs, err := run.Runs(home, repo, number)
			if err != nil {
				return fmt.Errorf("reading the records of %s: %w", repo, err)
			}
			out := cmd.OutOrStdout()
			if len(runs) == 0 {
				fmt.Fprintf(out, "There is no run of %d in %s.\n", number, repo)
			}
			for _, r := range runs {
				fmt.Fprintf(out, "=== %s ===\n\n", heading(r))
				if err := writeLog(out, run.LogPath(home, repo, r.Run)); err != nil {
					return err
				}
				fmt.Fprintln(out)
			}
			return nil
		},
	}
}

// writeLog copies a log. Sessions and checks wrote it, so it is made safe for a
// terminal.
func writeLog(out io.Writer, path string) error {
	log, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintln(out, "The log of this run was deleted.")
		return nil
	}
	if err != nil {
		return err
	}
	defer log.Close()
	in := bufio.NewReader(log)
	for {
		line, err := in.ReadString('\n')
		if _, failed := io.WriteString(out, job.Printable(strings.ToValidUTF8(line, "?"))); failed != nil {
			return failed
		}
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func newStopCmd(outside Outside) *cobra.Command {
	var whole bool
	stop := &cobra.Command{
		Use:   "stop NUMBER",
		Short: "End the run of an issue or pull request and hand it to a person",
		Long: `End the run of an issue or pull request and hand it to a person.

Run it in a clone of the repo. The issue loses the ready label, gets the waiting
label and a comment, and isn't built again until somebody asks for it. The same goes for
a pull request, which goes on once you add the ready label. The work so far is kept on
this server, and cook unfinished lists it.

It does the same with finished work that waits to be pushed, which is then never pushed.

A number that waits in a list of cook run is taken off it, and nothing changes on GitHub.
The list goes on in both cases. With --list, the whole list that the number is in ends:
its current run as above, and nothing more of it is started.`,
		Example: "  cook stop 12\n  cook stop --list 12",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := numberOf(args[0], "cook stop")
			if err != nil {
				return err
			}
			home, repo, err := here(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if whole {
				ended, stopped, err := run.StopList(cmd.Context(), home, repo, number, out)
				if err == nil && stopped {
					writeState(out, ended, outside.Clock.Now())
				}
				return err
			}
			off, err := run.TakeOff(cmd.Context(), home, repo, number, out)
			if err != nil {
				return err
			}
			ended, found, err := run.Stop(cmd.Context(), home, repo, number, out)
			if off && (!found && err == nil || errors.Is(err, run.ErrStarting)) {
				// The list may just have looked whether it can start that, so no run is.
				found, err = false, nil
				waiting, waitErr := run.FinishedWork(home, repo)
				if waitErr != nil {
					return fmt.Errorf("looking for finished work of %d: %w", number, waitErr)
				}
				if !slices.ContainsFunc(waiting, func(r run.Record) bool { return r.Number == number }) {
					return nil
				}
			}
			if err != nil {
				return err
			}
			if !found {
				defer run.SayIfSlow(out)()
				r, err := runner(outside, repo, out)
				if err == nil {
					if ended, found, err = r.Drop(cmd.Context(), number); found && err == nil {
						writeState(out, ended, outside.Clock.Now())
						return nil
					}
					if found || err != nil {
						return err
					}
					// A killed run can have left its label.
					err = r.CorrectLabels(cmd.Context())
				}
				noRun := fmt.Errorf("no run of %d is going; see how the last one ended with: cook status %d", number, number)
				if testing, testErr := run.Testing(home, repo, number); testErr != nil || testing != "" {
					noRun = errors.Join(fmt.Errorf("no run of %d is going, but the shift is %s; to end that, run: cook pause --now", number, testing), testErr)
				}
				return errors.Join(noRun, err)
			}
			writeState(out, ended, outside.Clock.Now())
			return nil
		},
	}
	stop.Flags().BoolVar(&whole, "list", false, "end the whole list of cook run that the number is in")
	return stop
}
