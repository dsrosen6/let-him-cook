package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/run"
	"github.com/spf13/cobra"
)

func newStatusCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:   "status NUMBER",
		Short: "Show the runs of an issue or pull request",
		Long: `Show the runs of an issue or pull request: the step that a run is at, or how it
ended and what to do.

Run it in a clone of the repo. It reads what this server keeps and asks GitHub
nothing.`,
		Example: "  cook status 12",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := numberOf(args[0], "cook status")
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
				fmt.Fprintf(out, "There is no run of %d in %s. Start one with: cook run %d\n", number, repo, number)
				return nil
			}
			fmt.Fprintf(out, "%d of %s: %s\n", number, repo, job.Printable(runs[len(runs)-1].Title))
			for _, r := range runs {
				fmt.Fprintf(out, "\n%s\n", heading(r))
				writeState(out, r, outside.Clock.Now())
			}
			return nil
		},
	}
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
	state := "It " + map[run.End]string{
		run.EndOpened:      "opened a pull request",
		run.EndAnswered:    "answered the comments on the pull request",
		run.EndHandedOver:  "ended without a pull request, and the issue says why",
		run.EndCancelled:   "was cancelled",
		run.EndStopped:     "was stopped",
		run.EndInterrupted: "was interrupted",
		run.EndFailed:      "failed",
		run.EndKilled:      "was killed",
		run.EndWaits:       "finished its work, and not all of that is on GitHub yet",
		run.EndLimit:       "ended at a usage limit of Claude",
	}[r.End]
	if r.End == run.EndHandedOver && r.FollowUp {
		state = "It ended without a push, and a comment on the pull request says why"
	}
	if r.End == run.EndAnswered && r.OnlyConflict {
		state = "It resolved the conflict of the pull request"
	}
	if state == "It " { // one that a later version wrote
		state = "It ended: " + string(r.End)
	}
	if !r.Ended.IsZero() {
		state += fmt.Sprintf(", after %s", r.Ended.Sub(r.Started).Round(shortest))
	}
	say(state + ".")
	say(r.Link)
	say(r.Said)
	if r.Next != "" {
		say("What to do: " + r.Next)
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
	return &cobra.Command{
		Use:   "stop NUMBER",
		Short: "End the run of an issue or pull request and hand it to a person",
		Long: `End the run of an issue or pull request and hand it to a person.

Run it in a clone of the repo. The issue loses the ready label, gets the waiting
label and a comment, and isn't built again until somebody asks for it. A pull request
gets a comment too, and goes on with the next one of yours. The work so far is kept on
this server, and cook unfinished lists it.

It does the same with finished work that waits to be pushed, which is then never pushed.`,
		Example: "  cook stop 12",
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
			ended, found, err := run.Stop(cmd.Context(), home, repo, number, out)
			if err != nil {
				return err
			}
			if !found {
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
				return errors.Join(fmt.Errorf("no run of %d is going; see how the last one ended with: cook status %d", number, number), err)
			}
			writeState(out, ended, outside.Clock.Now())
			return nil
		},
	}
}
