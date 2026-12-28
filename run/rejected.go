package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// PullComment is a comment on a pull request, the text of a submitted review, or a
// review's comment on a line of the change.
type PullComment struct {
	Text
	File string // empty when it isn't on a line
	Line int    // in the version that was reviewed
	Diff string // the part of the change that ends at the line
}

// rejected is an earlier pull request for the issue that was closed without being
// merged, with the comments that count.
type rejected struct {
	number   int
	comments []PullComment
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
		comments, is, err := r.Tracker.Rejected(ctx, number)
		if errors.Is(err, ErrNoAccess) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading pull request %d, an earlier one for issue %d: %w", number, issue, err)
		}
		if !is {
			continue
		}
		found := rejected{number: number}
		for _, comment := range comments {
			// As on the issue, only the runner's questions say anything new.
			if comment.byRunner() && !comment.isQuestion() {
				continue
			}
			if counts, err := access.counts(ctx, comment.Text); err != nil {
				return nil, err
			} else if counts {
				found.comments = append(found.comments, comment)
			} else {
				found.leftOut++
			}
		}
		if len(found.comments)+found.leftOut > 0 {
			all = append(all, found)
		}
	}
	return all, nil
}

func (r rejected) texts() []Text {
	var texts []Text
	for _, comment := range r.comments {
		texts = append(texts, comment.Text)
	}
	return texts
}

// shownDiff is how many lines of the change are shown above a comment on a line.
const shownDiff = 8

func (r rejected) render(b *strings.Builder, mark string) {
	say := func(format string, args ...any) { fmt.Fprintf(b, format, args...) }
	if len(r.comments) > 0 {
		say("\nPull request %d was an earlier attempt at this issue, and was closed without being merged. "+
			"Its changes aren't in the repo. Take into account what was said there:\n\n", r.number)
		say("<rejected-%s pull_request=\"%d\">\n", mark, r.number)
		for _, comment := range r.comments {
			by := comment.Author.Name
			switch {
			case comment.isQuestion():
				by = "the runner, with a question from an earlier session"
			case comment.Author.Own:
				by = "the maintainer"
			}
			say("<comment-%s by=\"%s\">\n", mark, by)
			if comment.File != "" {
				lines := strings.Split(comment.Diff, "\n")
				say("On line %d of %q, where that attempt had:\n%s\n\n", comment.Line, comment.File, strings.Join(lines[max(0, len(lines)-shownDiff):], "\n"))
			}
			body, _ := comment.visible()
			say("%s\n</comment-%s>\n", strings.TrimSpace(body), mark)
		}
		say("</rejected-%s>\n", mark)
	}
	if r.leftOut > 0 {
		say("\nLeft out of pull request %d, an earlier attempt at this issue: %d comments. Only text from people with write access to this repo is copied.\n", r.number, r.leftOut)
	}
	if slices.ContainsFunc(r.texts(), func(t Text) bool { _, hidden := t.visible(); return hidden }) {
		say("\nRemoved from the comments on pull request %d: HTML comments that GitHub doesn't show on the page.\n", r.number)
	}
}
