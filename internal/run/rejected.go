package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// rejected is an earlier pull request for the issue that was closed without being
// merged, with the comments that count, oldest first.
type rejected struct {
	number   int
	comments []Comment
	leftOut  int
}

// rejections reads the rejected pull requests that runs of this server opened for an
// issue, oldest first.
func (r Runner) rejections(ctx context.Context, access reader, issue int) ([]rejected, error) {
	runs, err := records(r.Home, r.Repo, func(n int) bool { return n == issue })
	if err != nil {
		return nil, fmt.Errorf("looking for earlier runs of issue %d: %w", issue, err)
	}
	var all []rejected
	for _, record := range runs {
		number := record.pull()
		if number == 0 {
			continue
		}
		pull, err := r.Tracker.Pull(ctx, number)
		if errors.Is(err, ErrNoAccess) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading pull request %d, an earlier one for issue %d: %w", number, issue, err)
		}
		if pull.Open || pull.Merged {
			continue
		}
		said, err := access.said(ctx, pull)
		if err != nil {
			return nil, err
		}
		comments := slices.Concat(said.earlier, said.unanswered)
		slices.SortStableFunc(comments, func(a, b Comment) int { return a.At.Compare(b.At) })
		if len(comments)+said.leftOut > 0 {
			all = append(all, rejected{number, comments, said.leftOut})
		}
	}
	return all, nil
}

func (r rejected) render(b *strings.Builder, mark string) {
	say := func(format string, args ...any) { fmt.Fprintf(b, format, args...) }
	if len(r.comments) > 0 {
		say("\nPull request %d was an earlier attempt at this issue, and was closed without being merged. "+
			"Its changes aren't in the repo. Take into account what was said there:\n\n", r.number)
		say("<rejected-%s pull_request=\"%d\">\n", mark, r.number)
		for _, comment := range r.comments {
			comment.render(b, mark, "")
		}
		say("</rejected-%s>\n", mark)
	}
	if r.leftOut > 0 {
		say("\nLeft out of pull request %d, an earlier attempt at this issue: %d of its comments. Only text from people with write access to this repo is copied.\n", r.number, r.leftOut)
	}
	found := kindsIn(slices.DeleteFunc(textsOf(r.comments), Text.byRunner))
	where := fmt.Sprintf("the comments on pull request %d", r.number)
	for _, line := range []string{found.removedFrom(where), found.hardToSeeOn("in "+where, "wrote them")} {
		if line != "" {
			say("\n%s\n", line)
		}
	}
}
