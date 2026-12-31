package cmd

import (
	"errors"
	"os"

	"github.com/dsrosen6/let-him-cook/internal/remove"
	"github.com/dsrosen6/let-him-cook/internal/update"
	"github.com/spf13/cobra"
)

func newUpdateCmd(version string, outside Outside) *cobra.Command {
	var undo bool
	cmd := &cobra.Command{
		Use:   "update",
		Short: "Update the plugin and cook, or go back to the version before",
		Long: `Update the plugin, and then cook to the plugin's version.

It can be run anywhere. It downloads the new version, which has to match the checksum in
the plugin, shows what is new and which settings were added, and asks. Before the new
version takes over, it has to read every approved copy and pass the test of the job unit.
If it can't, nothing changes.

A run that is going keeps the version that it started with. A shift or a list goes on
with the new one from its next run. The schedule stays on or off, as it was.

When a part that needs root is different, each root command is shown first. After the yes,
no new run starts, and the runs that are going are listed and waited for. Ctrl-C calls
the update off while it waits.

With --undo, it goes back to the version from before the last update in the same way.
That is refused if an approved copy has a setting that the older version doesn't know.
Only one version is kept. The plugin itself stays as it is.`,
		Example: "  cook update\n  cook update --undo",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Getuid() == 0 {
				return errors.New("cook update was started as root; start it from the account that installed cook, and it calls sudo itself")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			server := update.Server{Home: home, Version: version, GitHub: outside.GitHub,
				Ask: remove.NewAsker(cmd.InOrStdin(), cmd.OutOrStdout())}
			if undo {
				return server.Undo(cmd.Context())
			}
			return server.Update(cmd.Context())
		},
	}
	cmd.Flags().BoolVar(&undo, "undo", false, "go back to the version from before the last update")
	return cmd
}

// newUpdatingCmd is what cook update starts another version with. Nobody types it.
func newUpdatingCmd(version string) *cobra.Command {
	return &cobra.Command{
		Use:       "updating STEP",
		Short:     "Take a step of cook update as this version",
		Hidden:    true,
		Args:      cobra.ExactArgs(1),
		ValidArgs: update.Steps(),
		RunE: func(cmd *cobra.Command, args []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			return update.Step(cmd.Context(), cmd.OutOrStdout(), home, version, args[0])
		},
	}
}
