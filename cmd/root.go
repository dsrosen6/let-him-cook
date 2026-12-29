// Package cmd holds the commands of cook.
package cmd

import "github.com/spf13/cobra"

// NewRootCmd returns the cook command of this version, with everything under it.
func NewRootCmd(version string, outside Outside) *cobra.Command {
	root := &cobra.Command{
		Use:           "cook",
		Short:         "Scheduled builds of ready issues",
		Version:       version,
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.AddCommand(newInstallCmd(outside), newAppCmd(outside), newTokenCmd(outside), newApplyCmd(outside), newRunCmd(outside), newStatusCmd(version, outside), newLogsCmd(), newStopCmd(outside), newRehearseCmd(outside), newPauseCmd(outside), newResumeCmd(), newNotifyCmd(outside), newUnfinishedCmd(), newUpdateCmd(version, outside), newUninstallCmd(outside), newUpdatingCmd(version), newCarryOutCmd(outside), newCarryOutListCmd(outside), newNoteStartCmd(outside), newShiftCmd(outside), newReportCrashCmd(outside), newHelperCmd(), newAttackCmd(), newStandInCmd(), newWorkspaceCmd())
	return root
}
