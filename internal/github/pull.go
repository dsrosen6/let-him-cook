package github

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/run"
)

// pullQuery reads a pull request with one page of its comments and one of its reviews.
// GitHub shows a review that isn't submitted yet only to its author. The totalCount of a pull request's events is that of all kinds.
const pullQuery = textFields + `
query($owner: String!, $name: String!, $number: Int!, $comments: String, $reviews: String) {
	repository(owner: $owner, name: $name) {
		pullRequest(number: $number) {
			url title state headRefName headRefOid baseRefName
			headRepository { nameWithOwner }
			...text
			userContentEdits(first: 100) { ...edits }
			renames: timelineItems(itemTypes: [RENAMED_TITLE_EVENT], last: 100) {
				totalCount: filteredCount
				nodes { ... on RenamedTitleEvent { at: createdAt by: actor { ...account } } }
			}
			labels(first: 100) { nodes { name } }
			labelings: timelineItems(itemTypes: [LABELED_EVENT], last: 100) {
				nodes { ... on LabeledEvent { createdAt actor { ...account } label { name } } }
			}
			assignedActors(first: 10) { nodes { ...account } }
			comments(first: 50, after: $comments) {
				pageInfo { hasNextPage endCursor }
				nodes { id ...text userContentEdits(first: 100) { ...edits } }
			}
			reviews(first: 20, after: $reviews) {
				pageInfo { hasNextPage endCursor }
				nodes {
					id state submittedAt
					...text
					userContentEdits(first: 100) { ...edits }
					comments(first: 100) {
						totalCount
						nodes { path line originalLine diffHunk ...text userContentEdits(first: 100) { ...edits } }
					}
				}
			}
		}
	}
}`

type pull struct {
	Address string      `json:"url"`
	Title   string      `json:"title"`
	State   string      `json:"state"`
	Branch  string      `json:"headRefName"`
	Base    string      `json:"baseRefName"`
	Commit  string      `json:"headRefOid"`
	Head    *repository `json:"headRepository"` // null when it was deleted
	text    `json:",inline"`
	Renames edits `json:"renames"`
	Labels  struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	Labelings labelings `json:"labelings"`
	Assignees struct {
		Nodes []account `json:"nodes"`
	} `json:"assignedActors"`
	Comments struct {
		Page  pageInfo `json:"pageInfo"`
		Nodes []struct {
			ID   string `json:"id"`
			text `json:",inline"`
		} `json:"nodes"`
	} `json:"comments"`
	Reviews struct {
		Page  pageInfo `json:"pageInfo"`
		Nodes []review `json:"nodes"`
	} `json:"reviews"`
}

type review struct {
	ID          string     `json:"id"`
	State       string     `json:"state"`
	SubmittedAt *time.Time `json:"submittedAt"`
	text        `json:",inline"`
	Comments    struct {
		Total int `json:"totalCount"`
		Nodes []struct {
			File         string `json:"path"`
			Line         *int   `json:"line"` // null when the line changed since
			OriginalLine *int   `json:"originalLine"`
			Diff         string `json:"diffHunk"`
			text         `json:",inline"`
		} `json:"nodes"`
	} `json:"comments"`
}

// Pull returns a pull request as it is now, with all its comments and submitted reviews.
func (r Repo) Pull(ctx context.Context, number int) (run.Pull, error) {
	bot, err := r.bot(ctx)
	if err != nil {
		return run.Pull{}, err
	}
	owner, name, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": name, "number": number, "comments": nil, "reviews": nil}
	var got run.Pull
	for first := true; ; first = false {
		var page struct {
			Repository struct {
				Pull *pull `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := r.query(ctx, pullQuery, variables, &page); err != nil {
			return run.Pull{}, err
		}
		found := page.Repository.Pull
		if found == nil {
			return run.Pull{}, errors.New("GitHub's answer holds no pull request")
		}
		if first {
			got = run.Pull{Number: number, Address: found.Address, Title: found.Title, Branch: found.Branch, Commit: found.Commit, Base: found.Base,
				Body: r.text(found.text, r.name, bot), Labelings: found.Labelings.read(bot)}
			got.Body.Edits = append(got.Body.Edits, found.Renames.read(bot)...)
			got.Open, got.Merged = found.State == "OPEN", found.State == "MERGED"
			for _, label := range found.Labels.Nodes {
				got.Labels = append(got.Labels, label.Name)
			}
			for _, assignee := range found.Assignees.Nodes {
				got.Assignees = append(got.Assignees, assignee.Login)
			}
			if found.Head != nil {
				got.Issue = run.BuiltFor(found.Body, got.Body.Author, found.Head.Name, r.name)
			}
		}
		for _, c := range found.Comments.Nodes {
			got.Comments = append(got.Comments, run.Comment{ID: c.ID, Text: r.text(c.text, r.name, bot)})
		}
		for _, review := range found.Reviews.Nodes {
			if review.SubmittedAt != nil && review.State != "PENDING" {
				got.Comments = append(got.Comments, r.review(review, bot))
			}
		}
		if !found.Comments.Page.More && !found.Reviews.Page.More {
			return got, nil
		}
		// After its last page a list has no new end, and goes on being empty.
		for list, end := range map[string]string{"comments": found.Comments.Page.End, "reviews": found.Reviews.Page.End} {
			if end != "" {
				variables[list] = end
			}
		}
	}
}

func (r Repo) review(v review, bot string) run.Comment {
	got := run.Comment{ID: v.ID, Text: r.text(v.text, r.name, bot), Cut: v.Comments.Total - len(v.Comments.Nodes),
		Verdict: strings.ToLower(strings.ReplaceAll(v.State, "_", " "))}
	got.At = *v.SubmittedAt
	for _, c := range v.Comments.Nodes {
		line := run.LineComment{Text: r.text(c.text, r.name, bot), File: c.File, Diff: c.Diff}
		switch {
		case c.Line != nil:
			line.Line = *c.Line
		case c.OriginalLine != nil:
			line.Line = *c.OriginalLine
		}
		got.Lines = append(got.Lines, line)
	}
	return got
}

// Rewrite gives a pull request another title and text.
func (r Repo) Rewrite(ctx context.Context, number int, title, body string) error {
	send := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}{title, body}
	return r.call(ctx, http.MethodPatch, fmt.Sprintf("/pulls/%d", number), send, new(jsontext.Value))
}
