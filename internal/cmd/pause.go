package cmd

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/spf13/cobra"
)

func newPauseCmd(outside Outside) *cobra.Command {
	var now bool
	pause := &cobra.Command{
		Use:   "pause",
		Short: "Start no more scheduled runs",
		Long: `Start no more scheduled runs, until cook resume. That also holds after a reboot.

Run it in a clone of the repo. The scheduled run that is going finishes. With --now
it ends too: its issue or pull request stays as it was, so a new run takes it once
the schedule is on again. The same goes for the test of a pull request merged with
the base branch, which is no run and starts none.

Runs started by hand go on in both cases, and cook run still starts new ones.`,
		Example: "  cook pause\n  cook pause --now",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, repo, err := here(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			paused, err := run.Pause(cmd.Context(), home, repo, now, out)
			if err != nil {
				return err
			}
			scheduled := false
			for _, r := range paused.Runs {
				scheduled = scheduled || r.Scheduled
				switch {
				case !r.Scheduled:
					fmt.Fprintf(out, "The run of %d was started by hand and goes on. To end it, run: cook stop %d\n", r.Number, r.Number)
				case r.End == "":
					fmt.Fprintf(out, "The scheduled run of %d finishes. To end it at once, run: cook pause --now\n", r.Number)
				default:
					fmt.Fprintf(out, "The scheduled run of %d has ended.\n", r.Number)
					writeState(out, r, outside.Clock.Now())
				}
			}
			first, lists, err := run.GoingLists(cmd.Context(), home, repo)
			if err != nil {
				return err
			}
			for i, list := range lists {
				fmt.Fprintf(out, "%s was started by hand and goes on too. To end all of it, run: cook stop --list %d\n", strings.ToUpper(list[:1])+list[1:], first[i])
			}
			if !scheduled && !paused.Other {
				fmt.Fprintln(out, "No scheduled run is going.")
			}
			return nil
		},
	}
	pause.Flags().BoolVar(&now, "now", false, "also end the scheduled run that is going")
	return pause
}

func newResumeCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "resume",
		Short: "Turn scheduled runs on, and show the next start",
		Long: `Turn scheduled runs on, and show the next start.

Run it in a clone of the repo. The schedule of a new job is off until then. It asks
first as long as no run has opened a pull request that was reviewed. It doesn't make
up for starts that were missed.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, repo, err := here(cmd.Context())
			if err != nil {
				return err
			}
			next, err := run.Resume(cmd.Context(), home, repo, cmd.InOrStdin(), cmd.OutOrStdout())
			if err != nil {
				return err
			}
			if next.IsZero() {
				return errors.New("no start time lies ahead, so nothing starts; correct the schedule in job.toml, commit it and run: cook apply")
			}
			fmt.Fprintf(cmd.OutOrStdout(), "The next start is at %s.\n", next.Local().Format(dayAndTime))
			return nil
		},
	}
}
