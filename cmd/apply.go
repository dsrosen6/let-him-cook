package cmd

import (
	"os"

	"github.com/dsrosen6/let-him-cook/apply"
	"github.com/spf13/cobra"
)

func newApplyCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "apply",
		Short: "Show what changed in the job files, and approve it by typing back a code",
		Long: `Show what changed in the job files, and approve it by typing back a code.

It compares the job files in the last commit with the approved copy on this
server. Scheduled work follows only the approved copy, so a change to the files
does nothing until it is applied.

It also writes the start times of the schedule as timers of your own systemd. A
schedule that is off stays off until cook resume.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			return apply.Run(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), home)
		},
	}
}
