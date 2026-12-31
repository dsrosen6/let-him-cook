package cmd

import (
	"errors"
	"os"

	"github.com/dsrosen6/let-him-cook/internal/remove"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/spf13/cobra"
)

func newUninstallCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:   "uninstall",
		Short: "Remove cook from this server: every job, the units, the rule, the job account, both tokens and the program",
		Long: `Remove cook from this server: every job, the units, the rule, the job account, both
tokens, clones, caches and the program.

It can be run anywhere, also after an installation that stopped halfway. It first
asks about runs and lists that are going, lists unfinished work and finished work that
waits to be pushed, and offers to save both as local branches in a clone.

Everything that goes and every command that needs root is shown before anything is
removed, and nothing is without a yes. Pull requests, branches, labels and the job
files in the repos stay. At the end it says where to revoke the GitHub App's key and
the Claude token. To remove the job of one repo only, see: cook apply --help`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Getuid() == 0 {
				return errors.New("cook uninstall was started as root; start it from the account that installed cook, and it calls sudo itself")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			server := remove.Server{Home: home, GitHub: outside.GitHub, Now: outside.Clock.Now(),
				Runner: func(repo string) (run.Runner, error) { return crashReporter(outside, repo, out) }}
			return server.All(cmd.Context(), remove.NewAsker(cmd.InOrStdin(), out))
		},
	}
}
