package cmd

import (
	"errors"
	"os"

	"github.com/dsrosen6/let-him-cook/internal/install"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/token"
	"github.com/spf13/cobra"
)

func newInstallCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:   "install",
		Short: "Create the job account, the job units and the root rule, test the units, and ask for the GitHub App and the Claude token",
		Long: `Create the job account, the job units and the root rule, then attack the units to
test them. The rule lets this account start and stop job units without a password,
and nothing else.

It then lists the files in /usr, /etc and /opt that a session could read and whose
names suggest a secret, such as .env or tls.key, with the command that closes each one
off. It changes none of them.

After that, it asks for the GitHub App as which the runner works, and for the Claude token,
and checks each before it saves it. Run it in a clone of the repo. For another repo,
run it in a clone of that one: it says whether the App can work there.

Every command that needs root is shown before any of them runs, and nothing runs
without a yes. Running it again repairs what is missing and changes nothing else.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if os.Getuid() == 0 {
				return errors.New("cook install was started as root; start it from your own account, and it calls sudo itself")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			if err := run.NotUpdating(home); err != nil {
				return err
			}
			forGitHub, err := gitHubApp(cmd.Context(), outside)
			if err != nil {
				return err
			}
			forClaude, err := claudeToken(cmd.Context(), outside)
			if err != nil {
				return err
			}
			return install.Run(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), home, jobunit.Systemd{},
				[]token.Token{forGitHub, forClaude})
		},
	}
}
