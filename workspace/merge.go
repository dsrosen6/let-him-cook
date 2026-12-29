package workspace

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// MergeCommit makes the commit of a merge without a conflict in the runner's clone, and
// returns it. No ref leads to it.
func MergeCommit(ctx context.Context, clone, ours, theirs string) (string, error) {
	merged, err := AutoMerge(ctx, clone, ours, theirs)
	if err != nil {
		return "", err
	}
	if len(merged.Conflicts) > 0 {
		return "", fmt.Errorf("merging %s into %s: there are conflicts in %q", theirs, ours, merged.Conflicts)
	}
	return GitWith(ctx, clone, ownName, nil, "commit-tree", "-p", ours, "-p", theirs, "-m", "Try the merge", merged.Tree)
}

// Merged is what git makes of two commits by itself.
type Merged struct {
	// Tree has the files. One with a conflict has both sides in it, with git's marks.
	Tree      string
	Conflicts []string // the names of the files with one, sorted
}

// AutoMerge merges two commits of the runner's clone the way git merge does in a
// workspace at ours, and leaves every branch as it is.
func AutoMerge(ctx context.Context, clone, ours, theirs string) (Merged, error) {
	// A bare clone has no files to read attributes from, such as merge=union.
	said, err := Git(ctx, clone, "--attr-source="+ours, "merge-tree", "--write-tree", "--allow-unrelated-histories",
		"--no-messages", "--name-only", "-z", ours, theirs)
	if err != nil && exitCode(err) != 1 { // which says that there are conflicts
		return Merged{}, fmt.Errorf("merging %s into %s: %w", theirs, ours, err)
	}
	parts := strings.FieldsFunc(said, func(r rune) bool { return r == 0 })
	// Exit code 1 is also that of some errors.
	if len(parts) == 0 || !isCommit(parts[0]) || (err != nil) != (len(parts) > 1) {
		return Merged{}, fmt.Errorf("merging %s into %s, git said something unknown: %.200q", theirs, ours, said)
	}
	conflicts := parts[1:]
	slices.Sort(conflicts)
	return Merged{Tree: parts[0], Conflicts: slices.Compact(conflicts)}, nil
}
