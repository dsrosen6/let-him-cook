package run

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/jobunit"
	"github.com/dsrosen6/let-him-cook/prompt"
	"github.com/dsrosen6/let-him-cook/workspace"
)

const (
	// repairs is how often the builder's session may repair a failure.
	repairs = 2
	// keptEnd is how much of a failed check's output is kept. The builder gets it as
	// a file with the name checkLog.
	keptEnd  = 4 << 20
	checkLog = "check-output.txt"
	// toldEnd is how much of it is in the builder's message.
	toldEnd = 16 << 10
	// shownEnd is how much of it cook prints.
	shownEnd = 1000
)

// checks runs the commands that the approved copy lists for one run.
type checks struct {
	runner Runner
	space  workspace.Workspace // of the builder
	tip    string              // the newest commit of the base branch
	repo   job.Repo
	limit  time.Duration
}

// failure is a check that didn't pass.
type failure struct {
	command string
	how     string // such as "ended with exit code 1"
	output  string // the end of it
	whole   bool   // the output is all of it
	number  int    // whose cook logs has all of it, or 0 when no log is kept
}

// end returns the last bytes of the output.
func (f failure) end(size int) string {
	return strings.ToValidUTF8(f.output[max(0, len(f.output)-size):], "")
}

func (f failure) String() string {
	text := fmt.Sprintf("the check %q %s", job.Printable(f.command), f.how)
	if f.output == "" {
		return text + ", and it printed nothing"
	}
	if f.whole && len(f.output) <= shownEnd {
		return text + "; what it printed:\n" + f.output
	}
	text += "; only the end of what it printed is below. "
	if f.number == 0 {
		text += "The rest wasn't kept, because the checks were only tried again, without a run"
	} else {
		first, _, _ := strings.Cut(f.command, "\n")
		text += fmt.Sprintf("To see all of it, run cook logs %d and look for the line: $ %s", f.number, job.Printable(first))
	}
	return text + "\n" + f.end(shownEnd)
}

// base returns a BrokenError with the cause when the commands fail twice on the base
// branch.
func (c checks) base(ctx context.Context, commands []string, cause Cause) error {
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
	failed, err := c.on(ctx, where, c.tip, commands)
	if err == nil && failed != nil {
		fmt.Fprintf(c.runner.Out, "The check %q %s. Trying once more.\n", job.Printable(failed.command), failed.how)
		failed, err = c.on(ctx, where, c.tip, commands)
	}
	if err != nil {
		return err
	}
	if failed != nil {
		return BrokenError{Cause: cause, Err: fmt.Errorf("the job is broken until the checks pass on %s: at commit %.12s, %v", where, c.tip, failed)}
	}
	if err := os.MkdirAll(filepath.Dir(remembered), 0o700); err != nil {
		return err
	}
	return os.WriteFile(remembered, nil, 0o600)
}

// passPath is a file that exists once the commands passed on that commit. Its
// name also covers what else in the approved copy can change their result.
func (c checks) passPath(commands []string) (string, error) {
	key, err := json.Marshal([]any{c.tip, commands, c.repo.Env, c.repo.Hosts}, json.Deterministic(true))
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
	space.Start, space.Merge = commit, ""
	c.runner.step("Checking %s, for %s at most.", what, c.limit)
	defer func() {
		if deleteErr := c.runner.deleteSpace(ctx, space); deleteErr != nil {
			err = errors.Join(err, fmt.Errorf("deleting the workspace of the checks: %w", deleteErr))
		}
	}()
	if err := space.Make(ctx); err != nil {
		return nil, fmt.Errorf("making a workspace for the checks: %w", err)
	}

	tooLong := fmt.Errorf("took longer than %s, the time in checks_limit for all of them together", c.limit)
	limited, cancel := c.runner.limited(ctx, c.limit, tooLong)
	defer cancel()
	number := c.runner.kept.Number
	for _, command := range commands {
		var out tail
		fmt.Fprintf(c.runner.kept, "$ %s\n", command)
		exit, err := space.Check(limited, []string{"sh", "-c", command}, io.MultiWriter(&out, c.runner.kept))
		switch {
		case err == nil && exit == 0:
		case err == nil:
			return out.failure(number, command, fmt.Sprintf("ended with exit code %d", exit)), nil
		case ctx.Err() != nil:
			return nil, fmt.Errorf("the checks were interrupted: %w", err)
		case context.Cause(limited) == tooLong:
			return out.failure(number, command, tooLong.Error()), nil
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
	// dropped says that a follow-up only replies, and the session committed something
	// all the same.
	dropped bool
}

// neverPassedError is a failure that the builder's session couldn't repair.
type neverPassedError struct{ failure }

func (e neverPassedError) Error() string {
	return "the checks never passed, so nothing was published: " + e.failure.String()
}

// pass returns the work once it passes checks, was reviewed, and passes full_checks.
// The builder's session goes on to repair a failure and to deal with findings. The
// newest work comes back also beside an error.
func (c checks) pass(ctx context.Context, b built, reviews *reviews) (built, error) {
	b, err := c.checked(ctx, b, reviews)
	if err != nil {
		return b, err
	}
	if b, err = reviews.rounds(ctx, b); err != nil {
		return b, err
	}
	failed, err := c.on(ctx, "the work with full_checks", b.work.Commit, c.repo.FullChecks)
	if err != nil || failed == nil {
		return b, err
	}
	fmt.Fprintf(c.runner.Out, "The check %q %s.\n", job.Printable(failed.command), failed.how)
	if err := c.base(ctx, c.repo.FullChecks, FullChecksFail); err != nil {
		return b, err
	}
	// A repair for full_checks can break what checks looks at.
	both := slices.Concat(c.repo.Checks, c.repo.FullChecks)
	before := b.work.Commit
	if b, err = c.repair(ctx, b, failed, both, reviews); err != nil {
		return b, err
	}
	return b, reviews.last(ctx, b, before, both)
}

// checked returns the work once it passes checks.
func (c checks) checked(ctx context.Context, b built, reviews *reviews) (built, error) {
	failed, err := c.on(ctx, "the work", b.work.Commit, c.repo.Checks)
	if err != nil {
		return b, err
	}
	return c.repair(ctx, b, failed, c.repo.Checks, reviews)
}

// repair has the builder's session repair a failure, if there is one, until the
// commands pass or its tries are used up.
func (c checks) repair(ctx context.Context, b built, failed *failure, commands []string, reviews *reviews) (built, error) {
	for try := 1; failed != nil; try++ {
		if try > repairs {
			return b, neverPassed(*failed)
		}
		c.runner.step("The check %q %s. The session gets try %d of %d to repair it.",
			job.Printable(failed.command), failed.how, try, repairs)
		next, err := reviews.build(ctx, b.answer, c.repairTask(*failed))
		if errors.Is(err, workspace.ErrNotStarted) {
			return b, err // the work is still that of the session before
		}
		if b = next; err != nil {
			return b, err
		}
		if failed, err = c.on(ctx, "the repaired work", b.work.Commit, commands); err != nil {
			return b, err
		}
	}
	return b, nil
}

// repairTask is what the builder's session is told about a failed check.
func (c checks) repairTask(f failure) task {
	log := filepath.Join(jobunit.Inside(c.space.Run), checkLog)
	return task{
		message: prompt.ChecksFailed(f.command, f.how, f.end(toldEnd), log, f.whole),
		files:   map[string][]byte{checkLog: []byte(f.output)},
	}
}

// tail holds the end of what is written to it.
type tail struct {
	end []byte
	cut bool // something before it is gone
}

func (t *tail) Write(p []byte) (int, error) {
	t.end = append(t.end, p...)
	// Not each time, because a check can print a lot in small pieces.
	if len(t.end) > 2*keptEnd {
		t.trim()
	}
	return len(p), nil
}

func (t *tail) trim() {
	if len(t.end) > keptEnd {
		t.end, t.cut = bytes.Clone(t.end[len(t.end)-keptEnd:]), true
	}
}

// failure returns the failure of the command that wrote this, in the run of an issue or
// pull request, or in none. Its text is safe in a terminal.
func (t *tail) failure(number int, command, how string) *failure {
	t.trim()
	text := job.Printable(strings.ToValidUTF8(string(bytes.TrimSpace(t.end)), "?"))
	return &failure{command, how, text, !t.cut, number}
}
