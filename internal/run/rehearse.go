package run

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"uuid"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/limit"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// Rehearsal is what the last rehearsal of a job that came to its end has shown. As in a
// Record, fields are only ever added.
type Rehearsal struct {
	Name    string    `json:"name"`
	Started time.Time `json:"started"`
	Ended   time.Time `json:"ended"`
	Checks  []Tried   `json:"checks"` // in the order in which they were made
}

// Tried is one check of a rehearsal.
type Tried struct {
	What   string      `json:"what"`
	Result TriedResult `json:"result"`
	Said   string      `json:"said"`         // what it has shown, or why it failed or wasn't made
	Fix    string      `json:"fix,omitzero"` // of one that failed
}

// TriedResult is how a check of a rehearsal ended.
type TriedResult string

const (
	TriedOK     TriedResult = "ok"
	TriedFailed TriedResult = "failed"
	TriedNot    TriedResult = "not tried" // because another one failed
)

// Failed counts the checks that failed. Without any, all of them were made.
func (r Rehearsal) Failed() int {
	failed := 0
	for _, check := range r.Checks {
		if check.Result == TriedFailed {
			failed++
		}
	}
	return failed
}

func rehearsalPath(home, repo, jobName string) string {
	return filepath.Join(job.StateFolder(home, repo), "rehearsals", jobName+".json")
}

// LastRehearsal returns the last rehearsal of a job that wasn't stopped, if there is one.
func LastRehearsal(home, repo, jobName string) (last Rehearsal, found bool, err error) {
	path := rehearsalPath(home, repo, jobName)
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Rehearsal{}, false, nil
	}
	if err != nil {
		return Rehearsal{}, false, err
	}
	if err := json.Unmarshal(text, &last); err != nil {
		return Rehearsal{}, false, fmt.Errorf("reading %s: %w", path, err)
	}
	return last, true, nil
}

// A rehearsal has two locks for each repo. The first is that of cook rehearse, for as
// long as somebody waits for the rehearsal: once it is free, the rehearsal ends. The
// second is that of the shift, for as long as the rehearsal is going.
func rehearsalAwaitedPath(home, repo string) string { return rehearsingPath(home, repo, "awaited") }
func rehearsalGoesPath(home, repo string) string    { return rehearsingPath(home, repo, "going") }

// rehearsalProgressPath has what the rehearsal says. It is deleted when that ends.
func rehearsalProgressPath(home, repo string) string { return rehearsingPath(home, repo, "progress") }

func rehearsingPath(home, repo, name string) string {
	return filepath.Join(job.StateFolder(home, repo), "rehearsing", name)
}

// isLockedAt is isLocked for a file that may not be there.
func isLockedAt(path string) (bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	return isLocked(file)
}

// rehearsalIsGoing says whether there is a rehearsal, or one is about to start.
func rehearsalIsGoing(home, repo string) (bool, error) {
	// In this order, because cook rehearse waits until the second one is free.
	awaited, err := isLockedAt(rehearsalAwaitedPath(home, repo))
	if err != nil || awaited {
		return awaited, err
	}
	return isLockedAt(rehearsalGoesPath(home, repo))
}

const (
	// shiftBegins is how long systemd gets to start the shift once it was asked to.
	shiftBegins = 15 * time.Second
	// rehearsalCleans is how long a rehearsal that was stopped gets to clean up.
	rehearsalCleans = 2 * time.Minute
)

// Rehearse has systemd start the job as at a start time, for a rehearsal, and follows
// that. When ctx ends, or this process does, the rehearsal ends too.
func (r Runner) Rehearse(ctx context.Context) error {
	_, theJob, err := r.approved()
	if err != nil {
		return err
	}
	if err := schedule.CanRehearse(ctx, r.Home, r.Repo, theJob.Name, r.Out); err != nil {
		return err
	}
	// Only a look. If the gate closes now, the shift waits at it.
	hold, err := r.holdByHand()
	if err != nil {
		return err
	}
	hold.Close()
	awaited, err := lockFile(rehearsalAwaitedPath(r.Home, r.Repo))
	if errors.Is(err, errClaimed) {
		return errors.New("a rehearsal is going already, in another terminal, so nothing was started")
	}
	if err != nil {
		return err
	}
	defer awaited.Close()
	// A removal takes the approved copy away and then looks for that lock. So it sees this
	// rehearsal, or the copy is gone here.
	if _, _, err := r.approved(); err != nil {
		return err
	}
	name := uuid.New().String()
	progress, err := r.askForRehearsal(ctx, theJob.Name, name)
	if err != nil {
		return err
	}
	defer progress.Close()
	fmt.Fprint(r.Out, "This rehearsal starts as a start time does, through systemd, and works on no issue or pull request. Ctrl-C ends it.\n\n")

	const more = "journalctl --user -u 'let-him-cook-*'"
	if err := schedule.StartRehearsal(ctx, r.Repo, theJob.Name); err != nil && ctx.Err() == nil {
		_ = os.Remove(rehearsalProgressPath(r.Home, r.Repo))
		// The note still asks for the rehearsal, which tells the crash reporter what failed.
		return fmt.Errorf("systemd couldn't start the service of the start times, so none of them would start work: %w\nSee why with: %s", err, more)
	}
	ended := make(chan struct{})
	following, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	go func() {
		defer close(ended)
		r.awaitRehearsal(following, theJob.Name, name)
	}()
	followErr := r.follow(ctx, progress, ended)
	awaited.Close()
	if ctx.Err() != nil {
		fmt.Fprintln(r.Out, "\nStopping the rehearsal, which cleans up first.")
	}
	if !r.rehearsalIsOver(following) {
		return errors.New("the rehearsal was stopped and is still cleaning up; see what it does with: " + more)
	}
	if err := removeIfThere(rehearsalProgressPath(r.Home, r.Repo)); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return errors.New("the rehearsal was stopped, so it doesn't show whether the schedule can work")
	}
	if followErr != nil {
		return fmt.Errorf("following the rehearsal: %w", followErr)
	}
	last, found, err := LastRehearsal(r.Home, r.Repo, theJob.Name)
	switch {
	case err != nil:
		return err
	case !found || last.Name != name:
		return errors.New("the rehearsal never began, or it was ended from outside, so it doesn't show whether the schedule can work\nSee why with: " + more)
	case last.Failed() > 0:
		return fmt.Errorf("the rehearsal failed; checks that failed: %d", last.Failed())
	}
	return nil
}

// askForRehearsal has the next shift begin with a rehearsal, unless one is going. What
// start times have set off until now is over, so the shift won't take it for new. The
// progress is what the rehearsal will say.
func (r Runner) askForRehearsal(ctx context.Context, jobName, name string) (progress *os.File, err error) {
	path := notePath(r.Home, r.Repo, jobName)
	unlock, err := lockNote(path) // no start time can come before this ends
	if err != nil {
		return nil, err
	}
	defer unlock()
	if goes, err := isLockedAt(rehearsalGoesPath(r.Home, r.Repo)); err != nil {
		return nil, err
	} else if goes {
		return nil, errors.New("the last rehearsal is still ending, so nothing was started; try again in a moment")
	}
	if starting, err := schedule.IsStarting(ctx, r.Repo); err != nil {
		return nil, err
	} else if starting {
		is := "going"
		if a, err := apartOf(r.Home, r.Repo); err == nil && a.What != "" {
			is = a.What
		}
		return nil, fmt.Errorf("a shift of the schedule is %s, so no rehearsal was started; run cook rehearse again once it has ended", is)
	}
	says := rehearsalProgressPath(r.Home, r.Repo)
	if err := os.WriteFile(says, nil, 0o600); err != nil {
		return nil, err
	}
	if progress, err = os.Open(says); err != nil {
		return nil, err
	}
	n, err := readNote(path)
	if err != nil { // there was no start yet, or it is damaged, and the next start replaces it
		n = note{}
	}
	n.Taken, n.Rehearsal = true, name
	if err := n.save(path); err != nil {
		progress.Close()
		return nil, fmt.Errorf("asking for the rehearsal: %w", err)
	}
	return progress, nil
}

// awaitRehearsal returns once a rehearsal has a result, or can't get one any more.
func (r Runner) awaitRehearsal(ctx context.Context, jobName, name string) {
	hasResult := func() bool {
		last, found, err := LastRehearsal(r.Home, r.Repo, jobName)
		return err == nil && found && last.Name == name
	}
	began, asked := false, time.Now()
	for ctx.Err() == nil && !hasResult() {
		switch goes, err := isLockedAt(rehearsalGoesPath(r.Home, r.Repo)); {
		case err != nil:
		case goes:
			began = true
		case began:
			return
		case time.Since(asked) > shiftBegins:
			// Its shift ended before it began, or systemd never started that.
			if going, err := schedule.ShiftIsGoing(ctx, r.Repo); err == nil && !going {
				return
			}
			asked = time.Now()
		}
		select {
		case <-ctx.Done():
		case <-time.After(lookAgain):
		}
	}
}

// rehearsalIsOver waits until a rehearsal has ended, and shortly for its shift. That goes
// on when a start time came meanwhile.
func (r Runner) rehearsalIsOver(ctx context.Context) bool {
	for from := time.Now(); ; time.Sleep(lookAgain) {
		if goes, err := isLockedAt(rehearsalGoesPath(r.Home, r.Repo)); err == nil && !goes {
			break
		}
		if time.Since(from) > rehearsalCleans {
			return false
		}
	}
	for from := time.Now(); time.Since(from) < 3*time.Second; time.Sleep(lookAgain) {
		if going, err := schedule.ShiftIsGoing(ctx, r.Repo); err != nil || !going {
			break
		}
	}
	return true
}

// NoteRehearsal is NoteStart for a rehearsal. What there is to note, cook rehearse has
// noted already.
func (r Runner) NoteRehearsal(jobName string) error {
	_, err := r.approvedJob(jobName)
	return err
}

// rehearsal carries out the rehearsal with a name, in the shift that it was asked of.
// After it, the note asks for none.
func (r Runner) rehearsal(ctx context.Context, jobName, name string) error {
	goes, err := lockFile(rehearsalGoesPath(r.Home, r.Repo))
	if err != nil {
		return fmt.Errorf("beginning the rehearsal: %w", err)
	}
	// Last, so that the next rehearsal finds nothing of this one.
	defer goes.Close()
	if err := r.rehearseFor(ctx, jobName, name); err != nil {
		return err // and the note still says to the crash reporter that this was a rehearsal
	}
	return r.forgetRehearsal(jobName, name)
}

func (r Runner) rehearseFor(ctx context.Context, jobName, name string) error {
	awaited := func() bool {
		is, err := isLockedAt(rehearsalAwaitedPath(r.Home, r.Repo))
		return is || err != nil
	}
	if !awaited() {
		fmt.Fprintln(r.Out, "Nobody waits for the rehearsal any more, so there is none.")
		return nil
	}
	says := rehearsalProgressPath(r.Home, r.Repo)
	progress, err := os.OpenFile(says, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("telling cook rehearse what goes on: %w", err)
	}
	defer progress.Close()
	defer os.Remove(says) // cook rehearse has it open
	r.Out = io.MultiWriter(r.Out, progress)

	ctx, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		for awaited() {
			select {
			case <-ctx.Done():
				return
			case <-time.After(lookAgain):
			}
		}
		stop()
	}()
	last := r.rehearse(ctx, jobName)
	if ctx.Err() != nil {
		fmt.Fprintln(r.Out, "The rehearsal was stopped.")
		return nil
	}
	last.Name = name
	text, err := json.Marshal(last)
	if err == nil {
		err = job.Keep(rehearsalPath(r.Home, r.Repo, jobName), text)
	}
	if err != nil {
		return fmt.Errorf("writing down what the rehearsal has shown: %w", err)
	}
	return nil
}

// forgetRehearsal has the note ask for a rehearsal no more.
func (r Runner) forgetRehearsal(jobName, name string) error {
	path := notePath(r.Home, r.Repo, jobName)
	unlock, err := lockNote(path)
	if err != nil {
		return err
	}
	defer unlock()
	n, err := readNote(path) // again, because a start time can have come
	if err != nil {
		return err
	}
	if n.Rehearsal != name {
		return nil
	}
	n.Rehearsal = ""
	return n.save(path)
}

// rehearsalCrashed says whether a crash was only that of a rehearsal, which is no reason
// to call the job broken. It deletes what the rehearsal left. When a start time came
// meanwhile, that one was lost, so the crash counts.
func (r Runner) rehearsalCrashed(ctx context.Context, jobName string) (only bool, err error) {
	n, err := readNote(notePath(r.Home, r.Repo, jobName))
	if err != nil || n.Rehearsal == "" {
		return false, nil // the caller says more about a damaged note
	}
	err = errors.Join(r.forgetRehearsal(jobName, n.Rehearsal),
		removeIfThere(rehearsalProgressPath(r.Home, r.Repo)), r.endInterrupted(ctx))
	if !n.Taken {
		if err != nil {
			fmt.Fprintf(r.Out, "Cleaning up after a rehearsal: %v\n", err)
		}
		return false, nil
	}
	fmt.Fprintln(r.Out, "The rehearsal ended before it could say why. That doesn't count as a crash of the job.")
	return true, err
}

// rehearse makes every check of a scheduled start and says what would be picked. What a
// start does after that, or changes on GitHub, it leaves out.
func (r Runner) rehearse(ctx context.Context, jobName string) Rehearsal {
	r = r.aside()
	r.kept.rehearses = true
	t := &trying{ctx: ctx, out: r.Out, Rehearsal: Rehearsal{Started: r.Clock.Now().UTC()}}
	r.rehearseAll(ctx, jobName, t)
	t.Ended = r.Clock.Now().UTC()
	return t.Rehearsal
}

// The checks of a rehearsal that others need.
const (
	tryCopy    = "approved copy"
	tryProgram = "Claude Code"
	trySaved   = "saved Claude token"
	tryApp     = "GitHub App"
	tryRepo    = "repo"
	tryBase    = "base branch"
	tryUnit    = "job unit"
	tryUsage   = "usage"
)

func (r Runner) rehearseAll(ctx context.Context, jobName string, t *trying) {
	var repo job.Repo
	var theJob job.Job
	if !t.try(tryCopy, nil, func() (string, error) {
		var err error
		if _, err = r.approvedJob(jobName); err == nil {
			repo, theJob, err = r.approved()
		}
		return "it can be read.", saysFix(err)
	}) {
		return
	}
	if err := r.endInterrupted(ctx); err != nil {
		fmt.Fprintf(r.Out, "Cleaning up: %v\n", err)
	}
	t.try(tryProgram, nil, func() (string, error) {
		if r.Claude == "" {
			return "", saysFix(r.Lacks)
		}
		version, err := r.Sessions.Version(ctx, r.Claude)
		if err != nil {
			return "", BrokenError{Cause: ClaudeCode, Err: err}
		}
		return "version " + version + " is installed.", nil
	})
	t.try(trySaved, nil, func() (string, error) {
		_, err := limit.NewCheck(jobunit.TokenPath())
		return "it is there. The reading of the usage shows whether Claude accepts it.", saysFix(err)
	})

	setup := r.rehearseGitHub(ctx, t, repo, theJob)
	space, tip, err := r.rehearseBase(ctx, t, repo, theJob, setup)
	if err != nil {
		t.fail(tryUnit, fmt.Errorf("preparing a workspace: %w", err))
	} else {
		t.try("push", []string{trySaved, tryApp}, func() (string, error) {
			err := r.Tracker.TryPush(ctx, space.Clone, space.Start, "let-him-cook/rehearsal-"+strings.TrimPrefix(r.kept.Run, againName))
			return "GitHub would take a new branch. This pushed nothing, and a rule of the repo can still refuse a real push.", err
		})
		r.rehearseUnit(ctx, t, repo, theJob, space, tip)
	}
	if ctx.Err() == nil {
		r.rehearsePick(ctx, t, theJob)
	}
}

// rehearseGitHub checks the App and what the job needs of the repo.
func (r Runner) rehearseGitHub(ctx context.Context, t *trying, repo job.Repo, theJob job.Job) (setup Setup) {
	t.try(tryApp, []string{trySaved}, func() (string, error) {
		return "it is installed on " + r.Repo + " and has the permissions that the runner needs.",
			r.Tracker.CheckApp(ctx, slices.Contains(theJob.Lift, job.CIWorkflows))
	})
	needed := []string{trySaved, tryApp}
	t.try(tryRepo, needed, func() (_ string, err error) {
		setup, err = r.setup(ctx, repo, repo.Base)
		return "the App can read it.", err
	})
	needed = append(needed, tryRepo)
	t.try("GitHub Issues", needed, func() (string, error) { return "it is on.", r.issuesOff(setup) })
	labels := []string{repo.Labels.Ready, repo.Labels.InProgress, repo.Labels.Waiting}
	t.try("labels", needed, func() (string, error) {
		return "the repo has " + strings.Join(labels, ", ") + ".", r.labelGone(setup)
	})
	t.try("write access to issues", needed, func() (string, error) {
		i := slices.IndexFunc(labels, func(name string) bool { return !slices.Contains(setup.Missing, name) })
		if i < 0 {
			return "", notTriedError("the repo has none of the labels, and saving one unchanged is what shows it")
		}
		return "the label " + labels[i] + " could be saved, unchanged.", r.Tracker.SaveLabel(ctx, labels[i])
	})
	return setup
}

// rehearseBase returns a workspace that isn't made yet, and the newest commit of the base
// branch. Without that branch the workspace starts from nothing, and the tip is empty.
func (r Runner) rehearseBase(ctx context.Context, t *trying, repo job.Repo, theJob job.Job, setup Setup) (space workspace.Workspace, tip string, err error) {
	t.try(tryBase, []string{trySaved, tryApp, tryRepo}, func() (string, error) {
		if err := r.baseGone(setup, repo); err != nil {
			return "", err
		}
		var err error
		space, tip, _, err = r.workspace(ctx, repo, theJob.Name, nil)
		return fmt.Sprintf("%s could be fetched and ends at %.12s.", repo.Base, tip), err
	})
	if tip != "" {
		return space, tip, nil
	}
	owner, name, _ := strings.Cut(r.Repo, "/")
	space = workspace.Workspace{Clone: r.clone()}
	if space.Run, err = jobunit.RunName(owner, name, theJob.Name, r.kept.Run); err != nil {
		return space, "", err
	}
	unlock, err := workspace.LockClone(ctx, space.Clone)
	if err != nil {
		return space, "", err
	}
	defer unlock()
	if err = workspace.InitClone(ctx, space.Clone); err == nil {
		space.Start, err = workspace.EmptyCommit(ctx, space.Clone)
	}
	return space, "", err
}

// rehearseUnit makes the checks that need the job unit.
func (r Runner) rehearseUnit(ctx context.Context, t *trying, repo job.Repo, theJob job.Job, space workspace.Workspace, tip string) {
	space.Folder = runFolder(r.Home, r.Repo, r.kept.Run)
	unmake := func() {}
	defer func() { unmake() }()
	t.try(tryUnit, []string{tryProgram, trySaved}, func() (_ string, err error) {
		programs, end, err := r.begin(space.Folder)
		if err != nil {
			return "", err
		}
		space.Programs = programs
		unmake = func() {
			r.dropAside(ctx, space)
			end()
		}
		r.step("Attacking the job unit from inside.")
		return "it starts, and nothing is in reach from inside that must not be.", space.Test(ctx)
	})

	session := Session{Workspace: space, Model: theJob.Build, Prompt: prompt.Builder(repo, theJob), Log: r.kept}
	t.try("stand-in session", []string{tryProgram, trySaved, tryUnit}, func() (string, error) {
		err := r.made(ctx, space, func() error { return r.standIn(ctx, session) })
		return "Claude Code and cook work together.", err
	})
	var used Usage
	var readErr error
	read := t.try(tryUsage, []string{tryProgram, trySaved, tryUnit}, func() (string, error) {
		fmt.Fprintln(r.Out, "A very short session reads how much of the usage limits is used.")
		readErr = r.made(ctx, space, func() (err error) {
			used, err = r.usageOf(ctx, space, theJob.Build)
			return err
		})
		if brokenBy(readErr).Cause == AtLimit { // a run would end that way, and the job works
			return "Claude refuses sessions until a limit resets, so no start would start work now. That doesn't fail a rehearsal.", nil
		}
		if cause := brokenBy(readErr).Cause; readErr != nil && (cause == "" || cause == MayPass) {
			return "", noUsage(readErr)
		}
		return r.usageShown(used, theJob), readErr
	})
	t.try("Claude token", []string{tryProgram, trySaved}, func() (string, error) {
		if !read && brokenBy(readErr).Cause != ClaudeToken { // then something else kept the reading from being made
			readErr = r.Sessions.CheckToken(ctx, r.Claude)
		} else if read {
			readErr = nil
		}
		return "Claude accepts it.", readErr
	})
	// The last, because it can take long.
	t.try("checks", []string{tryProgram, trySaved, tryUnit, tryBase}, func() (string, error) {
		if len(repo.Checks) == 0 {
			return "the job has none.", nil
		}
		said := "they pass on " + repo.Base + "."
		if len(repo.FullChecks) > 0 {
			said += " full_checks weren't run, because a run starts them only before it opens a pull request."
		}
		return said, checks{runner: r, space: space, tip: tip, repo: repo, limit: theJob.ChecksLimit}.base(ctx, repo.Checks, ChecksFail)
	})
}

// made does something in a workspace that it makes and deletes.
func (r Runner) made(ctx context.Context, space workspace.Workspace, do func() error) error {
	err := space.Make(ctx)
	if err != nil {
		err = fmt.Errorf("making the workspace: %w", err)
	} else {
		err = do()
	}
	return errors.Join(err, r.deleteSpace(ctx, space))
}

// usageShown says what a reading has shown, and which start times would hold back now.
func (r Runner) usageShown(reported Usage, theJob job.Job) string {
	now := r.Clock.Now()
	all, err := readUsage(r.Home)
	if err != nil { // it was written just now
		all = reported
	}
	lines := []string{fmt.Sprintf("%s of the 5-hour window and %s of the week are used.", reported.FiveHour.percent(), reported.Week.percent())}
	for i, start := range theJob.Schedule {
		if l, over := all.reached(start, now, theJob.Build.Name, theJob.Review.Name); over {
			lines = append(lines, fmt.Sprintf("Start time %d (%s) would start no work now: %s of %s is used, and %s is %d. It resets at %s. That doesn't fail a rehearsal.",
				i+1, start.At, l.Window.percent(), l.what, l.setting, l.percent, l.Resets.Local().Format(clockTime)))
		}
	}
	return strings.Join(lines, "\n")
}

// rehearsePick shows what a start would pick, and what the rehearsal can't show.
func (r Runner) rehearsePick(ctx context.Context, t *trying, theJob job.Job) {
	var choice Choice
	picked := t.try("choice of work", []string{trySaved, tryApp, tryRepo}, func() (_ string, err error) {
		choice, err = r.Pick(ctx)
		return "it could be made, and is below.", err
	})
	if ctx.Err() != nil {
		return
	}
	fmt.Fprintln(r.Out)
	if waiting, err := FinishedWork(r.Home, r.Repo); err == nil {
		for _, w := range waiting {
			fmt.Fprintf(r.Out, "The finished work of %d waits to be pushed, and a start would try only that first.\n", w.Number)
		}
	}
	if picked {
		choice.Write(r.Out, r.Overview(ctx))
	}
	const trial = "\nWrite access to pull requests shows only in the trial run, which opens a real one, such as: cook run 12"
	if failed := t.Failed(); failed > 0 {
		fmt.Fprintf(r.Out, "%s\n\nThe rehearsal failed. Fix what is marked FAILED, then run cook rehearse again.\n", trial)
		return
	}
	fmt.Fprintf(r.Out, "%s\n\nThe rehearsal passed: a start time can start work.\n", trial)
	if on, err := schedule.IsOn(ctx, r.Home, r.Repo, theJob.Name); err == nil && !on {
		fmt.Fprintln(r.Out, "The job is paused, so none does until: cook resume")
	}
}

// notTriedError is why a check can't be made, when that is no failure of its own.
type notTriedError string

func (e notTriedError) Error() string { return string(e) }

// fixError is an error that says how to fix it.
type fixError struct{ error }

func saysFix(err error) error {
	if err == nil {
		return nil
	}
	return fixError{err}
}

// trying makes the checks of a rehearsal, one after another.
type trying struct {
	Rehearsal
	ctx context.Context
	out io.Writer
}

// try makes one check, unless another one that it needs has failed. The check returns
// what it has shown.
func (t *trying) try(what string, needs []string, do func() (string, error)) (ok bool) {
	if t.ctx.Err() != nil {
		return false
	}
	for _, need := range needs {
		if slices.ContainsFunc(t.Checks, func(c Tried) bool { return c.What == need && c.Result != TriedOK }) {
			t.add(Tried{What: what, Result: TriedNot, Said: "it needs this first: " + need})
			return false
		}
	}
	said, err := do()
	if t.ctx.Err() != nil {
		return false // it failed only because the rehearsal was stopped
	}
	if not, ok := errors.AsType[notTriedError](err); ok {
		t.add(Tried{What: what, Result: TriedNot, Said: string(not)})
		return false
	}
	if err != nil {
		t.fail(what, err)
		return false
	}
	t.add(Tried{What: what, Result: TriedOK, Said: said})
	return true
}

func (t *trying) fail(what string, err error) {
	t.add(Tried{What: what, Result: TriedFailed, Said: err.Error(), Fix: fixOf(err)})
}

func (t *trying) add(c Tried) {
	t.Checks = append(t.Checks, c)
	mark := map[TriedResult]string{TriedOK: "ok", TriedFailed: "FAILED", TriedNot: "not tried"}[c.Result]
	text := c.What + ": " + c.Said
	if c.Fix != "" {
		text += "\nTo fix it: " + c.Fix
	}
	fmt.Fprintf(t.out, "%-10s %s\n", mark, strings.ReplaceAll(job.Printable(strings.TrimSpace(text)), "\n", "\n"+strings.Repeat(" ", 11)))
}

// fixOf is the smallest fix of what an error says, unless the error itself names it.
func fixOf(err error) string {
	if _, ok := errors.AsType[fixError](err); ok {
		return ""
	}
	switch brokenBy(err).Cause {
	case ChecksFail:
		return "repair what fails on the base branch. If the command itself is wrong, correct checks in repo.toml, commit it and run: cook apply"
	case UnitFails:
		return "run cook install, which puts the job unit back and tests it again"
	case ClaudeToken:
		return "enter a new one with: cook token claude"
	case ClaudeCode:
		return "go back to a version of Claude Code that worked, with: claude install VERSION"
	case PushRefused:
		return "give the GitHub App write access to Contents. cook install says whether it has that, and where to change it"
	case NoUsage:
		return "run cook rehearse again if the network was down. Otherwise Claude Code may no longer report it, so go back to the version before with: claude install VERSION"
	case GitHubApp, IssuesOff, LabelGone, BaseGone, NotApproved:
		return "" // the error says it
	}
	return "run cook rehearse again once the network, GitHub and Claude work. If it fails the same way, what it says above is the cause"
}
