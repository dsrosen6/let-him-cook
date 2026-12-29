package run

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/workspace"
	"golang.org/x/sys/unix"
)

const (
	// runTime is how the name of a run's folder writes the time of its start.
	runTime = "20060102T150405Z"
	// published is an empty file in the folder of a run that opened its pull
	// request.
	published = "published"
)

// Unfinished is the work of one run that never reached a pull request.
type Unfinished struct {
	Run     string
	Work    Work // that the run was about, without a title
	Started time.Time
	Bundles []string // where it is
	Waits   bool     // it is finished and still has to be pushed
}

func runsFolder(home, repo string) string { return filepath.Join(job.StateFolder(home, repo), "runs") }

// runFolder holds the programs of a run while it goes on, and the work that it made.
func runFolder(home, repo, run string) string { return filepath.Join(runsFolder(home, repo), run) }

// ListUnfinished returns the unfinished work of a repo, by the name of the run. A
// run that is still going isn't in it, and one that was killed is.
func ListUnfinished(home, repo string) ([]Unfinished, error) {
	runs := runsFolder(home, repo)
	entries, err := os.ReadDir(runs)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var all []Unfinished
	for _, entry := range entries {
		number, started, _ := strings.Cut(entry.Name(), "-")
		of, numberErr := strconv.Atoi(number)
		at, timeErr := time.Parse(runTime, started)
		if numberErr != nil || timeErr != nil {
			continue
		}
		folder := filepath.Join(runs, entry.Name())
		unlock, err := lockRun(folder)
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, fs.ErrNotExist) {
			continue // it is going, or just ended without work
		}
		if err != nil {
			return nil, err
		}
		unlock()
		if _, err := os.Stat(filepath.Join(folder, published)); err == nil {
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		made, err := bundles(folder)
		if err != nil {
			return nil, err
		}
		if len(made) > 0 {
			record, err := readRecord(home, repo, entry.Name())
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			record.Number, record.Title = of, ""
			all = append(all, Unfinished{Run: entry.Name(), Work: record.work(), Started: at, Bundles: made, Waits: isFinished(home, repo, entry.Name())})
		}
	}
	return all, nil
}

// Branches is what the names of the branches start with that get the work in a bundle.
func (u Unfinished) Branches(bundle string) string {
	branches := fmt.Sprintf("unfinished/%d-%s", u.Work.Number, u.Started.Format(runTime))
	if name := filepath.Base(bundle); name != workspace.Bundle {
		branches += "-" + strings.TrimSuffix(name, ".bundle") // such as -first-try
	}
	return branches
}

// String says whose work it is and since when.
func (u Unfinished) String() string {
	what := u.Work.String() // such as issue 12
	waits := ""
	if u.Waits {
		waits = ", finished and waiting to be pushed"
	}
	return fmt.Sprintf("%s, from the run of %s%s", strings.ToUpper(what[:1])+what[1:], u.Started.Local().Format("2006-01-02 15:04:05"), waits)
}

// bundles returns the work in the folder of a run.
func bundles(folder string) ([]string, error) {
	var all []string
	for _, name := range []string{firstTry, droppedFix, workspace.Bundle} {
		bundle := filepath.Join(folder, name)
		if _, err := os.Stat(bundle); err == nil {
			all = append(all, bundle)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	return all, nil
}

// lockRun marks a run as going, until unlock or the end of this process. The error
// is EWOULDBLOCK when it is marked already.
func lockRun(folder string) (unlock func(), err error) {
	file, err := os.Open(folder)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}
