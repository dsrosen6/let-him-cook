package run

import (
	"bytes"
	"context"
	"crypto/sha256"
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

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/workspace"
)

const (
	// repairs is how often the builder's session may repair a failure.
	repairs = 2
	// keptEnd is how much of a failed check's output is kept. The builder gets it
	// in its message, which Linux limits to 128 KiB.
	keptEnd = 16 << 10
	// shownEnd is how much of it cook prints.
	shownEnd = 1000
)

// checks runs the commands that the approved copy lists for one run.
type checks struct {
	runner Runner
	space  workspace.Workspace // of the builder
	repo   job.Repo
	limit  time.Duration
}

// failure is a check that didn't pass.
type failure struct {
	command string
	how     string // such as "ended with exit code 1"
	output  string // the end of it
}

func (f failure) String() string {
	text := fmt.Sprintf("the check %q %s", job.Printable(f.command), f.how)
	if f.output == "" {
		return text + ", and it printed nothing"
	}
	end := strings.ToValidUTF8(f.output[max(0, len(f.output)-shownEnd):], "")
	return text + "; the end of what it printed:\n" + end
}

// base returns an error when the commands fail twice on the commit that the run
// starts from.
func (c checks) base(ctx context.Context, commands []string) error {
	if len(commands) == 0 {
		return nil
	}
	remembered, err := c.passPath(commands)
	if err != nil {
		return err
	}
	if _, err := os.Stat(remembered); err == nil {
		fmt.Fprintf(c.runner.Out, "The checks passed before on this commit of %s.\n", c.repo.Base)
		return nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	where := "the base branch " + c.repo.Base
	failed, err := c.on(ctx, where, c.space.Start, commands)
	if err == nil && failed != nil {
		fmt.Fprintf(c.runner.Out, "The check %q %s. Trying once more.\n", job.Printable(failed.command), failed.how)
		failed, err = c.on(ctx, where, c.space.Start, commands)
	}
	if err != nil {
		return err
	}
	if failed != nil {
		return fmt.Errorf("the job is broken until the checks pass on %s: at commit %.12s, %v", where, c.space.Start, failed)
	}
	if err := os.MkdirAll(filepath.Dir(remembered), 0o700); err != nil {
		return err
	}
	return os.WriteFile(remembered, nil, 0o600)
}

// passPath is a file that exists once the commands passed on the start commit. Its
// name also covers what else in the approved copy can change their result.
func (c checks) passPath(commands []string) (string, error) {
	key, err := json.Marshal([]any{c.space.Start, commands, c.repo.Env, c.repo.Hosts}, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	return filepath.Join(job.StateFolder(c.runner.Home, c.runner.Repo), "passed", fmt.Sprintf("%x", sha256.Sum256(key))), nil
}

// on runs the commands in order on a commit, until one fails. They get a workspace
// of their own, because the builder's can hold changes that are in no commit, and
// settings in its home folder.
func (c checks) on(ctx context.Context, what, commit string, commands []string) (failed *failure, err error) {
	if len(commands) == 0 {
		return nil, nil
	}
	space := c.space
	// One part more than any run's own name has.
	space.Run += "-checks"
	space.Start = commit
	fmt.Fprintf(c.runner.Out, "Checking %s, for %s at most.\n", what, c.limit)
	defer func() {
		if deleteErr := space.Delete(context.WithoutCancel(ctx)); deleteErr != nil {
			err = errors.Join(err, fmt.Errorf("deleting the workspace of the checks: %w", deleteErr))
		}
	}()
	if err := space.Make(ctx); err != nil {
		return nil, fmt.Errorf("making a workspace for the checks: %w", err)
	}

	tooLong := fmt.Errorf("took longer than %s, the time in checks_limit for all of them together", c.limit)
	limited, cancel := c.runner.limited(ctx, c.limit, tooLong)
	defer cancel()
	for _, command := range commands {
		argv := []string{"env"}
		for _, name := range slices.Sorted(maps.Keys(c.repo.Env)) {
			argv = append(argv, name+"="+c.repo.Env[name])
		}
		var out tail
		exit, err := space.Check(limited, append(argv, "sh", "-c", command), &out)
		switch {
		case err == nil && exit == 0:
		case err == nil:
			return &failure{command, fmt.Sprintf("ended with exit code %d", exit), out.String()}, nil
		case ctx.Err() != nil:
			return nil, fmt.Errorf("the checks were interrupted: %w", err)
		case context.Cause(limited) == tooLong:
			return &failure{command, tooLong.Error(), out.String()}, nil
		default:
			return nil, fmt.Errorf("running the check %q: %w", job.Printable(command), err)
		}
	}
	return nil, nil
}

// built is what the builder's session made, as of its last answer.
type built struct {
	answer Answer
	work   workspace.Work
}

// pass returns the work once it passes checks and then full_checks. The builder's
// session goes on to repair a failure. The newest work comes back also beside an
// error.
func (c checks) pass(ctx context.Context, b built, build func(message string) (built, error)) (built, error) {
	failed, err := c.on(ctx, "the work", b.work.Commit, c.repo.Checks)
	if err != nil {
		return b, err
	}
	if b, err = c.repair(ctx, b, failed, c.repo.Checks, build); err != nil {
		return b, err
	}
	if failed, err = c.on(ctx, "the work with full_checks", b.work.Commit, c.repo.FullChecks); err != nil {
		return b, err
	}
	if failed != nil {
		fmt.Fprintf(c.runner.Out, "The check %q %s.\n", job.Printable(failed.command), failed.how)
		if err := c.base(ctx, c.repo.FullChecks); err != nil {
			return b, err
		}
	}
	// A repair for full_checks can break what checks looks at.
	return c.repair(ctx, b, failed, slices.Concat(c.repo.Checks, c.repo.FullChecks), build)
}

// repair has the builder's session repair a failure, if there is one, until the
// commands pass or its tries are used up.
func (c checks) repair(ctx context.Context, b built, failed *failure, commands []string, build func(message string) (built, error)) (built, error) {
	for try := 1; failed != nil; try++ {
		if try > repairs {
			return b, fmt.Errorf("the checks never passed, so no pull request was opened: %v", failed)
		}
		fmt.Fprintf(c.runner.Out, "The check %q %s. The session gets try %d of %d to repair it.\n",
			job.Printable(failed.command), failed.how, try, repairs)
		var err error
		if b, err = build(checkFailed(*failed)); err != nil {
			return b, err
		}
		if failed, err = c.on(ctx, "the repaired work", b.work.Commit, commands); err != nil {
			return b, err
		}
	}
	return b, nil
}

// checkFailed is what the builder's session is told about a failed check.
func checkFailed(f failure) string {
	return fmt.Sprintf("The runner ran the checks on your commits, and this one %s:\n\n    %s\n\n"+
		"Fix the cause, and commit. Then give your whole answer again. It replaces your last one.\n\n"+
		"The end of what the check printed:\n\n%s\n", f.how, f.command, f.output)
}

// tail holds the end of what is written to it.
type tail struct{ end []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.end = append(t.end, p...)
	t.end = bytes.Clone(t.end[max(0, len(t.end)-keptEnd):])
	return len(p), nil
}

// String returns text that fits in an argument and is safe in a terminal.
func (t *tail) String() string {
	return job.Printable(strings.ToValidUTF8(string(bytes.TrimSpace(t.end)), "?"))
}
