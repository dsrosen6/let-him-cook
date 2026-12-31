package schedule

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

// lock keeps every other cook from changing the schedule of a repo, or from looking
// while cook apply has it off for a moment.
func lock(ctx context.Context, home, repo string) (unlock func(), err error) {
	return job.Lock(ctx, filepath.Join(job.StateFolder(home, repo), "schedule.lock"))
}

// IsOn says whether the start times of a job set anything off. systemd keeps that
// across a reboot.
func IsOn(ctx context.Context, home, repo, jobName string) (bool, error) {
	name, err := unitName(repo, jobName)
	if err != nil {
		return false, err
	}
	unlock, err := lock(ctx, home, repo)
	if err != nil {
		return false, err
	}
	defer unlock()
	return isEnabled(ctx, targetOf(name))
}

// TurnOn has the start times of a job set off shifts from now on, and returns the next
// one. It is zero when none lies ahead.
func TurnOn(ctx context.Context, home, repo, jobName string, out io.Writer) (next time.Time, err error) {
	if err := warnOfLingering(ctx, out); err != nil {
		return time.Time{}, err
	}
	name, err := unitName(repo, jobName)
	if err != nil {
		return time.Time{}, err
	}
	unlock, err := lock(ctx, home, repo)
	if err != nil {
		return time.Time{}, err
	}
	defer unlock()
	have, err := installed(home, repo)
	if err != nil {
		return time.Time{}, err
	}
	if _, found := have[targetOf(name)]; !found {
		return time.Time{}, fmt.Errorf("the start times of the job %s aren't set up; run: cook apply", jobName)
	}
	if err := systemctl(ctx, "enable", targetOf(name)); err != nil {
		return time.Time{}, err
	}
	fmt.Fprintf(out, "The schedule of the job %s is on.\n", jobName)
	return nextOf(ctx, startPrefix+name+"@*.timer")
}

// TurnOff keeps the start times of all jobs of a repo from setting anything off, until
// TurnOn. It needs no approved copy, and leaves a shift that is going alone.
func TurnOff(ctx context.Context, home, repo string) error {
	unlock, err := lock(ctx, home, repo)
	if err != nil {
		return err
	}
	defer unlock()
	have, err := installed(home, repo)
	if err != nil {
		return err
	}
	var targets []string
	for name := range have {
		if strings.HasPrefix(name, targetPrefix) {
			targets = append(targets, name)
		}
	}
	if len(have) == 0 {
		return fmt.Errorf("%s has no schedule on this server, so nothing starts by itself", repo)
	}
	slices.Sort(targets)
	return systemctl(ctx, "disable", targets...)
}

// EndShift ends the shift of a repo with its run, and waits until it has ended. It does
// nothing when none is going. The schedule has to be off.
func EndShift(ctx context.Context, repo string) error {
	ofRepo, err := prefixOf(repo)
	if err != nil {
		return err
	}
	// First what a start time set off just before. Its start of the shift would cancel
	// the stop.
	if err := manage(ctx, "stop", startPrefix+ofRepo+"*.service"); err != nil {
		return err
	}
	return manage(ctx, "stop", shiftPrefix+ofRepo+"*.service")
}

// ShiftIsGoing says whether a shift of a repo is going.
func ShiftIsGoing(ctx context.Context, repo string) (bool, error) {
	ofRepo, err := prefixOf(repo)
	if err != nil {
		return false, err
	}
	// A pattern, because cook apply can have removed the job since its shift started.
	return isActive(ctx, shiftPrefix+ofRepo+"*.service")
}

// isActive says whether one of the units with such a name is, or is about to be.
func isActive(ctx context.Context, units string) (bool, error) {
	said, err := ask(ctx, "is-active", units)
	return slices.ContainsFunc(strings.Fields(said), func(state string) bool {
		return state != "inactive" && state != "failed"
	}), err
}

func isEnabled(ctx context.Context, unit string) (bool, error) {
	said, err := ask(ctx, "is-enabled", unit)
	return said == "enabled", err
}

// ask returns what systemctl says about units. Its exit code is also about their state,
// so it failed only if it complains.
func ask(ctx context.Context, verb, units string) (string, error) {
	said, err := exec.CommandContext(ctx, "systemctl", "--user", verb, units).Output()
	if failed, ok := errors.AsType[*exec.ExitError](err); ok && ctx.Err() == nil {
		err = nil
		if problem := strings.TrimSpace(string(failed.Stderr)); problem != "" && len(said) == 0 {
			err = errors.New(problem)
		}
	}
	if err != nil {
		return "", fmt.Errorf("systemctl --user %s: %w", verb, err)
	}
	return strings.TrimSpace(string(said)), nil
}

// nextOf returns when the first of the timers elapses.
func nextOf(ctx context.Context, timers string) (time.Time, error) {
	said, err := exec.CommandContext(ctx, "systemctl", "--user", "list-timers", "--output=json", timers).Output()
	if err != nil {
		return time.Time{}, fmt.Errorf("asking systemd for the next start: %w", err)
	}
	var list []struct {
		Next *int64 `json:"next"` // in microseconds
	}
	if err := json.Unmarshal(said, &list); err != nil {
		return time.Time{}, fmt.Errorf("reading systemd's list of timers: %w", err)
	}
	var next time.Time
	for _, timer := range list {
		if timer.Next == nil || *timer.Next <= 0 {
			continue // it never elapses again
		}
		if at := time.UnixMicro(*timer.Next); next.IsZero() || at.Before(next) {
			next = at
		}
	}
	return next, nil
}
