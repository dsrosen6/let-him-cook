// Package cmd holds the commands of cook.
package cmd

import "github.com/spf13/cobra"

// NewRootCmd returns the cook command with everything under it.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "cook",
		Short:         "Scheduled builds of ready issues",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE:          func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	root.AddCommand(newInstallCmd(), newApplyCmd(), newHelperCmd(), newAttackCmd())
	return root
}
