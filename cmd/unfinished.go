package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/run"
	"github.com/dsrosen6/let-him-cook/workspace"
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
				what := u.Work.String() // such as issue 12
				waits := ""
				if u.Waits {
					waits = ", finished and waiting to be pushed"
				}
				fmt.Fprintf(out, "\n%s, from the run of %s%s\n", strings.ToUpper(what[:1])+what[1:], u.Started.Local().Format("2006-01-02 15:04:05"), waits)
				for _, bundle := range u.Bundles {
					branches := fmt.Sprintf("unfinished/%d-%s", u.Work.Number, u.Started.Format("20060102T150405Z"))
					if name := filepath.Base(bundle); name != workspace.Bundle {
						branches += "-" + strings.TrimSuffix(name, ".bundle") // such as -first-try
					}
					fmt.Fprintf(out, "  git fetch '%s' '%s*:refs/heads/%s/*'\n", bundle, workspace.BundleRefs, branches)
				}
			}
			fmt.Fprintf(out, "\nThe schedule deletes such work %d days after its run ended, but not while its pull request is open or it waits to be pushed.\n", run.KeepUnfinishedDays)
			return nil
		},
	}
}
