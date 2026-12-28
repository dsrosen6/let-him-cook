package cmd

import (
	"fmt"
	"os"
	"strconv"

	"github.com/dsrosen6/let-him-cook/claude"
	"github.com/dsrosen6/let-him-cook/github"
	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/jobunit"
	"github.com/dsrosen6/let-him-cook/limit"
	"github.com/dsrosen6/let-him-cook/run"
	"github.com/dsrosen6/let-him-cook/token"
	"github.com/spf13/cobra"
)

// Outside is what lies outside the program and has a stand-in in the tests.
// System commands have theirs on PATH.
type Outside struct {
	GitHub github.Server
	Clock  run.Clock
}

func newRunCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:   "run ISSUE",
		Short: "Build an issue and open a pull request for it",
		Long: `Build an issue and open a pull request for it.

Run it in a clone of the repo. A session builds the issue in a workspace of its
own, which starts from the newest commit of the base branch on GitHub. Your clone
isn't used. The settings are those of the approved copy, which cook apply updates.`,
		Example: "  cook run 12",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil || number < 1 {
				return fmt.Errorf("%q isn't the number of an issue; write for example: cook run 12", args[0])
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			repo, err := job.CurrentRepo(cmd.Context())
			if err != nil {
				return err
			}
			claudeCode, err := claude.Program()
			if err != nil {
				return err
			}
			check, err := limit.NewCheck(jobunit.TokenPath())
			if err != nil {
				return err
			}
			return run.Runner{
				Home:     home,
				Repo:     repo,
				Claude:   claudeCode,
				Tracker:  outside.GitHub.Repo(repo, check, token.GitHubPath(home, repo)),
				Sessions: claude.Code{},
				Clock:    outside.Clock,
				Out:      cmd.OutOrStdout(),
			}.Build(cmd.Context(), number)
		},
	}
}
