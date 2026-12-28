package cmd

import (
	"context"
	"errors"
	"os"

	"github.com/dsrosen6/let-him-cook/claude"
	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/token"
	"github.com/spf13/cobra"
)

func newTokenCmd(outside Outside) *cobra.Command {
	parent := &cobra.Command{
		Use:   "token",
		Short: "Replace the GitHub token or the Claude token",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	enter := func(which func(context.Context, Outside) (token.Token, error)) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, _ []string) error {
			if os.Getuid() == 0 {
				return errors.New("this was started as root; start it from your own account, which keeps the tokens")
			}
			t, err := which(cmd.Context(), outside)
			if err != nil {
				return err
			}
			return t.Enter(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
		}
	}
	parent.AddCommand(
		&cobra.Command{
			Use:   "github",
			Short: "Enter the GitHub token of a repo, which is checked and then saved",
			Long: `Enter the GitHub token of a repo, which is checked and then saved.

Run it in a clone of the repo. The runner uses this token for all it does on
GitHub, and no session or check gets it.`,
			Args: cobra.NoArgs,
			RunE: enter(gitHubToken),
		},
		&cobra.Command{
			Use:   "claude",
			Short: "Enter the Claude token of this server, which is checked and then saved",
			Long: `Enter the Claude token of this server, which is checked and then saved.

Every session signs in with it. The checks that the runner starts don't get it.`,
			Args: cobra.NoArgs,
			RunE: enter(claudeToken),
		},
	)
	return parent
}

func gitHubToken(ctx context.Context, outside Outside) (token.Token, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return token.Token{}, err
	}
	repo, err := job.CurrentRepo(ctx)
	if err != nil {
		return token.Token{}, err
	}
	return token.GitHub(outside.GitHub, home, repo)
}

func claudeToken(_ context.Context, outside Outside) (token.Token, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return token.Token{}, err
	}
	program, err := claude.Program()
	if err != nil {
		return token.Token{}, err
	}
	return token.Claude(home, outside.Clock.Now(), func(ctx context.Context, text string) error {
		return claude.CheckToken(ctx, program, text)
	}), nil
}
