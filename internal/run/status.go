package run

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
)

// Problem is something about a job that a person can put right, with the smallest fix. The
// fix is empty when what is wrong says it already.
type Problem struct{ What, Fix string }

// ProblemOf splits an error at its last "; ", after which the errors here name the fix.
func ProblemOf(err error) Problem {
	if what, fix, found := strings.CutLast(err.Error(), "; "); found {
		return Problem{what, fix}
	}
	return Problem{What: err.Error()}
}

// Overview is what this server knows about the job of a repo.
type Overview struct {
	Name     string // such as the job build-issues of owner/repo
	State    string // such as idle, or broken and paused
	Times    []string
	Problems []Problem
	Going    []string
	Usage    []string
	Unread   []string // what couldn't be read, and why
	// Gone says that there is no approved copy, and Damaged that it can't be used.
	Gone, Damaged bool
	// Lacks says that something is missing without which no run can start.
	Lacks bool

	repoName string
	repo     job.Repo
	job      job.Job
	approved bool // the two are known
	schedule schedule.State
	timed    bool    // the schedule is known
	updating bool    // cook update lets nothing start
	fails    bool    // the next start would, because of the repo on GitHub
	broken   trouble // without a cause unless the job is broken
	going    Going
	held     bool      // by the usage limits, whatever the start time
	free     time.Time // the first start that they don't hold back, if there are others before it
	records  []Record
	finished []Record // whose work waits to be pushed
	untried  bool     // no run has opened a reviewed pull request
}

func (o *Overview) unread(what string, err error) {
	o.Unread = append(o.Unread, fmt.Sprintf("%s: %v", what, err))
}

// Overview looks at what this server keeps. It asks GitHub nothing, starts no session and
// changes nothing. What can't be read is left out and named.
func (r Runner) Overview(ctx context.Context) Overview {
	o := Overview{repoName: r.Repo}
	var approvedErr error
	if o.repo, o.job, approvedErr = r.approved(); approvedErr == nil {
		o.approved = true
	}
	_, err := job.Approved(r.Home, r.Repo)
	o.Gone = errors.Is(err, fs.ErrNotExist)
	if o.Damaged = approvedErr != nil && !o.Gone; o.Damaged {
		p := ProblemOf(approvedErr)
		if !strings.Contains(p.Fix, "cook apply") { // it was fine once, for another version of cook
			p = Problem{approvedErr.Error(), "correct the job files if they say the same, commit them and run: cook apply"}
		}
		o.Problems = append(o.Problems, p)
	}

	scheduleErr := error(nil)
	if o.schedule, scheduleErr = schedule.Look(ctx, r.Home, r.Repo); scheduleErr != nil {
		o.unread("Whether the job is paused, and its next start", scheduleErr)
	}
	o.timed = scheduleErr == nil
	name := o.job.Name
	if name == "" && len(o.schedule.Jobs) > 0 {
		name = o.schedule.Jobs[0]
	}
	if o.Name = "the job of " + r.Repo; name != "" {
		o.Name = fmt.Sprintf("the job %s of %s", name, r.Repo)
	}
	if o.going, err = GoingOn(ctx, r.Home, r.Repo); err != nil {
		o.unread("What is going on now", err)
	}
	o.Going = o.going.Lines()
	if o.updating, err = isLockedAt(gatePath(r.Home)); err != nil {
		o.unread("Whether cook update is going", err)
	} else if o.updating {
		o.Going = append(o.Going, "cook update, which lets no new run start until it has changed the parts of cook that need root")
	}
	if o.records, err = runsOf(r.Home, r.Repo, everyRun); err != nil {
		o.unread("The records of the runs", err)
	}
	o.untried = err == nil && !tried(o.records)

	if name != "" {
		r.lastStart(&o, name)
		r.lastRehearsal(&o, name)
	}
	if scheduleErr == nil {
		r.nextStart(ctx, &o)
	}
	var states []string
	if o.Damaged || o.broken.Cause != "" {
		states = append(states, "broken")
	}
	if g := o.going; len(g.Runs) > 0 || len(g.Lists) > 0 || g.Shift && !g.Rehearsal {
		states = append(states, "working")
	}
	if o.going.Rehearsal {
		states = append(states, "rehearsing")
	}
	if o.schedule.Starts > 0 && !o.schedule.On {
		states = append(states, "paused")
	}
	if o.State = strings.Join(states, " and "); len(states) == 0 {
		o.State = "idle"
	}

	r.unpushed(&o)
	r.oldLabels(&o)
	r.cutOffList(&o)
	r.skippedSteps(&o)
	r.tokenEnds(&o)
	r.unsent(&o)
	r.usage(ctx, &o)
	return o
}

// lastStart says how the last start of the schedule ended, and whether that means that
// the job is broken.
func (r Runner) lastStart(o *Overview, jobName string) {
	t, found, troubleErr := readTrouble(troublePath(r.Home, r.Repo, jobName))
	start, err := readNote(notePath(r.Home, r.Repo, jobName))
	never := errors.Is(err, fs.ErrNotExist) || err == nil && !start.started()
	if err != nil && !never {
		o.unread("The last start", err)
	}
	if err == nil && !never {
		at := "Last start: " + start.At.Local().Format(clockTime)
		end, ended, err := readEnd(r.Home, r.Repo, jobName)
		switch {
		case err != nil:
			o.unread("How the last start ended", err)
		case ended && end.Start.Equal(start.At):
			how, why := "It ended at", ": "+brief(end.Why)
			if end.Failed {
				how = "It failed at"
			}
			if end.Failed && found && o.approved && t.Cause != NotApproved && t.Said == end.Why {
				why = ", as below."
			}
			o.Times = append(o.Times, fmt.Sprintf("%s. %s %s%s", at, how, end.Ended.Local().Format(clockTime), why))
		case o.going.Rehearsal && !start.Taken:
			o.Times = append(o.Times, at+". It waits until the rehearsal has ended.")
		case o.going.Shift && !o.going.Rehearsal:
			o.Times = append(o.Times, at+". Its shift is going.")
		default:
			o.Times = append(o.Times, at+". How it ended isn't known, such as after a power cut or an update of cook. What it said is in: "+journal)
		}
	} else if never && o.schedule.Starts > 0 {
		o.Times = append(o.Times, "Last start: none yet.")
	}

	switch {
	case troubleErr != nil:
		o.unread("Whether the job is broken", troubleErr)
	case !found, !o.approved, t.Cause == NotApproved: // that one can be read, or is a problem already
	case t.isClear() || aDayAfter(start.At, t.Since):
		o.broken = t
		what, fix := t.explain(o.repo)
		what = strings.ReplaceAll(what, "`", "")
		if t.Said != "" {
			what += " The last start said: " + brief(t.Said)
		}
		what += fmt.Sprintf("\nThe job has been broken since %s.", t.Since.Local().Format(clockTime))
		if t.Issue != 0 {
			what += fmt.Sprintf(" Issue %d says so too.", t.Issue)
		}
		o.Problems = append(o.Problems, Problem{what, strings.ReplaceAll(fix, "`", "") + " " + o.tries("The next start tries again.")})
	default:
		o.Problems = append(o.Problems, Problem{"The last start failed: " + brief(t.Said),
			"Nothing yet, because that may pass by itself. " + o.tries("The next start tries again.") + " The job counts as broken if none works for a full day."})
	}
}

// tries returns what a start does by itself, unless none comes.
func (o Overview) tries(does string) string {
	switch {
	case !o.timed || o.schedule.On && o.schedule.Starts > 0:
		return does
	case o.schedule.Starts > 0:
		return "Nothing tries again before cook resume, because the job is paused."
	}
	return "Nothing tries again by itself, because the schedule has no start times."
}

// lastRehearsal says when the last rehearsal was and how it ended.
func (r Runner) lastRehearsal(o *Overview, jobName string) {
	last, found, err := LastRehearsal(r.Home, r.Repo, jobName)
	if err != nil {
		o.unread("The last rehearsal", err)
	}
	if err != nil || !found {
		return
	}
	how := "It passed."
	if last.Failed() > 0 {
		var failed []string
		for _, check := range last.Checks {
			if check.Result == TriedFailed {
				failed = append(failed, check.What)
			}
		}
		how = fmt.Sprintf("It failed at: %s. To see why, or whether that is fixed, run: cook rehearse", strings.Join(failed, ", "))
	}
	o.Times = append(o.Times, fmt.Sprintf("Last rehearsal: %s. %s", last.Started.Local().Format(clockTime), how))
}

// brief keeps the start of what a program printed.
func brief(text string) string {
	const most = 600
	text = strings.TrimSpace(text)
	if runes := []rune(text); len(runes) > most {
		return string(runes[:most]) + "… (all of it is in: " + journal + ")"
	}
	return text
}

func (r Runner) nextStart(ctx context.Context, o *Overview) {
	const none = "Next start: none, because "
	s := o.schedule
	switch {
	case !s.SetUp && !o.approved:
		return // because of that
	case !s.SetUp && len(o.job.Schedule) > 0:
		o.Times = append(o.Times, none+"the start times aren't set up.")
		o.Problems = append(o.Problems, Problem{"The start times of the job aren't set up on this server, so nothing starts by itself.", "cook apply"})
	case s.Starts == 0:
		o.Times = append(o.Times, none+"the schedule has no start times. Runs start only by hand, such as with: cook run 12")
	case !s.On:
		o.Times = append(o.Times, none+"the job is paused. To turn its schedule on, run: cook resume")
	case s.Next.IsZero():
		o.Times = append(o.Times, none+"no start time lies ahead.")
		o.Problems = append(o.Problems, Problem{"No start time of the schedule lies ahead, so nothing starts any more.",
			"correct the schedule in job.toml, commit it and run: cook apply"})
	default:
		o.Times = append(o.Times, fmt.Sprintf("Next start: %s, %s", s.Next.Local().Format(clockTime), fromNow(s.Next.Sub(r.Clock.Now()))))
	}
	if !s.On || s.Starts == 0 {
		if o.untried {
			o.Times = append(o.Times, "Trial run: no run has opened a reviewed pull request yet. To start one, take a small issue, such as with: cook run 12")
		}
		return
	}
	if command, err := schedule.LingeringOff(ctx); err != nil {
		o.unread("Whether the schedule goes on while nobody is logged in", err)
	} else if command != "" {
		o.Problems = append(o.Problems, Problem{schedule.NoLingering, command})
	}
}

func fromNow(d time.Duration) string {
	if d < time.Minute {
		return "which is now"
	}
	return "in " + strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
}

// unpushed names finished work that no run is publishing now.
func (r Runner) unpushed(o *Overview) {
	for _, record := range o.records {
		if !isFinished(r.Home, r.Repo, record.Run) || slices.ContainsFunc(o.going.Runs, func(g Record) bool { return g.Number == record.Number }) {
			continue
		}
		o.finished = append(o.finished, record)
		what := fmt.Sprintf("The finished work of %s waits to be pushed, and nothing new starts until it is.", record.work())
		if record.Said != "" && o.broken.Cause != PushRefused { // which says it already
			what += " The last try said: " + brief(record.Said)
		}
		o.Problems = append(o.Problems, Problem{what,
			o.tries("Each start tries again.") + fmt.Sprintf(" To try now, run: cook run %d. To drop the work, run: cook stop %[1]d", record.Number)})
	}
}

// Finished says that finished work goes before anything new.
func (o Overview) Finished() []string {
	var lines []string
	for _, w := range o.finished {
		lines = append(lines, fmt.Sprintf("The finished work of %d waits to be pushed, and nothing new starts until it is. %s\nTo drop it, run: cook stop %d",
			w.Number, o.tries("The next start tries that first."), w.Number))
	}
	return lines
}

// oldLabels names the issues and pull requests that look as if a run had them, such as
// after a reboot. A waiting label that the run took off is missing there too.
func (r Runner) oldLabels(o *Overview) {
	for _, record := range o.records {
		if !record.InProgress || record.End == "" || slices.ContainsFunc(o.going.Runs, func(g Record) bool { return g.Number == record.Number }) {
			continue
		}
		o.Problems = append(o.Problems, Problem{
			fmt.Sprintf("The run of %s %s, and the labels on GitHub still say that it is going.", record.work(), record.Outcome()),
			o.corrects() + fmt.Sprintf("To have that corrected now, run: cook stop %d. To start a new run, run: cook run %[1]d", record.Number)})
	}
}

func (o Overview) corrects() string {
	if o.timed && o.schedule.On && o.schedule.Starts > 0 {
		return "Nothing, because the next start corrects that. "
	}
	return ""
}

// cutOffList names what the newest list never got to, unless there was a run of it since.
func (r Runner) cutOffList(o *Overview) {
	const oldNews = 7 * 24 * time.Hour
	paths, err := filepath.Glob(listPath(r.Home, r.Repo, "*"))
	if err != nil || len(paths) == 0 {
		return
	}
	name := strings.TrimSuffix(filepath.Base(paths[len(paths)-1]), ".json")
	l := list{Name: name}
	going, err := l.isGoing(r.Home, r.Repo)
	if err == nil && !going { // read only now, because one that just ended wrote down how before that
		l, err = readList(r.Home, r.Repo, name)
	}
	if err != nil {
		o.unread("How the last list of runs ended", err)
		return
	}
	if going || r.Clock.Now().Sub(l.Started) > oldNews {
		return
	}
	var left []string
	for _, item := range l.Items {
		if (item.waits() || item.Why == endedBefore) && !slices.ContainsFunc(o.records, func(r Record) bool {
			return r.Number == item.Number && r.Started.After(l.Started)
		}) {
			left = append(left, fmt.Sprint(item.Number))
		}
	}
	if len(left) > 0 {
		o.Problems = append(o.Problems, Problem{fmt.Sprintf("%s ended before these had their turn: %s.", upper(l.String()), strings.Join(left, ", ")),
			"If they are still wanted, run: cook run " + strings.Join(left, " ")})
	}
}

func upper(text string) string { return strings.ToUpper(text[:1]) + text[1:] }

// skippedSteps names the steps that the newest finished work went without.
func (r Runner) skippedSteps(o *Overview) {
	for _, record := range slices.Backward(o.records) {
		if record.Skipped == nil {
			continue
		}
		if len(record.Skipped) > 0 {
			o.Problems = append(o.Problems, Problem{
				fmt.Sprintf("The job skips steps that the repo's docs ask for. The newest finished work, of %s, went without:\n- %s",
					record.work(), strings.Join(record.Skipped, "\n- ")),
				"Give the job what they need, such as a host in repo.toml, or say in its instructions.md that it goes without them. Then commit that and run: cook apply"})
		}
		return
	}
}

// usage shows the last figures, and which start times they hold back now.
func (r Runner) usage(ctx context.Context, o *Overview) {
	u, err := readUsage(r.Home)
	if err != nil {
		o.unread("The usage", err)
		return
	}
	now := r.Clock.Now()
	o.Usage = strings.Split(u.text(now), "\n")
	if !o.approved {
		return
	}
	for _, start := range o.job.Schedule {
		if limit, reached := u.reached(start, now, o.job.Build.Name, o.job.Review.Name); reached {
			o.Usage = append(o.Usage, fmt.Sprintf("  So the start time %q starts no run until %s: %s.", start.At, limit.Resets.Local().Format(clockTime), limit))
		}
	}
	if !o.timed || !o.schedule.On || o.schedule.Next.IsZero() {
		return
	}
	if o.free, o.held, err = firstFree(ctx, o.job.Schedule, u.heldUntil(o.job, now), now); err != nil {
		o.unread("Which start the usage limits don't hold back", err)
		o.timed = false
	}
}

// Labelled is an open issue or pull request with a label.
type Labelled struct {
	Number  int
	Title   string
	Address string
	Pull    bool
}

// Item is an issue or pull request, with what to do about it.
type Item struct {
	Number     int
	Title, Why string
}

// OnTracker is the part of an overview that has to be asked for.
type OnTracker struct {
	Problems []Problem
	// Waiting has what waits on a person, and Passed what is ready, or has a conflict or
	// checks that fail once it is merged, and isn't picked. Both are nil when that isn't
	// known.
	Waiting, Passed []Item
	Next            string // what would be picked, and when
	Unread          []string
}

// LookAtRepo adds to an overview whether the next start would fail because of the repo on
// GitHub, and says why. The error is there when what is ready can't be known then.
func (r Runner) LookAtRepo(ctx context.Context, o *Overview) (problems []Problem, err error) {
	err = r.lookAtRepo(ctx, o.repo, o.job)
	cause := brokenBy(err).Cause
	if err == nil || cause == "" {
		return nil, err
	}
	if cause != o.broken.Cause {
		p := ProblemOf(err)
		p.What = "The next start would fail: " + p.What
		problems = append(problems, p)
		o.fails = true
	}
	if cause == GitHubApp || cause == IssuesOff {
		return problems, errors.New("not while that is so")
	}
	return problems, nil
}

// LookAtTracker adds to an overview what waits on a person and what is ready.
func (r Runner) LookAtTracker(ctx context.Context, o Overview) (t OnTracker) {
	if !o.approved {
		t.Unread = append(t.Unread, "What waits on a person and what is ready: that needs the approved copy, which names the labels")
		return t
	}
	unread := func(what string, err error) { t.Unread = append(t.Unread, fmt.Sprintf("%s: %v", what, err)) }
	const all = "What waits on a person and what is ready"
	var err error
	if t.Problems, err = r.LookAtRepo(ctx, &o); err != nil {
		unread(all, err)
		return t
	}
	waiting, waitingErr := r.Tracker.Labelled(ctx, o.repo.Labels.Waiting)
	choice, err := r.Pick(ctx)
	if err != nil { // what the runner takes itself isn't known either
		unread(all, err)
		return t
	}
	inRun := func(number int) bool {
		return slices.ContainsFunc(o.going.Runs, func(g Record) bool { return g.Number == number })
	}
	told := map[int]bool{} // what waits on a person for the reason that it isn't picked
	if waitingErr != nil {
		unread("What waits on a person", waitingErr)
	} else {
		t.Waiting = []Item{}
		// The next start gives those the label again.
		waiting = append(waiting, choice.unlabelled...)
		slices.SortStableFunc(waiting, func(a, b Labelled) int { return cmp.Compare(a.Number, b.Number) })
		for _, w := range waiting {
			// The label can be wrong, such as when GitHub couldn't be told.
			if choice.takes(w.Number) || inRun(w.Number) || o.going.listed(w.Number) {
				continue
			}
			why := o.whatToDo(w)
			if i := slices.IndexFunc(choice.Skipped, func(s Skipped) bool { return s.Number == w.Number }); i >= 0 {
				why, told[w.Number] = o.why(choice.Skipped[i]), true
			}
			t.Waiting = append(t.Waiting, Item{w.Number, w.Title, why})
		}
	}
	t.Passed = []Item{}
	for _, s := range choice.Skipped {
		if inRun(s.Number) || told[s.Number] {
			continue // it is shown already
		}
		t.Passed = append(t.Passed, Item{s.Number, s.Title, o.why(s)})
	}
	if n := choice.Next; n.Number != 0 {
		t.Next = fmt.Sprintf("%s is next: %s\n%s", upper(n.String()), n.titled(), o.when(choice))
	}
	return t
}

func startNow(number int) string { return fmt.Sprintf("To start it now, run: cook run %d", number) }

// hold says why no start of the schedule takes any work, or nothing. ByHand says that
// cook run would.
func (o Overview) hold() (why string, byHand bool) {
	s := o.schedule
	paused := o.timed && s.Starts > 0 && !s.On
	after := func(what string) string {
		if paused {
			return what + " The job is paused too, so then run cook resume."
		}
		return what
	}
	switch {
	case o.updating:
		return after("It waits until cook update has ended."), false
	case o.Lacks:
		return after("It waits until cook has what is missing."), false
	case o.broken.Cause != "":
		return after("It waits until the job isn't broken any more."), false
	case o.fails:
		return after("It waits until what is wrong on GitHub is fixed."), false
	case len(o.finished) > 0:
		return after("It waits until the finished work is pushed or dropped."), false
	case !o.timed:
		return "Its next start isn't known.", true
	case paused:
		return "The job is paused, so run cook resume.", true
	case o.going.Shift && !o.going.Rehearsal: // which looks at it later
		return "", true
	case !s.SetUp && len(o.job.Schedule) > 0:
		return "The start times aren't set up, so run cook apply.", true
	case s.Starts == 0:
		return "The schedule has no start times.", true
	case s.Next.IsZero():
		return "No start time lies ahead.", true
	}
	return "", true
}

// inList says so of a number that waits in a list.
func inList(number int) string {
	return fmt.Sprintf("It waits in a list, so see what comes before it with: cook status %d", number)
}

// holdFor says why a start wouldn't take work whose turn it is, and what to do.
func (o Overview) holdFor(number int) string {
	if o.going.listed(number) {
		return inList(number)
	}
	why, byHand := o.hold()
	if why != "" && byHand {
		why += " " + startNow(number)
	}
	return why
}

// why says why work isn't picked, and what a person can do. Only what a start is going to
// take by itself is to be waited for.
func (o Overview) why(s Skipped) string {
	merge := ""
	if s.Mergeable {
		merge = " You can also merge it without that."
	}
	switch {
	case o.going.Apart.Pull == s.Number:
		return fmt.Sprintf("The shift is running the checks on it merged with %s now.", o.repo.Base) + merge
	case o.going.listed(s.Number):
		return inList(s.Number)
	case s.Wish == "":
		return s.Why
	}
	why, byHand := o.hold()
	if why == "" {
		why = s.Itself
		if s.afterRun && !o.free.IsZero() {
			why = fmt.Sprintf("The start at %s does that by itself. %s", o.free.Local().Format(clockTime), othersHeld)
		}
	}
	switch {
	case why == "":
		return fmt.Sprintf("%s, so wait, or %s now with: cook run %d", s.Why, s.Wish, s.Number)
	case byHand:
		if merge != "" {
			merge = "." + merge
		}
		return fmt.Sprintf("%s. %s To %s now, run: cook run %d", s.Why, why, s.Wish, s.Number) + merge
	}
	return s.Why + ". " + why + merge
}

// when says when the work that is next would start, and why not sooner.
func (o Overview) when(c Choice) string {
	number, s := c.Next.Number, o.schedule
	if why := o.holdFor(number); why != "" {
		return why
	}
	byHand := startNow(number)
	first := ""
	if c.Next.Kind == Build && len(c.untested) > 0 {
		first = fmt.Sprintf(" once the checks ran on pull request %d merged with %s", c.untested[0].number, o.repo.Base)
	}
	switch {
	case o.going.Shift && !o.going.Rehearsal:
		after := "its current run"
		if o.going.Apart.What != "" {
			after = "what it does now"
		}
		return fmt.Sprintf("The shift that is going looks at it after %s. %s", after, byHand)
	case o.held:
		return "The usage limits above hold it back. " + byHand
	}
	at := s.Next
	if !o.free.IsZero() {
		at, byHand = o.free, othersHeld+" "+byHand
	}
	return fmt.Sprintf("The start at %s takes it%s. %s", at.Local().Format(clockTime), first, byHand)
}

// whatToDo is the next step of a person with an issue or pull request that waits.
func (o Overview) whatToDo(w Labelled) string {
	if w.Number == o.broken.Issue && w.Number != 0 {
		return "It says that the job is broken, as above. " + o.tries("It closes by itself once a start works.")
	}
	for _, r := range slices.Backward(o.records) {
		about := r.Number == w.Number && r.FollowUp == w.Pull || w.Pull && r.Link != "" && r.Link == w.Address
		switch {
		case !about || r.End == "" || r.Next == "":
			continue
		case !w.Pull && r.pullIsClosed():
			return fmt.Sprintf("Its pull request is closed, and the issue is still open. To have it built again, add the %s label. Otherwise close it.", o.repo.Labels.Ready)
		case w.Pull && !r.settledIt(): // and by now nothing is left of what it was about
			continue
		}
		return r.Next
	}
	if w.Pull {
		return fmt.Sprintf("Read the pull request, then merge or close it, or comment what is to change and add the %s label.", o.repo.Labels.Ready)
	}
	return fmt.Sprintf("Read its last comments, then add the %s label or close it.", cmp.Or(o.repo.Labels.Ready, "ready"))
}
