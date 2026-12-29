package schedule

import (
	"context"
	"path"
	"slices"
	"strings"
	"time"
)

// State is what systemd has of the schedule of a repo. It needs no approved copy.
type State struct {
	SetUp  bool     // cook apply made the units
	Jobs   []string // that have units, by name
	Starts int      // times in the schedule
	On     bool
	Next   time.Time // zero when it is off, or when none lies ahead
}

// Look returns the schedule of a repo as it is now, and changes nothing.
func Look(ctx context.Context, home, repo string) (State, error) {
	// First without the lock, which would make the folder of a repo that has no job here.
	if has, err := Has(home, repo); err != nil || !has {
		return State{}, err
	}
	unlock, err := lock(ctx, home, repo)
	if err != nil {
		return State{}, err
	}
	defer unlock()
	have, err := installed(home, repo)
	if err != nil {
		return State{}, err
	}
	var s State
	for name, text := range have {
		switch {
		case strings.HasPrefix(name, targetPrefix):
			s.SetUp = true
			on, err := isEnabled(ctx, name)
			if err != nil {
				return State{}, err
			}
			s.On = s.On || on
		case path.Ext(name) == ".timer":
			s.Starts++
		case strings.HasPrefix(name, shiftPrefix):
			if job, found := jobIn(text); found {
				s.Jobs = append(s.Jobs, job)
			}
		}
	}
	slices.Sort(s.Jobs)
	if s.On && s.Starts > 0 {
		ofRepo, err := prefixOf(repo)
		if err != nil {
			return State{}, err
		}
		if s.Next, err = nextOf(ctx, startPrefix+ofRepo+"*.timer"); err != nil {
			return State{}, err
		}
	}
	return s, nil
}

// jobIn returns the name of the job that the text of a shift's unit is for.
func jobIn(text string) (name string, found bool) {
	for line := range strings.Lines(text) {
		if _, args, ok := strings.CutLast(strings.TrimSpace(line), `" cook shift `); ok {
			_, name, found = strings.Cut(args, " ")
		}
	}
	return name, found
}
