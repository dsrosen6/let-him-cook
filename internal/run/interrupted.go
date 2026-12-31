package run

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
	"golang.org/x/sys/unix"
)

// programsFolder is in the folder of a run for as long as the run may have a workspace or
// a job unit. One that is left behind without its lock is that of an interrupted run.
const programsFolder = "programs"

// againName starts the name of what tries a broken job again, reads the usage or
// rehearses, which is no run.
const againName = "again-"

// begin locks the folder of a run and puts the run's own programs there. Call end once
// its workspaces are deleted.
func (r Runner) begin(folder string) (programs string, end func(), err error) {
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return "", nil, fmt.Errorf("making the run's own folder: %w", err)
	}
	// First, because programs without a lock are those of an interrupted run.
	unlock, err := lockRun(folder)
	if err != nil {
		return "", nil, fmt.Errorf("locking the run's own folder: %w", err)
	}
	programs = filepath.Join(folder, programsFolder)
	end = func() {
		if !r.kept.leftover { // otherwise the next start deletes the rest
			os.RemoveAll(programs)
			os.Remove(folder) // which fails when it holds the work
		}
		unlock()
	}
	if err := jobunit.KeepPrograms(programs, r.Claude); err != nil {
		end()
		return "", nil, fmt.Errorf("putting the programs into the run's own folder: %w", err)
	}
	return programs, end, nil
}

// deleteSpace deletes a workspace of the run that is going, also when that was cancelled.
func (r Runner) deleteSpace(ctx context.Context, space workspace.Workspace) error {
	err := space.Delete(context.WithoutCancel(ctx))
	if err != nil {
		r.kept.leftover = true
	}
	return err
}

// endInterrupted ends what runs that were killed, or that couldn't clean up after
// themselves, left on the server: job units, workspaces, programs and git's lock files.
// What fails is tried again at the next start.
func (r Runner) endInterrupted(ctx context.Context) error {
	return r.endEach(ctx, r.endRun)
}

func (r Runner) endEach(ctx context.Context, end func(ctx context.Context, run string) error) error {
	entries, err := os.ReadDir(runsFolder(r.Home, r.Repo))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	unlock, err := workspace.LockClone(ctx, r.clone())
	if err != nil {
		return err
	}
	err = workspace.DropStaleLocks(r.clone())
	unlock()
	if err != nil {
		return fmt.Errorf("deleting git's old lock files: %w", err)
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := end(ctx, entry.Name()); err != nil {
			// The others would most likely fail the same way, and each takes a while.
			return fmt.Errorf("deleting what the interrupted run %s left behind: %w", entry.Name(), err)
		}
	}
	return nil
}

func (r Runner) endRun(ctx context.Context, run string) error {
	return r.endRunOr(ctx, run, func(err error) error {
		// Without a repo in the workspace there is nothing to fetch, and a bundle from
		// before stays.
		fmt.Fprintf(r.Out, "The interrupted run %s left no work that can be fetched: %v\n", run, err)
		return nil
	})
}

// endRunOr has unfetched decide about a run whose work can't be fetched. If that returns an
// error, the workspace stays.
func (r Runner) endRunOr(ctx context.Context, run string, unfetched func(error) error) error {
	folder := runFolder(r.Home, r.Repo, run)
	programs := filepath.Join(folder, programsFolder)
	if _, err := os.Stat(programs); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	unlock, err := lockRun(folder)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, fs.ErrNotExist) {
		return nil // it is going, or just ended
	}
	if err != nil {
		return err
	}
	defer unlock()
	spaces, err := workspace.Of(ctx, r.clone(), run)
	if err != nil {
		return err
	}
	for _, space := range spaces {
		// The unit belongs to the server, so it goes on without its runner.
		if err := jobunit.Stop(ctx, space.Run); err != nil {
			return err
		}
	}
	for _, space := range spaces {
		space.Folder = folder
		if space.IsOwn() && !strings.HasPrefix(run, againName) && !isFinished(r.Home, r.Repo, run) {
			if work, err := space.Fetch(ctx); err != nil {
				if err := unfetched(err); err != nil {
					return err
				}
			} else if work != (workspace.Work{}) {
				fmt.Fprintf(r.Out, "What the interrupted run %s made is kept in %s\n", run, filepath.Join(folder, workspace.Bundle))
			}
		}
		if err := space.Delete(ctx); err != nil {
			return err
		}
	}
	halves, err := filepath.Glob(filepath.Join(folder, ".work-*"))
	if err != nil {
		return err
	}
	if strings.HasPrefix(run, againName) { // it has no work, only what a stand-in session made
		halves = append(halves, filepath.Join(folder, workspace.Bundle))
		if err := workspace.DropRun(ctx, r.clone(), run); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(programs); err != nil {
		return err
	}
	if err := remove(folder, append(halves, filepath.Join(folder, "start.bundle"))...); err != nil {
		return err
	}
	fmt.Fprintf(r.Out, "Cleaned up after the interrupted run %s.\n", run)
	return nil
}
