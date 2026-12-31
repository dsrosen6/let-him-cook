package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/notify"
	"github.com/dsrosen6/let-him-cook/internal/remove"
	"github.com/spf13/cobra"
)

func newNotifyCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:   "notify [none | github | ntfy | command COMMAND]",
		Short: "Choose how you hear that something needs you, and send a test message",
		Long: `Choose how you hear that something needs you, and send a test message.

The choice holds for every repo on this server and is kept only there. Without one,
cook sends nothing. Without an argument, this shows the ways and asks.

  none      No messages. cook status shows what needs you, and a broken job opens an
            issue.
  github    GitHub's own emails, so cook sends nothing itself. GitHub sends them to
            whoever watches the repo.
  ntfy      A push message through ntfy.sh, with a random topic. Whoever knows the
            topic can read the messages, and so can the operator of ntfy.sh.
  command   A command of your own, which gets the message on its input.

There is a message when a pull request opens or a follow-up finishes, an issue gets a
question or is handed back to you, the job breaks or works again, the Claude token ends
within 14 days, or usage limits or stop times have kept all ready work from starting for
three days.

Your command runs with sh, as your account. It gets PATH as it is now and a few
variables such as HOME, and no token or key. It has two minutes.`,
		Example: `  cook notify
  cook notify ntfy
  cook notify command 'mail -s "let-him-cook" me@example.com'`,
		Args: cobra.MaximumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Getuid() == 0 {
				return errors.New("this was started as root; start it from your own account, which the schedule runs as")
			}
			home, err := os.UserHomeDir()
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			before, err := notify.Read(home)
			if err != nil {
				fmt.Fprintln(out, err) // and this replaces it
			}
			choice, err := chosen(cmd.Context(), remove.NewAsker(cmd.InOrStdin(), out), args, before)
			if err != nil {
				return fmt.Errorf("nothing was changed: %w", err)
			}
			if err := choice.Save(home); err != nil {
				return fmt.Errorf("saving the choice: %w", err)
			}
			return tryOut(cmd.Context(), out, outside, choice)
		},
	}
}

var ways = []notify.Way{notify.None, notify.GitHub, notify.Ntfy, notify.Command}

// chosen returns the choice that the arguments name, or that the person makes.
func chosen(ctx context.Context, ask *remove.Asker, args []string, before notify.Choice) (notify.Choice, error) {
	var way notify.Way
	if len(args) > 0 {
		way = notify.Way(args[0])
	} else {
		now := before.Way
		if now == "" {
			now = "not known"
		}
		answer, err := ask.Ask(ctx, fmt.Sprintf(`How do you want to hear that something needs you? Now it is: %s

  1. none      No messages
  2. github    GitHub's own emails
  3. ntfy      A push message through ntfy.sh
  4. command   A command of your own

Number or name: `, now))
		if err != nil {
			return notify.Choice{}, err
		}
		way = notify.Way(strings.ToLower(answer))
		for i, w := range ways {
			if answer == fmt.Sprint(i+1) {
				way = w
			}
		}
	}
	if len(args) > 1 && way != notify.Command {
		return notify.Choice{}, fmt.Errorf("only command takes something after it; see: cook notify --help")
	}
	switch way {
	case notify.None, notify.GitHub:
		return notify.Choice{Way: way}, nil
	case notify.Ntfy:
		if before.Way == notify.Ntfy && before.Topic != "" { // which a phone may be subscribed to
			return before, nil
		}
		return notify.Choice{Way: way, Topic: notify.NewTopic()}, nil
	case notify.Command:
		line := ""
		if len(args) > 1 {
			line = args[1]
		} else {
			var err error
			if line, err = ask.Ask(ctx, "The command, which gets the message on its input: "); err != nil {
				return notify.Choice{}, err
			}
		}
		if strings.TrimSpace(line) == "" {
			return notify.Choice{}, errors.New("there is no command")
		}
		return notify.Choice{Way: way, Command: line, Path: os.Getenv("PATH")}, nil
	}
	return notify.Choice{}, fmt.Errorf("%q isn't one of the ways: none, github, ntfy or command", way)
}

// tryOut says what the choice means and sends the test message.
func tryOut(ctx context.Context, out io.Writer, outside Outside, choice notify.Choice) error {
	switch choice.Way {
	case notify.None:
		fmt.Fprintln(out, "Saved. No messages are sent. cook status shows what needs you.")
		return nil
	case notify.GitHub:
		fmt.Fprintf(out, `Saved. cook sends nothing itself, so there is no test message. For GitHub's emails:
1. In each repo with a job, choose "Watch", then "All Activity".
2. On %s/settings/notifications, have email on for "Watching".
GitHub also emails you about everything else in those repos. It can't tell you that the
Claude token is about to end, that ready work is held back, or that the job is broken
while the GitHub App or GitHub Issues doesn't work. cook status shows the token and a
broken job.
`, outside.GitHub.Git)
		return nil
	case notify.Ntfy:
		fmt.Fprintf(out, `Saved. Subscribe to this topic in the ntfy app, or open the page:
  %s
  %s/%[1]s
Keep the topic to yourself, because whoever knows it can read the messages. They hold the
names of repos and the titles of issues and pull requests, and ntfy.sh can read them too.
For a new topic, choose none and then ntfy again.
`, choice.Topic, outside.Ntfy)
	case notify.Command:
		fmt.Fprintln(out, "Saved. Trying your command.")
	}
	if err := choice.Send(ctx, outside.Ntfy, notify.Message{
		Headline: "cook can reach you",
		Text:     "This is a test message. From now on there is one when something needs you.",
	}); err != nil {
		return fmt.Errorf("the choice is saved, but the test message couldn't be sent: %w\nTo try again, run: cook notify", err)
	}
	fmt.Fprintln(out, "The test message is sent. If it doesn't arrive, choose again with: cook notify")
	return nil
}
