package cmd

import (
	"context"
	"fmt"
	"io"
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
		Use:   "run [NUMBER...]",
		Short: "Build issues or continue pull requests in the background, or show what would be picked next",
		Long: `Build an issue in the background and open a pull request for it.

Run it in a clone of the repo. A session builds the issue in a workspace of its
own, which starts from the newest commit of the base branch on GitHub. Your clone
isn't used. The settings are those of the approved copy, which cook apply updates.

The terminal follows the run. Ctrl-C or closing the terminal ends only that.
The issue needs no ready label and can be assigned to anyone. Finished work that waits
to be pushed goes first, and nothing new starts until it is pushed or dropped.
The usage limits of the schedule don't count. The last figures are shown first, with
their age.

With the number of a pull request that cook opened, a new session answers the comments
there that have no answer yet, resolves a conflict with the base branch, and pushes the
result on top.

With several numbers, it works through them as a list, one run after another in the
order given. Each run is like that of cook run with this number alone. All questions and
refusals come before the first one, and nothing starts until every number can have a
run. A number that can't have one any more at its turn is skipped. The list goes on
after a run that failed, and ends when no other run could work either: the job is broken,
a usage limit of Claude is reached, or finished work can't be pushed. A reboot ends it
too. cook stop 12 ends one run of it or takes a number off, and cook stop --list 12 ends
the whole list that 12 is in.

Without a number, it shows what would be picked next, and why every other ready issue
and every other pull request with a new comment or a conflict is passed over. That
starts nothing and changes nothing on GitHub.`,
		Example: "  cook run 12\n  cook run 64 71 62\n  cook run",
		Args:    cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			var numbers []int
			for _, arg := range args {
				number, err := numberOf(arg, "cook run")
				if err != nil {
					return err
				}
				numbers = append(numbers, number)
			}
			repo, err := job.CurrentRepo(cmd.Context())
			if err != nil {
				return err
			}
			r, err := runner(outside, repo, cmd.OutOrStdout())
			if err != nil {
				return err
			}
			switch len(numbers) {
			case 0:
			case 1:
				return r.ByHand(cmd.Context(), numbers[0], cmd.InOrStdin())
			default:
				return r.ListByHand(cmd.Context(), numbers, cmd.InOrStdin())
			}
			waiting, err := run.FinishedWork(r.Home, repo)
			if err != nil {
				return err
			}
			for _, w := range waiting {
				fmt.Fprintf(cmd.OutOrStdout(), "The finished work of %d waits to be pushed. The next start tries that first, and starts nothing new until it works.\n"+
					"To drop it, run: cook stop %d\n\n", w.Number, w.Number)
			}
			choice, err := r.Pick(cmd.Context())
			if err != nil {
				return err
			}
			writeChoice(cmd.OutOrStdout(), repo, choice)
			return nil
		},
	}
}

func writeChoice(out io.Writer, repo string, choice run.Choice) {
	next := choice.Next
	switch {
	case next.Number > 0:
		fmt.Fprintf(out, "Next in %s is %s: %s\nNothing was started. To start it now, run: cook run %d\n",
			repo, next, job.Printable(next.Title), next.Number)
	case len(choice.Skipped) > 0:
		fmt.Fprintf(out, "Nothing in %s would be picked now.\n", repo)
	default:
		fmt.Fprintf(out, "Nothing in %s would be picked now, because no open issue has the ready label and no pull request of cook's has a new comment or a conflict.\n", repo)
	}
	if len(choice.Skipped) > 0 {
		fmt.Fprintln(out, "\nPassed over:")
	}
	for _, skipped := range choice.Skipped {
		writeItem(out, skipped.Number, skipped.Title, skipped.Why)
	}
}

func writeItem(out io.Writer, number int, title, why string) {
	fmt.Fprintf(out, "  %d: %s\n     %s\n", number, job.Printable(title), job.Printable(why))
}

// newCarryOutCmd is what cook run starts in the background. Nobody types it.
func newCarryOutCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:    "carry-out REPO RUN",
		Short:  "Carry out a run that cook run prepared",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			const firstExtraFile = 3
			claim := run.ClaimHandedIn(firstExtraFile)
			r, err := runner(outside, args[0], io.Discard)
			if err != nil {
				return err
			}
			// Its error is in the record by now, and in the log.
			_ = r.CarryOut(cmd.Context(), args[1], claim)
			return nil
		},
	}
}

// newCarryOutListCmd is what cook run starts in the background for several numbers.
// Nobody types it.
func newCarryOutListCmd(outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:    "carry-out-list REPO LIST",
		Short:  "Take one run after another of a list that cook run prepared",
		Hidden: true,
		Args:   cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			r, err := runner(outside, args[0], cmd.OutOrStdout())
			if err != nil {
				return err
			}
			return r.CarryOutList(cmd.Context(), args[1])
		},
	}
}

func runner(outside Outside, repo string, out io.Writer) (run.Runner, error) {
	r, err := crashReporter(outside, repo, out)
	if err != nil {
		return run.Runner{}, err
	}
	if r.Claude, err = claude.Program(); err != nil {
		return run.Runner{}, err
	}
	_, err = limit.NewCheck(jobunit.TokenPath())
	return r, err
}

// crashReporter is a runner that can only say what is wrong, so it does without what a
// run needs and may be what is missing.
func crashReporter(outside Outside, repo string, out io.Writer) (run.Runner, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return run.Runner{}, err
	}
	// Without the Claude token, the check lets nothing through.
	check, _ := limit.NewCheck(jobunit.TokenPath())
	return run.Runner{
		Home:     home,
		Repo:     repo,
		Tracker:  outside.GitHub.Repo(repo, check, token.AppPath(home), outside.Clock.Now),
		Sessions: claude.Code{},
		Clock:    outside.Clock,
		Out:      out,
	}, nil
}

func numberOf(arg, command string) (int, error) {
	number, err := strconv.Atoi(arg)
	if err != nil || number < 1 {
		return 0, fmt.Errorf("%q isn't the number of an issue or pull request; write for example: %s 12", arg, command)
	}
	return number, nil
}

// here returns the maintainer's home folder and the repo of the current folder.
func here(ctx context.Context) (home, repo string, err error) {
	if home, err = os.UserHomeDir(); err != nil {
		return "", "", err
	}
	repo, err = job.CurrentRepo(ctx)
	return home, repo, err
}
