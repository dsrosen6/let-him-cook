// Package workspace gives a run its own copy of a repo inside the job unit, and
// brings the work back out as a git bundle. The runner never runs git inside a
// workspace, because the git settings and hooks there belong to the session.
package workspace

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/jobunit"
	"golang.org/x/sys/unix"
)

// Bundle is the name of the kept bundle in a run's folder.
const Bundle = "work.bundle"

// BundleRefs is what the names of the refs in a bundle start with.
const BundleRefs = "refs/let-him-cook/"

// runRefs is what the names of all runs' refs in the runner's clone start with.
const runRefs = "refs/let-him-cook/runs/"

const (
	// maxBundle bounds what one run can put on the maintainer's disk.
	maxBundle = 1 << 30
	// maxHeader bounds the names and commits that a bundle starts with.
	maxHeader = 1 << 20

	fetchTime = 10 * time.Minute
)

// Workspace is the copy of a repo that belongs to one run.
type Workspace struct {
	Run    string // from jobunit.RunName
	Clone  string // the runner's own clone of the repo
	Folder string // where the bundle is kept
	Start  string // the full id of the commit that the run starts from
	// Also is one more commit that Make puts into the copy, if it is set. It need not
	// be in the history of the start.
	Also string
	// Hosts are the internet hosts granted to the run's sessions and checks.
	Hosts []string
	// Env is set for the run's sessions and checks.
	Env map[string]string
	// Programs is the folder from jobunit.KeepPrograms that the units run cook and
	// Claude Code from. Without one, they run this program and no Claude Code.
	Programs string
}

// ErrNotStarted is the error of a session that never began.
var ErrNotStarted = errors.New("no session was started")

// Work is what a run made, as commits in the runner's clone. Either can be empty.
type Work struct {
	// Commit is where the session's own commits end. A session can rewrite
	// history, so it may not descend from the start.
	Commit string
	// Unfinished holds the changes that were in no commit. It must never be
	// published.
	Unfinished string
}

// Make creates the workspace at the start commit.
func (w Workspace) Make(ctx context.Context) error {
	refs := []string{w.ref("start")}
	if _, err := w.git(ctx, "update-ref", w.ref("start"), w.Start); err != nil {
		return err
	}
	if w.Also != "" {
		refs = append(refs, w.ref("also"))
		if _, err := w.git(ctx, "update-ref", w.ref("also"), w.Also); err != nil {
			return err
		}
	}
	// The unit waits only a minute for its files, so the slow part comes before.
	if err := os.MkdirAll(w.Folder, 0o700); err != nil {
		return err
	}
	bundle := filepath.Join(w.Folder, startBundle)
	defer os.Remove(bundle)
	if _, err := w.git(ctx, append([]string{"bundle", "create", "--quiet", "--version=2", bundle}, refs...)...); err != nil {
		return err
	}
	handIn := func(folder string) error {
		return copyFile(filepath.Join(folder, startBundle), bundle)
	}
	return w.cook(ctx, handIn, nil, "make", w.Start)
}

// Session carries out command in the workspace, with the restrictions of a
// session, copies what it prints to out, and fetches the work. The work comes
// back also when the session was killed or ctx ended, beside the error. The files
// are in jobunit.Inside for as long as the session goes on, and it can't change
// them. The one named jobunit.Input is its standard input.
func (w Workspace) Session(ctx context.Context, command []string, files map[string][]byte, out io.Writer) (exit int, work Work, err error) {
	exit, err = w.ThrowawaySession(ctx, command, files, out)
	if errors.Is(err, ErrNotStarted) {
		return 0, Work{}, err
	}
	// A new start of the unit, so nothing that the session left running is there.
	work, fetchErr := w.Fetch(context.WithoutCancel(ctx))
	return exit, work, errors.Join(err, fetchErr)
}

// ThrowawaySession is Session without the work, which stays in the workspace.
//
// It tests the job unit from inside first. If anything is in reach that must not
// be, the error is ErrNotStarted. No session starts in any other way.
func (w Workspace) ThrowawaySession(ctx context.Context, command []string, files map[string][]byte, out io.Writer) (exit int, err error) {
	home, err := os.UserHomeDir()
	if err == nil {
		err = w.unit(jobunit.Cook).Closed(ctx, w.Run, home)
	}
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrNotStarted, err)
	}
	return w.do(ctx, jobunit.Session, command, files, out, jobunit.Cook, jobunit.Claude)
}

// Check carries out command in the workspace, with the restrictions of a check.
func (w Workspace) Check(ctx context.Context, command []string, out io.Writer) (exit int, err error) {
	return w.do(ctx, jobunit.Check, command, nil, out, jobunit.Cook)
}

func (w Workspace) do(ctx context.Context, kind jobunit.Kind, command []string, files map[string][]byte, out io.Writer, programs ...string) (int, error) {
	unit := w.unit(programs...)
	unit.Hosts, unit.Env = w.Hosts, w.Env
	unit.HandIn = func(folder string) error {
		for name, content := range files {
			if err := writeFile(filepath.Join(folder, name), bytes.NewReader(content)); err != nil {
				return err
			}
		}
		return nil
	}
	inRepo := append([]string{"env", "--chdir=" + repoFolder}, command...)
	return unit.Run(ctx, kind, w.Run, inRepo, out)
}

// unit returns the job unit with some of the run's own programs.
func (w Workspace) unit(programs ...string) jobunit.Systemd {
	var unit jobunit.Systemd
	if w.Programs != "" {
		for _, name := range programs {
			unit.Programs = append(unit.Programs, filepath.Join(w.Programs, name))
		}
	}
	return unit
}

// Fetch brings the work into the runner's clone and keeps the bundle. A bundle
// that can't be used changes neither the clone's refs nor the bundle from before.
func (w Workspace) Fetch(ctx context.Context) (Work, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTime)
	defer cancel()
	work, err := w.fetch(ctx)
	if err != nil {
		return Work{}, fmt.Errorf("fetching the work of the run: %w", err)
	}
	return work, nil
}

func (w Workspace) fetch(ctx context.Context) (Work, error) {
	if err := os.MkdirAll(w.Folder, 0o700); err != nil {
		return Work{}, err
	}
	kept := filepath.Join(w.Folder, Bundle)
	// CreateTemp makes a file that only this account can read.
	file, err := os.CreateTemp(w.Folder, ".work-")
	if err != nil {
		return Work{}, err
	}
	defer os.Remove(file.Name()) // fails once the file has its real name
	defer file.Close()
	if err := w.cook(ctx, nil, file, "pack", w.Start); err != nil {
		return Work{}, err
	}

	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return Work{}, err
	}
	header, err := io.ReadAll(io.LimitReader(file, maxHeader))
	if err != nil {
		return Work{}, err
	}
	var work Work
	if len(header) > 0 {
		if work, err = readHeader(header); err != nil {
			return Work{}, err
		}
		if err := w.checkPack(ctx, file, int64(bytes.Index(header, []byte("\n\n"))+2)); err != nil {
			return Work{}, err
		}
	}
	args := []string{
		"fetch", "--quiet", "--atomic", "--no-tags", "--no-recurse-submodules", "--no-write-fetch-head", "--no-auto-maintenance",
		file.Name(),
	}
	if work.Commit != "" {
		args = append(args, "+"+workRef+":"+w.ref("work"))
	}
	if work.Unfinished != "" {
		args = append(args, "+"+unfinishedRef+":"+w.ref("unfinished"))
	}
	if work != (Work{}) {
		if _, err := w.git(ctx, args...); err != nil {
			return Work{}, err
		}
	}
	// What an earlier session of the run left behind may be gone since.
	if work.Commit == "" {
		if _, err := w.git(ctx, "update-ref", "-d", w.ref("work")); err != nil {
			return Work{}, err
		}
	}
	if work.Unfinished == "" {
		if _, err := w.git(ctx, "update-ref", "-d", w.ref("unfinished")); err != nil {
			return Work{}, err
		}
	}
	if work == (Work{}) {
		if err := os.Remove(kept); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Work{}, err
		}
		return Work{}, nil
	}
	return work, os.Rename(file.Name(), kept)
}

// Reset puts the workspace back to a commit that a session made there, and fetches
// the work as it is then. Files that git ignores stay, and so does what Claude Code
// knows of its sessions.
func (w Workspace) Reset(ctx context.Context, commit string) (Work, error) {
	if err := w.cook(ctx, nil, nil, "reset", commit); err != nil {
		return Work{}, err
	}
	return w.Fetch(ctx)
}

// SameFiles says whether two commits in the runner's clone hold the same files.
func (w Workspace) SameFiles(ctx context.Context, a, b string) (bool, error) {
	tree, err := w.git(ctx, "rev-parse", "--verify", a+"^{tree}")
	if err != nil {
		return false, err
	}
	other, err := w.git(ctx, "rev-parse", "--verify", b+"^{tree}")
	return tree == other, err
}

// checkPack lets git check every object in the bundle's pack, which starts at the
// offset, and puts the pack into the clone only when all are sound. git fetch does
// so itself with fetch.fsckObjects, but before git 2.46 it ignores that setting for
// a bundle, without a word.
func (w Workspace) checkPack(ctx context.Context, bundle *os.File, offset int64) error {
	if _, err := bundle.Seek(offset, io.SeekStart); err != nil {
		return err
	}
	_, err := git{dir: w.Clone, env: ownSettings, in: bundle}.run(ctx, "index-pack", "--strict", "--fix-thin", "--stdin")
	return err
}

// Delete deletes the workspace at the end of the run. Only the job account can.
// The runner's clone and the bundle stay.
func (w Workspace) Delete(ctx context.Context) error {
	return w.cook(ctx, nil, nil, "clean")
}

// DropRun deletes what the runner's clone has of a run by its name, such as
// 12-20261227T120000Z. Git deletes the commits themselves some time after that.
func DropRun(ctx context.Context, clone, name string) error {
	name, err := jobunit.JoinName(name)
	if err != nil {
		return err
	}
	all, err := Git(ctx, clone, "for-each-ref", "--format=%(refname)", runRefs)
	if err != nil {
		return err
	}
	for ref := range strings.Lines(all) {
		ref = strings.TrimSpace(ref)
		run, _, _ := strings.Cut(strings.TrimPrefix(ref, runRefs), "/")
		// See jobunit.RunName. The workspaces for checks and reviews have one part more.
		if parts := strings.Split(run, "-"); len(parts) < 4 || parts[3] != name {
			continue
		}
		if _, err := Git(ctx, clone, "update-ref", "-d", ref); err != nil {
			return err
		}
	}
	return nil
}

// cook runs this program's own part inside the job unit, in the unit for checks,
// which has no token. What it prints goes to out, if there is one.
func (w Workspace) cook(ctx context.Context, handIn func(folder string) error, out io.Writer, args ...string) error {
	unit := w.unit(jobunit.Cook)
	unit.HandIn = handIn
	said := &limited{left: maxBundle, out: out}
	exit, err := unit.Run(ctx, jobunit.Check, w.Run, append([]string{jobunit.Cook, "workspace"}, args...), said)
	if err != nil {
		return err
	}
	if exit != 0 {
		return fmt.Errorf("cook workspace %s ended in the job unit with exit code %d: %q", args[0], exit, said.end)
	}
	return nil
}

// ref returns the name of one of the run's refs in the runner's clone.
func (w Workspace) ref(name string) string {
	// A ref can't hold these characters of a run's name, and a run's name can't
	// hold the ones in their place.
	run := strings.NewReplacer(`\`, "=", ":", "+", ".", "%").Replace(w.Run)
	return runRefs + run + "/" + name
}

// ownSettings keeps the maintainer's settings away from git.
var ownSettings = []string{"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0"}

// Git runs git in the runner's clone, without the maintainer's own settings and
// hooks, and returns what it printed.
func Git(ctx context.Context, clone string, args ...string) (string, error) {
	return GitWith(ctx, clone, nil, args...)
}

// GitWith is Git with more in its environment.
func GitWith(ctx context.Context, clone string, env []string, args ...string) (string, error) {
	return git{dir: clone, env: slices.Concat(ownSettings, env)}.run(ctx, append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
}

// GitStream is Git with an input, and with an output of any length.
func GitStream(ctx context.Context, clone string, in io.Reader, out io.Writer, args ...string) error {
	return git{dir: clone, env: ownSettings, in: in}.stream(ctx, out, append([]string{"-c", "core.hooksPath=/dev/null"}, args...)...)
}

// InitClone makes the runner's clone, empty, unless it is there.
func InitClone(ctx context.Context, clone string) error {
	if err := os.MkdirAll(clone, 0o700); err != nil {
		return err
	}
	_, err := Git(ctx, clone, "init", "--quiet", "--bare", "--template=")
	return err
}

// LockClone waits until no other run holds the clone. It is for the parts that all
// runs share, such as the base branch, where git gives up when another git is at
// work. Call unlock at the end.
func LockClone(ctx context.Context, clone string) (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(clone), 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(clone+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { file.Close() }, nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			file.Close()
			return nil, fmt.Errorf("locking %s: %w", file.Name(), err)
		}
		select {
		case <-ctx.Done():
			file.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (w Workspace) git(ctx context.Context, args ...string) (string, error) {
	return Git(ctx, w.Clone, args...)
}

// FollowsStart says whether a commit descends from the one that the run started
// from. That of a session that rewrote history doesn't.
func (w Workspace) FollowsStart(ctx context.Context, commit string) (bool, error) {
	_, err := w.git(ctx, "merge-base", "--is-ancestor", w.Start, commit)
	if failed, ok := errors.AsType[*exec.ExitError](err); ok && failed.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}

// readHeader returns the commits that a bundle names. It refuses any name but the
// two that Pack uses, and the newer format, in which a bundle can say that
// objects are left out.
func readHeader(bundle []byte) (Work, error) {
	header, _, whole := bytes.Cut(bundle, []byte("\n\n"))
	lines := strings.Split(string(header), "\n")
	if !whole || lines[0] != "# v2 git bundle" {
		return Work{}, errors.New("the job unit sent something other than a git bundle of version 2")
	}
	var work Work
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "-") {
			continue // a commit that the clone has to have, which git checks
		}
		commit, name, _ := strings.Cut(line, " ")
		commits := map[string]*string{workRef: &work.Commit, unfinishedRef: &work.Unfinished}
		if commits[name] == nil || *commits[name] != "" || !isCommit(commit) {
			return Work{}, fmt.Errorf("the job unit sent a bundle with the line %.200q, which doesn't belong to the run", line)
		}
		*commits[name] = commit
	}
	if work == (Work{}) {
		return Work{}, errors.New("the job unit sent a bundle without work")
	}
	return work, nil
}

func isCommit(id string) bool {
	return len(id) == 40 && !slices.ContainsFunc([]byte(id), func(c byte) bool {
		return !strings.ContainsRune("0123456789abcdef", rune(c))
	})
}

// limited passes on a limited number of bytes, and keeps the last for an error.
type limited struct {
	left int
	end  []byte
	out  io.Writer
}

func (l *limited) Write(p []byte) (int, error) {
	if len(p) > l.left {
		return 0, fmt.Errorf("the job unit sent more than %d MiB", maxBundle>>20)
	}
	l.left -= len(p)
	l.end = append(l.end, p...)
	l.end = bytes.Clone(l.end[max(0, len(l.end)-1000):])
	if l.out == nil {
		return len(p), nil
	}
	return l.out.Write(p)
}

// copyFile makes a copy that every account can read.
func copyFile(to, from string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	return writeFile(to, in)
}

// writeFile makes a file that every account can read.
func writeFile(to string, in io.Reader) (err error) {
	out, err := os.Create(to)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, out.Close()) }()
	if err := out.Chmod(0o644); err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return err
}
