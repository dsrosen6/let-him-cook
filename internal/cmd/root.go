// Package cmd holds the commands of cook.
package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// Main is cook of this version, and returns the code that its process ends with.
func Main(version string, outside Outside) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := NewRootCmd(version, outside).ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "cook:", err)
		return 1
	}
	return 0
}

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
