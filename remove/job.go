// Package remove takes a job, or all of cook, off this server, without losing work that
// the maintainer didn't know about.
package remove

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/run"
	"github.com/dsrosen6/let-him-cook/schedule"
	"github.com/dsrosen6/let-him-cook/workspace"
)

// Keeps says whether this server keeps anything of a repo.
func Keeps(home, repo string) (bool, error) {
	entries, err := os.ReadDir(job.StateFolder(home, repo))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	if slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() != "schedule.lock" }) {
		return true, nil
	}
	return schedule.Has(home, repo)
}

// Repo removes all that this server keeps of the runner's repo, which has no job any
// more. The clone is that of the maintainer. Confirm asks for the last word, with all said
// before it.
func Repo(ctx context.Context, ask *Asker, r run.Runner, clone string, confirm func() error) error {
	out := ask.Out
	if err := EndRuns(ctx, ask, r.Home, r.Repo); err != nil {
		return err
	}
	unfetched, err := r.Rescue(ctx)
	if err != nil {
		return fmt.Errorf("nothing was removed, because what a killed run left can't be kept: %w\n"+
			"cook install repairs the job unit, which that needs. Then run cook apply again", err)
	}
	work, err := saveWork(ctx, ask, r.Home, r.Repo, clone)
	if err != nil {
		return err
	}
	work.addUnfetched(r.Repo, unfetched)
	fmt.Fprintf(out, "\nThis is removed from this server for good: the timers of %s, its approved copy, logs and records, and the runner's own clone.\n", r.Repo)
	work.sayLost(out)
	fmt.Fprintln(out, "\nThese stay:")
	sayOnGitHub(out, r.Home, []string{r.Repo})
	fmt.Fprintf(out, "  - The job files that the repo still has in %s.\n"+
		"  - What every job on this server shares, such as the GitHub App, the Claude token and the job account. The App also stays installed on the repo.\n"+
		"  - Empty folders with the names of its runs, which only root can delete, and the cache that all jobs share. cook uninstall deletes both.\n\n", job.Folder)
	if err := confirm(); err != nil {
		return err
	}
	restore, err := seal(ctx, r.Home, "cook apply", work)
	if err != nil {
		return err
	}
	if len(unfetched) > 0 {
		if err := r.EndInterrupted(ctx); err != nil {
			return errors.Join(fmt.Errorf("nothing was removed, but the schedule is off until cook resume: %w; "+
				"cook install repairs the job unit, which that needs. Then run cook apply again", err), restore())
		}
	}
	if err := drop(ctx, r.Home, r.Repo); err != nil {
		return fmt.Errorf("%w; fix that and run cook apply again", err)
	}
	fmt.Fprintf(out, "Removed. This server keeps nothing of %s any more.\n", r.Repo)
	left, err := run.Repos(r.Home)
	if err == nil && len(left) == 0 {
		fmt.Fprintln(out, "No other repo has a job here. To remove the rest of cook too, run: cook uninstall")
	}
	return nil
}

// EndRuns asks what to do about the runs that go on in the repos, and does it. After it,
// none goes on. If there were some, the schedules are off.
func EndRuns(ctx context.Context, ask *Asker, home string, repos ...string) error {
	out := ask.Out
	if err := run.NotUpdating(home); err != nil {
		return err
	}
	var busy []string
	for _, repo := range repos {
		g, err := run.GoingOn(ctx, home, repo)
		if err != nil {
			return fmt.Errorf("looking for runs of %s that go on: %w", repo, err)
		}
		if !g.Any() {
			continue
		}
		if busy = append(busy, repo); len(busy) == 1 {
			fmt.Fprintln(out, "Nothing can be removed while something goes on:")
		}
		for _, line := range g.Lines() {
			fmt.Fprintf(out, "  - In %s, %s\n", repo, line)
		}
	}
	if len(busy) == 0 {
		return nil
	}
	answer, err := ask.Ask(ctx, "Type w to wait until all of that has ended, or e to end it now. That keeps the work of a run and leaves its issue as it was, and nothing more of a list is started.\n"+
		"In both cases the schedule is turned off first. Anything else changes nothing: ")
	if err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	now := strings.EqualFold(answer, "e")
	if !now && !strings.EqualFold(answer, "w") {
		return errors.New("nothing was changed, because the answer was neither w nor e")
	}
	for _, repo := range repos {
		if off, err := turnOff(ctx, home, repo); err != nil {
			return err
		} else if off {
			fmt.Fprintf(out, "The schedule of %s is off now, whatever you answer next. cook resume turns it on again.\n", repo)
		}
	}
	for _, repo := range busy {
		if err := run.AwaitEnd(ctx, home, repo, now, out); err != nil {
			return fmt.Errorf("nothing was removed, and the schedule is off until cook resume: %w", err)
		}
	}
	fmt.Fprintln(out, "Nothing goes on any more.")
	return nil
}

// Quiet turns the schedule of a repo off, and returns an error when something goes on all
// the same.
func Quiet(ctx context.Context, home, repo string) error {
	if _, err := turnOff(ctx, home, repo); err != nil {
		return err
	}
	g, err := run.GoingOn(ctx, home, repo)
	if err != nil {
		return err
	}
	if len(g.Lists) > 0 {
		return fmt.Errorf("a list of runs of %s started in the meantime", repo)
	}
	if g.Rehearsal {
		return fmt.Errorf("a rehearsal of %s started in the meantime", repo)
	}
	if g.Shift && len(g.Runs) == 0 {
		return fmt.Errorf("a shift of the schedule of %s started in the meantime", repo)
	}
	if g.Any() {
		return fmt.Errorf("a run of %s started in the meantime", repo)
	}
	return nil
}

// turnOff turns the schedule of a repo off, if it has one.
func turnOff(ctx context.Context, home, repo string) (has bool, err error) {
	has, err = schedule.Has(home, repo)
	if err == nil && has {
		err = schedule.TurnOff(ctx, home, repo)
	}
	if err != nil {
		return false, fmt.Errorf("turning the schedule of %s off: %w", repo, err)
	}
	return has, nil
}

// kept is the work that is only on this server, of one or more repos.
type kept struct {
	repos []string
	known map[string]bool // each run with such work
	lost  []string        // that isn't saved elsewhere
}

func (k *kept) add(other kept) {
	k.repos = append(k.repos, other.repos...)
	k.lost = append(k.lost, other.lost...)
	if k.known == nil {
		k.known = map[string]bool{}
	}
	for run := range other.known {
		k.known[run] = true
	}
}

func (k *kept) addUnfetched(repo string, runs []string) {
	for _, run := range runs {
		k.lost = append(k.lost, fmt.Sprintf("%s: What the interrupted run %s may have made, because it can't be fetched", repo, run))
	}
}

func (k *kept) sayLost(out io.Writer) {
	if len(k.lost) == 0 {
		return
	}
	fmt.Fprintln(out, "\nThis work is saved nowhere else, so it is LOST then:")
	for _, line := range k.lost {
		fmt.Fprintf(out, "  - %s\n", line)
	}
}

// workOf returns all work of a repo that git can save: what is unfinished, what is finished
// and waits to be pushed, and what runs left out of their pull requests.
func workOf(home, repo string) ([]run.Unfinished, error) {
	all, err := run.ListUnfinished(home, repo)
	if err != nil {
		return nil, err
	}
	leftOut, err := run.ListLeftOut(home, repo)
	return append(all, leftOut...), err
}

// saveWork lists the unfinished work of a repo, and the finished work that waits to be
// pushed, and offers to save it as local branches. Without a clone, it asks for one.
func saveWork(ctx context.Context, ask *Asker, home, repo, clone string) (kept, error) {
	out := ask.Out
	k := kept{repos: []string{repo}, known: map[string]bool{}}
	all, err := workOf(home, repo)
	if err != nil {
		return kept{}, fmt.Errorf("listing the unfinished work of %s: %w", repo, err)
	}
	waiting, err := run.FinishedWork(home, repo)
	if err != nil {
		return kept{}, fmt.Errorf("listing the finished work of %s: %w", repo, err)
	}
	if len(all)+len(waiting) == 0 {
		return k, nil
	}

	fmt.Fprintf(out, "\nThis work of %s is only on this server:\n", repo)
	for _, u := range all {
		k.known[repo+" "+u.Run] = true
		fmt.Fprintf(out, "  - %s\n", u)
	}
	for _, r := range waiting {
		if r.FollowUp { // also beside commits, which are listed above
			line := fmt.Sprintf("The answers to the comments on pull request %d, finished and waiting to be sent", r.Number)
			k.lost = append(k.lost, fmt.Sprintf("%s: %s", repo, line))
			fmt.Fprintf(out, "  - %s. No branch can hold them.\n", line)
		} else if !k.known[repo+" "+r.Run] {
			fmt.Fprintf(out, "  - The labels of issue %d and its pull request, which is open. GitHub couldn't be told about them, so correct them by hand.\n", r.Number)
		}
		k.known[repo+" "+r.Run] = true
	}
	for _, r := range waiting {
		fmt.Fprintf(out, "To have the finished work of %d on GitHub instead, stop here and run in a clone of %s: cook run %d\n", r.Number, repo, r.Number)
	}
	if len(all) == 0 {
		return k, nil
	}

	save := true
	if clone != "" {
		answer, err := ask.Ask(ctx, fmt.Sprintf("Save it as local branches in %s? [Y/n] ", clone))
		if err != nil {
			return kept{}, fmt.Errorf("nothing was removed: %w", err)
		}
		save = !strings.HasPrefix(strings.ToLower(answer), "n")
	} else if clone, err = askForClone(ctx, ask, repo); err != nil {
		return kept{}, err
	} else {
		save = clone != ""
	}
	if !save {
		for _, u := range all {
			k.lost = append(k.lost, fmt.Sprintf("%s: %s", repo, u))
		}
		return k, nil
	}
	for _, u := range all {
		for _, bundle := range u.Bundles {
			saved, err := workspace.Save(ctx, run.Clone(home, repo), u.Run, bundle, clone, u.Branches(bundle), u.LeftOut && filepath.Base(bundle) == workspace.Bundle)
			if err != nil {
				return kept{}, fmt.Errorf("nothing was removed, because this work can't be saved: %s: %w\n"+
					"To remove it all the same, answer the offer to save it with no", u, err)
			}
			for _, branch := range saved {
				fmt.Fprintf(out, "Saved the branch %s\n", branch)
			}
		}
	}
	return k, nil
}

// askForClone returns the path of a clone of the repo, or nothing when the person wants
// none.
func askForClone(ctx context.Context, ask *Asker, repo string) (string, error) {
	for {
		path, err := ask.Ask(ctx, fmt.Sprintf("To save it as local branches, type the path of a clone of %s. To go on without that, type nothing: ", repo))
		if err != nil {
			return "", fmt.Errorf("nothing was removed: %w", err)
		}
		if path == "" {
			return "", nil
		}
		if rest, found := strings.CutPrefix(path, "~/"); found {
			if home, err := os.UserHomeDir(); err == nil {
				path = filepath.Join(home, rest)
			}
		}
		if path, err = filepath.Abs(path); err != nil {
			return "", err
		}
		remote, err := workspace.Git(ctx, path, "remote", "get-url", "origin")
		name := ""
		if err == nil {
			name, err = job.RepoName(remote)
		}
		switch {
		case err != nil:
			fmt.Fprintf(ask.Out, "%s can't be used: %v\n", job.Printable(path), err)
		case !strings.EqualFold(name, repo):
			fmt.Fprintf(ask.Out, "%s is a clone of %s.\n", job.Printable(path), name)
		default:
			return path, nil
		}
	}
}

// sayOnGitHub names what stays outside this server.
func sayOnGitHub(out io.Writer, home string, repos []string) {
	fmt.Fprintln(out, "  - On GitHub: pull requests, branches and labels. No runner answers comments on the pull requests any more.")
	for _, repo := range repos {
		inProgress, keptOff, reports, err := run.OnGitHub(home, repo)
		if err != nil {
			fmt.Fprintf(out, "  - What the records of %s say about its issues can't be read: %v\n", repo, err)
		}
		for _, number := range inProgress {
			fmt.Fprintf(out, "  - The in progress label on %d in %s, because GitHub couldn't be told. Take it off by hand.\n", number, repo)
		}
		for _, number := range keptOff {
			fmt.Fprintf(out, "  - Pull request %d in %s without the label for what waits on a person, because GitHub couldn't be told. Add it by hand.\n", number, repo)
		}
		for _, number := range reports {
			fmt.Fprintf(out, "  - Issue %d in %s, which reports that the job is broken. Close it by hand.\n", number, repo)
		}
	}
}

// seal keeps new runs from starting, and looks once more whether one did since the
// questions. Then everything is put back but the schedule, which stays off. Restore does
// the same later.
func seal(ctx context.Context, home, command string, k kept) (restore func() error, err error) {
	var undo []func() error
	restore = func() error {
		var failed []error
		for _, put := range undo {
			failed = append(failed, put())
		}
		return errors.Join(failed...)
	}
	if err := run.NotUpdating(home); err != nil { // one can have started during the questions
		return nil, err
	}
	for _, repo := range k.repos {
		err := func() error {
			if _, err := turnOff(ctx, home, repo); err != nil {
				return err
			}
			put, err := job.Withdraw(home, repo)
			if err != nil {
				return fmt.Errorf("deleting the approved copy of %s: %w", repo, err)
			}
			undo = append(undo, put)
			return unchanged(ctx, home, repo, k)
		}()
		if err != nil {
			return nil, errors.Join(fmt.Errorf("nothing was removed, but the schedule is off until cook resume: %w; run %s again", err, command), restore())
		}
	}
	return restore, nil
}

func unchanged(ctx context.Context, home, repo string, k kept) error {
	if err := Quiet(ctx, home, repo); err != nil {
		return err
	}
	all, err := workOf(home, repo)
	if err != nil {
		return err
	}
	waiting, err := run.FinishedWork(home, repo)
	if err != nil {
		return err
	}
	for _, r := range waiting {
		all = append(all, run.Unfinished{Run: r.Run})
	}
	if slices.ContainsFunc(all, func(u run.Unfinished) bool { return !k.known[repo+" "+u.Run] }) {
		return fmt.Errorf("a run of %s left work in the meantime", repo)
	}
	return nil
}

// drop deletes what this server keeps of a repo in the maintainer's own folders.
func drop(ctx context.Context, home, repo string) error {
	if err := schedule.Remove(ctx, home, repo); err != nil {
		return fmt.Errorf("removing the timers of %s: %w", repo, err)
	}
	folder := job.StateFolder(home, repo)
	if err := os.RemoveAll(folder); err != nil {
		return fmt.Errorf("deleting what is kept of %s: %w", repo, err)
	}
	dropEmpty(filepath.Dir(folder), job.ServerFolder(home))
	return nil
}

// dropEmpty deletes a folder and those above it, up to the first that isn't empty. It
// leaves the one named last alone.
func dropEmpty(folder, last string) {
	for folder != last && strings.HasPrefix(folder, last+"/") {
		// os.Remove also deletes a link to a folder that isn't empty.
		if info, err := os.Lstat(folder); err != nil && !errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
			return
		}
		if err := os.Remove(folder); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return
		}
		folder = filepath.Dir(folder)
	}
}
