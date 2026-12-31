package run

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

// maxLog bounds what the sessions and checks of one run can put on the maintainer's
// disk by printing it.
const maxLog = 256 << 20

// End is how a run ended.
type End string

const (
	EndOpened      End = "opened"      // its pull request
	EndAnswered    End = "answered"    // the comments on its pull request
	EndHandedOver  End = "handed over" // the issue or pull request says why
	EndCancelled   End = "cancelled"   // through the issue or pull request
	EndStopped     End = "stopped"     // with cook stop
	EndInterrupted End = "interrupted" // such as by a shutdown
	EndFailed      End = "failed"      // for a reason that isn't in the issue or the work
	EndKilled      End = "killed"      // it never said how it ended
	// EndWaits is the end of one whose work is finished and couldn't be published yet.
	EndWaits End = "waits to be pushed"
	// EndLimit is the end at a usage limit of Claude, which isn't a try.
	EndLimit End = "usage limit"
)

// Record is the short record of a run, which stays until the job is removed. Any
// version of this program may read it. So fields are only ever added, never renamed
// or given another meaning, and a reader ignores what it doesn't know.
type Record struct {
	Run       string    `json:"run"`    // such as 12-20261227T120000Z
	Number    int       `json:"number"` // of the issue, or of the pull request in a follow-up
	Title     string    `json:"title"`
	Scheduled bool      `json:"scheduled"` // and not started by hand
	Started   time.Time `json:"started"`
	Step      string    `json:"step"` // the last one
	StepSince time.Time `json:"step_since"`
	Ended     time.Time `json:"ended,omitzero"`
	End       End       `json:"end,omitzero"`  // empty while it goes on
	Said      string    `json:"said,omitzero"` // the error that it ended with
	Next      string    `json:"next,omitzero"` // what a person can do
	Link      string    `json:"link,omitzero"` // to the pull request
	Reviewed  bool      `json:"reviewed"`      // the work in the pull request that it opened
	// Cause is there when the run ended for a reason that keeps any other run from
	// working too.
	Cause Cause `json:"cause,omitzero"`
	// InProgress says that the issue may still have the in progress label from this
	// run, and WasWaiting that the waiting mark has to go back on when that comes off. On a
	// pull request, the ready mark decides that.
	InProgress bool `json:"in_progress"`
	WasWaiting bool `json:"was_waiting"`
	// Once the pull request closed, these say that its branch and its issue were dealt
	// with, so that what a person does with either after that stays.
	BranchSettled bool `json:"branch_settled,omitzero"`
	IssueSettled  bool `json:"issue_settled,omitzero"`
	// FollowUp says that the run continues a pull request. The assignees are those that
	// it had when a person started the run all the same.
	FollowUp  bool     `json:"follow_up,omitzero"`
	Assignees []string `json:"assignees,omitzero"`
	// Continues is the address of that pull request, however the run ended. Link is there
	// only when it worked out.
	Continues string `json:"continues,omitzero"`
	// ReadyAt is when a person last added the ready label to that pull request, as far as
	// the run has seen. One that was added since stays when the run ends.
	ReadyAt time.Time `json:"ready_at,omitzero"`
	// OnlyConflict says that such a run resolves a conflict and answers no comment.
	OnlyConflict bool `json:"only_conflict,omitzero"`
	// FailedMerge says that git sees no conflict there, and that the run is about the
	// checks on the merge.
	FailedMerge bool `json:"failed_merge,omitzero"`
	// Skipped are the steps that the repo's docs ask for and that the finished work went
	// without. It is nil when the run finished no commit, or an older version wrote this.
	Skipped []string `json:"skipped,omitzero"`
}

// Outcome says how the run ended, in words that go on after "It".
func (r Record) Outcome() string {
	switch {
	case r.End == EndHandedOver && r.FollowUp:
		return "ended without a push, and a comment on the pull request says why"
	case r.End == EndAnswered && r.OnlyConflict && r.FailedMerge:
		return "repaired the merge of the pull request with the base branch"
	case r.End == EndAnswered && r.OnlyConflict:
		return "resolved the conflict of the pull request"
	}
	outcome, known := map[End]string{
		EndOpened:      "opened a pull request",
		EndAnswered:    "answered the comments on the pull request",
		EndHandedOver:  "ended without a pull request, and the issue says why",
		EndCancelled:   "was cancelled",
		EndStopped:     "was stopped",
		EndInterrupted: "was interrupted",
		EndFailed:      "failed",
		EndKilled:      "was killed",
		EndWaits:       "finished its work, and not all of that is on GitHub yet",
		EndLimit:       "ended at a usage limit of Claude",
	}[r.End]
	if !known { // one that a later version wrote
		return "ended: " + string(r.End)
	}
	return outcome
}

// settledIt says whether the run ended in a way that leaves the next step to a person.
// After any other end, the schedule takes the same work again.
func (r Record) settledIt() bool {
	return !slices.Contains([]End{"", EndInterrupted, EndFailed, EndKilled, EndWaits, EndLimit}, r.End)
}

// IsLeft says whether the run ended without settling anything.
func (r Record) IsLeft() bool { return r.End != "" && !r.settledIt() }

// pullIsClosed says whether the pull request that the run opened was closed, as far as a
// start has seen.
func (r Record) pullIsClosed() bool { return r.Link != "" && r.IssueSettled }

// ToDo is what a person can do about the run now.
func (r Record) ToDo() string {
	if r.pullIsClosed() {
		return "Nothing, because its pull request is closed."
	}
	return r.Next
}

// work is what the run is about.
func (r Record) work() Work {
	if r.FollowUp {
		return Work{Kind: FollowUp, Number: r.Number, Title: r.Title}
	}
	return Work{Kind: Build, Number: r.Number, Title: r.Title}
}

// mergeRepaired is what a follow-up is for when the checks fail on the merge.
const mergeRepaired = "its merge with the base branch repaired"

// wish is what a follow-up is for.
func (r Record) wish() string {
	if r.OnlyConflict && r.FailedMerge {
		return mergeRepaired
	}
	if r.OnlyConflict {
		return "its conflict resolved"
	}
	return "its comments answered"
}

// kind is what the number belongs to.
func (r Record) kind() string {
	if r.FollowUp {
		return "pull request"
	}
	return "issue"
}

func recordsFolder(home, repo string) string {
	return filepath.Join(job.StateFolder(home, repo), "records")
}

func recordPath(home, repo, run string) string {
	return filepath.Join(recordsFolder(home, repo), run+".json")
}

func logFolder(home, repo, run string) string {
	return filepath.Join(job.StateFolder(home, repo), "logs", run)
}

// LogPath is the full log of a run: what it said, what its sessions were asked and
// did, and what its checks printed.
func LogPath(home, repo, run string) string {
	return filepath.Join(logFolder(home, repo, run), "full")
}

// progressPath has only what the run said, for whoever follows it.
func progressPath(home, repo, run string) string {
	return filepath.Join(logFolder(home, repo, run), "progress")
}

func (r Record) save(home, repo string) error {
	text, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return job.Keep(recordPath(home, repo, r.Run), text)
}

func readRecord(home, repo, run string) (Record, error) {
	path := recordPath(home, repo, run)
	text, err := os.ReadFile(path)
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err := json.Unmarshal(text, &r); err != nil {
		return Record{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return r, nil
}

// records returns those that are wanted, oldest first.
func records(home, repo string, want func(number int) bool) ([]Record, error) {
	entries, err := os.ReadDir(recordsFolder(home, repo))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Record
	for _, entry := range entries {
		run, isRecord := strings.CutSuffix(entry.Name(), ".json")
		before, _, _ := strings.Cut(run, "-")
		number, err := strconv.Atoi(before)
		if !isRecord || err != nil || !want(number) {
			continue
		}
		r, err := readRecord(home, repo, run)
		if err != nil {
			return nil, err
		}
		all = append(all, r)
	}
	slices.SortStableFunc(all, func(a, b Record) int { return a.Started.Compare(b.Started) })
	return all, nil
}

// Runs returns the runs of an issue or pull request, oldest first. Only one that is
// going has no End.
func Runs(home, repo string, number int) ([]Record, error) {
	return runsOf(home, repo, func(n int) bool { return n == number })
}

// runsOf returns the runs that are wanted, oldest first. Only one that is going has no
// End.
func runsOf(home, repo string, want func(number int) bool) ([]Record, error) {
	all, err := records(home, repo, want)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].End != "" {
			continue
		}
		h, claimed, err := holderOf(home, repo, all[i].Number)
		if err != nil {
			return nil, err
		}
		if claimed && h.Run == all[i].Run {
			continue
		}
		// It may have ended since its record was read.
		if all[i], err = readRecord(home, repo, all[i].Run); err != nil {
			return nil, err
		}
		if all[i].End == "" {
			all[i].killed()
		}
	}
	return all, nil
}

// killed says how a run ended that couldn't do so itself.
func (r *Record) killed() {
	r.End = EndKilled
	r.Said = "The run ended without a word. It was killed, or the server went off. Its last step was: " + r.Step
	r.Next = fmt.Sprintf("Start it again with: cook run %d", r.Number)
	if r.Scheduled {
		r.Next = fmt.Sprintf("The next start takes it again. To have that before, start it again with: cook run %d", r.Number)
	}
}

// newRun completes the record of a run that starts now, and makes its empty logs. Its
// name also keeps apart the branches that the runs of one issue push.
func (r Runner) newRun(record Record) (Record, error) {
	r.notHeld() // some work starts
	now := r.Clock.Now().UTC()
	record.Scheduled, record.Started, record.StepSince = r.Scheduled, now, now
	record.Step = fmt.Sprintf("Reading the %s.", record.kind())
	for at := now; ; at = at.Add(time.Second) {
		record.Run = fmt.Sprintf("%d-%s", record.Number, at.Format(runTime))
		folder := logFolder(r.Home, r.Repo, record.Run)
		if err := os.MkdirAll(filepath.Dir(folder), 0o700); err != nil {
			return Record{}, err
		}
		err := os.Mkdir(folder, 0o700)
		if errors.Is(err, fs.ErrExist) {
			continue // two runs in one second
		}
		if err != nil {
			return Record{}, err
		}
		break
	}
	for _, path := range []string{LogPath(r.Home, r.Repo, record.Run), progressPath(r.Home, r.Repo, record.Run)} {
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			return Record{}, err
		}
	}
	return record, record.save(r.Home, r.Repo)
}

// keeping writes down what a run does while it goes on.
type keeping struct {
	Record
	log, progress *os.File
	left          int // of maxLog
	checks        int // that started
	// handed says that the issue or pull request was handed over, or that it was tried.
	handed bool
	// In a follow-up, head is where the branch ended when the run read it, and ids are
	// the comments, the reviews and the conflict that the run is about.
	head  string
	ids   []string
	base  string // the base branch
	ready string // the name of that label
	// testing says that the run is only about a merge that the checks still have to run
	// on, and gaveUp that an earlier run gave up on that merge.
	testing, gaveUp bool
	// pushed says that its commits are on the pull request.
	pushed bool
	// leftover says that a workspace of the run couldn't be deleted.
	leftover bool
	// rehearses says that this is a rehearsal, which tries also what worked before.
	rehearses bool
	// titleCounts says that nobody without write access can have written the title of the
	// issue, or of the pull request in a follow-up.
	titleCounts bool
}

// keep opens the logs of a run that newRun made.
func (r Runner) keep(run string) (*keeping, error) {
	record, err := readRecord(r.Home, r.Repo, run)
	if err != nil {
		return nil, err
	}
	open := func(path string) (*os.File, error) { return os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) }
	log, err := open(LogPath(r.Home, r.Repo, run))
	if err != nil {
		return nil, err
	}
	progress, err := open(progressPath(r.Home, r.Repo, run))
	if err != nil {
		log.Close()
		return nil, err
	}
	return &keeping{Record: record, log: log, progress: progress, left: maxLog}, nil
}

// handedOver notes what the ready label on the pull request says when the run reads it.
func (k *keeping) handedOver(h handover) {
	if k.ReadyAt = (time.Time{}); h.counts {
		k.ReadyAt = h.at
	}
}

func (k *keeping) close() {
	k.log.Close()
	k.progress.Close()
}

// Write adds what a session or a check printed to the full log. A log that can't be
// written fails no run.
func (k *keeping) Write(p []byte) (int, error) {
	if k.left > 0 {
		_, _ = k.log.Write(p[:min(len(p), k.left)])
		if k.left -= len(p); k.left <= 0 {
			fmt.Fprintf(k.log, "\nWhat sessions and checks print after this is left out, because it is more than %d MiB.\n", maxLog>>20)
		}
	}
	return len(p), nil
}

// check notes in the full log that a check starts, under a name that no other one has,
// because the same command can run many times. A log that is full gets the name too.
func (k *keeping) check(command string) (name string) {
	k.checks++
	name = fmt.Sprintf("check %d of %s", k.checks, k.Run)
	fmt.Fprintf(k.log, "=== %s ===\n$ %s\n", name, command)
	return name
}

// rest says where all is that the check with this name printed, which was the last.
func (k *keeping) rest(name string) string {
	switch {
	case k.Number == 0:
		return "The rest wasn't kept, because this was no run, so it has no log"
	case k.left <= 0:
		return fmt.Sprintf("The log of the run is full, so not all of it was kept. To see what was, run cook logs %d and look for: %s", k.Number, name)
	}
	return fmt.Sprintf("To see all of it, run cook logs %d and look for: %s", k.Number, name)
}

// step says what the run does next, also in its record.
func (r Runner) step(format string, args ...any) {
	text := fmt.Sprintf(format, args...)
	fmt.Fprintln(r.Out, text)
	r.kept.Step, r.kept.StepSince = text, r.Clock.Now().UTC()
	r.save()
}

// save writes the record. A run doesn't fail over it. What tries a broken job again or
// reads the usage is no run, and has none.
func (r Runner) save() {
	if r.kept.Number == 0 {
		return
	}
	if err := r.kept.Record.save(r.Home, r.Repo); err != nil {
		fmt.Fprintf(r.Out, "The record of this run couldn't be written: %v\n", err)
	}
}

// settled notes that the issue now has the marks that it should have, but for the in
// progress label. The next is what a person can do.
func (r Runner) settled(next string) {
	r.kept.handed, r.kept.WasWaiting, r.kept.Next = true, false, next
	r.save()
}

var _ io.Writer = (*keeping)(nil)
