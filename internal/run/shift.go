package run

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"golang.org/x/sys/unix"
)

// note is what a start time leaves for the shift of its job.
type note struct {
	At    time.Time `json:"at"`    // in UTC
	Entry int       `json:"entry"` // its number in the schedule, from 1
	// Limits is that entry as it was approved at the time.
	Limits job.Start `json:"limits"`
	// Taken says that a shift took it up, so it sets off nothing any more.
	Taken bool `json:"taken,omitzero"`
	// Rehearsal names the rehearsal that cook rehearse asks the next shift for. It is
	// beside the start, because a start time can come before it or during it.
	Rehearsal string `json:"rehearsal,omitzero"`

	began time.Time // when the shift took it up
}

// started says whether there was a start. A rehearsal before the first one leaves a note
// without.
func (n note) started() bool { return !n.At.IsZero() }

func (n note) is(other note) bool { return n.Entry == other.Entry && n.At.Equal(other.At) }

func notePath(home, repo, jobName string) string {
	return filepath.Join(job.StateFolder(home, repo), "starts", jobName+".json")
}

// shiftEnd is how the last shift ended for its start time. As in a Record, fields are only
// ever added.
type shiftEnd struct {
	Start time.Time `json:"start"` // that of the note
	Ended time.Time `json:"ended"`
	Why   string    `json:"why"` // for the server only; it can hold output and paths
	// Failed says that the reason is one that makes a job broken, at once or in time.
	Failed bool `json:"failed"`
}

func endPath(home, repo, jobName string) string {
	return filepath.Join(job.StateFolder(home, repo), "ends", jobName+".json")
}

// noteEnd writes down how a shift ended, for cook status. Nothing else depends on it.
func (r Runner) noteEnd(jobName string, start note, why string, failed bool) {
	text, err := json.Marshal(shiftEnd{Start: start.At, Ended: r.Clock.Now().UTC(), Why: why, Failed: failed})
	if err == nil {
		err = job.Keep(endPath(r.Home, r.Repo, jobName), text)
	}
	if err != nil {
		fmt.Fprintf(r.Out, "Why the shift ended couldn't be written down: %v\n", err)
	}
}

func readEnd(home, repo, jobName string) (e shiftEnd, found bool, err error) {
	path := endPath(home, repo, jobName)
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return shiftEnd{}, false, nil
	}
	if err != nil {
		return shiftEnd{}, false, err
	}
	if err := json.Unmarshal(text, &e); err != nil {
		return shiftEnd{}, false, fmt.Errorf("reading %s: %w", path, err)
	}
	return e, true, nil
}

// lockNote waits until nobody else has the note of a job. The lock ends with unlock or
// with this process.
func lockNote(path string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// Not an os.File, which would be closed once nothing refers to it.
	fd, err := unix.Open(path+".lock", unix.O_CREAT|unix.O_RDWR|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening %s.lock: %w", path, err)
	}
	for {
		if err = unix.Flock(fd, unix.LOCK_EX); err == nil {
			return func() { unix.Close(fd) }, nil
		}
		if !errors.Is(err, unix.EINTR) {
			unix.Close(fd)
			return nil, fmt.Errorf("locking %s.lock: %w", path, err)
		}
	}
}

func readNote(path string) (note, error) {
	text, err := os.ReadFile(path)
	if err != nil {
		return note{}, err
	}
	var n note
	if err := json.Unmarshal(text, &n); err != nil {
		return note{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return n, nil
}

func (n note) save(path string) error {
	text, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return job.Keep(path, text)
}

// NoteStart writes down for the shift of a job which entry of its schedule starts now.
// Of two that start in the same minute, the later one in the file stays.
func (r Runner) NoteStart(jobName string, entry int) error {
	theJob, err := r.approvedJob(jobName)
	if err != nil {
		return err
	}
	if entry < 1 || entry > len(theJob.Schedule) {
		return fmt.Errorf("the approved copy of %s has no start time number %d; correct the timers with: cook apply", r.Repo, entry)
	}
	path := notePath(r.Home, r.Repo, jobName)
	unlock, err := lockNote(path)
	if err != nil {
		return err
	}
	defer unlock()
	n := note{At: r.Clock.Now().UTC(), Entry: entry, Limits: theJob.Schedule[entry-1]}
	before, err := readNote(path)
	n.Rehearsal = before.Rehearsal
	if err == nil && before.At.Truncate(time.Minute).Equal(n.At.Truncate(time.Minute)) && before.Entry > entry {
		return nil
	}
	return n.save(path)
}

// approvedJob is approved for a caller that was started for one job.
func (r Runner) approvedJob(name string) (job.Job, error) {
	_, theJob, err := r.approved()
	if err == nil && theJob.Name != name {
		err = fmt.Errorf("the approved copy of %s has no job %s; correct the timers with: cook apply", r.Repo, name)
	}
	if err != nil {
		err = BrokenError{Cause: NotApproved, Err: err}
	}
	return theJob, err
}

// Shift takes one run after another, until nothing is left or the stop time of the
// last start has passed. After it returned, this process has to end: until then, a new
// start waits, so that systemd doesn't take it for one during this shift. A rehearsal
// that somebody asked for comes first, and sets off no work.
func (r Runner) Shift(ctx context.Context, jobName string) error {
	r.Scheduled = true
	// A cook stop that comes as its run ends must not end the shift.
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, stopSignal)
	defer signal.Stop(stopped)

	path := notePath(r.Home, r.Repo, jobName)
	var (
		start note
		fresh bool   // nothing was done for this start yet
		last  Work   // that this start took
		over  string // why this start is over, once it is
		stays bool   // with this program, because the new one can't be started
		hold  *Hold  // from one look at the note to the next
		seen  Choice // the last one, without what a run settled since
	)
	defer func() { hold.Close() }()
	for {
		hold.Close()
		var err error
		if hold, err = r.awaitHold(ctx); ctx.Err() != nil {
			r.endedOutside(jobName, start, over, seen)
			return nil
		}
		if err != nil {
			return err
		}
		unlock, err := lockNote(path)
		if err != nil {
			return err
		}
		now, err := readNote(path)
		if err != nil {
			unlock()
			return fmt.Errorf("reading which start time set off this shift: %w", err)
		}
		inForce := !start.began.IsZero() && over == ""
		if program, is := replacement(); is && !stays && (inForce || !now.Taken || now.Rehearsal != "") {
			err := r.handOn(program, path, now, inForce)
			signal.Notify(stopped, stopSignal)
			stays = true
			if err != nil {
				unlock()
				return err
			}
		}
		if now.Rehearsal != "" {
			unlock()
			err := r.rehearsal(ctx, jobName, now.Rehearsal)
			if ctx.Err() != nil {
				fmt.Fprintln(r.Out, "The shift was ended from outside.")
				return nil
			}
			if err != nil {
				return err
			}
			continue // a start time may have come meanwhile
		}
		first := start.began.IsZero()
		if first && now.Taken {
			fmt.Fprintln(r.Out, "No start time came, so no work starts.")
			return nil // and the lock stays
		}
		if first && r.Lacks != nil {
			unlock()
			return r.Lacks
		}
		if first || !now.is(start) {
			now.Taken = true
			if err := now.save(path); err != nil {
				unlock()
				return fmt.Errorf("noting that the start time is taken up: %w", err)
			}
			start, last, over, fresh, seen = now, Work{}, "", true, Choice{}
			start.began = r.Clock.Now()
			fmt.Fprintf(r.Out, "Start time %d (%s) is in force.\n", start.Entry, start.Limits.At)
		}
		if over != "" {
			return nil // and the lock stays
		}
		unlock()
		if fresh {
			r.cleanUp(ctx, jobName)
			r.tellTokenEnds(ctx)
			r.sendMessages(ctx)
			fresh = false
		}
		var why error
		last, over, why = r.next(ctx, jobName, start, last, &seen)
		if ctx.Err() != nil {
			r.endedOutside(jobName, start, "", seen)
			return nil
		}
		if why != nil {
			over = why.Error()
		}
		if over != "" { // before what follows, which can take a while or fail
			r.noteEnd(jobName, start, over, why != nil)
		}
		if why != nil {
			err = r.failed(ctx, jobName, start.At, why)
		}
		if ctx.Err() != nil {
			fmt.Fprintln(r.Out, "The shift was ended from outside.")
			return nil
		}
		if err != nil {
			return err // which has systemd start the crash reporter
		}
	}
}

// endedOutside says so. A start that was over by then has its reason already.
func (r Runner) endedOutside(jobName string, start note, over string, seen Choice) {
	fmt.Fprintln(r.Out, "The shift was ended from outside.")
	if !start.began.IsZero() && over == "" {
		why := "It was ended from outside, such as by cook pause --now or a shutdown."
		r.noteEnd(jobName, start, r.endWith(why, seen), false)
	}
}

// handOn has the shift go on as the program that cook update put in the place of this
// one. The caller has the lock of the note, which ends with this program. The start that
// is in force becomes one that nobody took up yet. It returns only when the new program
// can't be started, and then everything is as before.
func (r Runner) handOn(program, path string, now note, inForce bool) error {
	before := now
	if inForce && now.Taken {
		now.Taken = false
		if err := now.save(path); err != nil {
			return fmt.Errorf("handing the start time on to the new version: %w", err)
		}
	}
	fmt.Fprintln(r.Out, "cook was updated, so the shift goes on with the new version.")
	fmt.Fprintf(r.Out, "That can't be started, so it goes on with this one: %v\n", goOnAs(program))
	return before.save(path)
}

// What a shift says when it ends for one of these reasons.
const (
	stopPassed  = "The stop time has passed."
	isPaused    = "The job is paused, so no scheduled run starts."
	nothingLeft = "Nothing is left to do."
	noneElse    = "Nothing else is left to do."
)

// leaves is what left says. Without the approved copy it is empty, because why the shift
// ends matters more.
func (r Runner) leaves(c Choice) string {
	repo, _, err := r.approved()
	if err != nil {
		return ""
	}
	return c.left(repo)
}

// endWith adds to why a shift ends what it leaves, and says that too.
func (r Runner) endWith(why string, c Choice) string {
	left := r.leaves(c)
	if left == "" {
		return why
	}
	fmt.Fprintln(r.Out, left)
	return why + " " + left
}

// left names the work that a shift leaves when it ends with this choice, and what that
// waits for. It is empty when nothing is left but what waits on a person, such as a pull
// request to merge. It stays true once the job is paused or that time has come, because cook
// status shows it until the next start.
func (c Choice) left(repo job.Repo) string {
	const later = "for a later start"
	var order []string
	names := map[string][]string{}
	leave := func(name, how string) {
		if names[how] == nil {
			order = append(order, how)
		}
		names[how] = append(names[how], name)
	}
	test := func(m untestedMerge) string {
		return fmt.Sprintf("the test of pull request %d merged with %s", m.number, repo.Base)
	}
	// Rounded up, because a start in the minute before the end of it still comes too early.
	calm := fmt.Sprintf("for a start at %s or later, because something had just been merged into %s",
		c.calmAt.Add(time.Minute-time.Nanosecond).Truncate(time.Minute).Local().Format(clockTime), repo.Base)
	if c.Next.Number != 0 {
		leave(c.Next.String(), later)
	}
	for _, s := range c.Skipped {
		if s.persons {
			continue
		}
		how := "to a person" // who finds the reason in cook status
		switch s.Reason {
		case Untested:
			continue // it is among those below
		case ComesAfter:
			how = later
		case NotCalm:
			how = calm
		case HasRun:
			how = "to a run that was going already"
		case TooManyPulls:
			how = "until fewer pull requests are open than max_open_pull_requests allows"
		case IsBlocked:
			how = "because of an open issue in the way"
		case HasPull:
			how = "because of an open pull request"
		case Assigned:
			how = "because of an assignee"
		case IsSplit:
			how = "because of sub-issues"
		case MarkedBy:
			how = "until a person with write access adds the label " + repo.Labels.Ready
		case Edited:
			how = "until a person accepts the edit of an outsider"
		}
		leave(s.String(), how)
	}
	for _, m := range c.untested {
		leave(test(m), later)
	}
	for _, m := range c.testLater {
		leave(test(m), calm)
	}
	var said []string
	for _, how := range order {
		was := "was"
		if len(names[how]) > 1 {
			was = "were"
		}
		said = append(said, fmt.Sprintf("%s %s left %s.", upper(inWords(names[how])), was, how))
	}
	return strings.Join(said, " ")
}

// next makes one run and returns what it took, or tests one pull request with the base
// branch. Over says why the shift is over, if it is,
// and the error the same if that isn't how a shift should end. The last work is what the
// run before had. Seen is set to what there was to choose from, without what the run settled.
func (r Runner) next(ctx context.Context, jobName string, start note, last Work, seen *Choice) (took Work, over string, why error) {
	if r.stopTimePassed(start) {
		return last, r.endWith(stopPassed, r.lookIfHeld(ctx, jobName, last.Number != 0)), nil
	}
	if _, err := r.approvedJob(jobName); err != nil {
		return last, "", err
	}
	if paused, err := r.paused(ctx, jobName); paused || err != nil {
		return last, isPaused, err
	}
	if err := r.lookAtSetup(ctx, jobName); err != nil {
		return last, "", err
	}
	switch over, err := r.sendFinished(ctx); {
	case err != nil:
		return last, "", err
	case len(over) > 0:
		r.worked(ctx, jobName)
		last = Work{} // after a push of a person it can be picked again
	}
	choice, err := r.Pick(ctx)
	if err != nil {
		return last, "", err
	}
	if err := r.HandBack(ctx, choice); err != nil {
		fmt.Fprintln(r.Out, err) // those issues aren't picked, so the others go on
	}
	r.correctTurns(ctx, choice.mislabelled...)
	*seen = choice
	work := choice.Next
	if (work.Number == 0 || work.Kind == Build) && len(choice.untested) > 0 {
		// One at a time, because each can take long. Then all is looked at again.
		return last, "", r.testMerge(ctx, choice.untested[0])
	}
	if work.Number != 0 && !work.same(last) {
		if held, err := r.heldBack(ctx, jobName, start); held != "" || err != nil {
			if err == nil {
				r.held(ctx, work)
				held = r.endWith(held, choice)
			}
			return last, held, err
		}
	}
	// Once more, because all of that takes a while.
	if paused, err := r.paused(ctx, jobName); paused || err != nil {
		return last, isPaused, err
	}
	if r.stopTimePassed(start) {
		if work.Number != 0 {
			r.held(ctx, work)
		}
		return last, r.endWith(stopPassed, choice), nil
	}
	switch {
	case work.Number == 0:
		r.notHeld()
		over := nothingLeft
		if repo, _, err := r.approved(); err != nil {
			return last, "", err
		} else if left := choice.left(repo); left != "" {
			over = left + " " + noneElse
		}
		fmt.Fprintln(r.Out, over)
		r.worked(ctx, jobName)
		return last, over, nil
	case work.same(last):
		// Its run changed nothing, so another one now would most likely end the same way.
		return last, "", fmt.Errorf("%s is still to be done after its run, so the shift ends. %s", work, r.leaves(choice))
	}
	if work.Kind == Build {
		err = r.Build(ctx, work.Number)
	} else {
		err = r.Continue(ctx, work.Number)
	}
	if errors.Is(err, errClaimed) {
		return last, "", nil // by a run by hand, since it was picked
	}
	if r.isSettled(work) {
		seen.Next = Work{}
	}
	if ctx.Err() != nil {
		return work, "", err
	}
	if brokenBy(err).Cause == AtLimit { // the job works, and any other run would end the same way
		over := fmt.Sprintf("The run of %s ended: %v", work, err)
		fmt.Fprintln(r.Out, over)
		r.worked(ctx, jobName)
		now, err := r.Pick(ctx) // because the run can have taken hours
		if err != nil {
			fmt.Fprintf(r.Out, "What else is left to do isn't known: %v\n", err)
			now = *seen
		}
		return work, r.endWith(over, now), nil
	}
	if brokenBy(err).Cause != "" {
		return work, "", fmt.Errorf("the run of %s ended: %w", work, err)
	}
	if err != nil {
		fmt.Fprintf(r.Out, "The run of %s ended: %v\n", work, err)
	}
	if showsTheJobWorks(err) {
		r.worked(ctx, jobName)
	}
	return work, "", nil
}

// isSettled says whether the last run of some work left nothing of it to take again.
func (r Runner) isSettled(work Work) bool {
	records, err := runsOf(r.Home, r.Repo, func(number int) bool { return number == work.Number })
	return err == nil && len(records) > 0 && records[len(records)-1].settledIt()
}

// stopTimePassed says so if it has.
func (r Runner) stopTimePassed(start note) bool {
	stop, set := stopAfter(start.At.Local(), start.Limits.Stop)
	if !set || r.Clock.Now().Before(stop) {
		return false
	}
	fmt.Fprintln(r.Out, stopPassed)
	return true
}

// stopAfter returns the first time after a start that a clock shows the stop time.
func stopAfter(start time.Time, stop string) (at time.Time, set bool) {
	clock, err := time.Parse("15:04", stop)
	if err != nil {
		return time.Time{}, false // there is none
	}
	at = time.Date(start.Year(), start.Month(), start.Day(), clock.Hour(), clock.Minute(), 0, 0, start.Location())
	if !at.After(start) {
		at = time.Date(start.Year(), start.Month(), start.Day()+1, clock.Hour(), clock.Minute(), 0, 0, start.Location())
	}
	return at, true
}

// stillPicked returns an error when an issue that the schedule picked can't be picked
// any more. Its text has to be copied before, so that no edit comes in between.
func (r Runner) stillPicked(ctx context.Context, number int, labels job.Labels) error {
	issues, err := r.Tracker.Marked(ctx, labels.Ready)
	if err != nil {
		return fmt.Errorf("looking whether issue %d is still ready: %w", number, err)
	}
	i := slices.IndexFunc(issues, func(m Marked) bool { return m.Number == number })
	if i < 0 {
		return cancelledError{fmt.Errorf("the run was cancelled, because issue %d was closed or lost the label %s", number, labels.Ready)}
	}
	c := candidates{writers: map[string]bool{}, ready: labels.Ready}
	if err := (reader{r.Tracker, c.writers}).know(ctx, issues[i]); err != nil {
		return err
	}
	_, why, edit := c.objection(issues[i], r.Repo)
	if edit != nil {
		if err := r.handBack(ctx, number, *edit, labels); err != nil {
			return fmt.Errorf("handing issue %d back after an edit: %w", number, err)
		}
		r.settled(fmt.Sprintf("Read the issue, then add the %s label, or run: cook run %d", labels.Ready, number))
		return fmt.Errorf("issue %d was edited after it was picked, by %s", number, outsider(edit.By))
	}
	if why != "" {
		return cancelledError{fmt.Errorf("the run was cancelled, because issue %d can't be picked any more. %s", number, why)}
	}
	return nil
}
