package cmd

import (
	"os"

	"github.com/dsrosen6/let-him-cook/install"
	"github.com/dsrosen6/let-him-cook/jobunit"
	"github.com/spf13/cobra"
)

func newInstallCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Create the job account, the job units and the root rule, then attack the units to test them",
		Long: `Create the job account, the job units and the root rule, then attack the units to
test them. The rule lets this account start and stop job units without a password,
and nothing else.

Every command that needs root is shown before any of them runs, and nothing runs
without a yes. Running it again repairs what is missing and changes nothing else.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			return install.Run(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), home, jobunit.Systemd{})
		},
	}
}
