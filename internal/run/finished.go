package run

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/limit"
)

// finishedFile is in the folder of a run from the moment that its work is finished until
// all of it is on GitHub, or it is dropped.
const finishedFile = "finished.json"

// finished is work that passed everything and only has to be published. It holds all that
// this needs, so that a later start can go on with it without a session. As in a Record,
// fields are only ever added.
type finished struct {
	Commit   string  `json:"commit"` // empty when a follow-up only replies
	Branch   string  `json:"branch"`
	Base     string  `json:"base"`
	Space    string  `json:"space"` // the name of the run's workspace
	Summary  summary `json:"summary"`
	Reviewed bool    `json:"reviewed"`
	// Whole says that the kept bundle holds nothing that isn't in the work.
	Whole bool `json:"whole"`
	// Issue is the title and the texts of the issue that it was built from.
	Issue []string `json:"issue"`
	// Sent says that a push of a new branch may have reached GitHub.
	Sent bool `json:"sent"`

	// The rest is for a follow-up. From is where the branch ended before it, and IDs are
	// the comments, the reviews and the conflict that it is about.
	From   string   `json:"from"`
	IDs    []string `json:"ids"`
	Pushed bool     `json:"pushed"`
	// Conflict says that it was also about a conflict with the base branch, and Merged is
	// the commit of that one that the work merges.
	Conflict bool   `json:"conflict"`
	Merged   string `json:"merged"`
	// Text is what the pull request was about to get, and Rewritten says that it did.
	Text      string `json:"text"`
	Rewritten bool   `json:"rewritten"`

	again bool // it was read from the file
}

func finishedPath(home, repo, run string) string {
	return filepath.Join(runFolder(home, repo, run), finishedFile)
}

func isFinished(home, repo, run string) bool {
	_, err := os.Stat(finishedPath(home, repo, run))
	return err == nil
}

// FinishedWork returns the runs whose finished work isn't on GitHub yet, oldest first.
func FinishedWork(home, repo string) ([]Record, error) {
	all, err := records(home, repo, everyRun)
	return slices.DeleteFunc(all, func(r Record) bool { return !isFinished(home, repo, r.Run) }), err
}

func (r Runner) readFinished() (f finished, err error) {
	path := finishedPath(r.Home, r.Repo, r.kept.Run)
	text, err := os.ReadFile(path)
	if err != nil {
		return finished{}, err
	}
	if err := json.Unmarshal(text, &f); err != nil {
		return finished{}, fmt.Errorf("reading %s: %w", path, err)
	}
	f.again = true
	return f, nil
}

func (r Runner) saveFinished(f finished) error {
	text, err := json.Marshal(f)
	if err == nil {
		err = job.Keep(finishedPath(r.Home, r.Repo, r.kept.Run), text)
	}
	if err != nil {
		return fmt.Errorf("keeping what is about to be published: %w", err)
	}
	return nil
}

// publishFinished keeps the work of a run on the server and then publishes it.
func (r Runner) publishFinished(ctx context.Context, reviews *reviews, b built, authors Authors) error {
	space, pull := reviews.checks.space, reviews.request.pull
	f := finished{
		Branch: branchOf(r.kept.Run), Base: reviews.checks.repo.Base, Space: space.Run,
		Summary: reviews.summary(b.answer), Reviewed: !reviews.missing, Whole: true,
	}
	if pull != nil {
		f.Branch, f.From, f.IDs = pull.Branch, space.Start, r.kept.ids
		if f.Conflict = space.Merge != ""; b.work.Commit != "" {
			f.Merged = space.Merge
		}
		f.Whole = !b.dropped && (b.work.Commit != "" || b.work.Unfinished == "")
	} else {
		f.Issue = reviews.request.issue.words()
	}
	if b.work.Commit != "" {
		var err error
		if f.Commit, err = r.writeAs(ctx, space, b.work.Commit, authors); err != nil {
			return err
		}
		if err := space.Keep(ctx, f.Commit); err != nil {
			return fmt.Errorf("keeping the commits that are about to be published: %w", err)
		}
		r.kept.Skipped = []string{}
		for _, step := range f.Summary.Answer.Skipped {
			r.kept.Skipped = append(r.kept.Skipped, r.withoutPaths(step, space.Run))
		}
		r.save()
	}
	if err := r.saveFinished(f); err != nil {
		return err
	}
	return r.send(ctx, reviews.checks.repo, reviews.job, f)
}

// send publishes finished work, and goes on from wherever an earlier try of it ended.
func (r Runner) send(ctx context.Context, repo job.Repo, theJob job.Job, f finished) error {
	if r.kept.FollowUp {
		return r.update(ctx, theJob, f)
	}
	return r.publish(ctx, repo, theJob, f)
}

// dropFinished ends the wait of finished work, which was published or never will be. A
// branch that got to GitHub without a pull request goes too.
func (r Runner) dropFinished(ctx context.Context) {
	f, err := r.readFinished()
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err == nil && f.Sent && r.kept.Link == "" && !r.kept.FollowUp {
		opened, err := r.Tracker.PullFrom(ctx, f.Branch) // deleting the branch would close it
		if err == nil && opened.Number == 0 {
			err = r.Tracker.DeleteBranch(ctx, r.clone(), f.Branch, f.Commit)
		}
		if err != nil {
			fmt.Fprintf(r.Out, "The branch %s, which has no pull request, may still be on GitHub: %v\n", f.Branch, err)
		}
	}
	path := finishedPath(r.Home, r.Repo, r.kept.Run)
	if err := os.Remove(path); err != nil {
		fmt.Fprintf(r.Out, "The finished work still waits to be pushed: %v\n", err)
	}
	_ = os.Remove(filepath.Dir(path)) // which fails when it holds the work
}

// sendFinished tries once more to publish the finished work of earlier runs, without a
// session. The error says that some of it still waits. The runs that no longer do are
// returned with how they ended. The numbers byHand are those that a person started this
// for.
func (r Runner) sendFinished(ctx context.Context, byHand ...int) (over map[int]error, err error) {
	waiting, err := FinishedWork(r.Home, r.Repo)
	if err != nil {
		return nil, fmt.Errorf("looking for finished work: %w", err)
	}
	over = map[int]error{}
	var failed []error
	for _, record := range waiting {
		if ctx.Err() != nil {
			return over, ctx.Err()
		}
		claim, err := takeClaim(r.Home, r.Repo, record.Number)
		if errors.Is(err, errClaimed) {
			continue // its run is publishing it, or cook stop drops it
		}
		if err != nil {
			return over, fmt.Errorf("claiming %s: %w", record.work(), err)
		}
		if !isFinished(r.Home, r.Repo, record.Run) { // any more
			claim.Close()
			continue
		}
		again := r
		again.Scheduled = record.Scheduled && !slices.Contains(byHand, record.Number)
		fmt.Fprintf(r.Out, "The finished work of %s waits to be pushed. Trying that again.\n", record.work())
		done := func() {}
		if r.Scheduled {
			done = r.noteApart(Apart{What: "publishing the finished work of " + record.work().String()})
		}
		err = again.carried(ctx, record.Run, claim, func(ctx context.Context, r Runner, repo job.Repo, theJob job.Job) error {
			r.step("Publishing the finished work.")
			f, err := r.readFinished()
			if err != nil {
				return err
			}
			if f.IDs != nil {
				r.kept.head, r.kept.ids = f.From, f.IDs
			}
			return r.handOver(ctx, repo.Labels, false, r.send(ctx, repo, theJob, f))
		})
		done()
		if isFinished(r.Home, r.Repo, record.Run) {
			failed = append(failed, fmt.Errorf("the finished work of %s still waits to be pushed, so no new session starts: %w\nTo drop it, run: cook stop %d",
				record.work(), err, record.Number))
			continue
		}
		over[record.Number] = err
		if err != nil {
			fmt.Fprintf(r.Out, "The finished work of %s isn't published: %v\n", record.work(), err)
		}
	}
	return over, errors.Join(failed...)
}

// sentBefore says whether an earlier run of a number was dealt with by sendFinished, so
// that no new one is needed, and with which error that one ended.
func sentBefore(over map[int]error, number int) (done bool, err error) {
	err, tried := over[number]
	_, cancelled := errors.AsType[cancelledError](err)
	return tried && !cancelled && !errors.Is(err, errMoved), err
}

// Drop gives up finished work that waits to be pushed, and hands its issue or pull
// request to a person. Without such work, found is false.
func (r Runner) Drop(ctx context.Context, number int) (record Record, found bool, err error) {
	waiting, err := FinishedWork(r.Home, r.Repo)
	if err != nil {
		return Record{}, false, err
	}
	i := slices.IndexFunc(waiting, func(r Record) bool { return r.Number == number })
	if i < 0 {
		return Record{}, false, nil
	}
	claim, err := takeClaim(r.Home, r.Repo, number)
	if errors.Is(err, errClaimed) {
		return Record{}, true, fmt.Errorf("the finished work of %d is just being pushed; try again in a moment", number)
	}
	if err != nil {
		return Record{}, true, err
	}
	run := waiting[i].Run
	fmt.Fprintf(r.Out, "Dropping the finished work of %s, which waited to be pushed.\n", waiting[i].work())
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	dropErr := r.carried(ctx, run, claim, func(ctx context.Context, r Runner, repo job.Repo, theJob job.Job) error {
		f, err := r.readFinished()
		if err == nil && f.Sent && !r.kept.FollowUp {
			opened, err := r.Tracker.PullFrom(ctx, f.Branch)
			if err != nil {
				return fmt.Errorf("looking whether its pull request is open already, so nothing was dropped: %w", err)
			}
			if opened.Number != 0 {
				return r.publish(ctx, repo, theJob, f)
			}
		}
		r.kept.ids, r.kept.pushed = f.IDs, f.Pushed
		stop(errStopped)
		return errStopped
	})
	if record, err = readRecord(r.Home, r.Repo, run); err != nil {
		return Record{}, true, errors.Join(dropErr, err)
	}
	if isFinished(r.Home, r.Repo, run) {
		return record, true, dropErr
	}
	return record, true, nil
}

// numbersOf names issues and pull requests the way GitHub links them.
func numbersOf(numbers []int) string {
	var names []string
	for _, number := range numbers {
		names = append(names, "#"+strconv.Itoa(number))
	}
	return strings.Join(names, ", ")
}

// stillWanted returns an error when a person took back that an issue is to be built.
func (r Runner) stillWanted(state State, ready string) error {
	number := r.kept.Number
	switch {
	case !state.Open:
		return cancelledError{fmt.Errorf("the run was cancelled, because issue %d was closed", number)}
	case r.Scheduled && !hasLabel(state, ready):
		return cancelledError{fmt.Errorf("the run was cancelled, because the label %s was taken off issue %d", ready, number)}
	}
	return nil
}

// notSent says whether an error of a push shows that GitHub has nothing of it.
func notSent(err error) bool {
	_, refused := errors.AsType[limit.Refusal](err)
	return refused || brokenBy(err).Cause == PushRefused
}
