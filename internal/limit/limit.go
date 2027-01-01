// Package limit refuses to publish what breaks a hard limit. It has the one check
// that everything goes through on its way to GitHub.
package limit

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// workflows is where GitHub looks for CI workflow files.
const workflows = ".github/workflows"

// Refusal is the error for work that breaks a hard limit.
type Refusal struct {
	reason  string
	comment string
}

func (r Refusal) Error() string { return r.reason }

// Comment is what the issue or pull request is told. It is a fixed text, so nothing from a session
// can be in it.
func (r Refusal) Comment() string { return r.comment }

// Check looks at everything before it goes to GitHub.
type Check struct {
	tokenFile string
	// tokens are all that the file held during the run. A session goes on with the
	// one it started with when a person replaces it.
	tokens []string
}

// NewCheck returns a check that looks for the Claude token in this file. It has to
// be made before a session starts.
func NewCheck(tokenFile string) (*Check, error) {
	c := &Check{tokenFile: tokenFile}
	return c, c.readToken()
}

// bearer has the characters that a bearer token can have, by RFC 6750. JSON writes
// each of them as it is, so a token looks the same there.
var bearer = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]+$`)

func (c *Check) readToken() error {
	text, err := os.ReadFile(c.tokenFile)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is missing, and without the Claude token the runner can't look for it before it publishes; run: cook install", c.tokenFile)
	}
	if err != nil {
		return fmt.Errorf("reading the Claude token, to look for it before publishing: %w", err)
	}
	token := strings.TrimSpace(string(text))
	if !bearer.MatchString(token) {
		return fmt.Errorf("%s doesn't hold a Claude token, and without it the runner can't look for it before it publishes; "+
			"enter one with: cook token claude", c.tokenFile)
	}
	if !slices.Contains(c.tokens, token) {
		c.tokens = append(c.tokens, token)
	}
	return nil
}

// Texts refuses texts that hold the Claude token.
func (c *Check) Texts(texts ...string) error {
	if err := c.readToken(); err != nil {
		return err
	}
	for _, text := range texts {
		if slices.ContainsFunc(c.tokens, func(token string) bool { return strings.Contains(text, token) }) {
			return tokenFound()
		}
	}
	return nil
}

func tokenFound() Refusal {
	return Refusal{
		"the Claude token is in what was about to be published, so nothing was",
		"The work wasn't published, because the Claude token was found in it. It is kept on the server.",
	}
}

// Push is a branch that is about to go to GitHub.
type Push struct {
	Clone  string // the runner's own clone
	Commit string // where the branch ends
	Branch string
	// From is where the branch ends on GitHub, when it is there already. What it holds
	// isn't the job's work, such as a change of the maintainer's to a CI workflow file.
	From string
	// Merged is the commit of the base branch that the work merges, if it does. What came
	// with it isn't the job's work either.
	Merged string
	Base   string   // the base branch, which is never pushed to
	Lift   []string // the hard limits that a person lifted for the job
	Locked []string // the files and folders that a person keeps the job from changing
	// Texts are what is sent once the branch is there, such as the text of its pull
	// request. A find in them has to stop the push too.
	Texts []string
}

// Workflows is what a push does to CI workflow files.
type Workflows int

const (
	// Unchanged means that the branch has the same ones after it.
	Unchanged Workflows = iota
	// FromBase means that it gets only what merging the base branch changes.
	FromBase
	// Changed means that the job changed some.
	Changed
)

// Push refuses a push that breaks a hard limit, and otherwise says what it does to CI
// workflow files. The base is a commit that the work starts from, and what it holds is
// on GitHub already.
func (c *Check) Push(ctx context.Context, p Push, base string) (Workflows, error) {
	if p.Branch == p.Base {
		return Unchanged, fmt.Errorf("%s is the base branch, and a job never pushes to it", p.Branch)
	}
	if err := c.Texts(append([]string{p.Branch}, p.Texts...)...); err != nil {
		return Unchanged, err
	}
	// The token comes first, because the other refusals name files.
	if err := c.objects(ctx, p, base); err != nil {
		return Unchanged, err
	}
	own, err := changed(ctx, p, base, job.Folder)
	if err != nil {
		return Unchanged, err
	}
	if len(own) > 0 {
		return Unchanged, Refusal{
			fmt.Sprintf("the work changes the job's own files, which a job may never do: %s", names(own)),
			"The work wasn't published, because it changes the job's own files in `" + job.Folder + "`, " +
				"which a job may never do. It is kept on the server.",
		}
	}
	if err := unlocked(ctx, p, base); err != nil {
		return Unchanged, err
	}
	ci, err := changed(ctx, p, base, workflows)
	if err != nil {
		return Unchanged, err
	}
	if len(ci) > 0 && !slices.Contains(p.Lift, job.CIWorkflows) {
		const fix = "lift = [\"" + job.CIWorkflows + "\"]"
		return Unchanged, Refusal{
			fmt.Sprintf("the work changes CI workflow files, which this job may not do: %s; "+
				"to allow it, set %s in job.toml, commit it and run: cook apply", names(ci), fix),
			"The work wasn't published, because it changes CI workflow files in `" + workflows + "`, " +
				"which this job may not do. It is kept on the server.\n\n" +
				"To allow such changes, set `" + fix + "` in the job's `job.toml`, commit it and run `cook apply`.",
		}
	}
	if len(ci) > 0 {
		return Changed, nil
	}
	if p.Merged != "" {
		if ci, err = differ(ctx, p.Clone, base, p.Commit, workflows); err != nil {
			return Unchanged, err
		}
		if len(ci) > 0 {
			return FromBase, nil
		}
	}
	return Unchanged, nil
}

// unlocked refuses a push that changes what a person locked for the job.
func unlocked(ctx context.Context, p Push, base string) error {
	if len(p.Locked) == 0 {
		return nil
	}
	// Git lists every file, because it can ignore case only for the letters of ASCII.
	files, err := changed(ctx, p, base)
	if err != nil {
		return err
	}
	var found, hit []string
	for _, path := range p.Locked {
		in := slices.DeleteFunc(slices.Clone(files), func(file string) bool { return !touches(file, path) })
		if len(in) > 0 {
			found = append(found, in...)
			hit = append(hit, prompt.Code(path))
		}
	}
	if len(hit) == 0 {
		return nil
	}
	slices.Sort(found)
	return Refusal{
		fmt.Sprintf("the work changes files that are locked for this job: %s; "+
			"to allow it, take them out of locked in job.toml, commit it and run: cook apply", names(slices.Compact(found))),
		"The work wasn't published, because it changes files that are locked for this job: " + strings.Join(hit, ", ") + ". " +
			"It is kept on the server.\n\n" +
			"To allow such changes, take them out of `locked` in the job's `job.toml`, commit it and run `cook apply`.",
	}
}

// touches says whether a file is a locked path, is under it, or is in the place of a folder
// above it, such as a link to another folder. Upper and lower case are the same, as in a
// checkout on a Mac or on Windows.
func touches(file, locked string) bool {
	a, b := strings.Split(file, "/"), strings.Split(locked, "/")
	shared := min(len(a), len(b))
	return slices.EqualFunc(a[:shared], b[:shared], strings.EqualFold)
}

// NeedsWorkflows is the refusal of a push that only brings in what the base branch did to
// CI workflow files, when GitHub doesn't take that from the App.
func NeedsWorkflows(base string) Refusal {
	return Refusal{
		fmt.Sprintf("merging %s changes CI workflow files, and GitHub doesn't take that from the App without the permission Workflows", base),
		"The work wasn't published, because merging `" + base + "` changes CI workflow files in `" + workflows + "`, " +
			"and GitHub doesn't take that from the runner's App without the permission Workflows. It is kept on the server.\n\n" +
			"Merge `" + base + "` yourself, or give the App write access to Workflows.",
	}
}

// objects looks for the token in every git object of the push: files, the names of
// files, and commits with their messages and authors.
func (c *Check) objects(ctx context.Context, p Push, base string) error {
	sent, err := workspace.Git(ctx, p.Clone, "rev-list", "--objects", "--no-object-names", p.Commit, "--not", base, cmp.Or(p.Merged, base))
	if err != nil {
		return fmt.Errorf("listing what is about to be pushed: %w", err)
	}
	find := &finder{tokens: c.tokens}
	if err := workspace.GitStream(ctx, p.Clone, strings.NewReader(sent), find, "cat-file", "--batch"); err != nil {
		return fmt.Errorf("reading what is about to be pushed: %w", err)
	}
	if find.found {
		return tokenFound()
	}
	return nil
}

// changed returns the files at or under some paths, or all files without a path, that the
// job changes with the push. It looks at the result, and at each commit, because an undone
// change would be on GitHub as well. What came in by merging the base branch isn't a change,
// also when the other side of the merge changed the same file and git put both together.
func changed(ctx context.Context, p Push, base string, paths ...string) ([]string, error) {
	known := cmp.Or(p.Merged, base)
	list := func(which string) (string, error) {
		commits, err := workspace.Git(ctx, p.Clone, "rev-list", which, p.Commit, "--not", base, known)
		if err != nil {
			err = fmt.Errorf("listing the commits that are about to be pushed: %w", err)
		}
		return commits, err
	}
	commits, err := list("--max-parents=1")
	if err != nil {
		return nil, err
	}
	merges, err := list("--min-parents=2")
	if err != nil {
		return nil, err
	}
	// A commit alone on a line is compared with its parent.
	files, err := compared(ctx, p.Clone, commits, paths...)
	if err != nil {
		return nil, err
	}
	for merge := range strings.FieldsSeq(merges) {
		// With -c, only the files that are unlike the ones in every parent.
		own, err := compared(ctx, p.Clone, merge, paths...)
		if err != nil {
			return nil, err
		}
		parents, err := workspace.Git(ctx, p.Clone, "show", "--no-patch", "--format=%P", merge)
		if err != nil {
			return nil, err
		}
		// Git makes no merge of more than two by itself that could be compared.
		if two := strings.Fields(parents); len(own) > 0 && len(two) == 2 {
			if own, err = byHand(ctx, p.Clone, two[0], two[1], merge, own, paths...); err != nil {
				return nil, err
			}
		}
		files = append(files, own...)
	}

	if p.Merged == "" {
		if known, err = workspace.Git(ctx, p.Clone, "merge-base", base, p.Commit); err != nil {
			return nil, fmt.Errorf("finding where the work left the base branch: %w", err)
		}
	}
	result, err := differ(ctx, p.Clone, known, p.Commit, paths...)
	if err != nil {
		return nil, err
	}
	// What the branch had before the job stays its own, beside what the base branch did.
	if p.Merged != "" && len(result) > 0 {
		if result, err = byHand(ctx, p.Clone, base, p.Merged, p.Commit, result, paths...); err != nil {
			return nil, err
		}
	}
	files = append(files, result...)
	slices.Sort(files)
	return slices.Compact(files), nil
}

// byHand returns those of the files that a commit has otherwise than git would when it
// merges the other two by itself. One with a conflict always counts.
func byHand(ctx context.Context, clone, ours, theirs, commit string, files []string, paths ...string) ([]string, error) {
	auto, err := workspace.AutoMerge(ctx, clone, ours, theirs)
	if err != nil {
		return nil, err
	}
	other, err := differ(ctx, clone, auto.Tree, commit, paths...)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(files, func(file string) bool {
		return !slices.Contains(other, file) && !slices.Contains(auto.Conflicts, file)
	}), nil
}

// differ returns the files at or under some paths that two commits or trees have otherwise.
func differ(ctx context.Context, clone, a, b string, paths ...string) ([]string, error) {
	files, err := workspace.Git(ctx, clone, append([]string{"--literal-pathspecs", "diff-tree", "-r", "-z", "--name-only", a, b, "--"}, paths...)...)
	if err != nil {
		return nil, fmt.Errorf("comparing the work with the base branch: %w", err)
	}
	return split(files), nil
}

// compared returns the files at or under some paths that commits have otherwise than their parents.
func compared(ctx context.Context, clone, commits string, paths ...string) ([]string, error) {
	if commits == "" {
		return nil, nil // git would print an empty line back
	}
	var out strings.Builder
	if err := workspace.GitStream(ctx, clone, strings.NewReader(commits+"\n"), &out,
		append([]string{"--literal-pathspecs", "diff-tree", "--stdin", "--root", "-r", "-c", "-z", "--no-commit-id", "--name-only", "--"}, paths...)...); err != nil {
		return nil, fmt.Errorf("looking at the commits that are about to be pushed: %w", err)
	}
	return split(out.String()), nil
}

func split(files string) []string {
	return strings.FieldsFunc(files, func(r rune) bool { return r == 0 })
}

// names lists files for a message, but not hundreds of them.
func names(files []string) string {
	const most = 5
	shown := job.Printable(strings.Join(files[:min(len(files), most)], ", "))
	if more := len(files) - most; more > 0 {
		shown += fmt.Sprintf(" and %d more", more)
	}
	return shown
}

// finder looks for tokens in what is written to it, also for one that is split
// between two writes.
type finder struct {
	tokens []string
	end    []byte // of what was written before
	found  bool
}

func (f *finder) Write(p []byte) (int, error) {
	f.end = append(f.end, p...)
	longest := 0
	for _, token := range f.tokens {
		f.found = f.found || bytes.Contains(f.end, []byte(token))
		longest = max(longest, len(token))
	}
	f.end = append(f.end[:0], f.end[max(0, len(f.end)-longest):]...)
	return len(p), nil
}
