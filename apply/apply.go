// Package apply updates the approved copy of a repo's job files.
package apply

import (
	"bufio"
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

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/schedule"
	"golang.org/x/term"
)

// Run shows what the last commit changes in the approved copy, and updates the
// copy and the timers once the person has typed back a code.
func Run(ctx context.Context, in io.Reader, out io.Writer, home string) error {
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
	now, err := job.Read(files)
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
		return setUpTimers(ctx, out, home, repo, now)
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

	if err := confirm(ctx, in, out); err != nil {
		return err
	}
	if err := job.Approve(home, repo, files); err != nil {
		return fmt.Errorf("saving the approved copy: %w", err)
	}
	fmt.Fprintf(out, "Applied. This is now the approved copy of %s.\n", repo)
	return setUpTimers(ctx, out, home, repo, now)
}

// setUpTimers also runs when there is nothing to apply, to repair what is missing.
func setUpTimers(ctx context.Context, out io.Writer, home, name string, repo job.Repo) error {
	if err := schedule.SetUp(ctx, home, name, repo.Jobs, out); err != nil {
		return fmt.Errorf("the approved copy is up to date, but its start times couldn't be set up: %w; "+
			"fix that and run cook apply again", err)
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

// committed returns the job files of the last commit.
func committed(ctx context.Context) (job.Files, error) {
	list, err := git(ctx, "ls-tree", "-r", "-z", "--full-tree", "HEAD", "--", job.Folder)
	if err != nil {
		return nil, err
	}
	if list == "" {
		return nil, fmt.Errorf("the last commit has no job files; add %s/repo.toml and commit it", job.Folder)
	}
	files := job.Files{}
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
				"The GitHub token then needs the permission Workflows too, which cook token github checks.", job.CIWorkflows, j.Name))
		}
	}
	return sentences
}

// confirm returns nil once the person has typed the code that it prints.
func confirm(ctx context.Context, in io.Reader, out io.Writer) error {
	terminal, ok := in.(*os.File)
	if !ok || !term.IsTerminal(int(terminal.Fd())) {
		return errors.New("nothing was applied, because there is no terminal to type the code in; " +
			"run cook apply in your own terminal")
	}
	code := rand.Text()[:6]
	fmt.Fprintf(out, "To apply this, type %s: ", code)

	type line struct {
		text string
		err  error
	}
	typed := make(chan line, 1)
	// This can outlive a Ctrl-C, but then the program ends.
	go func() {
		text, err := bufio.NewReader(terminal).ReadString('\n')
		typed <- line{text, err}
	}()
	select {
	case <-ctx.Done():
		fmt.Fprintln(out)
		return errors.New("nothing was applied, because it was interrupted")
	case answer := <-typed:
		if answer.err != nil && !errors.Is(answer.err, io.EOF) {
			return fmt.Errorf("nothing was applied: reading the code: %w", answer.err)
		}
		if !strings.EqualFold(strings.TrimSpace(answer.text), code) {
			return errors.New("nothing was applied, because that wasn't the code; run cook apply again for a new one")
		}
		return nil
	}
}
