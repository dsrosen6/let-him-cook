package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"
	"uuid"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

const (
	// firstTry is the name of the bundle with what a first try made.
	firstTry = "first-try.bundle"

	// A stand-in session takes seconds, and its costs are made up.
	standInTime = 5 * time.Minute
	standInUSD  = 1
)

// builder has a session build an issue or continue a pull request, and go on with it.
type builder struct {
	runner  Runner
	limit   time.Duration // for each time that the session works
	session Session
	retried bool
	replies bool              // it answers comments, so a first answer can come without commits
	base    string            // the base branch
	files   map[string][]byte // for every session
	news    string            // what the next message starts with
}

// task is what the builder's session is asked to do next.
type task struct {
	message string
	files   map[string][]byte // more than those that every session gets
}

// build has the session do a task. When a session crashes, or runs
// out of time or budget, the run gets one more try. A new build then starts
// afresh, and a session that went on does so again, because its earlier work is
// good.
func (b *builder) build(ctx context.Context, t task) (built, error) {
	r, space := b.runner, b.session.Workspace
	b.session.Message, b.news = b.news+t.message, ""
	b.session.Files = maps.Clone(b.files)
	maps.Copy(b.session.Files, t.files)
	made, crashed, err := b.try(ctx)
	if !crashed {
		return made, err
	}
	if b.retried {
		return made, failedTwice(err)
	}
	b.retried = true
	fmt.Fprintf(r.Out, "The first try failed: %v\n", err)
	if !b.session.Continue {
		if made.work != (workspace.Work{}) {
			kept := filepath.Join(space.Folder, firstTry)
			if err := os.Rename(filepath.Join(space.Folder, workspace.Bundle), kept); err != nil {
				return made, fmt.Errorf("keeping what the first try made: %w", err)
			}
			fmt.Fprintf(r.Out, "What it made is kept in %s\n", kept)
		}
		if err := r.remake(ctx, space); err != nil {
			return built{}, err
		}
		if err := startMerge(ctx, space, b.base); err != nil {
			return built{}, err
		}
	}
	r.step("Trying once more.")
	made, crashed, err = b.try(ctx)
	if crashed {
		err = failedTwice(fmt.Errorf("the second try failed too: %w", err))
	}
	return made, err
}

// try has the session work once, and says whether it crashed. One that says that
// it built the issue and left no commit, or no finished merge, has crashed too.
func (b *builder) try(ctx context.Context) (made built, crashed bool, err error) {
	if !b.session.Continue {
		b.session.ID = uuid.New().String()
	}
	answer, work, err := b.runner.session(ctx, b.limit, b.session)
	made = built{answer: answer, work: work}
	if err != nil {
		err = b.runner.explain(ctx, b.session, err)
		return made, ctx.Err() == nil && brokenBy(err).Cause == "", err
	}
	built, merges := answer.Outcome == Built, b.session.Workspace.Merge != ""
	if b.replies && !b.session.Continue && built && work.Commit == "" && work.Unfinished != "" {
		return made, true, errors.New("the session says that it is done, but it never committed its changes")
	}
	if !b.replies && !merges && built && strings.TrimSpace(answer.Title) == "" {
		return made, true, errors.New("the session named no title for the pull request")
	}
	if b.replies && !b.session.Continue && (!built || work.Commit == "" && !merges) {
		made.answer = answer.asReply(b.runner.kept.ready)
		if made.answer.Reply == "" {
			return made, true, errors.New("the session made no commit and answered no comment")
		}
		b.session.Continue = true
		return made, false, nil
	}
	if err := usable(ctx, b.session.Workspace, answer, work); err != nil {
		return made, built && work.Commit == "" || !b.session.Continue && errors.Is(err, errNotMerged), err
	}
	b.session.Continue = true
	return made, false, nil
}

// standIn makes one stand-in session when this server's Claude Code isn't the
// version that last passed one. So an update that breaks the runner is noticed
// before it costs usage or fails an issue.
func (r Runner) standIn(ctx context.Context, s Session) error {
	version, err := r.Sessions.Version(ctx, filepath.Join(s.Workspace.Programs, jobunit.Claude))
	if err != nil {
		return err
	}
	// It belongs to the server and not to the repo.
	record := filepath.Join(r.Home, ".local/state/let-him-cook/claude-version")
	passed, err := os.ReadFile(record)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if string(passed) == version && !r.kept.rehearses {
		return nil
	}

	if r.kept.rehearses {
		r.step("A stand-in session, which spends no usage, tries Claude Code %s.", job.Printable(version))
	} else {
		r.step("Claude Code %s is new here. A stand-in session, which spends no usage, tries it first.", job.Printable(version))
	}
	space := s.Workspace
	s.Workspace.Merge = "" // it has nothing to finish
	s.StandIn, s.USD = true, standInUSD
	s.Message = "This is a stand-in session, so no model reads this."
	_, _, err = (&builder{runner: r, limit: standInTime, session: s}).try(ctx)
	if removeErr := os.Remove(filepath.Join(s.Workspace.Folder, workspace.Bundle)); !errors.Is(removeErr, fs.ErrNotExist) {
		err = errors.Join(err, removeErr)
	}
	switch {
	case err == nil:
	case ctx.Err() != nil, brokenBy(err).Cause != "":
		return err
	default:
		// Without %w, because what a stand-in session answers says nothing about the
		// issue.
		err = fmt.Errorf("cook doesn't work with Claude Code %s, so no real session was started and the issue stays as it is: "+
			"in a stand-in session, %v", job.Printable(version), err)
		if len(passed) > 0 && string(passed) != version {
			err = fmt.Errorf("%w\nTo go back to the last version that worked, run: claude install %s", err, job.Printable(string(passed)))
		}
		return BrokenError{Cause: ClaudeCode, Err: err}
	}
	if err := r.remake(ctx, space); err != nil {
		return err
	}
	return os.WriteFile(record, []byte(version), 0o600)
}

// remake puts the workspace back to the commit that the run starts from.
func (r Runner) remake(ctx context.Context, space workspace.Workspace) error {
	if err := r.deleteSpace(ctx, space); err != nil {
		return fmt.Errorf("deleting the workspace: %w", err)
	}
	if err := space.Make(ctx); err != nil {
		r.kept.leftover = true
		return fmt.Errorf("making the workspace: %w", err)
	}
	return nil
}
