// Package run takes one issue from its text to a pull request, and continues that one.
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

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/limit"
	"github.com/dsrosen6/let-him-cook/internal/notify"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// Tracker is where the issues and pull requests of one repo are. Only its
// methods change anything there, and each of them returns a limit.Refusal in place
// of sending what breaks a hard limit.
type Tracker interface {
	// Address is the page of an issue.
	Address(number int) string
	// Issue returns an issue with text from anyone, or ErrNoAccess.
	Issue(ctx context.Context, ref Ref) (Issue, error)
	// CanWrite says whether an account has write access to the repo.
	CanWrite(ctx context.Context, account string) (bool, error)
	// Standing returns what decides whether an issue can be built now.
	Standing(ctx context.Context, number int) (Standing, error)
	// Marked returns the open issues with a label, in any order.
	Marked(ctx context.Context, label string) ([]Marked, error)
	// Labelled returns the open issues and pull requests with a label, lowest number first.
	Labelled(ctx context.Context, label string) ([]Labelled, error)
	// OwnPulls returns the open pull requests that the runner opened.
	OwnPulls(ctx context.Context) ([]OwnPull, error)
	Image(ctx context.Context, image Image) ([]byte, error)
	// Fetch brings a branch into the clone and returns its newest commit.
	Fetch(ctx context.Context, clone, branch string) (commit string, err error)
	// Push has a branch end at a commit of the clone. It makes the branch if it isn't
	// there, and otherwise only adds commits. Without a commit it only checks the texts.
	Push(ctx context.Context, p limit.Push) error
	// TryPush asks whether a new branch could be pushed, and pushes nothing.
	TryPush(ctx context.Context, clone, commit, branch string) error
	OpenPullRequest(ctx context.Context, p PullRequest) (Opened, error)
	// PullFrom returns the newest pull request from a branch, open or not. Its number is
	// 0 when there is none.
	PullFrom(ctx context.Context, branch string) (Opened, error)
	// OpenPulls returns all open pull requests of the repo.
	OpenPulls(ctx context.Context) ([]OpenPull, error)
	// PullEnd returns what became of a pull request, and where the branch ends now.
	PullEnd(ctx context.Context, number int, branch string) (PullEnd, error)
	// DeleteBranch deletes a branch if it still ends at the commit.
	DeleteBranch(ctx context.Context, clone, branch, commit string) error
	// Pull returns a pull request with text from anyone, or ErrNoAccess.
	Pull(ctx context.Context, number int) (Pull, error)
	// Rewrite gives a pull request another title and text.
	Rewrite(ctx context.Context, number int, title, body string) error
	// Comment adds a comment to an issue or a pull request.
	Comment(ctx context.Context, number int, text string) error
	// State returns the state of an issue as it is now.
	State(ctx context.Context, number int) (State, error)
	AddLabel(ctx context.Context, number int, name string) error
	// RemoveLabel does nothing when the issue doesn't have the label.
	RemoveLabel(ctx context.Context, number int, name string) error
	// SaveLabel saves a label of the repo as it is, which takes write access to issues.
	SaveLabel(ctx context.Context, name string) error
	// AddBlocker marks an issue as blocked by another one, or returns
	// ErrCannotBlock.
	AddBlocker(ctx context.Context, number, blocker int) error
	// Setup says whether the base branch and the labels are there. An empty base isn't
	// looked for.
	Setup(ctx context.Context, base string, labels ...string) (Setup, error)
	// CheckApp returns a BrokenError when the runner can't work as its App on the repo, or
	// not with all that it needs. Changing CI workflow files needs more.
	CheckApp(ctx context.Context, workflows bool) error
	// FindIssue returns the runner's own open issue whose text starts with the tag, or 0.
	FindIssue(ctx context.Context, tag string) (number int, err error)
	OpenIssue(ctx context.Context, title, body string, labels []string) (number int, err error)
	// ReopenIssue also gives the issue another text.
	ReopenIssue(ctx context.Context, number int, body string) error
	CloseIssue(ctx context.Context, number int) error
	// Authors returns whose the commits are, with names and addresses that can be public.
	Authors(ctx context.Context) (Authors, error)
}

// Authors are those of a run's commits, beside Claude.
type Authors struct {
	Bot        workspace.Author // the runner's account
	Maintainer workspace.Author // co-author of each commit, or zero when it isn't known who that is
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
	// Usage has a session answer with one word, and returns what Claude Code reported
	// about the usage meanwhile.
	Usage(ctx context.Context, s Session) (Usage, error)
	// CheckToken returns a BrokenError when Claude doesn't accept the saved token, by
	// asking for one word with the Claude Code at a path.
	CheckToken(ctx context.Context, program string) error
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
	// Report gets the usage each time that Claude Code reports it, if it is set.
	Report func(Usage)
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
	// Reply answers the comments on a pull request, and Settled names the decisions
	// there that they answer.
	Reply   string `json:"reply"`
	Settled []int  `json:"settled"`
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
	// Lacks is what keeps every run from starting, such as that there is no Claude Code.
	// A shift returns it, once a rehearsal has said what is wrong.
	Lacks error
	// Ntfy is the address of the ntfy server.
	Ntfy string

	kept *keeping // of the run that is going
}

// Build has a session build an issue, pushes the work as a new branch and opens
// a pull request for it. It does all of that in this process.
func (r Runner) Build(ctx context.Context, number int) error {
	return r.carry(ctx, Record{Number: number})
}

// Continue has a session answer the new comments on a pull request that the runner
// opened, or resolve its conflict with the base branch or a merge that fails the checks,
// and pushes the result on top. It does all of that in this process.
func (r Runner) Continue(ctx context.Context, number int) error {
	return r.carry(ctx, Record{Number: number, FollowUp: true})
}

func (r Runner) carry(ctx context.Context, record Record) error {
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	claim, err := takeClaim(r.Home, r.Repo, record.Number)
	if err != nil {
		return fmt.Errorf("claiming %s: %w", record.work(), err)
	}
	defer claim.Close()
	r.correctLabels(ctx, repo.Labels, record.Number)
	if record, err = r.newRun(record); err != nil {
		return fmt.Errorf("making the record of the run: %w", err)
	}
	return r.CarryOut(ctx, record.Run, claim)
}

// build is the run that is going, once its issue or pull request is claimed and marked.
func (r Runner) build(ctx context.Context, repo job.Repo, theJob job.Job) error {
	folder := runFolder(r.Home, r.Repo, r.kept.Run)
	programs, end, err := r.begin(folder)
	if err != nil {
		return err
	}
	defer end()

	for left := mostRestarts; ; left-- {
		work, err := r.attempt(ctx, repo, theJob, folder, programs)
		err = r.limitAgain(err)
		if left == 0 {
			r.kept.head = "" // another push changes nothing any more
			if errors.Is(err, errMoved) {
				err = ending{
					err: err,
					why: fmt.Sprintf("somebody pushed to its branch during each of the %d tries.", mostRestarts+1),
				}
			}
		}
		err = r.handOver(ctx, repo.Labels, work != (workspace.Work{}), err)
		if errors.Is(err, errMoved) && left > 0 && ctx.Err() == nil {
			made, err := bundles(folder)
			for _, bundle := range made {
				err = errors.Join(err, os.Remove(bundle))
			}
			if removeErr := os.Remove(filepath.Join(folder, finishedFile)); !errors.Is(removeErr, fs.ErrNotExist) {
				err = errors.Join(err, removeErr)
			}
			if err != nil {
				return fmt.Errorf("dropping the work: %w", err)
			}
			r.step("Somebody pushed to the pull request in the meantime. This run drops its work and starts again from there.")
			continue
		}
		if work != (workspace.Work{}) {
			kept := filepath.Join(folder, workspace.Bundle)
			if err != nil {
				return fmt.Errorf("%w\nwhat the session made is kept in %s", err, kept)
			}
			if work.Unfinished != "" {
				fmt.Fprintf(r.Out, "The session left changes that it never committed. They aren't in the pull request, and are kept in %s\n", kept)
			}
		}
		return err
	}
}

// attempt does the work once and publishes it. The work comes back also beside an
// error.
func (r Runner) attempt(ctx context.Context, repo job.Repo, theJob job.Job, folder, programs string) (workspace.Work, error) {
	var request request
	var err error
	if r.kept.FollowUp {
		request, err = r.readPull(ctx)
	} else {
		request, err = r.read(ctx, r.kept.Number, nil)
		// Only now, because the text can change until it is copied. A pull request comes
		// with all that decides about it, so readPull looks at the copy.
		if err == nil && r.Scheduled {
			err = r.stillPicked(ctx, r.kept.Number, repo.Labels)
		}
	}
	if err != nil {
		return workspace.Work{}, err
	}
	authors, err := r.Tracker.Authors(ctx)
	if err != nil {
		return workspace.Work{}, fmt.Errorf("asking whose commits the work will be: %w", err)
	}
	space, tip, from, err := r.workspace(ctx, repo, theJob.Name, request.pull)
	if err != nil {
		return workspace.Work{}, err
	}
	r.kept.titleCounts = request.titleCounts
	does, title := "Building", request.issue.Title
	if request.pull != nil {
		does, title = "Continuing", request.pull.Title
	}
	fmt.Fprintf(r.Out, "%s %s of %s: %s\n", does, r.kept.work(), r.Repo, job.Printable(title))
	space.Folder, space.Programs = folder, programs
	checks := checks{runner: r, space: space, tip: tip, repo: repo, limit: theJob.ChecksLimit}
	if err := checks.base(ctx, repo.Checks, ChecksFail); err != nil {
		return workspace.Work{}, err
	}
	if pull := request.pull; pull != nil {
		if pull.untested {
			if err := checks.merge(ctx, pull.Number, &pull.branches); err != nil {
				return workspace.Work{}, err
			}
			if err := r.decide(pull, repo.Base); err != nil {
				return workspace.Work{}, err
			}
		}
		if pull.needsMerge() {
			space.Merge = tip
			checks.space = space
		}
	}
	if err := space.Make(ctx); err != nil {
		r.kept.leftover = true // it may be half made
		if ctx.Err() != nil {
			r.kept.leftover = false
			err = errors.Join(err, r.deleteSpace(ctx, space))
		}
		return workspace.Work{}, fmt.Errorf("making the workspace: %w", err)
	}
	builder := &builder{runner: r, limit: theJob.SessionTime, files: request.files, base: repo.Base, session: Session{
		Workspace: space,
		Model:     theJob.Build,
		Prompt:    prompt.Builder(repo, theJob),
		USD:       theJob.SessionUSD,
		Log:       r.kept,
	}}
	reviews := &reviews{checks: checks, builder: builder, request: request, job: theJob, from: from}
	if space.Merge != "" {
		reviews.from = space.Merge // what came with the base branch isn't the change
	}
	var b built
	err = r.standIn(ctx, builder.session)
	inside, base := jobunit.Inside(space.Run), repo.Base
	if request.pull != nil {
		builder.replies, base = len(request.pull.unanswered) > 0, from
		reviews.goOn()
	}
	if err == nil {
		err = startMerge(ctx, space, repo.Base)
	}
	if err == nil {
		r.step("%s", request.asks(repo.Base))
		b, err = builder.build(ctx, task{message: request.message(inside, base, repo.Base)})
	}
	if err == nil && request.pull != nil {
		b, err = onlyChanges(ctx, space, b)
	}
	if err == nil && b.work.Commit != "" {
		b, err = checks.pass(ctx, b, reviews)
	}
	// The work is in the runner's clone by now, whatever became of the session.
	deleteErr := r.deleteSpace(ctx, space)
	if err == nil && request.pull == nil { // update looks itself
		err = r.look(ctx, repo.Labels)
	}
	if err == nil {
		if len(repo.Checks)+len(repo.FullChecks) == 0 {
			fmt.Fprintln(r.Out, noChecks)
		}
		r.step("Publishing the work.")
		err = r.publishFinished(ctx, reviews, b, authors)
	}
	if deleteErr != nil {
		err = errors.Join(err, fmt.Errorf("deleting the workspace: %w", deleteErr))
	}
	return b.work, err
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

// workspace returns a workspace that starts from the newest commit of the base branch on
// the tracker, or from that of the pull request that a follow-up continues. It also
// settles what that one is about. The tip is the newest commit of the base branch, and
// from is where the change starts.
func (r Runner) workspace(ctx context.Context, repo job.Repo, jobName string, pull *followed) (space workspace.Workspace, tip, from string, err error) {
	failed := func(err error) (workspace.Workspace, string, string, error) {
		return workspace.Workspace{}, "", "", err
	}
	owner, name, _ := strings.Cut(r.Repo, "/")
	run, err := jobunit.RunName(owner, name, jobName, r.kept.Run)
	if err != nil {
		return failed(err)
	}
	clone := r.clone()
	unlock, err := workspace.LockClone(ctx, clone)
	if err != nil {
		return failed(err)
	}
	defer unlock()
	if err := workspace.InitClone(ctx, clone); err != nil {
		return failed(fmt.Errorf("making the runner's own clone: %w", err))
	}
	if tip, err = r.Tracker.Fetch(ctx, clone, repo.Base); err != nil {
		return failed(fmt.Errorf("fetching the base branch %s: %w", repo.Base, err))
	}
	start, from := tip, tip
	if pull != nil {
		if start, err = r.Tracker.Fetch(ctx, clone, pull.Branch); err != nil {
			return failed(fmt.Errorf("fetching the branch %s: %w", pull.Branch, err))
		}
		b, err := r.compare(ctx, repo, pull.Number, tip, start)
		if err != nil {
			return failed(fmt.Errorf("comparing pull request %d with the base branch %s: %w", pull.Number, repo.Base, err))
		}
		if pull.Base == repo.Base {
			pull.branches = b
		}
		if err := r.decide(pull, repo.Base); err != nil {
			return failed(err)
		}
		from, r.kept.head = b.from, start
	}
	return workspace.Workspace{
		Run:   run,
		Clone: clone,
		Start: start,
		Hosts: repo.Hosts,
		Env:   repo.Env,
	}, tip, from, nil
}

// session has a session build for no longer than the limit.
func (r Runner) session(ctx context.Context, limit time.Duration, s Session) (answer Answer, work workspace.Work, err error) {
	if !s.StandIn { // whose figures would be made up
		s.Report = r.reporter()
	}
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

func (e unusableError) Unwrap() error { return e.error }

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
			err: unusableError{errors.New("the session rewrote commits that were there before it, so its work can't be published")},
			why: "the session rewrote commits that were there before it.",
		}
	}
	if space.Merge != "" {
		if merged, err := space.Merged(ctx, work.Commit); err != nil {
			return err
		} else if !merged {
			return ending{err: unusableError{errNotMerged}, why: "the session never finished the merge of the base branch."}
		}
	}
	return nil
}

// publish pushes finished work to a new branch and opens the pull request. After
// that the issue waits for nobody, and the pull request for a person. Every step can be
// made again.
func (r Runner) publish(ctx context.Context, repo job.Repo, theJob job.Job, f finished) error {
	var opened Opened
	var err error
	if f.Sent { // it can be open, with only the answer lost
		if opened, err = r.Tracker.PullFrom(ctx, f.Branch); err != nil {
			return fmt.Errorf("looking for a pull request from the branch %s: %w", f.Branch, err)
		}
	}
	if opened.Number == 0 {
		if opened, err = r.open(ctx, repo, theJob, f); err != nil {
			return err
		}
	}
	// After it, an end would leave the issue ready to be built again.
	ctx = context.WithoutCancel(ctx)
	fmt.Fprintf(r.Out, "Opened %s\n", job.Printable(opened.Address))
	r.kept.Link, r.kept.Reviewed = opened.Address, f.Reviewed
	r.save()
	r.tell(ctx, runEvent(r.kept.Run), notify.Message{
		Headline: fmt.Sprintf("Pull request %d of %s is open", opened.Number, r.Repo),
		Text:     r.title(f.Summary.Answer, f.Space), Link: opened.Address,
	})
	if err := errors.Join(
		os.WriteFile(filepath.Join(runFolder(r.Home, r.Repo, r.kept.Run), published), nil, 0o600),
		r.Tracker.AddLabel(ctx, opened.Number, repo.Labels.Waiting),
		r.Tracker.RemoveLabel(ctx, r.kept.Number, repo.Labels.Ready),
		r.Tracker.RemoveLabel(ctx, r.kept.Number, repo.Labels.InProgress),
	); err != nil {
		return fmt.Errorf("the pull request is open, but not everything after that worked, such as its labels and those of issue %d: %w", r.kept.Number, err)
	}
	return nil
}

// open pushes the branch of finished work and opens a pull request from it.
func (r Runner) open(ctx context.Context, repo job.Repo, theJob job.Job, f finished) (Opened, error) {
	number := r.kept.Number
	if f.again {
		state, err := r.Tracker.State(ctx, number)
		if err != nil {
			return Opened{}, fmt.Errorf("looking whether issue %d is still to be built: %w", number, err)
		}
		if err := r.stillWanted(state, repo.Labels.Ready); err != nil {
			return Opened{}, err
		}
	}
	changed, err := r.changed(ctx, f.Issue)
	if err != nil {
		return Opened{}, err
	}
	body, whole, err := r.body(f.Summary.with(written{}, changed), f.Space)
	if err != nil {
		return Opened{}, err
	}
	p := PullRequest{Title: r.title(f.Summary.Answer, f.Space), Body: body, Head: f.Branch, Base: f.Base}
	f.Sent = true // before it is, in case the run is killed
	if err := r.saveFinished(f); err != nil {
		return Opened{}, err
	}
	if err := r.Tracker.Push(ctx, limit.Push{
		Clone:  r.clone(),
		Commit: f.Commit,
		Branch: p.Head,
		Base:   p.Base,
		Lift:   theJob.Lift,
		Locked: theJob.Locked,
		// A token that was cut in half wouldn't be found in the other two.
		Texts: []string{p.Title, p.Body, f.Summary.Answer.Title, whole},
	}); err != nil {
		if notSent(err) {
			f.Sent = false
			err = errors.Join(err, r.saveFinished(f))
		}
		return Opened{}, fmt.Errorf("pushing the branch %s, so no pull request was opened: %w", p.Head, err)
	}
	// Once GitHub has the request, nobody could tell whether it was carried out.
	opened, err := r.Tracker.OpenPullRequest(context.WithoutCancel(ctx), p)
	if err != nil {
		return Opened{}, fmt.Errorf("opening a pull request for the branch %s, which is pushed: %w", p.Head, err)
	}
	return opened, nil
}

// clone is the runner's own clone of the repo.
func (r Runner) clone() string { return Clone(r.Home, r.Repo) }

// Clone is the runner's own clone of a repo.
func Clone(home, repo string) string { return filepath.Join(job.StateFolder(home, repo), "clone.git") }

// writeAs makes the run's commits the bot's.
func (r Runner) writeAs(ctx context.Context, space workspace.Workspace, commit string, authors Authors) (string, error) {
	commit, err := space.WriteAs(ctx, commit, authors.Bot, func(message string) string {
		return r.commitMessage(message, space.Run, authors)
	})
	if err != nil {
		return "", fmt.Errorf("making the commits the bot's: %w", err)
	}
	return commit, nil
}
