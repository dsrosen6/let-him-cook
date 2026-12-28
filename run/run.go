// Package run takes one issue from its text to a pull request.
package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/jobunit"
	"github.com/dsrosen6/let-him-cook/limit"
	"github.com/dsrosen6/let-him-cook/prompt"
	"github.com/dsrosen6/let-him-cook/workspace"
)

// Tracker is where the issues and pull requests of one repo are. Only its
// methods change anything there, and each of them returns a limit.Refusal in place
// of sending what breaks a hard limit.
type Tracker interface {
	// Issue returns an issue with text from anyone, or ErrNoAccess.
	Issue(ctx context.Context, ref Ref) (Issue, error)
	// CanWrite says whether an account has write access to the repo.
	CanWrite(ctx context.Context, account string) (bool, error)
	// Standing returns what decides whether an issue can be built now.
	Standing(ctx context.Context, number int) (Standing, error)
	// Marked returns the open issues with a label, in any order.
	Marked(ctx context.Context, label string) ([]Marked, error)
	// OwnPulls returns the open pull requests that the runner opened.
	OwnPulls(ctx context.Context) ([]OwnPull, error)
	Image(ctx context.Context, image Image) ([]byte, error)
	// Fetch brings a branch into the clone and returns its newest commit.
	Fetch(ctx context.Context, clone, branch string) (commit string, err error)
	// Push makes a new branch that ends at a commit of the clone.
	Push(ctx context.Context, p limit.Push) error
	OpenPullRequest(ctx context.Context, p PullRequest) (Opened, error)
	// OpenPulls returns all open pull requests of the repo.
	OpenPulls(ctx context.Context) ([]OpenPull, error)
	// PullEnd returns what became of a pull request, and where the branch ends now.
	PullEnd(ctx context.Context, number int, branch string) (PullEnd, error)
	// DeleteBranch deletes a branch if it still ends at the commit.
	DeleteBranch(ctx context.Context, clone, branch, commit string) error
	// Rejected returns the comments on a pull request that was closed without being
	// merged, oldest first. On any other one, rejected is false.
	Rejected(ctx context.Context, number int) (comments []PullComment, rejected bool, err error)
	// Comment adds a comment to an issue or a pull request.
	Comment(ctx context.Context, number int, text string) error
	// State returns the state of an issue as it is now.
	State(ctx context.Context, number int) (State, error)
	AddLabel(ctx context.Context, number int, name string) error
	// RemoveLabel does nothing when the issue doesn't have the label.
	RemoveLabel(ctx context.Context, number int, name string) error
	// AddBlocker marks an issue as blocked by another one, or returns
	// ErrCannotBlock.
	AddBlocker(ctx context.Context, number, blocker int) error
	// Maintainer returns the name and address that the maintainer's commits can have
	// in public.
	Maintainer(ctx context.Context) (workspace.Author, error)
}

// PullRequest asks to merge the branch Head into the branch Base.
type PullRequest struct {
	Title, Body, Head, Base string
}

// Opened is a new pull request.
type Opened struct {
	Number  int
	Address string
}

// Sessions has Claude Code work in a workspace.
type Sessions interface {
	// Build has a session do what the message asks. The work comes back also when
	// the session failed, beside the error.
	Build(ctx context.Context, s Session) (Answer, workspace.Work, error)
	// Review has a session read a change and answer. What it does in the workspace
	// stays there.
	Review(ctx context.Context, s Session) (Review, error)
	// Version returns the version of the Claude Code at a path.
	Version(ctx context.Context, program string) (string, error)
}

// Session is what a session gets.
type Session struct {
	Workspace workspace.Workspace
	Model     job.Model
	Prompt    string // added to Claude Code's system prompt
	Message   string
	// Files are what the first message names in jobunit.Inside. A session that goes
	// on gets them again.
	Files map[string][]byte
	USD   float64 // what it may cost
	// ID is a UUID that the runner chose for the session.
	ID string
	// Continue says that the session with this ID goes on. Otherwise it is new.
	Continue bool
	// StandIn makes it a stand-in session, which ignores the message, makes a
	// commit and answers that it built something.
	StandIn bool
	// Log gets all that the session prints.
	Log io.Writer
}

// Outcome is how a session says that it ended.
type Outcome string

const (
	// Built means that the work is committed.
	Built Outcome = "built"
	// Question means that nothing sensible can be built without an answer.
	Question Outcome = "question"
	// Blocked means that another open issue has to be built first.
	Blocked Outcome = "blocked"
)

// Answer is what a session says about its work.
type Answer struct {
	Outcome Outcome `json:"outcome"`
	Title   string  `json:"title"` // of the pull request
	// Question is there with the outcome Question, and BlockedBy with Blocked.
	Question  string   `json:"question"`
	BlockedBy int      `json:"blocked_by"`
	Decisions []string `json:"decisions"`
	Choices   []string `json:"choices"`
	HowToTry  string   `json:"how_to_try"`
	Missing   []string `json:"missing"`
	Skipped   []string `json:"skipped"`
	// Findings says what became of the findings that the session was given.
	Findings []Reply `json:"findings"`
}

// ErrBudget is the error of a session that used up what it may cost.
var ErrBudget = errors.New("it used up its budget, the usd in session_limit")

// errTime is that of one that reached its time limit.
var errTime = errors.New("the time in session_limit")

// Clock tells the time. Tests have one that they set.
type Clock interface {
	Now() time.Time
	After(d time.Duration) <-chan time.Time
}

// SystemClock is the real time.
type SystemClock struct{}

// Now returns the time.
func (SystemClock) Now() time.Time { return time.Now() }

// After sends the time once the duration has passed.
func (SystemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// Runner carries out runs for one repo.
type Runner struct {
	Home     string // the maintainer's home folder
	Repo     string // such as owner/repo
	Claude   string // where Claude Code is
	Tracker  Tracker
	Sessions Sessions
	Clock    Clock
	Out      io.Writer // says what is going on
	// Scheduled says that a start time set the run off. Such a run needs the ready
	// mark, so taking it off cancels the run.
	Scheduled bool

	kept *keeping // of the run that is going
}

// Build has a session build an issue, pushes the work as a new branch and opens
// a pull request for it. It does all of that in this process.
func (r Runner) Build(ctx context.Context, number int) error {
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	claim, err := takeClaim(r.Home, r.Repo, number)
	if err != nil {
		return fmt.Errorf("claiming issue %d: %w", number, err)
	}
	defer claim.Close()
	r.correctLabels(ctx, repo.Labels, number)
	record, err := r.newRun(number, "")
	if err != nil {
		return fmt.Errorf("making the record of the run: %w", err)
	}
	return r.CarryOut(ctx, record.Run, claim)
}

// build is the run with this name, once the issue is claimed and marked.
func (r Runner) build(ctx context.Context, number int, id string, repo job.Repo, theJob job.Job) error {
	folder := runFolder(r.Home, r.Repo, id)
	programs := filepath.Join(folder, "programs")
	if err := jobunit.KeepPrograms(programs, r.Claude); err != nil {
		return fmt.Errorf("putting the programs into the run's own folder: %w", err)
	}
	defer func() {
		os.RemoveAll(programs)
		os.Remove(folder) // which fails when it holds the work
	}()
	unlock, err := lockRun(folder)
	if err != nil {
		return fmt.Errorf("locking the run's own folder: %w", err)
	}
	defer unlock()

	request, err := r.read(ctx, number)
	if err != nil {
		return err
	}
	// Only now, because the text can change until it is copied.
	if r.Scheduled {
		if err := r.stillPicked(ctx, number, repo.Labels); err != nil {
			return err
		}
	}
	maintainer, err := r.Tracker.Maintainer(ctx)
	if err != nil {
		return fmt.Errorf("asking whose commits the work will be: %w", err)
	}
	fmt.Fprintf(r.Out, "Building issue %d of %s: %s\n", number, r.Repo, job.Printable(request.issue.Title))

	space, err := r.workspace(ctx, repo, theJob.Name, id)
	if err != nil {
		return err
	}
	space.Folder, space.Programs = folder, programs
	checks := checks{runner: r, issue: number, space: space, repo: repo, limit: theJob.ChecksLimit}
	if err := checks.base(ctx, repo.Checks); err != nil {
		return err
	}
	if err := space.Make(ctx); err != nil {
		if ctx.Err() != nil {
			err = errors.Join(err, space.Delete(context.WithoutCancel(ctx))) // it may be half made
		}
		return fmt.Errorf("making the workspace: %w", err)
	}
	builder := &builder{runner: r, limit: theJob.SessionTime, files: request.files, session: Session{
		Workspace: space,
		Model:     theJob.Build,
		Prompt:    prompt.Builder(repo, theJob),
		USD:       theJob.SessionUSD,
		Log:       r.kept,
	}}
	reviews := &reviews{checks: checks, builder: builder, request: request, job: theJob}
	var b built
	err = r.standIn(ctx, builder.session)
	if err == nil {
		r.step("Having a session build it.")
		b, err = builder.build(ctx, task{message: request.message(jobunit.Inside(space.Run), repo.Base)})
	}
	if err == nil {
		b, err = checks.pass(ctx, b, reviews)
	}
	answer, work := b.answer, b.work
	// The work is in the runner's clone by now, whatever became of the session.
	deleteErr := space.Delete(context.WithoutCancel(ctx))
	if err == nil {
		err = r.look(ctx, number, repo.Labels)
	}
	if err == nil {
		if len(repo.Checks)+len(repo.FullChecks) == 0 {
			fmt.Fprintln(r.Out, noChecks)
		}
		r.step("Publishing the work.")
		err = r.publish(ctx, reviews, built{answer, work}, maintainer, "let-him-cook/"+id)
	}
	err = r.handOver(ctx, number, repo.Labels, work != (workspace.Work{}), err)
	if deleteErr != nil {
		err = errors.Join(err, fmt.Errorf("deleting the workspace: %w", deleteErr))
	}
	if work != (workspace.Work{}) {
		kept := filepath.Join(space.Folder, workspace.Bundle)
		if err != nil {
			return fmt.Errorf("%w\nwhat the session made is kept in %s", err, kept)
		}
		if work.Unfinished != "" {
			fmt.Fprintf(r.Out, "The session left changes that it never committed. They aren't in the pull request, and are kept in %s\n", kept)
		}
	}
	return err
}

// approved returns the approved copy of the repo's settings and its one job.
func (r Runner) approved() (job.Repo, job.Job, error) {
	files, err := job.Approved(r.Home, r.Repo)
	if errors.Is(err, fs.ErrNotExist) {
		return job.Repo{}, job.Job{}, fmt.Errorf("%s has no approved job files; commit them and run: cook apply", r.Repo)
	}
	if err != nil {
		return job.Repo{}, job.Job{}, fmt.Errorf("%w; replace the approved copy with: cook apply", err)
	}
	repo, err := job.Read(files)
	if err != nil {
		return job.Repo{}, job.Job{}, fmt.Errorf("the approved copy of %s: %w", r.Repo, err)
	}
	if len(repo.Jobs) != 1 {
		return job.Repo{}, job.Job{}, fmt.Errorf("the approved copy of %s has %d jobs, and cook run needs exactly one; "+
			"correct the job files, commit them and run: cook apply", r.Repo, len(repo.Jobs))
	}
	return repo, repo.Jobs[0], nil
}

// workspace returns a workspace that starts from the newest commit of the base
// branch on the tracker.
func (r Runner) workspace(ctx context.Context, repo job.Repo, jobName, id string) (workspace.Workspace, error) {
	owner, name, _ := strings.Cut(r.Repo, "/")
	run, err := jobunit.RunName(owner, name, jobName, id)
	if err != nil {
		return workspace.Workspace{}, err
	}
	clone := filepath.Join(job.StateFolder(r.Home, r.Repo), "clone.git")
	unlock, err := workspace.LockClone(ctx, clone)
	if err != nil {
		return workspace.Workspace{}, err
	}
	defer unlock()
	if err := workspace.InitClone(ctx, clone); err != nil {
		return workspace.Workspace{}, fmt.Errorf("making the runner's own clone: %w", err)
	}
	start, err := r.Tracker.Fetch(ctx, clone, repo.Base)
	if err != nil {
		return workspace.Workspace{}, fmt.Errorf("fetching the base branch %s: %w", repo.Base, err)
	}
	return workspace.Workspace{
		Run:   run,
		Clone: clone,
		Start: start,
		Hosts: repo.Hosts,
		Env:   repo.Env,
	}, nil
}

// session has a session build for no longer than the limit.
func (r Runner) session(ctx context.Context, limit time.Duration, s Session) (answer Answer, work workspace.Work, err error) {
	err = r.timed(ctx, limit, s, func(ctx context.Context) (err error) {
		answer, work, err = r.Sessions.Build(ctx, s)
		return err
	})
	if err != nil {
		answer = Answer{}
	}
	return answer, work, err
}

// timed waits for a session, for no longer than the limit, and says why it failed.
func (r Runner) timed(ctx context.Context, limit time.Duration, s Session, work func(context.Context) error) error {
	fmt.Fprintf(r.Out, "Starting a session, for %s at most.\n", limit)
	fmt.Fprintf(r.kept, "It is told:\n%s\n\nWhat it prints:\n", s.Message)
	tooLong := fmt.Errorf("it took longer than %s, %w", limit, errTime)
	if s.StandIn {
		tooLong = fmt.Errorf("it took longer than %s", limit)
	}
	limited, cancel := r.limited(ctx, limit, tooLong)
	defer cancel()
	err := work(limited)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return fmt.Errorf("the session was interrupted: %w", err)
	case limited.Err() != nil:
		return fmt.Errorf("the session was ended, because %w: %w", context.Cause(limited), err)
	case errors.Is(err, workspace.ErrNotStarted):
		return err
	default:
		return fmt.Errorf("the session failed: %w", err)
	}
}

// limited returns a context that ends with the cause once the time is over.
func (r Runner) limited(ctx context.Context, limit time.Duration, cause error) (context.Context, context.CancelFunc) {
	limited, cancel := context.WithCancelCause(ctx)
	over := r.Clock.After(limit)
	go func() {
		select {
		case <-over:
			cancel(cause)
		case <-limited.Done():
		}
	}()
	return limited, func() { cancel(nil) }
}

// unusableError is why the work of a session that didn't crash can't be used.
type unusableError struct{ error }

// usable returns an error when a session ended without work to go on with.
func usable(ctx context.Context, space workspace.Workspace, answer Answer, work workspace.Work) error {
	if answer.Outcome != Built {
		return notBuilt(answer)
	}
	if work.Commit == "" {
		return errors.New("the session says that it built the issue, but it made no commit")
	}
	if follows, err := space.FollowsStart(ctx, work.Commit); err != nil {
		return err
	} else if !follows {
		return ending{
			err:  unusableError{errors.New("the session rewrote commits that were there before it, so its work can't be published")},
			tag:  gaveUpTag,
			why:  "No pull request was opened, because the session rewrote commits that were there before it.",
			next: buildAgain,
		}
	}
	return nil
}

// publish pushes finished work to a new branch and opens the pull request. After
// that the issue waits for nobody, and the pull request for a person.
func (r Runner) publish(ctx context.Context, reviews *reviews, b built, maintainer workspace.Author, branch string) error {
	space, repo, issue := reviews.checks.space, reviews.checks.repo, reviews.request.issue
	changed, err := r.changed(ctx, issue)
	if err != nil {
		return err
	}
	body, whole, err := r.body(reviews.pullText(b.answer, changed), space.Run)
	if err != nil {
		return err
	}
	commit, err := space.WriteAs(ctx, b.work.Commit, maintainer, func(message string) string {
		return r.commitMessage(message, space.Run, fmt.Sprintf("%s <%s>", maintainer.Name, maintainer.Email))
	})
	if err != nil {
		return fmt.Errorf("making the commits the maintainer's: %w", err)
	}
	p := PullRequest{
		Title: shortened(plain(r.withoutPaths(b.answer.Title, space.Run)), maxTitle),
		Body:  body,
		Head:  branch,
		Base:  repo.Base,
	}
	if err := r.Tracker.Push(ctx, limit.Push{
		Clone:  space.Clone,
		Commit: commit,
		Branch: p.Head,
		Base:   p.Base,
		Lift:   reviews.job.Lift,
		// A token that was cut in half wouldn't be found in the other two.
		Texts: []string{p.Title, p.Body, b.answer.Title, whole},
	}); err != nil {
		return fmt.Errorf("pushing the branch %s, so no pull request was opened: %w", p.Head, err)
	}
	// Once GitHub has the request, nobody could tell whether it was carried out. And
	// after it, an end would leave the issue ready to be built again.
	ctx = context.WithoutCancel(ctx)
	opened, err := r.Tracker.OpenPullRequest(ctx, p)
	if err != nil {
		return fmt.Errorf("opening a pull request for the branch %s, which is pushed: %w", p.Head, err)
	}
	fmt.Fprintf(r.Out, "Opened %s\n", job.Printable(opened.Address))
	r.kept.Link = opened.Address
	r.save()
	if err := errors.Join(
		os.WriteFile(filepath.Join(space.Folder, published), nil, 0o600),
		r.Tracker.AddLabel(ctx, opened.Number, repo.Labels.Waiting),
		r.Tracker.RemoveLabel(ctx, issue.Number, repo.Labels.Ready),
		r.Tracker.RemoveLabel(ctx, issue.Number, repo.Labels.InProgress),
	); err != nil {
		return fmt.Errorf("the pull request is open, but not everything after that worked, such as its labels and those of issue %d: %w", issue.Number, err)
	}
	return nil
}
