package cmd

import (
	"github.com/spf13/cobra"
)

func newRehearseCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:   "rehearse",
		Short: "Show that the schedule can start work, without starting any",
		Long: `Show that the schedule can start work, without starting any.

Run it in a clone of the repo. It has your own systemd start the job the way a timer
does, makes every check of a scheduled start, and shows what would be picked and why. It
ends before any issue or pull request is worked on, and leaves nothing on GitHub.

The checks are: Claude Code, the Claude token, the GitHub App, the repo with its labels
and base branch, a push, the job unit, a stand-in session, one reading of the usage, and
the checks of the repo on the base branch. When one fails, it says why and how to fix
it, and goes on with those that don't need it. Being over a usage limit is no failure. A
reading that can't be made is.

It works while the job is paused. While a shift is going, it starts nothing. Ctrl-C or
closing the terminal ends the rehearsal.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, repo, err := here(cmd.Context())
			if err != nil {
				return err
			}
			// What a run needs and this server lacks, the rehearsal itself has to say.
			r, err := crashReporter(outside, repo, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			return r.Rehearse(cmd.Context())
		},
	}
}
