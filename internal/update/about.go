package update

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/install"
	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
)

// The steps that one version of cook has another one take, as cook updating STEP. Their
// names and what they print stay, because the two versions can be far apart.
const (
	stepAbout  = "about"
	stepTest   = "test"
	stepTimers = "timers"
)

// Steps lists them.
func Steps() []string { return []string{stepAbout, stepTest, stepTimers} }

// about is what a version of cook says about itself on this server. Fields are only ever
// added.
type about struct {
	Version  string        `json:"version"`
	Settings []string      `json:"settings"` // that it knows
	Unread   []unread      `json:"unread"`
	Root     install.Parts `json:"root"`
}

// unread is an approved copy that a version can't read.
type unread struct {
	Repo string `json:"repo"`
	Why  string `json:"why"`
}

func aboutThis(ctx context.Context, home, version string) (about, error) {
	a := about{Version: version, Settings: job.Settings()}
	var err error
	if a.Root, err = install.RootParts(ctx); err != nil {
		return about{}, err
	}
	repos, err := run.Repos(home)
	if err != nil {
		return about{}, err
	}
	for _, repo := range repos {
		files, err := job.Approved(home, repo)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			_, err = job.Read(files)
		}
		if err != nil {
			a.Unread = append(a.Unread, unread{repo, err.Error()})
		}
	}
	return a, nil
}

// Step takes one of the steps as this version of cook.
func Step(ctx context.Context, out io.Writer, home, version, name string) error {
	switch name {
	case stepAbout:
		a, err := aboutThis(ctx, home, version)
		if err != nil {
			return err
		}
		return json.MarshalWrite(out, a)
	case stepTest:
		return install.Test(ctx, out, home, jobunit.Systemd{})
	case stepTimers:
		return setUpTimers(ctx, out, home)
	}
	return fmt.Errorf("cook updating has no step %q", name)
}

// setUpTimers writes the timers of every repo the way this version has them.
func setUpTimers(ctx context.Context, out io.Writer, home string) error {
	repos, err := schedule.Repos(home)
	if err != nil {
		return err
	}
	var failed []error
	for _, repo := range repos {
		files, err := job.Approved(home, repo)
		if errors.Is(err, fs.ErrNotExist) {
			continue // a removal stopped partway, and cook status says so
		}
		var approved job.Repo
		if err == nil {
			approved, err = job.Read(files)
		}
		if err == nil {
			err = schedule.SetUp(ctx, home, repo, approved.Jobs, out)
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("%s: %w", repo, err))
		}
	}
	return errors.Join(failed...)
}

// step has the cook at a path take a step.
func step(ctx context.Context, program, name string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, program, "updating", name)
	cmd.Args[0] = "cook"
	var said bytes.Buffer
	cmd.Stdout, cmd.Stderr = out, &said
	// Ctrl-C is for this process, which decides what it ends.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 3 * time.Minute // a job unit can take a while to stop
	err := cmd.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil {
		return nil
	}
	if text := strings.TrimSpace(strings.TrimPrefix(said.String(), "cook: ")); text != "" {
		return errors.New(text)
	}
	return err
}

func aboutProgram(ctx context.Context, program string) (about, error) {
	var said bytes.Buffer
	if err := step(ctx, program, stepAbout, &said); err != nil {
		return about{}, err
	}
	var a about
	if err := json.Unmarshal(said.Bytes(), &a); err != nil {
		return about{}, fmt.Errorf("reading what it says about itself: %w", err)
	}
	return a, nil
}
