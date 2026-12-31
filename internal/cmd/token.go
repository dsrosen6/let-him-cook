package cmd

import (
	"context"
	"errors"
	"os"

	"github.com/dsrosen6/let-him-cook/internal/claude"
	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/token"
	"github.com/spf13/cobra"
)

func newAppCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:   "app",
		Short: "Enter the GitHub App of this server, which is checked and then saved",
		Long: `Enter the GitHub App of this server, which is checked and then saved.

Run it in a clone of a repo that the App is for. It asks for the App's Client ID and
private key, and says how to create an App and what it may do. The runner makes tokens
with the key that end after an hour and are good for one repo. No session or check
gets the key or such a token.

One App does for every repo on this server. To add a repo, install the App on it on
GitHub, then run cook install in a clone of it.`,
		Args: cobra.NoArgs,
		RunE: enter(outside, gitHubApp),
	}
}

func newTokenCmd(outside Outside) *cobra.Command {
	parent := &cobra.Command{
		Use:   "token",
		Short: "Replace the Claude token",
		Args:  cobra.NoArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	parent.AddCommand(&cobra.Command{
		Use:   "claude",
		Short: "Enter the Claude token of this server, which is checked and then saved",
		Long: `Enter the Claude token of this server, which is checked and then saved.

Every session signs in with it. The checks that the runner starts don't get it.`,
		Args: cobra.NoArgs,
		RunE: enter(outside, claudeToken),
	})
	return parent
}

func enter(outside Outside, which func(context.Context, Outside) (token.Token, error)) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		if os.Getuid() == 0 {
			return errors.New("this was started as root; start it from your own account, which keeps the App's key and the token")
		}
		t, err := which(cmd.Context(), outside)
		if err != nil {
			return err
		}
		return t.Enter(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
	}
}

func gitHubApp(ctx context.Context, outside Outside) (token.Token, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return token.Token{}, err
	}
	repo, err := job.CurrentRepo(ctx)
	if err != nil {
		return token.Token{}, err
	}
	return token.GitHub(outside.GitHub, home, repo, outside.Clock.Now)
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
		if err := claude.CheckToken(ctx, program, text); err != nil {
			return err
		}
		return run.ForgetUsage(home) // it may be another account's
	}), nil
}
