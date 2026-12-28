// Package limit refuses to publish what breaks a hard limit. It has the one check
// that everything goes through on its way to GitHub.
package limit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/workspace"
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
	Base string   // the base branch, which is never pushed to
	Lift []string // the hard limits that a person lifted for the job
	// Texts are what is sent once the branch is there, such as the text of its pull
	// request. A find in them has to stop the push too.
	Texts []string
}

// Push refuses a push that breaks a hard limit, and otherwise says whether it changes CI
// workflow files. The base is a commit that the work starts from, and what it holds is
// on GitHub already.
func (c *Check) Push(ctx context.Context, p Push, base string) (workflowsToo bool, err error) {
	if p.Branch == p.Base {
		return false, fmt.Errorf("%s is the base branch, and a job never pushes to it", p.Branch)
	}
	if err := c.Texts(append([]string{p.Branch}, p.Texts...)...); err != nil {
		return false, err
	}
	// The token comes first, because the other refusals name files.
	if err := c.objects(ctx, p, base); err != nil {
		return false, err
	}
	own, err := changed(ctx, p, base, job.Folder)
	if err != nil {
		return false, err
	}
	if len(own) > 0 {
		return false, Refusal{
			fmt.Sprintf("the work changes the job's own files, which a job may never do: %s", names(own)),
			"The work wasn't published, because it changes the job's own files in `" + job.Folder + "`, " +
				"which a job may never do. It is kept on the server.",
		}
	}
	ci, err := changed(ctx, p, base, workflows)
	if err != nil {
		return false, err
	}
	if len(ci) > 0 && !slices.Contains(p.Lift, job.CIWorkflows) {
		const fix = "lift = [\"" + job.CIWorkflows + "\"]"
		return false, Refusal{
			fmt.Sprintf("the work changes CI workflow files, which this job may not do: %s; "+
				"to allow it, set %s in job.toml, commit it and run: cook apply", names(ci), fix),
			"The work wasn't published, because it changes CI workflow files in `" + workflows + "`, " +
				"which this job may not do. It is kept on the server.\n\n" +
				"To allow such changes, set `" + fix + "` in the job's `job.toml`, commit it and run `cook apply`.",
		}
	}
	return len(ci) > 0, nil
}

// objects looks for the token in every git object of the push: files, the names of
// files, and commits with their messages and authors.
func (c *Check) objects(ctx context.Context, p Push, base string) error {
	sent, err := workspace.Git(ctx, p.Clone, "rev-list", "--objects", "--no-object-names", p.Commit, "--not", base)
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

// changed returns the files in a folder that the push changes. It looks at the
// result, and at each commit, because an undone change would be on GitHub as well.
// What came in by merging the base branch isn't a change.
func changed(ctx context.Context, p Push, base, folder string) ([]string, error) {
	commits, err := workspace.Git(ctx, p.Clone, "rev-list", p.Commit, "--not", base)
	if err != nil {
		return nil, fmt.Errorf("listing the commits that are about to be pushed: %w", err)
	}
	from, err := workspace.Git(ctx, p.Clone, "merge-base", base, p.Commit)
	if err != nil {
		return nil, fmt.Errorf("finding where the work left the base branch: %w", err)
	}
	// A line with two commits compares the first with the second. One with a single
	// commit compares it with its parents, and -c shows only those files of a merge
	// that are unlike the ones in every parent.
	var out strings.Builder
	if err := workspace.GitStream(ctx, p.Clone, strings.NewReader(commits+"\n"+p.Commit+" "+from+"\n"), &out,
		"diff-tree", "--stdin", "--root", "-r", "-c", "-z", "--no-commit-id", "--name-only", "--", folder); err != nil {
		return nil, fmt.Errorf("comparing the work with the base branch: %w", err)
	}
	files := strings.FieldsFunc(out.String(), func(r rune) bool { return r == 0 })
	slices.Sort(files)
	return slices.Compact(files), nil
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
