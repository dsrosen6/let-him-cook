package run

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

// list is several numbers that a person gave to one cook run. As in a Record, fields
// are only ever added. The process that works through it holds the lock of its progress
// file, and everyone changes it only under the one lock for all lists.
type list struct {
	Name    string    `json:"name"` // of its files
	Started time.Time `json:"started"`
	Items   []listed  `json:"items"` // in the order in which they are taken
}

// listed is one number of a list. It waits as long as it has neither a run nor a reason
// why it gets none.
type listed struct {
	Number int `json:"number"`
	// Accepted is what the person confirmed about it before the first run.
	Accepted []string `json:"accepted,omitempty"`
	Run      string   `json:"run,omitzero"`
	Why      string   `json:"why,omitzero"` // goes on after the number
}

// endedBefore is why a number got no run when the list ended because none could work.
const endedBefore = "wasn't started, because the list ended before"

func (i listed) waits() bool { return i.Run == "" && i.Why == "" }

func (l list) String() string {
	var numbers []string
	for _, item := range l.Items {
		numbers = append(numbers, fmt.Sprint(item.Number))
	}
	return "the list " + strings.Join(numbers, " ")
}

func (l list) index(number int) int {
	return slices.IndexFunc(l.Items, func(i listed) bool { return i.Number == number })
}

// giveUp has everything that still waits get no run.
func (l *list) giveUp(why string) {
	for i := range l.Items {
		if l.Items[i].waits() {
			l.Items[i].Why = why
		}
	}
}

func listsFolder(home, repo string) string {
	return filepath.Join(job.StateFolder(home, repo), "lists")
}

func listPath(home, repo, name string) string {
	return filepath.Join(listsFolder(home, repo), name+".json")
}

// listProgressPath has all that a list says. It is deleted when the list ends.
func listProgressPath(home, repo, name string) string {
	return filepath.Join(listsFolder(home, repo), name+".progress")
}

func lockLists(ctx context.Context, home, repo string) (unlock func(), err error) {
	return job.Lock(ctx, filepath.Join(listsFolder(home, repo), "lock"))
}

func readList(home, repo, name string) (list, error) {
	path := listPath(home, repo, name)
	text, err := os.ReadFile(path)
	if err != nil {
		return list{}, err
	}
	var l list
	if err := json.Unmarshal(text, &l); err != nil {
		return list{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return l, nil
}

func (l list) save(home, repo string) error {
	text, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return job.Keep(listPath(home, repo, l.Name), text)
}

// isGoing says whether a process works through the list.
func (l list) isGoing(home, repo string) (bool, error) {
	file, err := os.Open(listProgressPath(home, repo, l.Name))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer file.Close()
	return isLocked(file)
}

// listOf returns the newest list with a number. A number never waits in an older one,
// because no list starts with a number that waits already.
func listOf(home, repo string, number int) (l list, found bool, err error) {
	paths, err := filepath.Glob(listPath(home, repo, "*")) // by time, because of their names
	if err != nil {
		return list{}, false, err
	}
	for _, path := range slices.Backward(paths) {
		l, err := readList(home, repo, strings.TrimSuffix(filepath.Base(path), ".json"))
		if err != nil {
			return list{}, false, err
		}
		if l.index(number) >= 0 {
			return l, true, nil
		}
	}
	return list{}, false, nil
}

// waitsAlready returns an error when a number waits in a list that is going.
func (r Runner) waitsAlready(number int) error {
	l, found, err := listOf(r.Home, r.Repo, number)
	if err != nil || !found || !l.Items[l.index(number)].waits() {
		return err
	}
	if going, err := l.isGoing(r.Home, r.Repo); err != nil || !going {
		return err
	}
	return fmt.Errorf("%d waits in %s already; take it off there with: cook stop %d", number, l, number)
}

// ListByHand starts several runs in the background, one after another, and follows them
// until the last one ends or ctx does. Each is like one of ByHand. All that a person has
// to be asked or told about the numbers comes before the first run.
func (r Runner) ListByHand(ctx context.Context, numbers []int, in io.Reader) error {
	for i, number := range numbers {
		if slices.Contains(numbers[:i], number) {
			return fmt.Errorf("%d is in the list twice, so nothing was started", number)
		}
	}
	repo, _, err := r.approved()
	if err != nil {
		return err
	}
	over, err := r.sendFinished(ctx, numbers...)
	if err != nil {
		return err
	}
	answered := SayIfSlow(r.Out)
	defer answered()
	r.correctLabels(ctx, repo.Labels, 0)

	l := list{}
	var doubts []doubt
	var refused []error
	for _, number := range numbers {
		item := listed{Number: number}
		if done, _ := sentBefore(over, number); done { // so this was its run
			item.Run, err = r.lastRun(number)
		} else {
			err = r.fits(ctx, number, repo, func(d doubt) error {
				doubts, item.Accepted = append(doubts, d), d.about
				return nil
			})
		}
		if err != nil {
			refused = append(refused, err)
		}
		l.Items = append(l.Items, item)
	}
	answered()
	if len(refused) > 0 {
		return fmt.Errorf("nothing was started, because not every number can have a run:\n%w", errors.Join(refused...))
	}
	in = bufio.NewReader(in) // the one for all answers, because it reads ahead
	for _, d := range doubts {
		if err := confirm(ctx, in, r.Out, d.question()); err != nil {
			return err
		}
	}

	l, progress, ended, err := r.startList(ctx, l)
	if err != nil {
		return fmt.Errorf("starting the list in the background: %w", err)
	}
	defer progress.Close()
	first := numbers[0]
	fmt.Fprintf(r.Out, "One run after another goes on in the background, also after Ctrl-C or when this terminal is closed. A reboot ends the list.\n"+
		"  cook status %[1]d        shows where %[1]d is, and so for each number\n"+
		"  cook stop %[1]d          ends the run of %[1]d or takes it off the list, which goes on\n"+
		"  cook stop --list %[1]d   ends the current run and the rest of the list\n", first)
	if err := r.follow(ctx, progress, ended); err != nil {
		if ctx.Err() == nil {
			return fmt.Errorf("following the list, which goes on: %w", err)
		}
		fmt.Fprintf(r.Out, "\nThe rest of %s goes on in the background. See where a number is with, for example: cook status %d\n", l, first)
		return nil
	}
	if l, err = readList(r.Home, r.Repo, l.Name); err != nil {
		return err
	}
	if slices.ContainsFunc(l.Items, listed.waits) {
		return fmt.Errorf("%s was ended from outside before all of it had its turn; see how far it came with, for example: cook status %d", l, first)
	}
	for _, item := range l.Items {
		if _, good, err := r.endOf(item); err != nil {
			return err
		} else if !good {
			return errors.New("not every number of the list got what it was for; the lines above say which")
		}
	}
	return nil
}

// fits returns an error when a number can't be put on a list now.
func (r Runner) fits(ctx context.Context, number int, repo job.Repo, confirmed func(doubt) error) error {
	if err := r.waitsAlready(number); err != nil {
		return err
	}
	claim, err := r.claimByHand(number)
	if err != nil {
		return err
	}
	defer claim.Close()
	_, err = r.wanted(ctx, number, repo, confirmed)
	return err
}

// lastRun is the name of the newest run of a number.
func (r Runner) lastRun(number int) (string, error) {
	runs, err := Runs(r.Home, r.Repo, number)
	if err != nil {
		return "", err
	}
	if len(runs) == 0 {
		return "", fmt.Errorf("the record of the run of %d is gone", number)
	}
	return runs[len(runs)-1].Run, nil
}

// startList makes the files of a list and starts the process that works through it. The
// progress is what that one says.
func (r Runner) startList(ctx context.Context, l list) (_ list, progress *os.File, ended <-chan struct{}, err error) {
	failed := func(err error) (list, *os.File, <-chan struct{}, error) { return list{}, nil, nil, err }
	// Before the lock too, which would make the folder of a repo again that was removed
	// during the questions.
	if _, _, err := r.approved(); err != nil {
		return failed(err)
	}
	unlock, err := lockLists(ctx, r.Home, r.Repo)
	if err != nil {
		return failed(err)
	}
	defer unlock()
	// A removal takes the approved copy away and then looks for lists under this lock. So
	// it sees this list, or the copy is gone here.
	if _, _, err := r.approved(); err != nil {
		return failed(err)
	}
	for _, item := range l.Items { // another list can have started during the questions
		if err := r.waitsAlready(item.Number); err != nil {
			return failed(err)
		}
	}
	if err := r.dropKilledLists(); err != nil {
		return failed(err)
	}
	l.Started = r.Clock.Now().UTC()
	for at := l.Started; ; at = at.Add(time.Second) { // two lists in one second
		l.Name = at.Format(runTime)
		if _, err := os.Stat(listPath(r.Home, r.Repo, l.Name)); errors.Is(err, fs.ErrNotExist) {
			break
		} else if err != nil {
			return failed(err)
		}
	}
	path := listProgressPath(r.Home, r.Repo, l.Name)
	going, err := lockFile(path)
	if err != nil {
		return failed(err)
	}
	defer going.Close() // the process has the lock by then, as its output
	if progress, err = os.Open(path); err != nil {
		return failed(err)
	}
	if err = l.save(r.Home, r.Repo); err == nil {
		ended, err = r.detach(going.file, nil, "carry-out-list", r.Repo, l.Name)
	}
	if err != nil {
		progress.Close()
		return failed(errors.Join(err, os.Remove(path), removeIfThere(listPath(r.Home, r.Repo, l.Name))))
	}
	return l, progress, ended, nil
}

func removeIfThere(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// dropKilledLists deletes what lists said that couldn't do so themselves, because they
// were killed.
func (r Runner) dropKilledLists() error {
	paths, err := filepath.Glob(listProgressPath(r.Home, r.Repo, "*"))
	if err != nil {
		return err
	}
	for _, path := range paths {
		l := list{Name: strings.TrimSuffix(filepath.Base(path), ".progress")}
		if going, err := l.isGoing(r.Home, r.Repo); err != nil {
			return err
		} else if !going {
			if err := removeIfThere(path); err != nil {
				return err
			}
		}
	}
	return nil
}

// CarryOutList works through a list that ListByHand started, whose lock is on the output
// of this process. Each run is a process of its own, so one that is killed doesn't end
// the list.
func (r Runner) CarryOutList(ctx context.Context, name string) error {
	// A cook stop while this process publishes finished work must not end the list.
	stopped := make(chan os.Signal, 1)
	signal.Notify(stopped, stopSignal)
	defer signal.Stop(stopped)

	for stays := false; ; {
		l, err := readList(r.Home, r.Repo, name)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(l.Items, listed.waits)
		if i < 0 {
			break
		}
		hold, err := r.awaitHold(ctx)
		if ctx.Err() != nil {
			fmt.Fprintln(r.Out, "The list was ended from outside.")
			return nil
		}
		if err != nil {
			return err
		}
		// All that is known about the list is in its files.
		if program, is := replacement(); is && !stays {
			fmt.Fprintln(r.Out, "\ncook was updated, so the list goes on with the new version.")
			fmt.Fprintf(r.Out, "That can't be started, so it goes on with this one: %v\n", goOnAs(program))
			signal.Notify(stopped, stopSignal)
			stays = true
		}
		fmt.Fprintf(r.Out, "\n=== %d, number %d of %d in the list ===\n", l.Items[i].Number, i+1, len(l.Items))
		why := r.turn(ctx, name, l.Items[i], hold)
		hold.Close()
		if ctx.Err() != nil {
			fmt.Fprintln(r.Out, "The list was ended from outside.")
			return nil
		}
		if why != nil {
			fmt.Fprintf(r.Out, "\nNo other run could work either, so the list ends: %v\n", why)
			if err := r.changeList(ctx, name, func(l *list) { l.giveUp(endedBefore) }); err != nil {
				return err
			}
			break
		}
	}

	l, err := readList(r.Home, r.Repo, name)
	if err != nil {
		return err
	}
	fmt.Fprintln(r.Out, "\nThe list is over:")
	for _, item := range l.Items {
		line, _, err := r.endOf(item)
		if err != nil {
			line = fmt.Sprintf("it isn't known how its run ended: %v", err)
		}
		fmt.Fprintf(r.Out, "  %d %s\n", item.Number, job.Printable(line))
	}
	return os.Remove(listProgressPath(r.Home, r.Repo, name)) // who follows it has it open
}

func (r Runner) changeList(ctx context.Context, name string, change func(*list)) error {
	unlock, err := lockLists(ctx, r.Home, r.Repo)
	if err != nil {
		return err
	}
	defer unlock()
	l, err := readList(r.Home, r.Repo, name)
	if err != nil {
		return err
	}
	change(&l)
	return l.save(r.Home, r.Repo)
}

// turn makes the run of one number and waits for its end, or notes why it gets none. An
// error means that no other run could work either.
func (r Runner) turn(ctx context.Context, name string, item listed, hold *Hold) error {
	repo, theJob, err := r.approved()
	if err != nil {
		return err
	}
	over, err := r.sendFinished(ctx, item.Number)
	if err != nil {
		return err
	}
	if done, _ := sentBefore(over, item.Number); done {
		run, err := r.lastRun(item.Number)
		if err != nil {
			return err
		}
		return r.changeList(ctx, name, func(l *list) { l.Items[l.index(item.Number)].Run = run })
	}
	skip := func(why error) error {
		_, isUnfit := errors.AsType[unfitError](why)
		if brokenBy(why).Cause != "" || ctx.Err() != nil || !isUnfit && !errors.Is(why, ErrNoAccess) {
			return why
		}
		first, _, _ := strings.Cut(why.Error(), "\n")
		fmt.Fprintf(r.Out, "%d is skipped: %s\n", item.Number, job.Printable(first))
		return r.changeList(ctx, name, func(l *list) {
			if i := l.index(item.Number); l.Items[i].waits() {
				l.Items[i].Why = "was skipped: " + first
			}
		})
	}
	claim, err := r.claimByHand(item.Number)
	if err != nil {
		return skip(err)
	}
	defer claim.Close()
	r.correctLabels(ctx, repo.Labels, item.Number)
	accepted := func(d doubt) error {
		if slices.ContainsFunc(d.about, func(a string) bool { return !slices.Contains(item.Accepted, a) }) {
			return unfit("%s Nobody was asked about that when the list started.", strings.ReplaceAll(d.says, "\n", " "))
		}
		return nil
	}
	var record Record
	var why error
	// One short fault of GitHub's says nothing about the number.
	if err := insist(func(bool) error {
		record, why = r.wanted(ctx, item.Number, repo, accepted)
		if _, isUnfit := errors.AsType[unfitError](why); isUnfit || ctx.Err() != nil {
			return nil
		}
		return why
	}); err != nil || why != nil {
		return skip(why)
	}

	// From here on, cook stop finds the run and no longer the waiting number.
	taken := false
	var startErr error
	if err := r.changeList(ctx, name, func(l *list) {
		if i := l.index(item.Number); l.Items[i].waits() {
			if record, startErr = r.newRun(record); startErr == nil {
				taken, l.Items[i].Run = true, record.Run
			}
		}
	}); err != nil {
		return err
	}
	if startErr != nil {
		return fmt.Errorf("making the record of the run: %w", startErr)
	}
	if !taken {
		return nil // somebody took it off meanwhile
	}
	r.sayUsage()
	ended, err := r.launch(claim, hold, record)
	if err != nil {
		return err
	}
	if err := r.followRun(ctx, record.Run, ended); err != nil {
		if ctx.Err() != nil {
			return err
		}
		fmt.Fprintf(r.Out, "What the run says can't be shown: %v\n", err)
		select { // because there are never two at once
		case <-ended:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if record, err = r.endedRun(record.Run); err != nil {
		return err
	}
	fmt.Fprintf(r.Out, "The run of %s %s.\n", record.work(), record.Outcome())
	if record.Said != "" {
		fmt.Fprintf(r.Out, "%s\n%s\n", record.Said, record.Next)
	}
	if record.Cause != "" {
		first, _, _ := strings.Cut(record.Said, "\n")
		return errors.New(first)
	}
	if record.End == EndFailed { // such as because the base branch is gone
		if err := r.lookAtRepo(ctx, repo, theJob); brokenBy(err).Cause != "" {
			return err
		}
	}
	return nil
}

// endedRun returns the record of a run whose process is gone.
func (r Runner) endedRun(run string) (Record, error) {
	record, err := readRecord(r.Home, r.Repo, run)
	if err == nil && record.End == "" {
		record.killed()
	}
	return record, err
}

// endOf says in one line how a number of a list ended, and whether that is what the run
// was for.
func (r Runner) endOf(item listed) (line string, good bool, err error) {
	if item.Why != "" {
		return item.Why, false, nil
	}
	record, err := r.endedRun(item.Run)
	if err != nil {
		return "", false, err
	}
	if record.Link != "" {
		return record.Outcome() + ": " + record.Link, true, nil
	}
	line = record.Outcome()
	if record.Continues != "" {
		line += ": " + record.Continues
	}
	return fmt.Sprintf("%s. See: cook status %d", line, item.Number), false, nil
}

// Place is where a number is in the newest list that has it.
type Place struct {
	List    string // such as the list 64 71 62
	Started time.Time
	Waits   bool
	Going   int    // the number before it whose run is going, or 0
	Before  []int  // those before it that wait too
	Why     string // it got no run; goes on after the number
}

// PlaceOf looks for a number in the lists of a repo.
func PlaceOf(home, repo string, number int) (p Place, found bool, err error) {
	l, found, err := listOf(home, repo, number)
	if err != nil || !found {
		return Place{}, false, err
	}
	going, err := l.isGoing(home, repo)
	if err != nil {
		return Place{}, false, err
	}
	// Only now, because a list that just ended wrote down how before that.
	if l, err = readList(home, repo, l.Name); err != nil {
		return Place{}, false, err
	}
	i := l.index(number)
	p = Place{List: l.String(), Started: l.Started, Waits: going && l.Items[i].waits(), Why: l.Items[i].Why}
	if !going && l.Items[i].waits() {
		p.Why = "wasn't started, because the list was ended before its turn, such as by a reboot"
	}
	if !p.Waits {
		return p, true, nil
	}
	for _, before := range l.Items[:i] {
		if before.waits() {
			p.Before = append(p.Before, before.Number)
		} else if before.Run != "" {
			record, err := readRecord(home, repo, before.Run)
			if err != nil {
				return Place{}, false, err
			}
			if record.End == "" {
				p.Going = before.Number
			}
		}
	}
	return p, true, nil
}

// TakeOff takes a number that waits off its list, which goes on. Without such a number,
// found is false.
func TakeOff(ctx context.Context, home, repo string, number int, out io.Writer) (found bool, err error) {
	l, found, err := changeGoing(ctx, home, repo, number, func(l *list) bool {
		item := &l.Items[l.index(number)]
		if !item.waits() {
			return false
		}
		item.Why = "was taken off the list with cook stop"
		return true
	})
	if err == nil && found {
		fmt.Fprintf(out, "%d is taken off %s, which goes on.\n", number, l)
	}
	return found, err
}

// StopList ends the list that a number is in: nothing that waits is started any more, and
// the current run ends as with Stop. Without a run that is going, stopped is false.
func StopList(ctx context.Context, home, repo string, number int, out io.Writer) (record Record, stopped bool, err error) {
	l, found, err := changeGoing(ctx, home, repo, number, func(l *list) bool {
		l.giveUp("wasn't started, because the list was ended with cook stop")
		return true
	})
	if err != nil {
		return Record{}, false, err
	}
	if !found {
		return Record{}, false, fmt.Errorf("%d isn't in a list that is going; see where it is with: cook status %d", number, number)
	}
	fmt.Fprintf(out, "Nothing more of %s is started.\n", l)
	for _, item := range l.Items {
		if item.Run == "" {
			continue
		}
		for {
			if record, err := readRecord(home, repo, item.Run); err != nil {
				return Record{}, false, err
			} else if record.End != "" {
				break
			}
			record, stopped, err := Stop(ctx, home, repo, item.Number, out)
			if !errors.Is(err, ErrStarting) {
				if stopped || err != nil {
					return record, stopped, err
				}
				break
			}
			select {
			case <-ctx.Done():
				return Record{}, false, err
			case <-time.After(lookAgain):
			}
		}
	}
	return Record{}, false, nil
}

// goingLists returns the lists that a process works through, oldest first.
func goingLists(ctx context.Context, home, repo string) ([]list, error) {
	if _, err := os.Stat(listsFolder(home, repo)); errors.Is(err, fs.ErrNotExist) {
		return nil, nil // the lock would make it
	}
	unlock, err := lockLists(ctx, home, repo)
	if err != nil {
		return nil, err
	}
	defer unlock()
	paths, err := filepath.Glob(listProgressPath(home, repo, "*"))
	if err != nil {
		return nil, err
	}
	var all []list
	for _, path := range paths {
		l := list{Name: strings.TrimSuffix(filepath.Base(path), ".progress")}
		if going, err := l.isGoing(home, repo); err != nil {
			return nil, err
		} else if !going {
			continue
		}
		if l, err = readList(home, repo, l.Name); err != nil {
			return nil, err
		}
		all = append(all, l)
	}
	return all, nil
}

// waiting returns the numbers that still wait for their turn.
func (l list) waiting() []int {
	var numbers []int
	for _, item := range l.Items {
		if item.waits() {
			numbers = append(numbers, item.Number)
		}
	}
	return numbers
}

// changeGoing changes the list that a number is in, if that is going. Found is what the
// change returns.
func changeGoing(ctx context.Context, home, repo string, number int, change func(*list) bool) (l list, found bool, err error) {
	unlock, err := lockLists(ctx, home, repo)
	if err != nil {
		return list{}, false, err
	}
	defer unlock()
	l, found, err = listOf(home, repo, number)
	if err != nil || !found {
		return list{}, false, err
	}
	if going, err := l.isGoing(home, repo); err != nil || !going {
		return list{}, false, err
	}
	if !change(&l) {
		return l, false, nil
	}
	return l, true, l.save(home, repo)
}
