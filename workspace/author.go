package workspace

import (
	"context"
	"fmt"
	"strings"
)

// Author is whom commits are by.
type Author struct{ Name, Email string }

// WriteAs makes the run's commits again as the author's, each with its files and
// dates and with the message that the function returns, and returns the newest. The
// job account's automatic name and address, which hold the server's host name, are
// in none of them. The commits that were there before the run stay as they are, and so
// do those that it merged.
func (w Workspace) WriteAs(ctx context.Context, commit string, author Author, message func(string) string) (string, error) {
	args := []string{"rev-list", "--reverse", "--topo-order", commit, "^" + w.Start}
	if w.Merge != "" {
		args = append(args, "^"+w.Merge)
	}
	list, err := w.git(ctx, args...)
	if err != nil {
		return "", fmt.Errorf("listing the commits of the run: %w", err)
	}
	again := map[string]string{} // the new commit for each old one
	for _, old := range strings.Fields(list) {
		said, err := w.git(ctx, "show", "--no-patch", "--encoding=UTF-8", "--format=%T%n%P%n%aI%n%cI%n%B", old)
		if err != nil {
			return "", err
		}
		parts := strings.SplitN(said, "\n", 5)
		if len(parts) < 5 {
			return "", fmt.Errorf("git shows commit %s without a message", old)
		}
		args := []string{"-c", "core.hooksPath=/dev/null", "commit-tree", "--no-gpg-sign", "-F", "-"}
		for _, parent := range strings.Fields(parts[1]) {
			if made, ok := again[parent]; ok {
				parent = made
			}
			args = append(args, "-p", parent)
		}
		as := git{dir: w.Clone, in: strings.NewReader(message(parts[4])), env: append([]string{
			"GIT_AUTHOR_NAME=" + author.Name, "GIT_AUTHOR_EMAIL=" + author.Email, "GIT_AUTHOR_DATE=" + parts[2],
			"GIT_COMMITTER_NAME=" + author.Name, "GIT_COMMITTER_EMAIL=" + author.Email, "GIT_COMMITTER_DATE=" + parts[3],
		}, ownSettings...)}
		if again[old], err = as.run(ctx, append(args, parts[0])...); err != nil {
			return "", fmt.Errorf("making commit %s again: %w", old, err)
		}
	}
	made, ok := again[commit]
	if !ok {
		return "", fmt.Errorf("commit %s isn't one of the run's", commit)
	}
	return made, nil
}
