package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// KeepUnfinishedDays is how long unfinished work is kept after its run ended.
const KeepUnfinishedDays = 30

// OpenPull is any open pull request, whoever opened it.
type OpenPull struct {
	Number int
	Head   string // its branch, or empty when that is in another repo
	Base   string // the branch that it is to be merged into
}

// PullEnd is what became of a pull request and its branch.
type PullEnd struct {
	Open   bool
	Head   string // its branch, or empty when that is in another repo
	Commit string // the last one that the pull request had
	Tip    string // where the branch ends now, or empty when it is gone
}

// branchOf is the branch that a run pushes a new pull request from.
func branchOf(run string) string { return "let-him-cook/" + run }

var pullNumber = regexp.MustCompile(`/pull/(\d+)$`)

// pull is the number of the pull request that the run opened, or 0.
func (r Record) pull() int {
	found := pullNumber.FindStringSubmatch(r.Link)
	if found == nil {
		return 0
	}
	number, _ := strconv.Atoi(found[1]) // one that is too large is none
	return number
}

// over is when the run ended. Of a killed one, only its last step is known.
func (r Record) over() time.Time {
	return slices.MaxFunc([]time.Time{r.Started, r.StepSince, r.Ended}, time.Time.Compare)
}

// openPulls are the open pull requests of the repo.
type openPulls []OpenPull

// have says whether one of them is that of a run: the run opened it, or continued it.
// GitHub numbers issues and pull requests together, so no issue has its number.
func (o openPulls) have(r Record) bool {
	return slices.ContainsFunc(o, func(p OpenPull) bool {
		return p.Head == branchOf(r.Run) || p.Number == r.pull() || p.Number == r.Number
	})
}

// need says whether one of them comes from a branch or goes into it.
func (o openPulls) need(branch string) bool {
	return slices.ContainsFunc(o, func(p OpenPull) bool { return p.Head == branch || p.Base == branch })
}

// cleanUp deletes what is no longer needed: what interrupted runs left behind, the
// branch of each pull request that was closed, old logs and old unfinished work. An issue
// that is still open after its pull request closed gets the waiting mark. What fails is
// tried again at the next start.
func (r Runner) cleanUp(ctx context.Context, jobName string) {
	repo, theJob, err := r.approved()
	if err != nil || theJob.Name != jobName {
		return // the shift says so itself
	}
	say := func(err error) {
		if err != nil {
			fmt.Fprintf(r.Out, "Cleaning up: %v\n", err)
		}
	}
	r.correctLabels(ctx, repo.Labels, 0)
	// Earlier versions noted there which pull requests wait for the runner.
	say(os.RemoveAll(filepath.Join(job.StateFolder(r.Home, r.Repo), "kept-off")))
	say(r.endInterrupted(ctx))
	// Nothing of an open pull request may go, so without this list nothing does.
	listed, err := r.Tracker.OpenPulls(ctx)
	if err != nil {
		say(fmt.Errorf("reading the open pull requests: %w", err))
		return
	}
	open := openPulls(listed)
	say(r.dropUnfinished(ctx, open))
	all, err := records(r.Home, r.Repo, func(int) bool { return true })
	if err != nil {
		say(fmt.Errorf("reading the records: %w", err))
		return
	}
	for _, record := range all {
		if ctx.Err() != nil {
			return
		}
		if err := r.settle(ctx, record, open, repo); err != nil {
			say(fmt.Errorf("after pull request %d closed: %w", record.pull(), err))
		}
		if err := r.dropLogs(record, open, theJob.KeepLogsDays); err != nil {
			say(fmt.Errorf("deleting the logs of the run %s: %w", record.Run, err))
		}
	}
}

// settle deals once with the branch and the issue of a pull request that was closed.
// The record is what shows that this server made the branch. The runner's account can have
// pull requests from another server too.
func (r Runner) settle(ctx context.Context, record Record, open openPulls, repo job.Repo) error {
	number := record.pull()
	if number == 0 || number == record.Number { // the branch is that of the run before
		return nil
	}
	reopened := open.have(record)
	if reopened && !record.BranchSettled && !record.IssueSettled || !reopened && record.BranchSettled && record.IssueSettled {
		return nil
	}
	// No run may have the issue or the pull request meanwhile.
	for _, claimed := range []int{record.Number, number} {
		claim, err := takeClaim(r.Home, r.Repo, claimed)
		if errors.Is(err, errClaimed) {
			return nil // the next start does it
		}
		if err != nil {
			return err
		}
		defer claim.Close()
	}
	record, err := readRecord(r.Home, r.Repo, record.Run)
	if err != nil {
		return err
	}
	if reopened {
		record.BranchSettled, record.IssueSettled = false, false
		return record.save(r.Home, r.Repo)
	}
	branch := branchOf(record.Run)
	pull, err := r.Tracker.PullEnd(ctx, number, branch)
	if err != nil {
		return err
	}
	if pull.Open {
		return nil // since the list was read
	}
	var branchErr, issueErr error
	if !record.BranchSettled {
		record.BranchSettled, branchErr = r.settleBranch(ctx, branch, pull, open, repo.Base)
	}
	if !record.IssueSettled {
		issueErr = r.settleIssue(ctx, record.Number, repo.Labels)
		record.IssueSettled = issueErr == nil
	}
	return errors.Join(branchErr, issueErr, record.save(r.Home, r.Repo))
}

// settleBranch deletes the branch of a closed pull request, unless somebody else has a
// use for it. It is settled when nothing is left to do.
func (r Runner) settleBranch(ctx context.Context, branch string, pull PullEnd, open openPulls, base string) (settled bool, err error) {
	switch {
	case pull.Tip == "":
		return true, nil // GitHub or a person deleted it
	case branch == base || pull.Head != branch || pull.Tip != pull.Commit:
		fmt.Fprintf(r.Out, "The branch %s stays, because it isn't as its pull request left it.\n", branch)
		return true, nil
	case open.need(branch):
		fmt.Fprintf(r.Out, "The branch %s stays for now, because an open pull request needs it.\n", branch)
		return false, nil
	}
	clone := r.clone()
	if err := r.Tracker.DeleteBranch(ctx, clone, branch, pull.Commit); err != nil {
		return false, fmt.Errorf("deleting the branch %s: %w", branch, err)
	}
	fmt.Fprintf(r.Out, "Deleted the branch %s, because its pull request is closed.\n", branch)
	return true, nil
}

// settleIssue has an issue wait for a person when its pull request left it open. One
// that is marked ready already, or has another open pull request, goes on without that.
func (r Runner) settleIssue(ctx context.Context, number int, labels job.Labels) error {
	standing, err := r.Tracker.Standing(ctx, number)
	if err != nil {
		return fmt.Errorf("reading issue %d: %w", number, err)
	}
	if !standing.Open || standing.PullRequest != "" || hasLabel(standing.State, labels.Ready) || hasLabel(standing.State, labels.Waiting) {
		return nil
	}
	if err := r.Tracker.AddLabel(ctx, number, labels.Waiting); err != nil {
		return fmt.Errorf("having issue %d wait for a person: %w", number, err)
	}
	fmt.Fprintf(r.Out, "Issue %d now has the label %s, because it is still open and its pull request isn't.\n", number, labels.Waiting)
	return nil
}

// dropLogs deletes the logs of a run that ended so many days ago, unless its pull
// request is open. The record stays.
func (r Runner) dropLogs(record Record, open openPulls, days int) error {
	folder := logFolder(r.Home, r.Repo, record.Run)
	if _, err := os.Stat(folder); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if !r.old(record.over(), days) || open.have(record) || isFinished(r.Home, r.Repo, record.Run) {
		return nil
	}
	if _, claimed, err := holderOf(r.Home, r.Repo, record.Number); err != nil || claimed {
		return err // it may be this run that is going
	}
	return remove(folder, LogPath(r.Home, r.Repo, record.Run), progressPath(r.Home, r.Repo, record.Run))
}

// old says whether something happened at least so many days ago. The number can be
// too large for a time.Duration.
func (r Runner) old(at time.Time, days int) bool {
	return !r.Clock.Now().Before(at.AddDate(0, 0, days))
}

// remove deletes these files in a folder of a run, and the folder if nothing else is in
// it. Whatever else is there, somebody put there.
func remove(folder string, files ...string) error {
	for _, file := range files {
		if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	_ = os.Remove(folder)
	return nil
}

// dropUnfinished deletes the unfinished work of runs that ended KeepUnfinishedDays ago,
// unless it was for a pull request that is still open.
func (r Runner) dropUnfinished(ctx context.Context, open openPulls) error {
	all, err := ListUnfinished(r.Home, r.Repo)
	if err != nil {
		return fmt.Errorf("listing the unfinished work: %w", err)
	}
	var failed []error
	for _, u := range all {
		if err := r.dropWork(ctx, u, open); err != nil {
			failed = append(failed, fmt.Errorf("deleting the unfinished work of the run %s: %w", u.Run, err))
		}
	}
	return errors.Join(failed...)
}

func (r Runner) dropWork(ctx context.Context, u Unfinished, open openPulls) error {
	run, over := u.Run, u.Started
	if record, err := readRecord(r.Home, r.Repo, run); err == nil {
		over = record.over()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if u.Waits || !r.old(over, KeepUnfinishedDays) || open.have(Record{Run: run, Number: u.Work.Number}) {
		return nil
	}
	folder := runFolder(r.Home, r.Repo, run)
	unlock, err := lockRun(folder)
	if err != nil {
		return err
	}
	defer unlock()
	// A copy of the work is in the runner's clone.
	clone := r.clone()
	unlockClone, err := workspace.LockClone(ctx, clone)
	if err != nil {
		return err
	}
	defer unlockClone()
	if err := workspace.InitClone(ctx, clone); err != nil {
		return err
	}
	if err := workspace.DropRun(ctx, clone, run); err != nil {
		return err
	}
	// A run that was killed left its programs, and maybe half a bundle.
	if err := os.RemoveAll(filepath.Join(folder, programsFolder)); err != nil {
		return err
	}
	halves, err := filepath.Glob(filepath.Join(folder, ".work-*"))
	if err != nil {
		return err
	}
	if err := remove(folder, slices.Concat(halves, u.Bundles)...); err != nil {
		return err
	}
	fmt.Fprintf(r.Out, "Deleted the unfinished work of the run %s, which ended %d days ago or more.\n", run, KeepUnfinishedDays)
	return nil
}
