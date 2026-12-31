package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/apply"
	"github.com/dsrosen6/let-him-cook/internal/claude"
	"github.com/dsrosen6/let-him-cook/internal/install"
	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/limit"
	"github.com/dsrosen6/let-him-cook/internal/remove"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/update"
	"github.com/spf13/cobra"
)

// trackerTime is how long cook status waits for GitHub.
const trackerTime = 45 * time.Second

func newStatusCmd(version string, outside Outside) *cobra.Command {
	return &cobra.Command{
		Use:   "status [NUMBER]",
		Short: "Show what the job is doing and what needs you, or the runs of an issue or pull request",
		Long: `Show what the job of this repo is doing, when it starts next, and why it isn't doing
more.

Run it in a clone of the repo. It says whether the job is working, rehearsing, idle,
paused or broken, how the last start and the last rehearsal ended, and what is wrong,
each with the smallest fix. It names what is going on now, also when that is no run, and
shows the last usage figures with their age. Then it asks GitHub what waits on a person,
and why other work isn't picked. Without GitHub, it shows the rest.

It starts no session and changes nothing about the job or on GitHub.

With a number, it shows the runs of that issue or pull request: the step that a run is
at, or how it ended and what to do. For a number that waits in a list of cook run, it
shows which list that is and what comes before it. That asks GitHub nothing.`,
		Example: "  cook status\n  cook status 12",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			number := 0
			if len(args) > 0 {
				var err error
				if number, err = numberOf(args[0], "cook status"); err != nil {
					return err
				}
			}
			home, repo, err := here(cmd.Context())
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if number > 0 {
				return writeRuns(cmd.Context(), out, home, repo, number, outside.Clock)
			}
			// What the parts of a run say on the way isn't for this.
			r, err := crashReporter(outside, repo, io.Discard)
			if err != nil {
				return err
			}
			return writeOverview(cmd.Context(), out, r, version)
		},
	}
}

func writeOverview(ctx context.Context, out io.Writer, r run.Runner, version string) error {
	keeps, err := remove.Keeps(r.Home, r.Repo)
	if err != nil {
		return fmt.Errorf("looking for what this server keeps of %s: %w", r.Repo, err)
	}
	committed, compareErr := apply.Compare(ctx, r.Home, r.Repo)
	var unread []string
	if compareErr != nil {
		unread = append(unread, fmt.Sprintf("Whether the job files of the last commit are applied: %v", compareErr))
	}
	if !keeps {
		fmt.Fprintf(out, "This server has no job for %s.\n", r.Repo)
		writeProblems(out, "What is missing for one:", []run.Problem{notSetUp(r.Home, committed, compareErr == nil)})
		writeUnread(out, unread)
		return nil
	}

	o := r.Overview(ctx)
	problems := missing()
	o.Lacks = len(problems) > 0
	if o.Gone {
		problems = append(problems, halfRemoved(committed, compareErr == nil, len(install.MissingUnits()) > 0))
	} else if compareErr == nil {
		problems = append(problems, notApplied(committed, o.Damaged)...)
	}
	problems = append(problems, o.Problems...)
	problems = append(problems, waitingUpdate(ctx, version)...)

	fmt.Fprintf(out, "%s is %s.\n", strings.ToUpper(o.Name[:1])+o.Name[1:], o.State)
	writeLines(out, "", o.Times)
	writeProblems(out, "What needs you:", problems)
	if len(o.Going) > 0 {
		var lines []string
		for _, line := range o.Going {
			lines = append(lines, "- "+line)
		}
		writeLines(out, "\nGoing on now. To follow a run, run cook status with its number:", lines)
	}
	if len(o.Usage) > 0 {
		fmt.Fprintf(out, "\n%s\n", job.Printable(strings.Join(o.Usage, "\n")))
	}

	// The rest can take a while.
	asking, cancel := context.WithTimeout(ctx, trackerTime)
	defer cancel()
	answered := run.SayIfSlow(out)
	t := r.LookAtTracker(asking, o)
	answered()
	if ctx.Err() != nil {
		return errors.New("it was interrupted before GitHub had answered")
	}
	writeProblems(out, "On GitHub:", t.Problems)
	if t.Waiting != nil {
		writeItems(out, "Waits on a person:", "Nothing waits on a person.", t.Waiting)
	}
	if t.Next != "" {
		fmt.Fprintf(out, "\n%s\n", job.Printable(t.Next))
	}
	if t.Passed != nil {
		none := "No other work is passed over."
		if t.Next == "" {
			none = "No issue and no pull request of cook's is ready, and none of those pull requests has a conflict or checks that fail once it is merged."
		}
		writeItems(out, "Passed over:", none, t.Passed)
	}
	writeUnread(out, slices.Concat(unread, o.Unread, t.Unread))
	return nil
}

// missing returns what every run needs and this server doesn't have.
func missing() []run.Problem {
	var problems []run.Problem
	if gone := install.MissingUnits(); len(gone) > 0 {
		problems = append(problems, run.Problem{
			What: "cook isn't installed as a whole, so no run can start. This is missing: " + strings.Join(gone, ", "),
			Fix:  "cook install. If cook uninstall stopped partway, finish that instead with: cook uninstall"})
	} else if _, err := limit.NewCheck(jobunit.TokenPath()); err != nil {
		problems = append(problems, run.ProblemOf(err))
	}
	if _, err := claude.Program(); err != nil {
		problems = append(problems, run.ProblemOf(err))
	}
	return problems
}

// waitingUpdate says that the plugin is newer than cook. Without the plugin or Claude Code,
// there is nothing to say here.
func waitingUpdate(ctx context.Context, version string) []run.Problem {
	plugin, found, err := claude.FindPlugin(ctx)
	if err != nil || !found {
		return nil
	}
	if order, err := update.Compare(plugin.Version, version); err != nil || order <= 0 {
		return nil
	}
	return []run.Problem{{
		What: fmt.Sprintf("Version %s of cook is waiting. The plugin has it already, and all scheduled work goes on with version %s until you take it.", plugin.Version, version),
		Fix:  "To see what is new and take it, run: cook update"}}
}

func lastCommit(c apply.Comparison) string {
	if c.Branch == "" || c.Branch == "HEAD" { // no branch is checked out
		return "the last commit here"
	}
	return "the last commit here, on " + c.Branch + ","
}

// notApplied says what cook apply would change.
func notApplied(c apply.Comparison, damaged bool) []run.Problem {
	var problems []run.Problem
	switch c.Kind {
	case apply.Different:
		if !damaged { // which is a problem of its own, with the same fix
			problems = append(problems, run.Problem{
				What: fmt.Sprintf("The job files of %s differ from the approved copy, which is what the job follows.", lastCommit(c)),
				Fix:  "To see the changes and approve them, run: cook apply"})
		}
	case apply.NoJob, apply.NoJobFiles:
		problems = append(problems, run.Problem{
			What: fmt.Sprintf("There is no job any more in %s but this server still has it.", lastCommit(c)),
			Fix:  "If that is meant, remove it here too with: cook apply"})
	case apply.Unusable:
		problems = append(problems, run.Problem{
			What: fmt.Sprintf("The job files of %s can't be applied: %v", lastCommit(c), c.Err),
			Fix:  "correct them, commit that and run: cook apply"})
	}
	if c.Uncommitted {
		problems = append(problems, run.Problem{
			What: fmt.Sprintf("Changes in %s aren't committed, so cook apply leaves them out.", job.Folder),
			Fix:  "commit them, then run: cook apply"})
	}
	return problems
}

// halfRemoved is for a job without an approved copy, of which this server still keeps
// something.
func halfRemoved(c apply.Comparison, known, uninstalled bool) run.Problem {
	p := run.Problem{What: "The job is partly removed: its approved copy is gone, and this server still keeps the rest. " +
		"So no run starts. Either cook apply or cook uninstall stopped partway, or one of them is still at it in another terminal."}
	switch {
	case uninstalled:
		p.Fix = "To finish that, run: cook uninstall"
	case known && (c.Kind == apply.NoJob || c.Kind == apply.NoJobFiles):
		p.Fix = "To finish that, run: cook apply"
	default:
		p.Fix = fmt.Sprintf("To have the job again, run: cook apply. To finish the removal, delete %s/jobs, commit that and run: cook apply", job.Folder)
	}
	return p
}

// notSetUp is for a repo of which this server keeps nothing.
func notSetUp(home string, c apply.Comparison, known bool) run.Problem {
	if len(install.MissingUnits()) > 0 {
		p := run.Problem{What: "cook isn't installed on this server.", Fix: "cook install"}
		if _, err := os.Stat(job.ServerFolder(home)); err == nil {
			p.What = "cook isn't installed as a whole on this server."
			p.Fix = "cook install. If cook uninstall stopped partway, finish that instead with: cook uninstall"
		}
		return p
	}
	switch {
	case known && c.Kind == apply.Different:
		return run.Problem{What: fmt.Sprintf("The job files of %s aren't applied on this server.", lastCommit(c)),
			Fix: "To see and approve them, run: cook apply"}
	case known && c.Kind == apply.Unusable:
		return notApplied(c, false)[0]
	}
	return run.Problem{What: fmt.Sprintf("The last commit here has no job in %s.", job.Folder),
		Fix: "add one there, commit it and run: cook apply"}
}

func writeProblems(out io.Writer, title string, problems []run.Problem) {
	var lines []string
	for _, p := range problems {
		lines = append(lines, "- "+strings.ReplaceAll(p.What, "\n", "\n  "))
		if p.Fix != "" {
			fix := p.Fix
			if !strings.HasPrefix(fix, "To ") {
				fix = "To fix it: " + fix
			}
			lines = append(lines, "  "+fix)
		}
	}
	if len(lines) > 0 {
		writeLines(out, "\n"+title, lines)
	}
}

func writeItems(out io.Writer, title, none string, items []run.Item) {
	if len(items) == 0 {
		fmt.Fprintf(out, "\n%s\n", none)
		return
	}
	fmt.Fprintf(out, "\n%s\n", title)
	for _, item := range items {
		fmt.Fprintf(out, "  %d: %s\n     %s\n", item.Number, job.Printable(item.Title), job.Printable(item.Why))
	}
}

func writeUnread(out io.Writer, unread []string) {
	var lines []string
	for _, line := range unread {
		lines = append(lines, "- "+line)
	}
	if len(lines) > 0 {
		writeLines(out, "\nThis couldn't be read:", lines)
	}
}

// writeLines prints lines under a title, if there is one, which then stand further in.
func writeLines(out io.Writer, title string, lines []string) {
	in := ""
	if title != "" {
		fmt.Fprintln(out, title)
		in = "  "
	}
	for _, line := range lines {
		fmt.Fprintf(out, "%s%s\n", in, strings.ReplaceAll(job.Printable(line), "\n", "\n"+in))
	}
}
