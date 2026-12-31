package run

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/prompt"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// calmFor is how long nothing may have been merged before the schedule resolves a conflict.
// During a round of merges, each of them could bring the next one.
const calmFor = 30 * time.Minute

// branches is how the branch of a pull request and the base branch stand to each other.
type branches struct {
	tip   string // the newest commit of the base branch
	start string // where the branch of the pull request ends
	from  string // the commit where that one left the base branch
	// conflicts are the files that git can't merge by itself.
	conflicts []string
	// Without a conflict, failed is the check that fails once the two are merged, and
	// untested says that nobody ran the checks on that merge yet.
	failed   *mergeFailure
	untested bool
	passed   bool // this run has seen the checks pass on it
}

// needsMerge says whether a run has to merge the base branch.
func (b branches) needsMerge() bool { return len(b.conflicts) > 0 || b.failed != nil }

// id names the conflict, or the merge that fails the checks, beside the comments that a
// follow-up was about. The commit in it changes once the base branch is merged. So a later
// push to either branch doesn't make another conflict of one that a run gave up on.
func (b branches) id() string {
	if len(b.conflicts) > 0 {
		return "conflict-" + b.from
	}
	return "failed-merge-" + b.from
}

// compare finds out how a pull request and the base branch go together, by two commits of
// the clone. It runs no checks, and only looks up what they said before.
func (r Runner) compare(ctx context.Context, repo job.Repo, number int, tip, start string) (branches, error) {
	b := branches{tip: tip, start: start}
	var err error
	if b.from, err = workspace.Git(ctx, r.clone(), "merge-base", tip, start); err != nil {
		return branches{}, fmt.Errorf("finding where it left the base branch: %w", err)
	}
	merged, err := workspace.AutoMerge(ctx, r.clone(), start, tip)
	if err != nil {
		return branches{}, err
	}
	b.conflicts = merged.Conflicts
	if len(b.conflicts) > 0 || b.from == tip || len(repo.Checks) == 0 {
		return b, nil
	}
	key, err := b.key(repo)
	if err != nil {
		return branches{}, err
	}
	last, err := readMergeTest(mergeTestPath(r.Home, r.Repo, number))
	if err != nil {
		return branches{}, err
	}
	if b.untested = last.Key != key; !b.untested {
		b.failed = last.Failed
	}
	return b, nil
}

// mergeTest is what the checks said about a pull request merged with the base branch. Only
// the last one of each pull request is kept.
type mergeTest struct {
	Key    string        `json:"key"`              // from branches.key
	Failed *mergeFailure `json:"failed,omitempty"` // nil when they passed
}

// mergeFailure is a check that failed twice on such a merge, or that took too long.
type mergeFailure struct {
	Command string `json:"command"`
	How     string `json:"how"`    // such as "ended with exit code 1"
	Output  string `json:"output"` // the end of it
}

// key stands for the merge and for what else can change the result of the checks on it.
func (b branches) key(repo job.Repo) (string, error) {
	return keyOf(b.start, b.tip, repo.Checks, repo.Env, repo.Hosts)
}

func mergeTestPath(home, repo string, number int) string {
	return filepath.Join(job.StateFolder(home, repo), "merges", strconv.Itoa(number)+".json")
}

// readMergeTest returns an empty one when there was none.
func readMergeTest(path string) (t mergeTest, err error) {
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return mergeTest{}, nil
	}
	if err != nil {
		return mergeTest{}, err
	}
	if err := json.Unmarshal(text, &t); err != nil {
		return mergeTest{}, fmt.Errorf("reading %s: %w; it can be deleted", path, err)
	}
	return t, nil
}

// merge runs checks on a pull request merged with the base branch, and keeps what they
// said. When they fail on the base branch too, the error is a BrokenError.
func (c checks) merge(ctx context.Context, number int, b *branches) error {
	commit, err := workspace.MergeCommit(ctx, c.space.Clone, b.start, b.tip)
	if err != nil {
		return err
	}
	what := fmt.Sprintf("pull request %d merged with %s", number, c.repo.Base)
	failed, err := c.onWork(ctx, what, commit, c.repo.Checks, &reviews{})
	if err != nil {
		return err
	}
	var test mergeTest
	if failed == nil {
		fmt.Fprintf(c.runner.Out, "The checks pass on %s.\n", what)
	} else {
		fmt.Fprintf(c.runner.Out, "On %s, %v\n", what, failed)
		if err := c.base(ctx, c.repo.Checks, ChecksFail); err != nil {
			return err
		}
		test.Failed = &mergeFailure{Command: failed.command, How: failed.how, Output: failed.end(toldEnd)}
	}
	if test.Key, err = b.key(c.repo); err != nil {
		return err
	}
	text, err := json.Marshal(test)
	if err == nil {
		err = job.Keep(mergeTestPath(c.runner.Home, c.runner.Repo, number), text)
	}
	if err != nil {
		return fmt.Errorf("keeping what the checks said about %s: %w", what, err)
	}
	b.failed, b.untested, b.passed = test.Failed, false, failed == nil
	return nil
}

// untestedMerge is a pull request that has to be tested with the base branch.
type untestedMerge struct {
	number int
	branches
}

// testMerge is merge outside of a run. It uses no session, and changes nothing on GitHub
// but the labels that say whose turn it is.
func (r Runner) testMerge(ctx context.Context, m untestedMerge) error {
	repo, theJob, err := r.approved()
	if err != nil {
		return err
	}
	what := Apart{What: fmt.Sprintf("testing pull request %d merged with the base branch %s", m.number, repo.Base), Pull: m.number}
	err = r.apart(ctx, repo, theJob, what, func(r Runner, space workspace.Workspace, _ string) error {
		checks := checks{runner: r, space: space, tip: m.tip, repo: repo, limit: theJob.ChecksLimit}
		return checks.merge(ctx, m.number, &m.branches)
	})
	if err == nil { // at once, because the shift can end before its next choice
		r.correctTurns(ctx, m.number)
	}
	return err
}

// conflicts finds those of pull requests, and the merges that fail the checks. It fetches
// the base branch once.
type conflicts struct {
	runner Runner
	repo   job.Repo
	tip    string // its newest commit, once it is fetched
}

// of compares a pull request with the base branch. One that goes into another branch has
// no conflict that the runner resolves.
func (c *conflicts) of(ctx context.Context, pull Pull) (branches, error) {
	if pull.Base != c.repo.Base {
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
		if c.tip, err = c.runner.Tracker.Fetch(ctx, clone, c.repo.Base); err != nil {
			return branches{}, err
		}
	}
	start := pull.Commit
	if _, err := workspace.Git(ctx, clone, "cat-file", "-e", start+"^{commit}"); err != nil {
		if start, err = c.runner.Tracker.Fetch(ctx, clone, pull.Branch); err != nil {
			return branches{}, err
		}
	}
	return c.runner.compare(ctx, c.repo, pull.Number, c.tip, start)
}

// calmAt returns when nothing will have been merged into the base branch for a while, or
// zero if that is so now. It goes by the date of the newest commit there, which GitHub sets
// when it merges.
func (c *conflicts) calmAt(ctx context.Context) (time.Time, error) {
	said, err := workspace.Git(ctx, c.runner.clone(), "show", "--no-patch", "--format=%ct", c.tip)
	if err != nil {
		return time.Time{}, err
	}
	seconds, err := strconv.ParseInt(said, 10, 64)
	if err != nil {
		return time.Time{}, err
	}
	// Somebody's clock can be wrong, and that must not hold a conflict back for long.
	merged := time.Unix(seconds, 0)
	if c.runner.Clock.Now().Sub(merged).Abs() >= calmFor {
		return time.Time{}, nil
	}
	return merged.Add(calmFor), nil
}

// decide settles what the run is about, now that both branches are compared: the comments
// that wait for an answer, the conflict or the merge that fails the checks, or both. The
// error is that there is neither. When the merge is still untested after this, the run has
// to test it and decide again.
func (r Runner) decide(pull *followed, base string) error {
	// With comments to answer, everything that is still open counts again. A person who
	// started the run needs no label to hand them over.
	comments := len(pull.unanswered) > 0 && (!r.Scheduled || pull.coversComments(pull.said))
	_, before := pull.handled[pull.id()]
	if r.Scheduled && !comments && !pull.covers(pull.said, pull.id()) {
		pull.conflicts, pull.failed, pull.untested = nil, nil, false
	}
	if comments && !before {
		pull.untested = false // the comments don't wait for that, and a later start does it
	}
	if !comments && !pull.needsMerge() && !pull.untested {
		has := "no new comment"
		if len(pull.unanswered) > 0 {
			has = "no new comment that a person handed over with the label " + r.kept.ready
		}
		why := fmt.Sprintf("pull request %d has %s and no new conflict with %s", pull.Number, has, base)
		if pull.passed {
			why += ", and the checks pass once the two are merged"
		}
		return cancelledError{fmt.Errorf("the run was cancelled, because %s", why)}
	}
	if !comments {
		// Nobody handed those over, or a run gave up on them and nobody did so since.
		pull.earlier = slices.SortedStableFunc(slices.Values(slices.Concat(pull.unanswered, pull.earlier)),
			func(a, b Comment) int { return a.At.Compare(b.At) })
		pull.unanswered = nil
	}
	about := pull.needsMerge() || pull.untested
	r.kept.OnlyConflict = !comments
	r.kept.FailedMerge = about && len(pull.conflicts) == 0
	r.kept.testing, r.kept.gaveUp = pull.untested && !comments, before
	r.kept.ids = append([]string{}, pull.ids()...) // not nil, because they are settled
	if pull.needsMerge() {                         // a merge that no check failed on is nothing to give up on
		r.kept.ids = append(r.kept.ids, pull.id())
	}
	return nil
}

// openIDs returns what a follow-up would be about that ended before it was settled.
// Untested says that nobody ran the checks on its merge with the base branch yet.
func (r Runner) openIDs(ctx context.Context, pull Pull, repo job.Repo) (ids []string, untested bool, err error) {
	said, err := reader{r.Tracker, map[string]bool{}}.said(ctx, pull)
	if err != nil {
		return nil, false, err
	}
	ids = said.ids()
	b, err := (&conflicts{runner: r, repo: repo}).of(ctx, pull)
	if err != nil {
		return nil, false, err
	}
	if b.needsMerge() {
		ids = append(ids, b.id())
	}
	return ids, b.untested, nil
}

// startMerge has the base branch merged into the workspace as far as git can do that by
// itself, if the run is to resolve a conflict or to repair the merge.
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

// saidOfConflict is what the reply of a run says about the conflict, or about the merge
// that failed the checks, after what it says about the comments.
func (r Record) saidOfConflict(reply, base string, resolved bool) string {
	what := "The conflict with " + prompt.Code(base) + " is resolved."
	switch {
	case r.FailedMerge && resolved:
		what = "The checks failed once " + prompt.Code(base) + " was merged. It is merged now, and they pass."
	case r.FailedMerge:
		what = "The checks still fail once " + prompt.Code(base) + " is merged."
	case !resolved:
		what = "The conflict with " + prompt.Code(base) + " isn't resolved yet."
	}
	if resolved && !r.OnlyConflict {
		reply = cmp.Or(reply, answered)
	}
	return strings.TrimSpace(reply + "\n\n" + what)
}
