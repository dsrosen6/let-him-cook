package run

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

const (
	fiveHours = 5 * time.Hour
	week      = 7 * 24 * time.Hour

	// readingTime is how long the session that reads the usage may take. Claude Code
	// waits and tries again for some minutes when the API refuses it.
	readingTime = 5 * time.Minute
	readingUSD  = 1

	// saveTime is how long to wait for another run that writes down its figures.
	saveTime = 10 * time.Second
)

var (
	// ErrSilent is the error of a session that ended without saying how. Claude Code is
	// reported to do that at the weekly limit.
	ErrSilent = errors.New("it ended without a word")

	// everything is what a start could allow at most.
	everything = job.Start{Max5h: 100, MaxWeek: 100}
)

// Window is how much of a usage limit is used up.
type Window struct {
	Used   float64   `json:"used"` // 1 is all of it
	Resets time.Time `json:"resets"`
	At     time.Time `json:"at"` // when a session reported it
}

// holds says whether the figure still says something. After the reset, it doesn't.
func (w Window) holds(now time.Time) bool { return now.Before(w.Resets) }

// reached says whether the window is at a limit or over it, and hasn't reset since.
func (w Window) reached(percent int, now time.Time) bool {
	return w.holds(now) && w.Used >= float64(percent)/100
}

// Usage is what sessions reported about the Claude account of this server. As in a
// Record, fields are only ever added.
type Usage struct {
	FiveHour Window `json:"five_hour,omitzero"`
	Week     Window `json:"week,omitzero"`
	// Models are the weekly limits that some models have to themselves, by the name that
	// the job files have for the model.
	Models map[string]Window `json:"models,omitempty"`
}

func usagePath(home string) string { return filepath.Join(job.ServerFolder(home), "usage.json") }

// readUsage returns the last figures, which are empty as long as there are none.
func readUsage(home string) (Usage, error) {
	path := usagePath(home)
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Usage{}, nil
	}
	if err != nil {
		return Usage{}, err
	}
	var u Usage
	if err := json.Unmarshal(text, &u); err != nil {
		return Usage{}, fmt.Errorf("reading %s: %w; it can be deleted", path, err)
	}
	return u, nil
}

// ForgetUsage drops the figures, because the next session may use another account.
func ForgetUsage(home string) error {
	if err := os.Remove(usagePath(home)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// keepUsage writes down what a session reported now. What it didn't report stays.
func (r Runner) keepUsage(ctx context.Context, reported Usage) error {
	path := usagePath(r.Home)
	unlock, err := job.Lock(ctx, path+".lock")
	if err != nil {
		return err
	}
	defer unlock()
	u, err := readUsage(r.Home)
	if err != nil {
		u = Usage{} // the new figures take the place of a damaged file
	}
	text, err := json.Marshal(u.with(reported, r.Clock.Now().UTC()))
	if err != nil {
		return err
	}
	return job.Keep(path, text)
}

// with returns the figures with those that were reported at a time. Something in the
// job unit can print what looks like a report, so none can hold work back for longer
// than its window lasts.
func (u Usage) with(reported Usage, now time.Time) Usage {
	update := func(old, reported Window, length time.Duration) Window {
		if reported.Resets.IsZero() {
			return old
		}
		reported.At = now
		if last := now.Add(length); reported.Resets.After(last) {
			reported.Resets = last
		}
		return reported
	}
	u.FiveHour = update(u.FiveHour, reported.FiveHour, fiveHours)
	u.Week = update(u.Week, reported.Week, week)
	models := maps.Clone(u.Models)
	for name, window := range reported.Models {
		if models == nil {
			models = map[string]Window{}
		}
		models[name] = update(models[name], window, week)
	}
	u.Models = models
	return u
}

// reporter returns what gets the figures of a session while it goes on. A run goes on
// when they can't be written down.
func (r Runner) reporter() func(Usage) {
	return func(u Usage) {
		ctx, cancel := context.WithTimeout(context.Background(), saveTime)
		defer cancel()
		if err := r.keepUsage(ctx, u); err != nil {
			fmt.Fprintf(r.Out, "The usage that the session reported couldn't be written down: %v\n", err)
		}
	}
}

// since says whether the figures of both windows were reported at that time or later,
// and still hold.
func (u Usage) since(at, now time.Time) bool {
	is := func(w Window) bool { return w.holds(now) && !w.At.Before(at) }
	return is(u.FiveHour) && is(u.Week)
}

// usageLimit is one that is reached.
type usageLimit struct {
	Window
	what    string // such as "the 5-hour window"
	setting string // that holds it back
	percent int    // in the setting
}

// reached returns the limit that holds back work with these models for the longest, if
// there is one.
func (u Usage) reached(limits job.Start, now time.Time, models ...string) (usageLimit, bool) {
	all := []usageLimit{
		{u.FiveHour, "the 5-hour window", "max_5h", limits.Max5h},
		{u.Week, "the week", "max_week", limits.MaxWeek},
	}
	for _, name := range slices.Compact(models) {
		if window, found := u.Models[name]; found {
			all = append(all, usageLimit{window, "the week for the model " + name, "max_week", limits.MaxWeek})
		}
	}
	all = slices.DeleteFunc(all, func(l usageLimit) bool { return !l.Window.reached(l.percent, now) })
	if len(all) == 0 {
		return usageLimit{}, false
	}
	return slices.MaxFunc(all, func(a, b usageLimit) int { return a.Resets.Compare(b.Resets) }), true
}

// heldUntil returns for each start time of a job until when a limit that is reached now
// holds it back, or zero.
func (u Usage) heldUntil(theJob job.Job, now time.Time) []time.Time {
	until := make([]time.Time, len(theJob.Schedule))
	for i, start := range theJob.Schedule {
		if limit, reached := u.reached(start, now, theJob.Build.Name, theJob.Review.Name); reached {
			until[i] = limit.Resets
		}
	}
	return until
}

// firstFree returns the first start that no usage limit holds back, if there are others
// before it. Otherwise it is zero. A limit holds back only the starts before its reset.
// Held says that it does so with the next start of every start time.
func firstFree(ctx context.Context, starts []job.Start, until []time.Time, now time.Time) (free time.Time, held bool, err error) {
	if !slices.ContainsFunc(until, func(t time.Time) bool { return !t.IsZero() }) {
		return time.Time{}, false, nil
	}
	sameMinute := func(a, b time.Time) bool { return a.Truncate(time.Minute).Equal(b.Truncate(time.Minute)) }
	var next time.Time                    // whatever holds it back
	due := make([]time.Time, len(starts)) // the first of each that isn't held back
	held = true
	for i, start := range starts {
		if due[i], err = schedule.After(ctx, start.At, now); err != nil {
			return time.Time{}, false, err
		}
		if due[i].IsZero() {
			continue
		}
		if next.IsZero() || due[i].Before(next) {
			next = due[i]
		}
		if !due[i].Before(until[i]) {
			held = false
		} else if due[i], err = schedule.After(ctx, start.At, until[i].Add(-time.Second)); err != nil {
			return time.Time{}, false, err
		}
	}
	if held {
		return time.Time{}, !next.IsZero(), nil
	}
	for {
		first := -1
		for i, at := range due {
			if !at.IsZero() && (first < 0 || at.Before(due[first]) || sameMinute(at, due[first])) {
				first = i
			}
		}
		if first < 0 {
			return time.Time{}, true, nil
		}
		at := due[first]
		// Of two in the same minute, the later one in the file counts, also if it is held back.
		replaced := false
		for i := first + 1; i < len(starts) && !replaced; i++ {
			if !at.Before(until[i]) {
				continue
			}
			other, err := schedule.After(ctx, starts[i].At, at.Truncate(time.Minute).Add(-time.Second))
			if err != nil {
				return time.Time{}, false, err
			}
			replaced = sameMinute(other, at)
		}
		if !replaced {
			if sameMinute(at, next) {
				at = time.Time{}
			}
			return at, false, nil
		}
		if due[first], err = schedule.After(ctx, starts[first].At, at); err != nil {
			return time.Time{}, false, err
		}
	}
}

// Taken returns the record of a run with the start that takes its work again, when usage
// limits hold back the next one.
func (r Runner) Taken(ctx context.Context, record Record) (Record, error) {
	if !strings.Contains(record.Next, takesAgain) {
		return record, nil
	}
	_, theJob, err := r.approved()
	if err != nil {
		return record, nil // cook status says so
	}
	u, err := readUsage(r.Home)
	if err != nil {
		return record, err
	}
	now := r.Clock.Now()
	free, _, err := firstFree(ctx, theJob.Schedule, u.heldUntil(theJob, now), now)
	if err == nil && !free.IsZero() {
		record.Next = strings.Replace(record.Next, takesAgain, fmt.Sprintf("he start at %s takes it again. %s", free.Local().Format(clockTime), othersHeld), 1)
	}
	return record, err
}

const (
	// takesAgain is how a run says so in its record, after a letter in either case.
	takesAgain = "he next start takes it again."
	othersHeld = "A usage limit holds back the ones before it."
)

const clockTime = "2006-01-02 15:04"

func (w Window) percent() string { return fmt.Sprintf("%.0f%%", w.Used*100) }

const noFigures = "Usage: no session has reported it yet."

// text says what is known for a person who starts a run.
func (u Usage) text(now time.Time) string {
	lines := u.lines(now)
	if len(lines) == 0 {
		return noFigures
	}
	return "Usage, which holds back no run that is started by hand:\n" + strings.Join(lines, "\n")
}

// lines has one for each window, or none as long as there are no figures.
func (u Usage) lines(now time.Time) []string {
	if u.FiveHour.Resets.IsZero() && u.Week.Resets.IsZero() && len(u.Models) == 0 {
		return nil
	}
	line := func(what string, w Window) string {
		age := "just now"
		if ago := now.Sub(w.At).Truncate(time.Minute); ago > 0 {
			age = strings.TrimSuffix(ago.String(), "0s") + " ago"
		}
		switch {
		case w.Resets.IsZero():
			return fmt.Sprintf("  %s: not known", what)
		case !w.holds(now):
			return fmt.Sprintf("  %s: not known since it reset at %s. Before that, %s was used, as reported %s.",
				what, w.Resets.Local().Format(clockTime), w.percent(), age)
		}
		return fmt.Sprintf("  %s: %s used, as reported %s. It resets at %s.", what, w.percent(), age, w.Resets.Local().Format(clockTime))
	}
	lines := []string{line("5-hour window", u.FiveHour), line("week", u.Week)}
	for _, name := range slices.Sorted(maps.Keys(u.Models)) {
		lines = append(lines, line("week for the model "+name, u.Models[name]))
	}
	return lines
}

// sayUsage shows the last figures. It starts no session.
func (r Runner) sayUsage() {
	u, err := readUsage(r.Home)
	if err != nil {
		fmt.Fprintf(r.Out, "The last usage figures can't be read: %v\n", err)
		return
	}
	fmt.Fprintln(r.Out, job.Printable(u.text(r.Clock.Now())))
}

func (l usageLimit) String() string {
	return fmt.Sprintf("%s of %s is used, and %s is %d", l.Window.percent(), l.what, l.setting, l.percent)
}

// heldBack says which usage limit of the start holds back its next run, or nothing. It
// makes a reading when nothing was reported since the start, unless the last reading
// already is at the limit: then that one holds until the window resets.
func (r Runner) heldBack(ctx context.Context, jobName string, start note) (held string, err error) {
	repo, theJob, err := r.approved()
	if err != nil {
		return "", err
	}
	u, err := readUsage(r.Home)
	if err != nil {
		fmt.Fprintf(r.Out, "The last usage figures can't be read, so there will be new ones: %v\n", err)
	}
	over := func() (usageLimit, bool) {
		return u.reached(start.Limits, r.Clock.Now(), theJob.Build.Name, theJob.Review.Name)
	}
	limit, reached := over()
	read := false
	if !reached && !u.since(start.began, r.Clock.Now()) {
		err := r.takeReading(ctx, repo, theJob)
		if brokenBy(err).Cause == AtLimit { // and it didn't say until when
			held := fmt.Sprintf("No run starts: %v", err)
			fmt.Fprintln(r.Out, held)
			r.worked(ctx, jobName)
			return held, nil
		}
		if err != nil {
			return "", err
		}
		if u, err = readUsage(r.Home); err != nil {
			return "", noUsage(err)
		}
		read = true
		limit, reached = over()
	}
	if !reached {
		return "", nil
	}
	held = fmt.Sprintf("%s, so no run starts. It resets at %s.", limit, limit.Resets.Local().Format(clockTime))
	fmt.Fprintln(r.Out, held)
	// An old reading doesn't show that a new one can be made, or that a run would work.
	if t, _, err := readTrouble(troublePath(r.Home, r.Repo, jobName)); read || err == nil && t.Cause == MayPass {
		r.worked(ctx, jobName)
	}
	return held, nil
}

// takeReading has a session of its own report the usage, before a scheduled run.
func (r Runner) takeReading(ctx context.Context, repo job.Repo, theJob job.Job) error {
	fmt.Fprintln(r.Out, "A very short session reads how much of the usage limits is used.")
	err := r.apart(ctx, repo, theJob, Apart{What: "reading how much of the usage limits is used"}, func(r Runner, space workspace.Workspace, _ string) error {
		if err := space.Make(ctx); err != nil {
			r.kept.leftover = true
			return fmt.Errorf("making the workspace: %w", err)
		}
		// A new Claude Code may no longer report it, or end in another way.
		err := r.standIn(ctx, Session{Workspace: space, Model: theJob.Build, Prompt: prompt.Builder(repo, theJob), Log: r.kept})
		if err == nil {
			_, err = r.usageOf(ctx, space, theJob.Build)
		}
		return errors.Join(err, r.deleteSpace(ctx, space))
	})
	if err == nil || ctx.Err() != nil {
		return err
	}
	if broken := brokenBy(err).Cause; broken != "" && broken != MayPass {
		return err
	}
	return noUsage(err)
}

func noUsage(err error) error {
	return BrokenError{Cause: NoUsage, Err: fmt.Errorf("the usage couldn't be read, so no run starts: %w", err)}
}

// usageOf has a session in the workspace report the usage, writes that down and returns
// it.
func (r Runner) usageOf(ctx context.Context, space workspace.Workspace, model job.Model) (Usage, error) {
	// None of it is the job's work, so it gets nothing that the job's sessions get.
	space.Hosts, space.Env = nil, nil
	s := Session{Workspace: space, Model: model, Message: "Answer with the word yes.", USD: readingUSD, Log: r.kept}
	var reported Usage
	if err := r.timed(ctx, readingTime, s, func(ctx context.Context) (err error) {
		reported, err = r.Sessions.Usage(ctx, s)
		return err
	}); err != nil {
		return Usage{}, err
	}
	now := r.Clock.Now()
	reported = Usage{}.with(reported, now)
	// At a limit, the other window may be missing.
	if _, reached := reported.reached(everything, now, model.Name); !reached && !reported.since(now, now) {
		return Usage{}, errors.New("the session didn't report how much of the 5-hour window and the week is used")
	}
	if err := r.keepUsage(ctx, reported); err != nil {
		return Usage{}, fmt.Errorf("writing down the usage: %w", err)
	}
	return reported, nil
}

// explain finds out whether a session that ended without a word did so at a usage limit.
// Any other error comes back as it is.
func (r Runner) explain(ctx context.Context, s Session, err error) error {
	if s.StandIn || ctx.Err() != nil || !errors.Is(err, ErrSilent) || errors.Is(err, errTime) {
		return err
	}
	fmt.Fprintln(r.Out, "The session ended without a word. A new reading shows whether that was at a usage limit.")
	space := s.Workspace
	// Not the workspace of the session, which can have changed the settings there.
	space.Run = strings.TrimSuffix(space.Run, reviewPart) + "-usage"
	space.Also, space.Merge = "", ""
	readErr := space.Make(ctx)
	var u Usage
	if readErr == nil {
		u, readErr = r.usageOf(ctx, space, s.Model)
	}
	if deleteErr := r.deleteSpace(ctx, space); deleteErr != nil {
		readErr = errors.Join(readErr, fmt.Errorf("deleting the workspace of the reading: %w", deleteErr))
	}
	switch cause := brokenBy(readErr).Cause; {
	case ctx.Err() != nil:
		return errors.Join(err, readErr)
	case cause != "" && cause != MayPass:
		return fmt.Errorf("%w; and then: %w", err, readErr)
	case readErr != nil:
		return BrokenError{Cause: NoUsage, Err: fmt.Errorf("%w; and the usage couldn't be read to see whether that was at a limit: %w", err, readErr)}
	}
	if limit, reached := u.reached(everything, r.Clock.Now(), s.Model.Name); reached {
		return BrokenError{Cause: AtLimit, Err: fmt.Errorf("all of %s is used, until it resets at %s: %w",
			limit.what, limit.Resets.Local().Format(clockTime), err)}
	}
	return err
}

// limitAgain hands the work to a person when the run before it ended at a usage limit
// too. It may never fit into one window.
func (r Runner) limitAgain(err error) error {
	if brokenBy(err).Cause != AtLimit {
		return err
	}
	all, readErr := records(r.Home, r.Repo, func(n int) bool { return n == r.kept.Number })
	if readErr != nil {
		return errors.Join(err, fmt.Errorf("looking how the run before ended: %w", readErr))
	}
	i := slices.IndexFunc(all, func(record Record) bool { return record.Run == r.kept.Run })
	if i < 1 || all[i-1].End != EndLimit {
		return err
	}
	return ending{err: err, why: "a usage limit of Claude was reached during this run, and during the one before it. " +
		"It may be too much for what is left of the limits when a run starts."}
}
