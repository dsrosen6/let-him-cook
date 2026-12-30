package run

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/schedule"
)

// Going is what goes on in a repo now.
type Going struct {
	// Runs have a claim. One that a person is still asked about has only its number.
	Runs []Record
	// Lists have a process that takes one run after another, also between two of them.
	Lists []list
	// Shift says that a shift is going, which can be between two runs.
	Shift bool
	// Apart is what that shift does when it is no run.
	Apart Apart
	// Rehearsal says that a rehearsal is going, or about to.
	Rehearsal bool
}

// Any says whether anything goes on.
func (g Going) Any() bool { return g.Shift || g.Rehearsal || len(g.Runs) > 0 || len(g.Lists) > 0 }

// Lines describes each thing that goes on.
func (g Going) Lines() []string {
	var lines []string
	for _, r := range g.Runs {
		switch {
		case r.Run == "":
			lines = append(lines, fmt.Sprintf("a run of %d, which is only being started", r.Number))
		case r.Scheduled:
			lines = append(lines, fmt.Sprintf("the scheduled run of %s, now at: %s", job.Printable(r.work().String()), job.Printable(r.Step)))
		default:
			lines = append(lines, fmt.Sprintf("the run by hand of %s, now at: %s", job.Printable(r.work().String()), job.Printable(r.Step)))
		}
	}
	for _, l := range g.Lists {
		waits := "nothing waits any more"
		if numbers := l.waiting(); len(numbers) > 0 {
			waits = "these still wait: " + strings.Trim(strings.ReplaceAll(fmt.Sprint(numbers), " ", ", "), "[]")
		}
		lines = append(lines, fmt.Sprintf("%s of cook run, in which %s", l, waits))
	}
	if g.Rehearsal {
		lines = append(lines, "a rehearsal, which starts no run")
	} else if g.Shift && !slices.ContainsFunc(g.Runs, func(r Record) bool { return r.Scheduled }) {
		is := "between two runs"
		if g.Apart.What != "" {
			is = g.Apart.What
		}
		lines = append(lines, "the shift of the schedule, which is "+is)
	}
	return lines
}

// listed says whether a number waits in a list that is going.
func (g Going) listed(number int) bool {
	return slices.ContainsFunc(g.Lists, func(l list) bool { return slices.Contains(l.waiting(), number) })
}

// GoingOn returns what goes on in a repo now.
func GoingOn(ctx context.Context, home, repo string) (g Going, err error) {
	// The shift and the lists first, because they can start a run after the runs were
	// looked at.
	if g.Shift, err = schedule.ShiftIsGoing(ctx, repo); err != nil {
		// Without a schedule there may be no systemd to ask either.
		if has, hasErr := schedule.Has(home, repo); has || hasErr != nil {
			return Going{}, errors.Join(err, hasErr)
		}
	}
	if g.Rehearsal, err = rehearsalIsGoing(home, repo); err != nil {
		return Going{}, fmt.Errorf("looking for a rehearsal: %w", err)
	}
	if g.Shift {
		if g.Apart, err = apartOf(home, repo); err != nil {
			return Going{}, fmt.Errorf("looking what the shift does: %w", err)
		}
	}
	if g.Lists, err = goingLists(ctx, home, repo); err != nil {
		return Going{}, fmt.Errorf("looking for lists: %w", err)
	}
	held, err := holders(home, repo)
	if err != nil {
		return Going{}, err
	}
	for number, h := range held {
		if h.Run == "" && g.listed(number) {
			continue // the list looks whether that can have a run
		}
		r := Record{Number: number}
		if h.Run != "" {
			// Of one that is just being started, there may be no record yet.
			if r, err = readRecord(home, repo, h.Run); errors.Is(err, fs.ErrNotExist) {
				r = Record{Number: number}
			} else if err != nil {
				return Going{}, err
			}
		}
		g.Runs = append(g.Runs, r)
	}
	slices.SortFunc(g.Runs, func(a, b Record) int { return a.Number - b.Number })
	return g, nil
}

// holders returns who has a claim, by the number of the issue or pull request.
func holders(home, repo string) (map[int]holder, error) {
	entries, err := os.ReadDir(filepath.Dir(claimPath(home, repo, 0)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	held := map[int]holder{}
	for _, entry := range entries {
		number, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		h, claimed, err := holderOf(home, repo, number)
		if err != nil {
			return nil, err
		}
		if claimed {
			held[number] = h
		}
	}
	return held, nil
}

// AwaitEnd waits until nothing goes on in a repo. The schedule has to be off. With now,
// it ends the runs, as a shutdown would: their work is kept, and their issues and pull
// requests are left as they were. Nothing more of a list is started then.
func AwaitEnd(ctx context.Context, home, repo string, now bool, out io.Writer) error {
	if has, err := schedule.Has(home, repo); err != nil {
		return err
	} else if now && has {
		if err := schedule.EndShift(ctx, repo); err != nil {
			return fmt.Errorf("ending the scheduled run: %w", err)
		}
	}
	told := map[holder]bool{}
	asking := false
	for {
		g, err := GoingOn(ctx, home, repo)
		if err != nil || !g.Any() {
			return err
		}
		if now && g.Rehearsal && g.Shift { // it was about to start before
			if err := schedule.EndShift(ctx, repo); err != nil {
				return fmt.Errorf("ending the rehearsal: %w", err)
			}
		}
		if now {
			// Before the runs, because a list starts its next one when one ends.
			for _, l := range g.Lists {
				if len(l.waiting()) == 0 {
					continue
				}
				if err := (Runner{Home: home, Repo: repo}).changeList(ctx, l.Name, func(l *list) {
					l.giveUp("wasn't started, because the list was ended for a removal")
				}); err != nil {
					return fmt.Errorf("ending %s: %w", l, err)
				}
				fmt.Fprintf(out, "Nothing more of %s is started.\n", l)
			}
		}
		held, err := holders(home, repo)
		if err != nil {
			return err
		}
		for number, h := range held {
			if h.PID == 0 {
				// A list takes a number off those that wait before its claim says which run
				// it has. If a person is asked about it all the same, that is said once the
				// list is over.
				inList := slices.ContainsFunc(g.Lists, func(l list) bool { return l.index(number) >= 0 })
				if h.Run == "" && !asking && !inList {
					asking = true
					fmt.Fprintf(out, "In another terminal, cook run %d may still wait for an answer. Give one there, or press Ctrl-C.\n", number)
				}
				continue
			}
			if now && !told[h] {
				told[h] = true
				if err := end(home, repo, number, h); err != nil {
					return err
				}
			}
		}
		select {
		case <-ctx.Done():
			return errors.New("it was interrupted before all runs had ended")
		case <-time.After(lookAgain):
		}
	}
}

// end asks the process that carries out a run to end it, as a shutdown would.
func end(home, repo string, number int, has holder) error {
	process, err := os.FindProcess(has.PID)
	if err != nil {
		return err
	}
	defer process.Release()
	// Now that it can't be mistaken for a later one with its number: is it still that?
	if now, claimed, err := holderOf(home, repo, number); err != nil || !claimed || now != has {
		return err
	}
	if err := process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("ending the process %d: %w", has.PID, err)
	}
	return nil
}

// Rescue keeps what killed runs made as unfinished work, deletes what else they left, and
// puts the labels right. What of them fails is in OnGitHub. It returns the runs whose work
// can't be fetched. Their workspaces stay until EndInterrupted.
func (r Runner) Rescue(ctx context.Context) (unfetched []string, err error) {
	errStays := errors.New("its workspace stays")
	if err := r.endEach(ctx, func(ctx context.Context, run string) error {
		err := r.endRunOr(ctx, run, func(err error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			fmt.Fprintf(r.Out, "What the interrupted run %s may have made can't be fetched: %v\n", run, err)
			unfetched = append(unfetched, run)
			return errStays
		})
		if errors.Is(err, errStays) {
			return nil
		}
		return err
	}); err != nil {
		return unfetched, err
	}
	if repo, _, err := r.approved(); err == nil {
		r.correctLabels(ctx, repo.Labels, 0)
		r.returnWaiting(ctx, repo.Labels)
	}
	return unfetched, nil
}

// EndInterrupted deletes what killed runs left, also what Rescue couldn't fetch.
func (r Runner) EndInterrupted(ctx context.Context) error { return r.endInterrupted(ctx) }

// OnGitHub returns what only the records of a repo still know about: the issues and pull
// requests that have the in progress label from a run that is over, the pull requests that
// the runner keeps the waiting label off, and the issues that report a broken job.
func OnGitHub(home, repo string) (inProgress, keptOff, reports []int, err error) {
	all, err := records(home, repo, everyRun)
	if err != nil {
		return nil, nil, nil, err
	}
	if keptOff, err = allKeptOff(home, repo); err != nil {
		return nil, nil, nil, err
	}
	for _, r := range all {
		if r.InProgress && !slices.Contains(inProgress, r.Number) {
			inProgress = append(inProgress, r.Number)
		}
	}
	paths, err := filepath.Glob(troublePath(home, repo, "*"))
	if err != nil {
		return nil, nil, nil, err
	}
	for _, path := range paths {
		t, found, err := readTrouble(path)
		if err == nil && found && t.Issue != 0 { // a damaged one names none
			reports = append(reports, t.Issue)
		}
	}
	return inProgress, keptOff, reports, nil
}

// ForgetOthers deletes what is kept for jobs that a repo no longer has, whose units are
// gone. The records, the logs and the work belong to the repo. It returns the issues that
// report such a job as broken.
func ForgetOthers(home, repo string, jobs []job.Job) (reports []int, err error) {
	for _, path := range []string{notePath(home, repo, "*"), endPath(home, repo, "*"), troublePath(home, repo, "*"), rehearsalPath(home, repo, "*")} {
		// The lock files too, which can be there alone.
		files, err := filepath.Glob(path + "*")
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			name := strings.TrimSuffix(strings.TrimSuffix(filepath.Base(file), ".lock"), ".json")
			if slices.ContainsFunc(jobs, func(j job.Job) bool { return j.Name == name }) {
				continue
			}
			if file == troublePath(home, repo, name) {
				if t, _, err := readTrouble(file); err == nil && t.Issue != 0 { // a damaged one names none
					reports = append(reports, t.Issue)
				}
			}
			if err := os.Remove(file); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return reports, err
			}
		}
	}
	return reports, nil
}

// Repos returns the repos that this server keeps something of, in lower case.
func Repos(home string) ([]string, error) {
	folders, err := filepath.Glob(job.StateFolder(home, "*/*"))
	if err != nil {
		return nil, err
	}
	var repos []string
	for _, folder := range folders {
		if info, err := os.Stat(folder); err == nil && info.IsDir() {
			repos = append(repos, filepath.Base(filepath.Dir(folder))+"/"+filepath.Base(folder))
		}
	}
	return repos, nil
}
