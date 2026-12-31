package workspace

import (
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
)

// What is in this file runs inside the job unit, as the job account, and starts
// in the folder that holds the workspace. That folder is also the home folder of
// the sessions, so the repo has a folder of its own in it.

const (
	repoFolder  = "repo"
	startBundle = "start.bundle"

	workRef       = BundleRefs + "work"
	unfinishedRef = BundleRefs + "unfinished"

	unfinishedMessage = "Unfinished work, never to be published\n\n" +
		"These changes were in the workspace and in no commit when the session ended.\n"
)

// ownName is for what this program itself does with git. WriteAs has it replaced in what
// is published.
var ownName = []string{
	"GIT_AUTHOR_NAME=let-him-cook", "GIT_AUTHOR_EMAIL=let-him-cook@localhost",
	"GIT_COMMITTER_NAME=let-him-cook", "GIT_COMMITTER_EMAIL=let-him-cook@localhost",
}

// Make creates the workspace at the commit, from the bundle that the runner put
// beside this program.
func Make(ctx context.Context, commit string) (err error) {
	program, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.Mkdir(repoFolder, 0o700); err != nil {
		return fmt.Errorf("making the workspace: %w", err)
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(repoFolder))
		}
	}()
	repo := git{dir: repoFolder}
	for _, args := range [][]string{
		{"init", "--quiet", "--initial-branch=work"},
		{"bundle", "unbundle", filepath.Join(filepath.Dir(program), startBundle)},
		{"reset", "--quiet", "--hard", commit},
	} {
		if _, err := repo.run(ctx, args...); err != nil {
			return err
		}
	}
	return nil
}

// Merge starts to merge a commit that the workspace has, and commits nothing. A session
// finds the branch that the commit is of where it would be after a git fetch.
func Merge(ctx context.Context, commit, branch string) error {
	repo := git{dir: repoFolder, env: ownName}
	from := "refs/remotes/origin/" + branch
	if _, err := repo.run(ctx, "update-ref", from, commit); err != nil {
		return err
	}
	_, err := repo.run(ctx, "merge", "--quiet", "--no-ff", "--no-commit", "-m", fmt.Sprintf("Merge branch '%s'", branch), from)
	if err != nil && exitCode(err) != 1 { // which says that there are conflicts
		return err
	}
	if _, headErr := repo.run(ctx, "rev-parse", "--verify", "MERGE_HEAD"); headErr != nil {
		return errors.Join(err, headErr)
	}
	return nil
}

// Reset puts the workspace back to a commit that it has.
func Reset(ctx context.Context, commit string) error {
	repo := git{dir: repoFolder}
	if _, err := repo.run(ctx, "reset", "--quiet", "--hard", commit); err != nil {
		return err
	}
	_, err := repo.run(ctx, "clean", "--quiet", "--force", "-d")
	return err
}

// Pack writes a bundle with what the workspace has and the runner doesn't, which has the
// commits in known: the commits up to HEAD, and a separate commit with the changes that
// are in no commit. It writes nothing when there is neither.
func Pack(ctx context.Context, out io.Writer, known ...string) error {
	repo, err := filepath.Abs(repoFolder)
	if err != nil {
		return err
	}
	session := git{dir: repo}
	head, err := session.run(ctx, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return err
	}
	paths, err := session.run(ctx, "rev-parse", "--path-format=absolute", "--git-path", "objects", "--git-path", "info/exclude")
	if err != nil {
		return err
	}
	objects, exclude, _ := strings.Cut(paths, "\n")

	// The session's settings, hooks and index could stop the work from getting
	// out. So the rest uses a git folder of its own, which only borrows the
	// session's objects.
	clean, err := os.MkdirTemp(filepath.Dir(repo), ".pack-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(clean)
	if _, err := (git{dir: clean}).run(ctx, "init", "--quiet", "--bare", "--template="); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(clean, "objects/info/alternates"), []byte(objects+"\n"), 0o600); err != nil {
		return err
	}
	pack := git{dir: repo, env: append([]string{
		"GIT_DIR=" + clean, "GIT_WORK_TREE=" + repo, "GIT_NO_REPLACE_OBJECTS=1",
	}, ownName...)}

	var refs []string
	added, err := pack.run(ctx, append([]string{"rev-list", "--count", head, "--not"}, known...)...)
	if err != nil {
		return err
	}
	if added != "0" {
		if _, err := pack.run(ctx, "update-ref", workRef, head); err != nil {
			return err
		}
		refs = append(refs, workRef)
	}
	unfinished, err := commitTheRest(ctx, pack, head, exclude)
	if err != nil {
		return err
	}
	if unfinished != "" {
		if _, err := pack.run(ctx, "update-ref", unfinishedRef, unfinished); err != nil {
			return err
		}
		refs = append(refs, unfinishedRef)
	}
	if len(refs) == 0 {
		return nil
	}
	return pack.stream(ctx, out, slices.Concat([]string{"bundle", "create", "--quiet", "--version=2", "-"}, refs, []string{"--not"}, known)...)
}

// commitTheRest returns a commit on top of head with the changes that are in no
// commit, or nothing when there are none. The workspace stays as it is, so a
// later session goes on from there and never builds on this commit.
func commitTheRest(ctx context.Context, pack git, head, exclude string) (string, error) {
	if _, err := pack.run(ctx, "read-tree", head); err != nil {
		return "", err
	}
	message := unfinishedMessage
	if _, err := pack.run(ctx, "-c", "core.excludesFile="+exclude, "add", "--all", "--ignore-errors"); err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		// One file that can't be read must not cost the others.
		message += "\nSome files are missing, because git couldn't add them.\n"
	}
	tree, err := pack.run(ctx, "write-tree")
	if err != nil {
		return "", err
	}
	before, err := pack.run(ctx, "rev-parse", "--verify", head+"^{tree}")
	if err != nil || tree == before {
		return "", err
	}
	return pack.run(ctx, "commit-tree", "-p", head, "-m", message, tree)
}

// Clean deletes everything in the folder that holds the workspace.
func Clean() error {
	// Go's module cache is read-only, and a file in such a folder can't be deleted.
	filepath.WalkDir(".", func(path string, entry fs.DirEntry, err error) error {
		if err == nil && entry.IsDir() {
			os.Chmod(path, 0o700)
		}
		return nil // what is still in the way fails below
	})
	entries, err := os.ReadDir(".")
	if err != nil {
		return err
	}
	var failed []error
	for _, entry := range entries {
		failed = append(failed, os.RemoveAll(entry.Name()))
	}
	return errors.Join(failed...)
}

// git runs git commands in a folder.
type git struct {
	dir  string
	env  []string  // on top of this program's own
	in   io.Reader // what the command reads, if anything
	file *os.File  // see GitWith
}

// run returns what the command printed, without the line break at the end.
func (g git) run(ctx context.Context, args ...string) (string, error) {
	var out strings.Builder
	err := g.stream(ctx, &out, args...)
	return strings.TrimSuffix(out.String(), "\n"), err
}

func (g git) stream(ctx context.Context, out io.Writer, args ...string) error {
	var said strings.Builder
	cmd := exec.CommandContext(ctx, "git", args...)
	// A setting such as GIT_DIR would lead git to another repo.
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	cmd.Dir, cmd.Env = g.dir, append(env, g.env...)
	if g.in != nil {
		cmd.Stdin = g.in
	}
	if g.file != nil {
		cmd.ExtraFiles = []*os.File{g.file}
	}
	cmd.Stdout, cmd.Stderr = out, &said
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(said.String()))
	}
	return nil
}
