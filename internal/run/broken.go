package run

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/limit"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// Cause is why a job can't work until a person fixes something.
type Cause string

const (
	ChecksFail     Cause = "checks"      // on the base branch
	FullChecksFail Cause = "full_checks" // the same
	UnitFails      Cause = "job unit"    // its test, or its start
	GitHubApp      Cause = "GitHub App"  // its key, its place on the repo, or a permission
	ClaudeToken    Cause = "Claude token"
	ClaudeCode     Cause = "Claude Code" // a new version that a stand-in session failed with
	LabelGone      Cause = "label"
	BaseGone       Cause = "base branch"
	IssuesOff      Cause = "GitHub Issues"
	NotApproved    Cause = "approved copy" // it can't be read, or has no such job
	Crashed        Cause = "crash"         // the runner, twice in a row
	PushRefused    Cause = "push"          // of finished work, by GitHub
	// MayPass is anything else, such as the network. It counts only after a full day.
	MayPass Cause = "may pass"
	// NoUsage is that no session reports the usage. It counts only after a full day too.
	NoUsage Cause = "usage"
	// AtLimit is a usage limit that ended a run. The job isn't broken then, and nothing
	// keeps this cause.
	AtLimit Cause = "usage limit"
)

// BrokenError is an error whose cause is known. It says nothing about the issue or pull
// request that a run was about.
type BrokenError struct {
	Cause Cause
	Err   error    // for the server only; it can hold output and paths
	Names []string // of the labels that are gone, or of the permission that a push needs
}

// Workflows is the App's permission without which GitHub can refuse a push, also when the
// work changes no CI workflow file.
const Workflows = "Workflows"

func (e BrokenError) Error() string { return e.Err.Error() }
func (e BrokenError) Unwrap() error { return e.Err }

// brokenBy returns the cause of an error, or an empty one when it isn't known.
func brokenBy(err error) BrokenError {
	if e, ok := errors.AsType[BrokenError](err); ok {
		return e
	}
	if errors.Is(err, workspace.ErrNotStarted) || errors.Is(err, jobunit.ErrStart) {
		return BrokenError{Cause: UnitFails, Err: err}
	}
	return BrokenError{Err: err}
}

// showsTheJobWorks says whether a run that ended like this got as far as the issue or
// the work, so that nothing is wrong with the job.
func showsTheJobWorks(err error) bool {
	_, ended := errors.AsType[ending](err)
	_, cancelled := errors.AsType[cancelledError](err)
	_, refused := errors.AsType[limit.Refusal](err)
	return err == nil || ended || cancelled || refused
}

// Setup is what a job needs from its repo on the tracker.
type Setup struct {
	Issues  bool     // GitHub Issues is on
	Base    bool     // the base branch is there
	Missing []string // labels
}

// trouble is what is kept from the first start that failed until one works. As in a
// Record, fields are only ever added.
type trouble struct {
	Cause   Cause     `json:"cause"`
	Names   []string  `json:"names,omitempty"`
	Work    []int     `json:"work,omitempty"` // the issues and pull requests whose push is refused
	Since   time.Time `json:"since"`          // the first of the starts that failed
	Said    string    `json:"said"`           // by the last of them
	Crashes int       `json:"crashes"`        // without a good start in between
	// Asked says that GitHub was asked to open an issue. Its number is 0 as long as no
	// answer came.
	Asked bool   `json:"asked"`
	Issue int    `json:"issue"`
	Body  string `json:"body"` // of that issue
}

// isClear says whether the cause is one that doesn't pass by itself.
func (t trouble) isClear() bool {
	return t.Cause != MayPass && t.Cause != NoUsage && (t.Cause != Crashed || t.Crashes > 1)
}

func troublePath(home, repo, jobName string) string {
	return filepath.Join(job.StateFolder(home, repo), "broken", jobName+".json")
}

func readTrouble(path string) (t trouble, found bool, err error) {
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return trouble{}, false, nil
	}
	if err != nil {
		return trouble{}, false, err
	}
	if err := json.Unmarshal(text, &t); err != nil {
		return trouble{}, false, fmt.Errorf("reading %s: %w", path, err)
	}
	return t, true, nil
}

func (t trouble) save(path string) error {
	text, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return job.Keep(path, text)
}

// lookAtSetup returns an error when the job can't work with the repo as it is on the
// tracker, or when what broke the job before still does. It starts no real session.
func (r Runner) lookAtSetup(ctx context.Context, jobName string) error {
	repo, theJob, err := r.approved()
	if err != nil {
		return err
	}
	if err := r.lookAtRepo(ctx, repo, theJob); err != nil {
		return err
	}
	t, found, err := readTrouble(troublePath(r.Home, r.Repo, jobName))
	if err != nil || !found || t.Cause == Crashed || t.Cause == MayPass || t.Cause == NoUsage {
		return err // only a run, or that there is nothing to do, shows that those are over
	}
	if t.Cause == PushRefused {
		waiting, err := FinishedWork(r.Home, r.Repo)
		if err != nil || len(waiting) > 0 {
			return err // only another push shows whether that is over
		}
	}
	if err := r.tryAgain(ctx, repo, theJob, t.Cause); err != nil {
		return fmt.Errorf("the job is still broken, so nothing was started: %w", err)
	}
	r.worked(ctx, jobName)
	return nil
}

// lookAtRepo returns an error when the job can't work with the repo as it is on the
// tracker.
func (r Runner) lookAtRepo(ctx context.Context, repo job.Repo, theJob job.Job) error {
	// What the App lacks can make GitHub say that something is gone.
	if err := r.Tracker.CheckApp(ctx, slices.Contains(theJob.Lift, job.CIWorkflows)); err != nil {
		return err
	}
	setup, err := r.setup(ctx, repo, repo.Base)
	if err != nil {
		return err
	}
	return cmp.Or(r.issuesOff(setup), r.baseGone(setup, repo), r.labelGone(setup))
}

func (r Runner) issuesOff(setup Setup) error {
	if setup.Issues {
		return nil
	}
	return BrokenError{Cause: IssuesOff, Err: fmt.Errorf("GitHub Issues is off for %s; turn it on in the settings of the repo", r.Repo)}
}

func (r Runner) baseGone(setup Setup, repo job.Repo) error {
	if setup.Base {
		return nil
	}
	return BrokenError{Cause: BaseGone, Err: fmt.Errorf("%s has no branch %s; correct base in repo.toml, commit it and run: cook apply", r.Repo, repo.Base)}
}

func (r Runner) labelGone(setup Setup) error {
	if len(setup.Missing) == 0 {
		return nil
	}
	return BrokenError{Cause: LabelGone, Names: setup.Missing, Err: fmt.Errorf("%s has no label %s; add it on GitHub, or correct [labels] in repo.toml, commit it and run: cook apply",
		r.Repo, strings.Join(setup.Missing, " and no label "))}
}

func (r Runner) setup(ctx context.Context, repo job.Repo, base string) (Setup, error) {
	setup, err := r.Tracker.Setup(ctx, base, repo.Labels.Ready, repo.Labels.InProgress, repo.Labels.Waiting)
	if err != nil {
		err = fmt.Errorf("looking for the labels and the base branch: %w", err)
	}
	return setup, err
}

// tryAgain returns an error when what broke the job isn't fixed. It touches no issue or
// pull request and has no record.
func (r Runner) tryAgain(ctx context.Context, repo job.Repo, theJob job.Job, cause Cause) error {
	switch cause {
	case GitHubApp:
		return r.Tracker.CheckApp(ctx, slices.Contains(theJob.Lift, job.CIWorkflows))
	case ClaudeToken:
		return r.Sessions.CheckToken(ctx, r.Claude)
	case ChecksFail, FullChecksFail, UnitFails, ClaudeCode:
	default:
		return nil // looking at the repo was enough
	}
	return r.apart(ctx, repo, theJob, Apart{What: "trying again what failed before"}, func(r Runner, space workspace.Workspace, tip string) error {
		checks := checks{runner: r, space: space, tip: tip, repo: repo, limit: theJob.ChecksLimit}
		switch cause {
		case ChecksFail:
			return checks.base(ctx, repo.Checks, ChecksFail)
		case FullChecksFail:
			return checks.base(ctx, repo.FullChecks, FullChecksFail)
		case UnitFails:
			return space.Test(ctx)
		}
		if err := space.Make(ctx); err != nil {
			r.kept.leftover = true
			return fmt.Errorf("making the workspace: %w", err)
		}
		err := r.standIn(ctx, Session{Workspace: space, Model: theJob.Build, Prompt: prompt.Builder(repo, theJob), Log: r.kept})
		return errors.Join(err, r.deleteSpace(ctx, space))
	})
}

// apart does something in the job unit that is no run: it touches no issue or pull
// request and has no record. Until it has cleaned up, the other commands can tell what it
// is. The workspace isn't made yet, and tip is its commit.
func (r Runner) apart(ctx context.Context, repo job.Repo, theJob job.Job, what Apart, do func(r Runner, space workspace.Workspace, tip string) error) error {
	defer r.noteApart(what)()
	r = r.aside()
	space, tip, _, err := r.workspace(ctx, repo, theJob.Name, nil)
	if err != nil {
		return err
	}
	space.Folder = runFolder(r.Home, r.Repo, r.kept.Run)
	programs, end, err := r.begin(space.Folder)
	if err != nil {
		return err
	}
	defer end()
	space.Programs = programs
	defer r.dropAside(ctx, space)
	return do(r, space, tip)
}

// aside returns the runner for something that is no run. It has a name of its own each
// time, because one that was killed can have left something.
func (r Runner) aside() Runner {
	r.kept = &keeping{Record: Record{Run: againName + r.Clock.Now().UTC().Format(runTime)}}
	return r
}

// dropAside deletes what the runner's clone has of it.
func (r Runner) dropAside(ctx context.Context, space workspace.Workspace) {
	if !r.kept.leftover { // the next start finds the workspace by these
		if dropErr := workspace.DropRun(context.WithoutCancel(ctx), space.Clone, r.kept.Run); dropErr != nil {
			fmt.Fprintf(r.Out, "The runner's clone keeps a commit that nothing needs: %v\n", dropErr)
		}
	}
}

// worked notes that the job works, and closes the issue that says otherwise. What fails
// is tried again the next time.
func (r Runner) worked(ctx context.Context, jobName string) {
	if err := r.closeReport(ctx, jobName); err != nil {
		fmt.Fprintf(r.Out, "The job works again, but not everything after that did: %v\n", err)
	}
}

func (r Runner) closeReport(ctx context.Context, jobName string) error {
	path := troublePath(r.Home, r.Repo, jobName)
	defer r.sendMessages(ctx) // after the unlock
	unlock, err := job.Lock(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	t, found, err := readTrouble(path)
	if err != nil || !found {
		return err
	}
	if t.Issue == 0 && t.Asked {
		if t.Issue, err = r.Tracker.FindIssue(ctx, reportTag(jobName)); err != nil {
			return fmt.Errorf("looking for the issue about the broken job: %w", err)
		}
	}
	if t.Issue != 0 {
		state, err := r.Tracker.State(ctx, t.Issue)
		if err != nil && !errors.Is(err, ErrNoAccess) {
			return fmt.Errorf("reading issue %d about the broken job: %w", t.Issue, err)
		}
		if state.Open {
			if err := r.Tracker.CloseIssue(ctx, t.Issue); err != nil {
				return fmt.Errorf("closing issue %d about the broken job: %w", t.Issue, err)
			}
			fmt.Fprintf(r.Out, "The job works again, so issue %d is closed.\n", t.Issue)
			// After it, because another try would comment again.
			if err := r.comment(ctx, t.Issue, "The job works again."); err != nil {
				fmt.Fprintf(r.Out, "Issue %d has no comment that says so: %v\n", t.Issue, err)
			}
		}
	}
	r.tellWorks(ctx, jobName, t) // before the file goes, so that a crash in between loses nothing
	return os.Remove(path)
}

// failed says and records why a start didn't work, and has one issue report it once the
// cause is clear or a full day has passed. The time is that of the start. An error means
// that it couldn't even be recorded.
func (r Runner) failed(ctx context.Context, jobName string, at time.Time, why error) error {
	fmt.Fprintln(r.Out, why)
	path := troublePath(r.Home, r.Repo, jobName)
	defer r.sendMessages(ctx) // after the unlock
	unlock, err := job.Lock(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	t, found, err := readTrouble(path)
	if err != nil {
		return err
	}
	if !found {
		t = trouble{Cause: MayPass, Since: at.UTC()}
	}
	broken := brokenBy(why)
	if broken.Cause == Crashed {
		t.Crashes++
	}
	now := t
	if now.Cause, now.Names, now.Work = broken.Cause, broken.Names, nil; now.Cause == "" {
		now.Cause = MayPass
	}
	if now.Cause == PushRefused {
		waiting, err := FinishedWork(r.Home, r.Repo)
		if err != nil {
			return err
		}
		for _, record := range waiting {
			now.Work = append(now.Work, record.Number)
		}
	}
	// One that may pass says nothing about whether the clear one before it is fixed.
	if now.isClear() || !t.isClear() {
		t = now
	}
	t.Said = why.Error()
	if err := t.save(path); err != nil {
		return fmt.Errorf("recording that the job doesn't work: %w", err)
	}
	if !t.isClear() && !aDayAfter(at, t.Since) {
		fmt.Fprintln(r.Out, "That may pass by itself. An issue reports it if no start works for a full day.")
		return nil
	}
	if t.Cause == IssuesOff || t.Cause == NotApproved {
		fmt.Fprintln(r.Out, "The job is broken, and no issue on GitHub can say so.")
		if paused, err := r.paused(ctx, jobName); err != nil || !paused {
			r.tellBroken(ctx, jobName, t)
		}
		return nil
	}
	if paused, err := r.paused(ctx, jobName); err != nil {
		return err
	} else if paused {
		fmt.Fprintln(r.Out, "The job is broken. No issue on GitHub says so while it is paused.")
		return nil
	}
	if err := r.report(ctx, jobName, path, &t); err != nil {
		fmt.Fprintf(r.Out, "The job is broken, and no issue on GitHub could be made to say so: %v\n", err)
	}
	r.tellBroken(ctx, jobName, t)
	return nil
}

// aDayAfter says whether one start came a full day after another. A daily one can come
// a moment earlier the next time, or an hour when the clocks change.
func aDayAfter(at, first time.Time) bool { return daysAfter(1, at, first) }

func daysAfter(days int, at, first time.Time) bool {
	return !at.Local().Truncate(time.Minute).Before(first.Local().Truncate(time.Minute).AddDate(0, 0, days))
}

// report has the one issue about a broken job say what is wrong now.
func (r Runner) report(ctx context.Context, jobName, path string, t *trouble) error {
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	setup, err := r.setup(ctx, repo, "") // the App may be unable to read any branch
	if err != nil {
		return err
	}
	if !setup.Issues {
		return errors.New("GitHub Issues is off")
	}
	body := t.text(repo, jobName)
	if t.Issue == 0 { // it can be there all the same, with only the answer lost
		if t.Issue, err = r.Tracker.FindIssue(ctx, reportTag(jobName)); err != nil {
			return err
		}
	}
	if t.Issue != 0 {
		state, err := r.Tracker.State(ctx, t.Issue)
		switch {
		case errors.Is(err, ErrNoAccess): // a person deleted it
			t.Issue = 0
		case err != nil:
			return err
		case !state.Open || t.Body != body:
			if err := r.Tracker.ReopenIssue(ctx, t.Issue, body); err != nil {
				return err
			}
		}
	}
	if t.Issue == 0 {
		t.Asked = true
		if err := t.save(path); err != nil {
			return err
		}
		// GitHub would make a label that it doesn't have.
		var labels []string
		if !slices.Contains(setup.Missing, repo.Labels.Waiting) {
			labels = []string{repo.Labels.Waiting}
		}
		title := fmt.Sprintf("The scheduled job %s needs attention", prompt.Code(jobName))
		if t.Issue, err = r.Tracker.OpenIssue(ctx, title, body, labels); err != nil {
			return err
		}
	}
	t.Body = body
	fmt.Fprintf(r.Out, "The job is broken, and issue %d says so.\n", t.Issue)
	return t.save(path)
}

func reportTag(jobName string) string { return fmt.Sprintf("%s broken %s -->", hiddenTag, jobName) }

// text is what the issue says. Anyone may be able to read it, so it is a fixed text for
// each cause, with nothing in it but names from the job files. What was printed, and
// where, stays on the server.
func (t trouble) text(repo job.Repo, jobName string) string {
	what, fix := t.explain(repo)
	return fmt.Sprintf("%s\nThe scheduled job %s has been broken since %s, so it starts no work.\n\n**What happened:** %s\n\n**To fix it:** %s\n\n"+
		"Each start time tries again, and the runner closes this issue once the job works. "+
		"The details are only on the server: `"+journal+"`",
		reportTag(jobName), prompt.Code(jobName), t.Since.UTC().Format("2006-01-02 at 15:04 UTC"), what, fix)
}

// journal is the command that shows what the shifts and the crash reporter said.
const journal = "journalctl --user -u 'let-him-cook-*'"

// explain says in Markdown what broke the job, and the smallest fix.
func (t trouble) explain(repo job.Repo) (what, fix string) {
	var labels []string
	for _, name := range t.Names {
		labels = append(labels, prompt.Code(name))
	}
	base := prompt.Code(repo.Base)
	const apply = ", commit it and run `cook apply`."
	cause := t.Cause
	if !t.isClear() && t.Cause != NoUsage {
		cause = MayPass // such as a first crash after a day without the network
	}
	switch cause {
	case ChecksFail, FullChecksFail:
		list := prompt.Code(string(t.Cause))
		what = fmt.Sprintf("A command in %s fails on the base branch %s.", list, base)
		fix = fmt.Sprintf("Fix what fails on %s. If the command itself is wrong, correct %s in `repo.toml`%s", base, list, apply)
	case UnitFails:
		what = "The job unit, which closes sessions off from the server, failed its test."
		fix = "Run `cook install` on the server. It puts the unit back and tests it again."
	case GitHubApp:
		what = "GitHub refuses the key of the runner's GitHub App, the App isn't installed on this repo, " +
			"or it lacks a permission that a person has to give it or accept."
		fix = "Run `cook install` in a clone on the server. It says which of these it is, and what to do."
	case ClaudeToken:
		what = "Claude doesn't accept the token that sessions sign in with."
		fix = "Run `cook token claude` on the server."
	case ClaudeCode:
		what = "`cook` doesn't work with the version of Claude Code on the server."
		fix = "Install the last version that worked. The log on the server names the command."
	case LabelGone:
		what = fmt.Sprintf("The repo lacks what the job needs as a label: %s.", strings.Join(labels, ", "))
		fix = "Add it on GitHub. If it was renamed, correct `[labels]` in `repo.toml`" + apply
	case BaseGone:
		what = fmt.Sprintf("The base branch %s is gone.", base)
		fix = "Bring it back, or correct `base` in `repo.toml`" + apply
	case IssuesOff:
		what = "GitHub Issues is off for this repo."
		fix = "Turn it on in the settings of the repo."
	case NotApproved:
		what = "The approved copy on the server can't be read, or it no longer has this job."
		fix = "Run `cook apply` in a clone on the server."
	case PushRefused:
		what = "GitHub refuses the push of finished work, such as because of a rule of this repo."
		fix = "Change what refuses it, often a ruleset in the repo's settings. The log on the server has GitHub's own words. "
		if slices.Contains(t.Names, Workflows) {
			what = fmt.Sprintf("GitHub refuses the push of finished work, because a CI workflow file changed on %s since the work began. The work itself changes none.", base)
			fix = "Give the runner's GitHub App write access to Workflows in its settings, and accept that on the page of its installation. " +
				"The next start then pushes the work, without a new session. The limit on changes to CI workflow files stays. "
		}
		if len(t.Work) > 0 {
			what += fmt.Sprintf(" The work for %s is kept on the server, and no new session starts until it is pushed.", numbersOf(t.Work))
			fix += fmt.Sprintf("Or drop the work with `cook stop %d`.", t.Work[0])
		}
	case Crashed:
		what = "The runner crashed, was killed or ran out of time, and not for the first time since a start last worked."
		fix = "Read the log on the server, which says what happened."
	case NoUsage:
		what = "No start has worked for a full day, and the last one couldn't read how much of the Claude usage limits is used. " +
			"Scheduled runs keep to `max_5h` and `max_week`, so none starts without that."
		fix = "Read the log on the server, which says why. Until then, `cook run` with a number still starts a run by hand."
	default:
		what = "No start has worked for a full day. The causes were ones that can pass by themselves, such as the network."
		fix = "Read the log on the server, which says what failed."
	}
	return what, fix
}

// ReportCrash is what systemd starts when a start time or a shift failed without
// recording why. The result is systemd's word for how it ended.
func (r Runner) ReportCrash(ctx context.Context, jobName, result string) error {
	if over, err := r.rehearsalCrashed(ctx, jobName); err != nil || over {
		return err
	}
	start := note{At: r.Clock.Now()}
	if n, err := readNote(notePath(r.Home, r.Repo, jobName)); err == nil && n.started() {
		start = n
	}
	_, why := r.approvedJob(jobName)
	if why == nil {
		if result == "" {
			result = "unknown"
		}
		why = BrokenError{Cause: Crashed, Err: fmt.Errorf("the runner ended before it could say why (to systemd, the result is %s); "+
			"what it printed last is above", job.Printable(result))}
	}
	r.noteEnd(jobName, start, why.Error(), true)
	return r.failed(ctx, jobName, start.At, why)
}
