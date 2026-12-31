package cmd

import (
	"fmt"
	"os"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
	"github.com/spf13/cobra"
)

func newUnfinishedCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unfinished",
		Short: "List the work of runs that never became a pull request",
		Long: `List the work of runs that never became a pull request.

Run it in a clone of the repo. The work is kept on this server only, with the
changes that a session never committed. The printed commands bring it into the
clone as branches. The schedule deletes the work 30 days after its run ended, but
not while the pull request that it was for is open.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			repo, err := job.CurrentRepo(cmd.Context())
			if err != nil {
				return err
			}
			all, err := run.ListUnfinished(home, repo)
			if err != nil {
				return fmt.Errorf("listing the unfinished work of %s: %w", repo, err)
			}
			out := cmd.OutOrStdout()
			if len(all) == 0 {
				fmt.Fprintf(out, "There is no unfinished work of %s.\n", repo)
				return nil
			}
			fmt.Fprintf(out, "Unfinished work of %s. To get it as branches, run git fetch origin and then the command under it.\n", repo)
			for _, u := range all {
				fmt.Fprintf(out, "\n%s\n", u)
				for _, bundle := range u.Bundles {
					fmt.Fprintf(out, "  git fetch '%s' '%s*:refs/heads/%s/*'\n", bundle, workspace.BundleRefs, u.Branches(bundle))
				}
			}
			fmt.Fprintf(out, "\nThe schedule deletes such work %d days after its run ended, but not while its pull request is open or it waits to be pushed.\n", run.KeepUnfinishedDays)
			return nil
		},
	}
}
