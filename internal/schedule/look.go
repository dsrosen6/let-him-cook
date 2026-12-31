package schedule

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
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
			if _, job, found := shiftIn(text); found {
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

// After returns the first time after another at which a start of a schedule comes, as
// systemd has it. It is zero when none does.
func After(ctx context.Context, start string, after time.Time) (time.Time, error) {
	cmd := exec.CommandContext(ctx, "systemd-analyze", "calendar", fmt.Sprintf("--base-time=@%d", after.Unix()), "--", start)
	// The timers go by the time zone of the server, whatever this shell has.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "TZ=") })
	said, err := cmd.Output()
	if err != nil {
		return time.Time{}, fmt.Errorf("asking systemd when %q comes: %w", start, err)
	}
	at, err := elapseIn(string(said))
	if err != nil {
		return time.Time{}, fmt.Errorf("reading when %q comes: %w", start, err)
	}
	return at, nil
}

// elapseIn returns the time in what systemd-analyze calendar prints. A line in UTC follows
// the one in local time, unless the two are the same.
func elapseIn(said string) (time.Time, error) {
	var at string
	for line := range strings.Lines(said) {
		what, value, _ := strings.Cut(strings.TrimSpace(line), ": ")
		if what == "Next elapse" || what == "(in UTC)" {
			at = strings.TrimSpace(value)
		}
	}
	if at == "never" {
		return time.Time{}, nil
	}
	local := strings.LastIndex(at, " ") // before the name of the zone
	if local < 0 {
		return time.Time{}, fmt.Errorf("systemd-analyze names no time: %q", said)
	}
	return time.Parse("Mon 2006-01-02 15:04:05", at[:local])
}

// shiftIn returns the repo and the job that the text of a shift's unit is for.
func shiftIn(text string) (repo, job string, found bool) {
	for line := range strings.Lines(text) {
		if _, args, ok := strings.CutLast(strings.TrimSpace(line), `" cook shift `); ok {
			repo, job, found = strings.Cut(args, " ")
		}
	}
	return repo, job, found
}

// Repos returns the repos that have a shift, spelled as cook apply was told.
func Repos(home string) ([]string, error) {
	paths, err := ofCook(home)
	if err != nil {
		return nil, err
	}
	var repos []string
	for _, path := range paths {
		if !strings.HasPrefix(filepath.Base(path), shiftPrefix) {
			continue
		}
		text, err := os.ReadFile(path)
		if err != nil {
			continue // it is a folder, or a link that leads nowhere
		}
		if repo, _, found := shiftIn(string(text)); found && !slices.Contains(repos, repo) {
			repos = append(repos, repo)
		}
	}
	return repos, nil
}
