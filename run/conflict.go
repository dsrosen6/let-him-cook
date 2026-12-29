package run

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/prompt"
	"github.com/dsrosen6/let-him-cook/workspace"
)

// calm is how long nothing may have been merged before the schedule resolves a conflict.
// During a round of merges, each of them could bring the next one.
const calm = 30 * time.Minute

// branches is how the branch of a pull request and the base branch stand to each other.
type branches struct {
	tip   string // the newest commit of the base branch
	start string // where the branch of the pull request ends
	from  string // the commit where that one left the base branch
	// conflicts are the files that git can't merge by itself.
	conflicts []string
}

// id names the conflict beside the comments that a follow-up was about. The commit in it
// changes once the base branch is merged. So a later push to either branch doesn't make
// another conflict of one that a run gave up on.
func (b branches) id() string { return "conflict-" + b.from }

// compare finds the conflicts between two commits of the clone.
func compare(ctx context.Context, clone, tip, start string) (branches, error) {
	b := branches{tip: tip, start: start}
	var err error
	if b.from, err = workspace.Git(ctx, clone, "merge-base", tip, start); err != nil {
		return branches{}, fmt.Errorf("finding where it left the base branch: %w", err)
	}
	merged, err := workspace.AutoMerge(ctx, clone, start, tip)
	b.conflicts = merged.Conflicts
	return b, err
}

// conflicts finds those of pull requests. It fetches the base branch once.
type conflicts struct {
	runner Runner
	base   string // the base branch
	tip    string // its newest commit, once it is fetched
}

// of compares a pull request with the base branch. One that goes into another branch has
// no conflict that the runner resolves.
func (c *conflicts) of(ctx context.Context, pull Pull) (branches, error) {
	if pull.Base != c.base {
		return branches{}, nil
	}
	b, err := c.look(ctx, pull)
	if err != nil {
		err = fmt.Errorf("looking whether pull request %d has a conflict: %w", pull.Number, err)
	}
	return b, err
}

func (c *conflicts) look(ctx context.Context, pull Pull) (branches, error) {
	clone := c.runner.clone()
	unlock, err := workspace.LockClone(ctx, clone)
	if err != nil {
		return branches{}, err
	}
	defer unlock()
	if c.tip == "" {
		if err := workspace.InitClone(ctx, clone); err != nil {
			return branches{}, err
		}
		if c.tip, err = c.runner.Tracker.Fetch(ctx, clone, c.base); err != nil {
			return branches{}, err
		}
	}
	start := pull.Commit
	if _, err := workspace.Git(ctx, clone, "cat-file", "-e", start+"^{commit}"); err != nil {
		if start, err = c.runner.Tracker.Fetch(ctx, clone, pull.Branch); err != nil {
			return branches{}, err
		}
	}
	return compare(ctx, clone, c.tip, start)
}

// isCalm says whether nothing was merged into the base branch for a while. It goes by the
// date of the newest commit there, which GitHub sets when it merges.
func (c *conflicts) isCalm(ctx context.Context) (bool, error) {
	said, err := workspace.Git(ctx, c.runner.clone(), "show", "--no-patch", "--format=%ct", c.tip)
	if err != nil {
		return false, err
	}
	seconds, err := strconv.ParseInt(said, 10, 64)
	if err != nil {
		return false, err
	}
	// Somebody's clock can be wrong, and that must not hold a conflict back for long.
	since := c.runner.Clock.Now().Sub(time.Unix(seconds, 0))
	return since.Abs() >= calm, nil
}

// decide settles what the run is about, now that both branches are fetched: the comments
// that wait for an answer, the conflict, or both. The error is that there is neither.
func (r Runner) decide(pull *followed, b branches, base string) error {
	if pull.Base == base {
		pull.branches = b
	}
	// With a new comment, everything that is still open counts again.
	comments := len(pull.unanswered) > 0 && (!r.Scheduled || pull.untried)
	if r.Scheduled && !comments && pull.handled[pull.id()] {
		pull.conflicts = nil
	}
	if !comments && len(pull.conflicts) == 0 {
		return cancelledError{fmt.Errorf("the run was cancelled, because pull request %d has no new comment and no new conflict with %s", pull.Number, base)}
	}
	if !comments {
		// A run gave up on those, and only their author can say more.
		pull.earlier = slices.SortedStableFunc(slices.Values(slices.Concat(pull.unanswered, pull.earlier)),
			func(a, b Comment) int { return a.At.Compare(b.At) })
		pull.unanswered = nil
	}
	r.kept.OnlyConflict = !comments
	r.kept.ids = pull.ids()
	if len(pull.conflicts) > 0 {
		r.kept.ids = append(r.kept.ids, pull.id())
	}
	return nil
}

// openIDs returns what a follow-up would be about that ended before it was settled.
func (r Runner) openIDs(ctx context.Context, pull Pull, base string) ([]string, error) {
	said, err := reader{r.Tracker, map[string]bool{}}.said(ctx, pull)
	if err != nil {
		return nil, err
	}
	ids := said.ids()
	b, err := (&conflicts{runner: r, base: base}).of(ctx, pull)
	if err != nil {
		return nil, err
	}
	if len(b.conflicts) > 0 {
		ids = append(ids, b.id())
	}
	return ids, nil
}

// startMerge has the base branch merged into the workspace as far as git can do that by
// itself, if the run is to resolve a conflict.
func startMerge(ctx context.Context, space workspace.Workspace, base string) error {
	if space.Merge == "" {
		return nil
	}
	if err := space.StartMerge(ctx, base); err != nil {
		return fmt.Errorf("starting to merge the base branch %s: %w", base, err)
	}
	return nil
}

// errNotMerged is the error of a session that didn't finish the merge.
var errNotMerged = errors.New("the session never finished the merge of the base branch")

// mergeCommit returns the first commit up to this one that has the base branch merged.
func mergeCommit(ctx context.Context, space workspace.Workspace, commit string) (string, error) {
	list, err := workspace.Git(ctx, space.Clone, "rev-list", "--topo-order", "--reverse", "--ancestry-path", "--min-parents=2",
		commit, "^"+space.Merge)
	first, _, _ := strings.Cut(list, "\n")
	if err == nil && first == "" {
		err = errNotMerged
	}
	return first, err
}

// saidOfConflict is what the reply of a run says about the conflict, after what it says
// about the comments.
func saidOfConflict(reply, base string, onlyConflict, resolved bool) string {
	what := "The conflict with " + prompt.Code(base) + " is resolved."
	switch {
	case !resolved:
		what = "The conflict with " + prompt.Code(base) + " isn't resolved yet."
	case !onlyConflict:
		reply = cmp.Or(reply, answered)
	}
	return strings.TrimSpace(reply + "\n\n" + what)
}
