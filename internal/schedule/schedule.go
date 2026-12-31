// Package schedule keeps the start times of jobs as timers in the maintainer's own
// systemd.
package schedule

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
)

//go:embed start.timer
var timer string

//go:embed start.service
var startService string

//go:embed shift.service
var shiftService string

//go:embed crash.service
var crashService string

//go:embed schedule.target
var target string

// Folder is where the units are.
func Folder(home string) string { return filepath.Join(home, ".config/systemd/user") }

// The kinds of unit. What follows the prefix names the repo and the job.
const (
	startPrefix  = "let-him-cook-start-"
	shiftPrefix  = "let-him-cook-shift-"
	crashPrefix  = "let-him-cook-crash-"
	targetPrefix = "let-him-cook-schedule-"
)

// targetOf returns the name of the unit that turns the start times of a job on and
// off, together.
func targetOf(name string) string { return targetPrefix + name + ".target" }

// units returns the units of a job by file name, with cook at the given path.
func units(program, repo string, j job.Job) (map[string]string, error) {
	name, err := unitName(repo, j.Name)
	if err != nil {
		return nil, err
	}
	step, shift, crash := startPrefix+name+"@", shiftPrefix+name+".service", crashPrefix+name+"@"
	files := map[string]string{}
	var timers []string
	fill := strings.NewReplacer("{{repo}}", repo, "{{job}}", j.Name, "{{target}}", targetOf(name),
		"{{shift}}", shift, "{{crash}}", crash, "{{cook}}", execPath(program)).Replace
	for i, start := range j.Schedule {
		entry := strconv.Itoa(i + 1)
		timers = append(timers, step+entry+".timer")
		files[step+entry+".timer"] = strings.NewReplacer("{{entry}}", entry, "{{at}}", start.At).Replace(fill(timer))
	}
	files[step+".service"] = fill(startService)
	files[shift] = fill(shiftService)
	files[crash+".service"] = fill(crashService)
	files[targetOf(name)] = strings.ReplaceAll(fill(target), "{{timers}}", strings.Join(timers, " "))
	if longest := crash + Rehearsal + ".service"; len(longest) > jobunit.MaxUnitName {
		return nil, fmt.Errorf("the unit's name %s is longer than systemd allows; use a shorter name for the job", longest)
	}
	return files, nil
}

// unitName names a job in a unit's name. No other job of any repo has the same.
func unitName(repo, jobName string) (string, error) {
	// GitHub ignores case in names, so two spellings are one repo.
	owner, name, _ := strings.Cut(strings.ToLower(repo), "/")
	return jobunit.JoinName(owner, name, jobName)
}

// prefixOf is what the names of all jobs of a repo start with in a unit's name, and
// those of no other repo.
func prefixOf(repo string) (string, error) {
	owner, name, _ := strings.Cut(strings.ToLower(repo), "/")
	ofRepo, err := jobunit.JoinName(owner, name)
	return ofRepo + "-", err
}

// execPath writes the path of cook for ExecStart=, which then names the process cook
// whatever its file is called.
func execPath(program string) string {
	return `"@` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%").Replace(program) + `" cook`
}

// SetUp writes the timers of a repo's jobs, and removes those that the jobs no longer
// have. A schedule that is off stays off, and one that is on follows the new times.
func SetUp(ctx context.Context, home, repo string, jobs []job.Job, out io.Writer) error {
	// First, because without lingering there may be no systemd to talk to.
	if err := warnOfLingering(ctx, out); err != nil {
		return err
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	want, targets := map[string]string{}, map[string]string{} // targets by job
	for _, j := range jobs {
		files, err := units(program, repo, j)
		if err != nil {
			return err
		}
		maps.Copy(want, files)
		name, err := unitName(repo, j.Name)
		if err != nil {
			return err
		}
		targets[j.Name] = targetOf(name)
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

	var on []string
	for _, target := range targets {
		if _, found := have[target]; !found {
			continue
		}
		// An error is no reason to stop, because without lingering systemd may be gone.
		if enabled, err := isEnabled(ctx, target); err == nil && enabled {
			on = append(on, target)
		}
	}
	if !maps.Equal(have, want) {
		// From here on, Ctrl-C would leave a schedule off that was on.
		ctx := context.WithoutCancel(ctx)
		// Disabled and not only stopped, because then systemd forgets when the timers were
		// started before. It counts from there, and would make up at once for a new start
		// time that has passed since.
		if err := systemctl(ctx, "disable", on...); err != nil {
			return err
		}
		if err := errors.Join(replace(ctx, home, have, want), systemctl(ctx, "enable", on...)); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(targets)) {
		state := "off, so nothing starts by itself. Turn it on with: cook resume"
		if slices.Contains(on, targets[name]) {
			state = "on."
		}
		fmt.Fprintf(out, "The schedule of the job %s is %s\n", name, state)
	}
	return nil
}

// replace puts the wanted units in the place of those that are there.
func replace(ctx context.Context, home string, have, want map[string]string) error {
	var gone []string
	for name := range have {
		// A shift that is going ends by itself.
		if _, wanted := want[name]; !wanted && !strings.HasSuffix(name, ".service") {
			gone = append(gone, name)
		}
	}
	if err := systemctl(ctx, "disable", gone...); err != nil {
		return err
	}
	for name := range have {
		if _, wanted := want[name]; !wanted {
			if err := os.Remove(filepath.Join(Folder(home), name)); err != nil {
				return err
			}
		}
	}
	for name, text := range want {
		if have[name] != text {
			if err := job.Keep(filepath.Join(Folder(home), name), []byte(text)); err != nil {
				return err
			}
		}
	}
	return manage(ctx, "daemon-reload")
}

// installed returns the units that a repo has, by file name.
func installed(home, repo string) (map[string]string, error) {
	files := map[string]string{}
	entries, err := os.ReadDir(Folder(home))
	if errors.Is(err, fs.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	ofRepo, err := prefixOf(repo)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		if !slices.ContainsFunc(prefixes(), func(prefix string) bool {
			return strings.HasPrefix(entry.Name(), prefix+ofRepo)
		}) || !entry.Type().IsRegular() {
			continue
		}
		text, err := os.ReadFile(filepath.Join(Folder(home), entry.Name()))
		if err != nil {
			return nil, err
		}
		files[entry.Name()] = string(text)
	}
	return files, nil
}

// warnOfLingering says how to turn lingering on for this account, if it is off.
func warnOfLingering(ctx context.Context, out io.Writer) error {
	command, err := LingeringOff(ctx)
	if err != nil {
		return err
	}
	if command != "" {
		fmt.Fprintf(out, "%s Turn it on with: %s\n", NoLingering, command)
	}
	return nil
}

// NoLingering says what it means that lingering is off.
const NoLingering = "Lingering is off for this account, so nothing would start while nobody is logged in."

// LingeringOff returns the command that turns lingering on for this account, or nothing
// when it is on.
func LingeringOff(ctx context.Context) (command string, err error) {
	account, err := user.Current()
	if err != nil {
		return "", fmt.Errorf("looking for the name of this account: %w", err)
	}
	if lingers, err := lingering(ctx, account.Uid); err != nil || lingers {
		return "", err
	}
	return "loginctl enable-linger " + account.Username, nil
}

// lingering says whether this account's own systemd runs while nobody is logged in.
func lingering(ctx context.Context, account string) (bool, error) {
	said, err := exec.CommandContext(ctx, "loginctl", "show-user", "--property=Linger", "--value", account).Output()
	if _, ok := errors.AsType[*exec.ExitError](err); ok && ctx.Err() == nil {
		return false, nil // it doesn't know an account that is neither logged in nor lingering
	}
	if err != nil {
		return false, fmt.Errorf("asking whether lingering is on: %w", err)
	}
	return strings.TrimSpace(string(said)) == "yes", nil
}

// systemctl enables and starts the units, or disables and stops them.
func systemctl(ctx context.Context, verb string, units ...string) error {
	if len(units) == 0 {
		return nil
	}
	return manage(ctx, append([]string{verb, "--now"}, units...)...)
}

// manage has the maintainer's own systemd do something.
func manage(ctx context.Context, args ...string) error {
	said, err := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("systemctl --user %s: %w: %s", args[0], err, strings.TrimSpace(string(said)))
	}
	return nil
}
