package run

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"golang.org/x/sys/unix"
)

// Standing is what decides whether an issue can be built now.
type Standing struct {
	State
	Title       string
	BlockedBy   []Ref  // only open ones
	SubIssues   int    // open or closed
	PullRequest string // the address of an open one that would close it, or that the runner opened for it
}

const (
	// stopSignal has a run end as cook stop means it. The others that end it, such as
	// that of a shutdown, say nothing about the issue.
	stopSignal = unix.SIGUSR1

	// lookAgain is how often a file or a claim is looked at while waiting.
	lookAgain = 100 * time.Millisecond
)

// errStopped is the cause of a context that ended with cook stop.
var errStopped = errors.New("the run was stopped with cook stop")

// ErrStarting means that a run can't be stopped yet.
var ErrStarting = errors.New("it is only being started; try again in a moment")

// cancelledError is the error of a run that a person cancelled through the issue or
// pull request.
type cancelledError struct{ error }

// ByHand starts a run for an issue, or for a pull request that the runner opened, in the
// background and follows it, until it ends or ctx does. The run ignores the ready mark
// and who the issue is assigned to. The person is asked, through in, about an issue that
// is blocked or split and about a pull request that is assigned.
func (r Runner) ByHand(ctx context.Context, number int, in io.Reader) error {
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	over, err := r.sendFinished(ctx, number)
	if err != nil {
		return err
	}
	if done, err := sentBefore(over, number); done {
		return err
	}
	claim, err := r.claimByHand(number)
	if err != nil {
		return err
	}
	defer claim.Close()
	answered := SayIfSlow(r.Out)
	defer answered()
	r.correctLabels(ctx, repo.Labels, number)
	record, err := r.wanted(ctx, number, repo, func(d doubt) error {
		answered()
		return confirm(ctx, in, r.Out, d.question())
	})
	answered()
	if err != nil {
		return err
	}
	hold, err := r.holdByHand()
	if err != nil {
		return err
	}
	defer hold.Close()
	if record, err = r.newRun(record); err != nil {
		return fmt.Errorf("making the record of the run: %w", err)
	}
	r.sayUsage()
	ended, err := r.launch(claim, hold, record)
	if err != nil {
		return err
	}
	fmt.Fprintf(r.Out, "The run goes on in the background, also after Ctrl-C or when this terminal is closed.\n"+
		"  cook status %d   shows where it is\n  cook stop %d     ends it\n\n", number, number)
	if err := r.followRun(ctx, record.Run, ended); err != nil {
		if ctx.Err() == nil {
			return fmt.Errorf("following the run, which goes on: %w", err)
		}
		fmt.Fprintf(r.Out, "\nThe run of %s goes on in the background. See where it is with: cook status %d\n", record.work(), number)
		return nil
	}

	if record, err = readRecord(r.Home, r.Repo, record.Run); err != nil {
		return err
	}
	if record.End == "" {
		record.killed()
		record.Said += fmt.Sprintf("\nIts log may say more: cook logs %d", number)
	}
	switch {
	case record.Said == "":
		return nil
	case slices.Contains([]End{EndInterrupted, EndFailed, EndKilled, EndWaits, EndLimit}, record.End):
		return fmt.Errorf("%s\n%s", record.Said, record.Next)
	}
	return errors.New(record.Said)
}

// claimByHand takes the claim on an issue or pull request, or says which run has it.
func (r Runner) claimByHand(number int) (*Claim, error) {
	claim, err := takeClaim(r.Home, r.Repo, number)
	if errors.Is(err, errClaimed) {
		is := fmt.Sprintf("issue %d is being built", number)
		if has, _, err := holderOf(r.Home, r.Repo, number); err == nil {
			if record, err := readRecord(r.Home, r.Repo, has.Run); err == nil && record.FollowUp {
				is = fmt.Sprintf("pull request %d is being continued", number)
			}
		}
		return nil, unfit("%s already\nSee where it is with: cook status %d\nEnd it with: cook stop %d", is, number, number)
	}
	if err != nil {
		return nil, fmt.Errorf("claiming issue %d: %w", number, err)
	}
	return claim, nil
}

// unfitError is the reason why an issue or pull request can't have a run as it is now.
// Any other error, such as a lost network, says nothing about that.
type unfitError struct{ error }

func unfit(format string, args ...any) error { return unfitError{fmt.Errorf(format, args...)} }

// doubt is why a person has to confirm that they want a run.
type doubt struct {
	says  string
	ask   string
	about []string // what it is about, to tell whether a person was asked about that before
}

func (d doubt) question() string { return d.says + "\n" + d.ask + " [y/N] " }

// wanted returns the record of the run that a person wants, or why there can be none.
func (r Runner) wanted(ctx context.Context, number int, repo job.Repo, confirmed func(doubt) error) (Record, error) {
	standing, err := r.Tracker.Standing(ctx, number)
	if errors.Is(err, ErrNoAccess) { // which is also so for a pull request
		pull, pullErr := r.Tracker.Pull(ctx, number)
		if pullErr == nil {
			return r.pullByHand(ctx, pull, repo, confirmed)
		}
		if !errors.Is(pullErr, ErrNoAccess) {
			err = pullErr
		}
	}
	if err != nil {
		return Record{}, fmt.Errorf("reading issue %d: %w", number, err)
	}
	if standing.Open && standing.PullRequest == "" {
		just, err := r.justOpened(ctx, func(issue int) bool { return issue == number })
		if err != nil {
			return Record{}, err
		}
		if len(just) > 0 {
			standing.PullRequest = just[0].Address
		}
	}
	switch {
	case !standing.Open:
		return Record{}, unfit("issue %d is closed; reopen it to have it built", number)
	case standing.PullRequest != "":
		return Record{}, unfit("issue %d already has an open pull request; merge or close it first: %s", number, job.Printable(standing.PullRequest))
	}
	if d := standing.doubts(number, r.Repo); d.says != "" {
		if err := confirmed(d); err != nil {
			return Record{}, err
		}
	}
	return Record{Number: number, Title: standing.Title}, nil
}

// doubts says why a person has to confirm that an issue is to be built, or nothing.
func (s Standing) doubts(number int, repo string) doubt {
	var why, about []string
	if len(s.BlockedBy) > 0 {
		verb := "is"
		if len(s.BlockedBy) > 1 {
			verb = "are"
		}
		why = append(why, fmt.Sprintf("Issue %d is blocked by %s, which %s still open.", number, s.blockers(repo), verb))
		for _, ref := range s.BlockedBy {
			about = append(about, "blocked by "+ref.String())
		}
	}
	if s.SubIssues > 0 {
		why = append(why, fmt.Sprintf("Issue %d is split into sub-issues (%d), so it may be too big for one run.", number, s.SubIssues))
		about = append(about, "split")
	}
	return doubt{says: strings.Join(why, "\n"), ask: "Build it anyway?", about: about}
}

// blockers names the open issues that this one waits for, those of the repo by number.
func (s Standing) blockers(repo string) string {
	var names []string
	for _, ref := range s.BlockedBy {
		name := ref.String()
		if strings.EqualFold(ref.Repo, repo) {
			name = fmt.Sprintf("#%d", ref.Number)
		}
		names = append(names, name)
	}
	return strings.Join(names, ", ")
}

// confirm returns nil after a yes.
func confirm(ctx context.Context, in io.Reader, out io.Writer, question string) error {
	fmt.Fprint(out, question)
	said := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(in).ReadString('\n') // without an answer it is empty
		said <- strings.ToLower(strings.TrimSpace(line))
	}()
	select {
	case answer := <-said:
		if answer == "y" || answer == "yes" {
			return nil
		}
	case <-ctx.Done():
	}
	fmt.Fprintln(out)
	return errors.New("nothing was started")
}

// launch starts a run in the background, which has the claim and the hold from then on.
func (r Runner) launch(claim *Claim, hold *Hold, record Record) (ended <-chan struct{}, err error) {
	defer claim.Close()
	defer hold.Close()
	ended, err = r.background(claim, hold, record.Run)
	if err != nil {
		record.End, record.Ended, record.Said = EndFailed, r.Clock.Now().UTC(), "it couldn't be started: "+err.Error()
		return nil, errors.Join(fmt.Errorf("starting the run in the background: %w", err), record.save(r.Home, r.Repo))
	}
	return ended, nil
}

// background starts a process that carries out the run.
func (r Runner) background(claim *Claim, hold *Hold, run string) (ended <-chan struct{}, err error) {
	if err := claim.hold(holder{Run: run}); err != nil {
		return nil, err
	}
	// Its own output is only that of a crash.
	log, err := os.OpenFile(LogPath(r.Home, r.Repo, run), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	return r.detach(log, []*os.File{claim.file, hold.file}, "carry-out", r.Repo, run)
}

// detach starts cook again as a process of its own. Its session of its own is what
// keeps Ctrl-C and the end of the terminal away from it. The channel is closed once it
// ended.
func (r Runner) detach(out *os.File, more []*os.File, args ...string) (ended <-chan struct{}, err error) {
	cmd := exec.Command("/proc/self/exe", args...)
	cmd.Args[0] = "cook"
	cmd.Dir = r.Home // the clone may be deleted
	cmd.Stdout, cmd.Stderr = out, out
	cmd.ExtraFiles = more
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	over := make(chan struct{})
	go func() {
		defer close(over)
		_ = cmd.Wait() // the record or the list says how it ended
	}()
	return over, nil
}

func (r Runner) followRun(ctx context.Context, run string, ended <-chan struct{}) error {
	progress, err := os.Open(progressPath(r.Home, r.Repo, run))
	if err != nil {
		return err
	}
	defer progress.Close()
	return r.follow(ctx, progress, ended)
}

// follow copies what a process in the background says until it ended.
func (r Runner) follow(ctx context.Context, progress io.Reader, ended <-chan struct{}) error {
	for over := false; ; {
		if _, err := io.Copy(r.Out, progress); err != nil {
			return err
		}
		if over {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ended:
			over = true // and once more, for the last lines
		case <-time.After(lookAgain):
		}
	}
}

// CarryOut carries out a run that ByHand started. How it ended is in its record.
func (r Runner) CarryOut(ctx context.Context, run string, claim *Claim) error {
	return r.carried(ctx, run, claim, func(ctx context.Context, r Runner, repo job.Repo, theJob job.Job) error {
		if !r.Scheduled { // the shift did so already
			if err := r.endInterrupted(ctx); err != nil {
				fmt.Fprintf(r.Out, "Cleaning up: %v\n", err)
			}
		}
		if err := r.mark(ctx, repo.Labels); err != nil {
			return err
		}
		return r.build(ctx, repo, theJob)
	})
}

// carried does a part of a run in this process, with its claim and its log, and writes
// down how the run ended.
func (r Runner) carried(ctx context.Context, run string, claim *Claim, do func(context.Context, Runner, job.Repo, job.Job) error) error {
	defer claim.Close()
	kept, err := r.keep(run)
	if err != nil {
		return fmt.Errorf("opening the log of the run %s: %w", run, err)
	}
	defer kept.close()
	r.kept = kept
	r.Out = io.MultiWriter(r.Out, kept.progress, kept.log)

	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, stopSignal)
	defer signal.Stop(stopped)
	go func() {
		select {
		case <-stopped:
			stop(errStopped)
		case <-ctx.Done():
		}
	}()
	if err := claim.hold(holder{Run: run, PID: os.Getpid()}); err != nil {
		return fmt.Errorf("noting which process carries out the run: %w", err)
	}

	repo, theJob, err := r.approved()
	if err != nil {
		return r.finish(context.WithoutCancel(ctx), repo.Labels, err) // without labels it can't be handed over
	}
	kept.base, kept.ready = repo.Base, repo.Labels.Ready
	return r.finish(ctx, repo.Labels, do(ctx, r, repo, theJob))
}

// mark shows on the issue or pull request that a run has it. It no longer waits for a
// person then. The ready label stays, so that a run which settles nothing leaves it as a
// person put it on. The labels only show all that, so a run goes on without them.
func (r Runner) mark(ctx context.Context, labels job.Labels) error {
	k := r.kept
	var state State
	if k.FollowUp {
		pull, err := r.openPull(ctx)
		if err != nil {
			return err
		}
		h, err := reader{r.Tracker, map[string]bool{}}.handover(ctx, pull, labels.Ready)
		if err != nil {
			return err
		}
		k.handedOver(h)
		k.Title, k.Continues, state = pull.Title, pull.Address, pull.State
	} else {
		standing, err := r.Tracker.Standing(ctx, k.Number)
		if err != nil {
			return fmt.Errorf("reading issue %d: %w", k.Number, err)
		}
		k.Title, state = standing.Title, standing.State
	}
	waits := hasLabel(state, labels.Waiting)
	k.WasWaiting = waits
	k.InProgress = true // before it is, in case the run is killed
	r.save()
	var err error
	if waits {
		err = r.Tracker.RemoveLabel(ctx, k.Number, labels.Waiting)
	}
	if !hasLabel(state, labels.InProgress) {
		err = errors.Join(err, r.Tracker.AddLabel(ctx, k.Number, labels.InProgress))
	}
	if err != nil {
		fmt.Fprintf(r.Out, "The labels of %s don't show that a run has it: %v\n", k.work(), err)
	}
	return nil
}

// unmark takes off what mark put on. If that fails, the record says so, and the next
// run or cook stop tries again.
func (r Runner) unmark(ctx context.Context, record *Record, labels job.Labels) {
	err := r.Tracker.RemoveLabel(ctx, record.Number, labels.InProgress)
	switch {
	case err != nil:
	case record.FollowUp:
		err = r.endTurn(ctx, *record, labels)
	case record.WasWaiting:
		err = r.Tracker.AddLabel(ctx, record.Number, labels.Waiting)
	}
	if err != nil {
		fmt.Fprintf(r.Out, "The labels of %s are still those of a run that is going. The next run or cook stop corrects that: %v\n", record.work(), err)
		return
	}
	record.InProgress, record.WasWaiting = false, false
}

// correctLabels takes the in progress label off issues and pull requests whose run was
// killed, or couldn't reach GitHub at its end. The caller has the claim on the one mine.
func (r Runner) correctLabels(ctx context.Context, labels job.Labels, mine int) {
	all, err := records(r.Home, r.Repo, func(int) bool { return true })
	if err != nil {
		fmt.Fprintf(r.Out, "The labels of earlier runs couldn't be checked: %v\n", err)
		return
	}
	for _, record := range all {
		if record.InProgress {
			r.correctLabel(ctx, record.Run, record.Number, labels, mine)
		}
	}
}

func (r Runner) correctLabel(ctx context.Context, run string, number int, labels job.Labels, mine int) {
	if number != mine {
		claim, err := takeClaim(r.Home, r.Repo, number)
		if err != nil {
			return // it is going, or else the next one tries again
		}
		defer claim.Close()
	}
	// Only now nobody else changes it.
	record, err := readRecord(r.Home, r.Repo, run)
	if err != nil || !record.InProgress {
		return
	}
	if r.unmark(ctx, &record, labels); record.End == "" {
		record.killed()
	}
	if err := record.save(r.Home, r.Repo); err != nil {
		fmt.Fprintf(r.Out, "The record of the run %s couldn't be written: %v\n", run, err)
	} else if !record.InProgress {
		fmt.Fprintf(r.Out, "The labels of %s no longer say that a run has it.\n", record.work())
	}
}

// finish hands the issue or pull request to a person if the run was stopped, takes the in progress
// label off, and writes down how the run ended.
func (r Runner) finish(ctx context.Context, labels job.Labels, err error) error {
	k := r.kept
	open := context.WithoutCancel(ctx)
	_, cancelled := errors.AsType[cancelledError](err)
	stopped := context.Cause(ctx) == errStopped && k.Link == "" && !k.handed && !cancelled
	if stopped {
		fmt.Fprintf(k.log, "The run was stopped at: %v\n", err)
		err = r.stopped(open, labels)
		_, cancelled = errors.AsType[cancelledError](err)
	}
	moved := errors.Is(err, errMoved) && !k.handed
	if err == nil || cancelled || stopped || moved || k.handed {
		r.dropFinished(open)
	}
	waits := isFinished(r.Home, r.Repo, k.Run)
	again := fmt.Sprintf("start it again with: cook run %d", k.Number)
	asItWas, goOn := "The issue is as it was. ", "To have it built"
	if k.FollowUp {
		asItWas, goOn = "The pull request is as it was. ", "To have "+k.wish()
	}
	switch {
	case k.Link != "" && k.FollowUp:
		k.End, k.Next = EndAnswered, fmt.Sprintf("Read what it says now, then merge or close the pull request, or comment again and add the %s label.", labels.Ready)
	case k.Link != "":
		k.End, k.Next = EndOpened, "Read the pull request, then merge or close it."
	case waits:
		k.End, k.Next = EndWaits, fmt.Sprintf("Each start tries that again, and no new session begins until it works. "+
			"To drop the work, run: cook stop %d\nTo try now, run: cook run %d", k.Number, k.Number)
	case cancelled && k.FollowUp:
		k.End, k.Next = EndCancelled, fmt.Sprintf("To have %s after all, reopen or unassign it if that ended the run, then run: cook run %d", k.wish(), k.Number)
	case cancelled:
		k.End, k.Next = EndCancelled, fmt.Sprintf("To have it built after all, reopen the issue if it is closed, then run: cook run %d", k.Number)
	case stopped:
		k.End = EndStopped
		if k.Next == "" { // GitHub couldn't be told
			k.Next = "Take the ready label off the issue, or " + again
			if k.FollowUp {
				k.Next = "Assign the pull request to yourself to keep the runner away, or " + again
			}
		}
	case k.handed:
		k.End = EndHandedOver
	case moved:
		k.End, k.Next = EndCancelled, fmt.Sprintf("To have %s from there, run: cook run %d", k.wish(), k.Number)
	case brokenBy(err).Cause == AtLimit:
		// What a person started may be nothing that the schedule takes.
		takes := "As long as it is ready, the schedule takes it once the limit has reset. "
		if k.Scheduled {
			takes = "The schedule takes it again once the limit has reset. "
		}
		k.End, k.Next = EndLimit, asItWas+"This doesn't count as a try. "+takes+goOn+" before that, "+again
	case ctx.Err() != nil && k.Scheduled:
		k.End, k.Next = EndInterrupted, asItWas+"The next start takes it again. "+goOn+" before that, "+again
	case ctx.Err() != nil:
		k.End, k.Next = EndInterrupted, asItWas+goOn+", "+again
	case k.Scheduled:
		k.End, k.Next = EndFailed, asItWas+"Once the cause is fixed, the next start takes it again. "+goOn+" before that, "+again
	default:
		k.End, k.Next = EndFailed, asItWas+"Once the cause is fixed, "+again
	}
	// Finished work that is pushed later has no in progress label any more.
	if k.InProgress || k.FollowUp && labels.Waiting != "" {
		k.WasWaiting = k.WasWaiting && k.Link == ""
		r.unmark(open, &k.Record, labels)
	}
	k.Ended, k.Cause = r.Clock.Now().UTC(), ""
	if ctx.Err() == nil { // otherwise the end itself can look like a cause
		k.Cause = brokenBy(err).Cause
	}
	if err != nil {
		k.Said = err.Error()
		fmt.Fprintln(k.log, k.Said)
	}
	r.save()
	r.sendMessages(ctx)
	return err
}

// stopped hands the issue or pull request of a stopped run to a person.
func (r Runner) stopped(ctx context.Context, labels job.Labels) error {
	made, err := bundles(runFolder(r.Home, r.Repo, r.kept.Run))
	stop := errStopped
	if len(made) > 0 {
		stop = fmt.Errorf("%w; the work so far is kept, and cook unfinished lists it", errStopped)
	}
	return errors.Join(r.handOver(ctx, labels, len(made) > 0, ending{
		err: stop,
		why: "this run was stopped by hand.",
	}), err)
}

// Stop ends the run of an issue or pull request, waits until it handed the work to a
// person, and returns its record. Without a run that is going, found is false.
func Stop(ctx context.Context, home, repo string, number int, out io.Writer) (record Record, found bool, err error) {
	has, claimed, err := holderOf(home, repo, number)
	if err != nil || !claimed {
		return Record{}, false, err
	}
	if has.PID == 0 {
		return Record{}, true, fmt.Errorf("the run of %d can't be stopped yet: %w", number, ErrStarting)
	}
	process, err := os.FindProcess(has.PID)
	if err != nil {
		return Record{}, true, err
	}
	defer process.Release()
	// Now that it can't be mistaken for a later one with its number: is it still that?
	if now, claimed, err := holderOf(home, repo, number); err != nil || !claimed || now != has {
		return Record{}, false, err
	}
	if err := process.Signal(stopSignal); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return Record{}, true, fmt.Errorf("stopping the process %d: %w", has.PID, err)
	}
	record, err = readRecord(home, repo, has.Run)
	if err != nil {
		return Record{}, true, err
	}
	fmt.Fprintf(out, "Stopping the run of %s, and keeping its work.\n", record.work())
	for {
		now, claimed, err := holderOf(home, repo, number)
		if err != nil {
			return Record{}, true, err
		}
		if !claimed || now.Run != has.Run {
			break
		}
		select {
		case <-ctx.Done():
			return Record{}, true, fmt.Errorf("the run is still ending; see how it ended with: cook status %d", number)
		case <-time.After(lookAgain):
		}
	}
	all, err := Runs(home, repo, number)
	if err != nil {
		return Record{}, true, err
	}
	i := slices.IndexFunc(all, func(r Record) bool { return r.Run == has.Run })
	if i < 0 {
		return Record{}, true, fmt.Errorf("the record of the run %s is gone", has.Run)
	}
	return all[i], true, nil
}

// CorrectLabels takes off what killed runs left on their issues.
func (r Runner) CorrectLabels(ctx context.Context) error {
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	r.correctLabels(ctx, repo.Labels, 0)
	return nil
}
