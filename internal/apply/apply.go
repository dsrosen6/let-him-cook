// Package apply updates the approved copy of a repo's job files.
package apply

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/remove"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
	"golang.org/x/term"
)

// Run shows what the last commit changes in the approved copy, and updates the
// copy and the timers once the person has typed back a code. When the last commit has no
// job any more, it removes what this server keeps of the repo, with that repo's runner.
func Run(ctx context.Context, in io.Reader, out io.Writer, home string, runner func(repo string) (run.Runner, error)) error {
	if os.Getuid() == 0 {
		return errors.New("cook apply was started as root; start it from your own account, which keeps the approved copy")
	}
	repo, err := job.CurrentRepo(ctx)
	if err != nil {
		return err
	}
	changed, err := git(ctx, "status", "--porcelain", "--", ":/"+job.Folder)
	if err != nil {
		return err
	}
	if changed != "" {
		fmt.Fprintf(out, "Changes in %s that aren't committed are left out. Commit them first to apply them.\n\n", job.Folder)
	}

	files, err := committed(ctx)
	if err != nil {
		return err
	}
	ask := remove.NewAsker(in, out)
	now, err := job.Read(files)
	if len(files) == 0 || err == nil && len(now.Jobs) == 0 {
		return removeJob(ctx, ask, in, home, repo, len(files) == 0, runner)
	}
	if err != nil {
		return err
	}
	if err := checkStarts(ctx, now); err != nil {
		return err
	}

	approved, err := job.Approved(home, repo)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		fmt.Fprintf(out, "%s has no approved copy yet, so everything is new:\n\n", repo)
	case err != nil:
		fmt.Fprintf(out, "The approved copy of %s is damaged, so everything is shown as new:\n\n", repo)
	case same(approved, files):
		fmt.Fprintf(out, "Nothing to apply. The approved copy of %s is the same as the last commit.\n", repo)
		return setUp(ctx, out, home, repo, now)
	default:
		fmt.Fprintf(out, "Changes since the approved copy of %s:\n\n", repo)
	}
	changes, err := diff(ctx, approved, files)
	if err != nil {
		return fmt.Errorf("comparing with the approved copy: %w", err)
	}
	fmt.Fprintln(out, job.Printable(changes))

	// If the approved copy can't be read, every host and lifted limit is new.
	before, _ := job.Read(approved)
	if allowed := newlyAllowed(before, now); len(allowed) > 0 {
		fmt.Fprint(out, "This allows more than before:\n\n")
		for _, sentence := range allowed {
			fmt.Fprintln(out, "  -", sentence)
		}
		fmt.Fprintln(out)
	}

	if err := needTerminal(in, "applied"); err != nil {
		return err
	}
	gone := goneJobs(before, now)
	if len(gone) > 0 {
		// Its shift would take the new copy for a broken one.
		if err := remove.EndRuns(ctx, ask, home, repo); err != nil {
			return err
		}
		fmt.Fprintf(out, "This removes %s: the timers, and the note that it is broken, if there is one. "+
			"The records, logs and unfinished work of %s stay, because they belong to the repo.\n", strings.Join(gone, ", "), repo)
	}
	if err := confirm(ctx, ask, "apply", "applied"); err != nil {
		return err
	}
	if len(gone) > 0 {
		if err := remove.Quiet(ctx, home, repo); err != nil {
			return fmt.Errorf("nothing was applied, but the schedule is off until cook resume: %w; run cook apply again", err)
		}
	}
	if err := job.Approve(home, repo, files); err != nil {
		return fmt.Errorf("saving the approved copy: %w", err)
	}
	fmt.Fprintf(out, "Applied. This is now the approved copy of %s.\n", repo)
	return setUp(ctx, out, home, repo, now)
}

// goneJobs returns the names of the jobs that are in before and not in now.
func goneJobs(before, now job.Repo) []string {
	var gone []string
	for _, b := range before.Jobs {
		if !slices.ContainsFunc(now.Jobs, func(j job.Job) bool { return j.Name == b.Name }) {
			gone = append(gone, b.Name)
		}
	}
	return gone
}

// removeJob is for a last commit without a job.
func removeJob(ctx context.Context, ask *remove.Asker, in io.Reader, home, repo string, noFiles bool, runner func(repo string) (run.Runner, error)) error {
	keeps, err := remove.Keeps(home, repo)
	switch {
	case err != nil:
		return err
	case !keeps && noFiles:
		return fmt.Errorf("the last commit has no job files; add %s/repo.toml and commit it", job.Folder)
	case !keeps:
		return fmt.Errorf("the last commit has no job, and this server keeps nothing of %s; add one in %s/jobs and commit it", repo, job.Folder)
	}
	branch, err := git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return err
	}
	clone, err := git(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	fmt.Fprintf(ask.Out, "The last commit here, on %s, has no job any more. So this removes the job of %s from this server.\n",
		job.Printable(strings.TrimSpace(branch)), repo)
	if err := needTerminal(in, "removed"); err != nil {
		return err
	}
	r, err := runner(repo)
	if err != nil {
		return err
	}
	return remove.Repo(ctx, ask, r, strings.TrimSuffix(clone, "\n"), func() error { return confirm(ctx, ask, "remove", "removed") })
}

// setUp makes the timers of the jobs, and removes what jobs left that are gone. It also
// runs when there is nothing to apply, to repair or finish that.
func setUp(ctx context.Context, out io.Writer, home, name string, repo job.Repo) error {
	if err := schedule.SetUp(ctx, home, name, repo.Jobs, out); err != nil {
		return fmt.Errorf("the approved copy is up to date, but its start times couldn't be set up: %w; "+
			"fix that and run cook apply again", err)
	}
	reports, err := run.ForgetOthers(home, name, repo.Jobs)
	for _, number := range reports {
		fmt.Fprintf(out, "Issue %d still reports a job as broken that is gone. Close it by hand.\n", number)
	}
	if err != nil {
		return fmt.Errorf("deleting what was noted about jobs that are gone: %w", err)
	}
	return nil
}

func git(ctx context.Context, args ...string) (string, error) {
	said, err := exec.CommandContext(ctx, "git", args...).Output()
	if failed, ok := errors.AsType[*exec.ExitError](err); ok {
		return "", fmt.Errorf("git %s: %s", args[0], job.Printable(strings.TrimSpace(string(failed.Stderr))))
	}
	if err != nil {
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(said), nil
}

// committed returns the job files of the last commit, if it has any.
func committed(ctx context.Context) (job.Files, error) {
	list, err := git(ctx, "ls-tree", "-r", "-z", "--full-tree", "HEAD", "--", job.Folder)
	if err != nil {
		return nil, err
	}
	files := job.Files{}
	if list == "" {
		return files, nil
	}
	for entry := range strings.SplitSeq(strings.TrimSuffix(list, "\x00"), "\x00") {
		// An entry is "MODE TYPE OBJECT\tPATH".
		about, name, _ := strings.Cut(entry, "\t")
		fields := strings.Fields(about)
		if len(fields) != 3 {
			return nil, fmt.Errorf("git ls-tree printed something unexpected: %q", entry)
		}
		if !strings.HasPrefix(fields[0], "100") {
			return nil, fmt.Errorf("%s is a link or a submodule; commit an ordinary file in its place", job.Printable(name))
		}
		text, err := git(ctx, "cat-file", "blob", fields[2])
		if err != nil {
			return nil, err
		}
		files[strings.TrimPrefix(name, job.Folder+"/")] = text
	}
	return files, nil
}

// checkStarts asks systemd about each start of a schedule.
func checkStarts(ctx context.Context, repo job.Repo) error {
	var refused []error
	for _, j := range repo.Jobs {
		for i, start := range j.Schedule {
			err := exec.CommandContext(ctx, "systemd-analyze", "calendar", "--", start.At).Run()
			if _, ok := errors.AsType[*exec.ExitError](err); ok && ctx.Err() == nil {
				refused = append(refused, fmt.Errorf(
					"%s: start%s is %q, which systemd doesn't accept as a time; write for example start = \"*:0/15\", "+
						"and test it with: systemd-analyze calendar \"*:0/15\"",
					path.Join(job.Folder, "jobs", j.Name, "job.toml"), job.EntryPlace(i), start.At))
			} else if err != nil {
				return fmt.Errorf("asking systemd about a start time: %w", err)
			}
		}
	}
	return errors.Join(refused...)
}

// Comparison is how the job files of the last commit differ from the approved copy.
type Comparison struct {
	Branch string // that is checked out here, or HEAD when none is
	Kind   Kind
	Err    error // why the files can't be used, when they are Unusable
	// Uncommitted says that there are changes in the job files that aren't committed.
	Uncommitted bool
}

// Kind is what cook apply would find.
type Kind int

const (
	Same       Kind = iota
	Different       // also when the approved copy is gone or damaged
	NoJob           // cook apply would remove the job
	NoJobFiles      // the same, because the last commit has none
	Unusable        // cook apply would refuse them
)

// Compare compares the last commit of the current folder's clone with the approved copy,
// and changes nothing.
func Compare(ctx context.Context, home, repo string) (Comparison, error) {
	var c Comparison
	branch, err := git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return c, err
	}
	c.Branch = strings.TrimSpace(branch)
	changed, err := git(ctx, "status", "--porcelain", "--", ":/"+job.Folder)
	if err != nil {
		return c, err
	}
	c.Uncommitted = changed != ""
	files, err := committed(ctx)
	if err != nil {
		return c, err
	}
	now, err := job.Read(files)
	switch approved, approvedErr := job.Approved(home, repo); {
	case len(files) == 0:
		c.Kind = NoJobFiles
	case err != nil:
		c.Kind, c.Err = Unusable, err
	case len(now.Jobs) == 0:
		c.Kind = NoJob
	case approvedErr != nil || !same(approved, files):
		c.Kind = Different
	}
	return c, nil
}

func same(a, b job.Files) bool {
	if len(a) != len(b) {
		return false
	}
	for name, text := range a {
		if other, found := b[name]; !found || other != text {
			return false
		}
	}
	return true
}

// diff compares the two versions with git, away from every git setting that
// could leave something out.
func diff(ctx context.Context, approved, files job.Files) (string, error) {
	dir, err := os.MkdirTemp("", "cook-apply-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	for side, content := range map[string]job.Files{"approved": approved, "committed": files} {
		if err := os.Mkdir(filepath.Join(dir, side), 0o700); err != nil {
			return "", err
		}
		// The approved copy is a file on disk, so its names aren't trusted.
		root, err := os.OpenRoot(filepath.Join(dir, side))
		if err != nil {
			return "", err
		}
		defer root.Close()
		for name, text := range content {
			if err := root.MkdirAll(path.Dir(name), 0o700); err != nil {
				return "", err
			}
			if err := root.WriteFile(name, []byte(text), 0o600); err != nil {
				return "", err
			}
		}
	}

	cmd := exec.CommandContext(ctx, "git", "-c", "core.attributesFile=/dev/null", "diff",
		"--no-index", "--no-prefix", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--text",
		"--", "approved", "committed")
	cmd.Dir = dir
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") }),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_ATTR_NOSYSTEM=1",
		"GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	var problem strings.Builder
	cmd.Stderr = &problem
	said, err := cmd.Output()
	// Exit code 1 means that there are differences.
	if failed, ok := errors.AsType[*exec.ExitError](err); err != nil && (!ok || failed.ExitCode() != 1) {
		return "", fmt.Errorf("git diff: %w: %s", err, strings.TrimSpace(problem.String()))
	}
	return string(said), nil
}

// newlyAllowed says what each host and lifted limit means that is in now and
// not in before.
func newlyAllowed(before, now job.Repo) []string {
	var sentences []string
	for _, host := range now.Hosts {
		if !slices.Contains(before.Hosts, host) {
			sentences = append(sentences, fmt.Sprintf("New host %s: sessions and checks can send it anything they can read, "+
				"which includes the code and, for a session, the Claude token.", host))
		}
	}
	for _, j := range now.Jobs {
		var lifted []string
		if i := slices.IndexFunc(before.Jobs, func(b job.Job) bool { return b.Name == j.Name }); i >= 0 {
			lifted = before.Jobs[i].Lift
		}
		if slices.Contains(j.Lift, job.CIWorkflows) && !slices.Contains(lifted, job.CIWorkflows) {
			sentences = append(sentences, fmt.Sprintf("Lifted limit %s: the job %s can change the repo's CI workflow files, "+
				"which GitHub runs with whatever secrets and rights the repo gives them. "+
				"The GitHub App then needs the permission Workflows too, which cook install checks.", job.CIWorkflows, j.Name))
		}
	}
	return sentences
}

// needTerminal returns an error unless a person can type at in. Done says what didn't
// happen then.
func needTerminal(in io.Reader, done string) error {
	if terminal, ok := in.(*os.File); ok && term.IsTerminal(int(terminal.Fd())) {
		return nil
	}
	return fmt.Errorf("nothing was %s, because there is no terminal to type the code in; run cook apply in your own terminal", done)
}

// confirm returns nil once the person has typed the code that it prints. Do and done are
// forms of what happens then.
func confirm(ctx context.Context, ask *remove.Asker, do, done string) error {
	code := rand.Text()[:6]
	answer, err := ask.Ask(ctx, fmt.Sprintf("To %s this, type %s: ", do, code))
	if err != nil {
		return fmt.Errorf("nothing was %s: %w", done, err)
	}
	if !strings.EqualFold(answer, code) {
		return fmt.Errorf("nothing was %s, because that wasn't the code; run cook apply again for a new one", done)
	}
	return nil
}
