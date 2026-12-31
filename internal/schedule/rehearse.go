package schedule

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

// Rehearsal stands in the place of a start time's number when cook rehearse starts the
// service of the start times. No timer has it.
const Rehearsal = "rehearsal"

// CanRehearse returns an error when the units of a job aren't there, or start another
// cook than this one, which may not know what a rehearsal is.
func CanRehearse(ctx context.Context, home, repo, jobName string, out io.Writer) error {
	if err := warnOfLingering(ctx, out); err != nil {
		return err
	}
	name, err := unitName(repo, jobName)
	if err != nil {
		return err
	}
	unlock, err := lock(ctx, home, repo)
	if err != nil {
		return err
	}
	defer unlock()
	have, err := installed(home, repo)
	if err != nil {
		return err
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	want, err := units(program, repo, job.Job{Name: jobName})
	if err != nil {
		return err
	}
	for _, unit := range []string{startPrefix + name + "@.service", shiftPrefix + name + ".service"} {
		switch have[unit] {
		case want[unit]:
		case "":
			return fmt.Errorf("the start times of the job %s aren't set up; run: cook apply", jobName)
		default:
			return fmt.Errorf("the start times of the job %s aren't as this cook sets them up, which is %s; set them up again with: cook apply", jobName, program)
		}
	}
	return nil
}

// StartRehearsal does what a timer of the job does at its time, whether the schedule is
// on or not. It returns once the shift was asked for.
func StartRehearsal(ctx context.Context, repo, jobName string) error {
	name, err := unitName(repo, jobName)
	if err != nil {
		return err
	}
	return manage(ctx, "start", startPrefix+name+"@"+Rehearsal+".service")
}

// IsStarting says whether a start time of a repo came just now, or a shift is going.
func IsStarting(ctx context.Context, repo string) (bool, error) {
	ofRepo, err := prefixOf(repo)
	if err != nil {
		return false, err
	}
	// In this order, because the first starts the second.
	starts, err := isActive(ctx, startPrefix+ofRepo+"*.service")
	if err != nil || starts {
		return starts, err
	}
	return ShiftIsGoing(ctx, repo)
}
