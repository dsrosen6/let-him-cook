package github

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/run"
)

// openPullsQuery reads which branches the open pull requests are about.
const openPullsQuery = `
query($owner: String!, $name: String!, $after: String) {
	repository(owner: $owner, name: $name) {
		open: pullRequests(first: 100, states: OPEN, after: $after) {
			pageInfo { hasNextPage endCursor }
			nodes { number headRefName baseRefName headRepository { nameWithOwner } }
		}
	}
}`

// pullEndQuery reads a pull request with the branch that it came from.
const pullEndQuery = `
query($owner: String!, $name: String!, $number: Int!, $ref: String!) {
	repository(owner: $owner, name: $name) {
		ref(qualifiedName: $ref) { target { oid } }
		pullRequest(number: $number) { state headRefName headRefOid headRepository { nameWithOwner } }
	}
}`

// rejectedQuery reads what was said on a pull request, with one page of its comments
// and one of its reviews. A pending review is shown to its author.
const rejectedQuery = `
fragment account on Actor { __typename login }
fragment edits on UserContentEditConnection { totalCount nodes { editor { ...account } } }
fragment text on Comment { body bodyHTML createdAt author { ...account } editor { ...account } lastEditedAt }
query($owner: String!, $name: String!, $number: Int!, $comments: String, $reviews: String) {
	viewer { login }
	repository(owner: $owner, name: $name) {
		pullRequest(number: $number) {
			state
			comments(first: 50, after: $comments) {
				pageInfo { hasNextPage endCursor }
				nodes { ...text userContentEdits(first: 100) { ...edits } }
			}
			reviews(first: 20, after: $reviews) {
				pageInfo { hasNextPage endCursor }
				nodes {
					state submittedAt
					...text
					userContentEdits(first: 100) { ...edits }
					comments(first: 100) {
						nodes { path line originalLine diffHunk ...text userContentEdits(first: 100) { ...edits } }
					}
				}
			}
		}
	}
}`

// closedPull is what the queries here read of a pull request.
type closedPull struct {
	Number int         `json:"number"`
	State  string      `json:"state"`
	Branch string      `json:"headRefName"`
	Base   string      `json:"baseRefName"`
	Commit string      `json:"headRefOid"`
	Repo   *repository `json:"headRepository"` // null when it was deleted
}

// head returns the branch, if it is in the repo itself.
func (p closedPull) head(repo string) string {
	if p.Repo == nil || !strings.EqualFold(p.Repo.Name, repo) {
		return ""
	}
	return p.Branch
}

type datedText struct {
	At   time.Time `json:"createdAt"`
	text `json:",inline"`
}

type submittedReview struct {
	State       string     `json:"state"`
	SubmittedAt *time.Time `json:"submittedAt"`
	datedText   `json:",inline"`
	Comments    struct {
		Nodes []struct {
			datedText    `json:",inline"`
			File         string `json:"path"`
			Line         *int   `json:"line"` // null when the line changed since
			OriginalLine *int   `json:"originalLine"`
			Diff         string `json:"diffHunk"`
		} `json:"nodes"`
	} `json:"comments"`
}

// OpenPulls returns all open pull requests of the repo.
func (r Repo) OpenPulls(ctx context.Context) ([]run.OpenPull, error) {
	owner, name, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": name, "after": nil}
	var all []run.OpenPull
	for {
		var page struct {
			Repository struct {
				Open *struct {
					Page  pageInfo     `json:"pageInfo"`
					Nodes []closedPull `json:"nodes"`
				} `json:"open"`
			} `json:"repository"`
		}
		if err := r.query(ctx, openPullsQuery, variables, &page); err != nil {
			return nil, err
		}
		open := page.Repository.Open
		if open == nil {
			// Whatever is missing here would be taken for closed.
			return nil, errors.New("GitHub's answer holds no pull requests")
		}
		for _, p := range open.Nodes {
			all = append(all, run.OpenPull{Number: p.Number, Head: p.head(r.name), Base: p.Base})
		}
		if !open.Page.More {
			return all, nil
		}
		variables["after"] = open.Page.End
	}
}

// PullEnd returns what became of a pull request, and where the branch ends now.
func (r Repo) PullEnd(ctx context.Context, number int, branch string) (run.PullEnd, error) {
	owner, name, _ := strings.Cut(r.name, "/")
	var page struct {
		Repository struct {
			Ref *struct {
				Target struct {
					ID string `json:"oid"`
				} `json:"target"`
			} `json:"ref"`
			Pull *closedPull `json:"pullRequest"`
		} `json:"repository"`
	}
	variables := map[string]any{"owner": owner, "name": name, "number": number, "ref": "refs/heads/" + branch}
	if err := r.query(ctx, pullEndQuery, variables, &page); err != nil {
		return run.PullEnd{}, err
	}
	pull := page.Repository.Pull
	if pull == nil {
		return run.PullEnd{}, errors.New("GitHub's answer holds no pull request")
	}
	end := run.PullEnd{Open: pull.State != "CLOSED" && pull.State != "MERGED", Head: pull.head(r.name), Commit: pull.Commit}
	if page.Repository.Ref != nil {
		end.Tip = page.Repository.Ref.Target.ID
	}
	return end, nil
}

// DeleteBranch deletes a branch on GitHub if it still ends at the commit. The lease is
// what has git refuse otherwise. It forces nothing, because no commit is pushed.
func (r Repo) DeleteBranch(ctx context.Context, clone, branch, commit string) error {
	if commit == "" {
		return errors.New("it isn't known where the branch should end") // git would then only want it to be there
	}
	ref := "refs/heads/" + branch
	_, err := r.git(ctx, clone, "push", "--quiet", "--force-with-lease="+ref+":"+commit, r.remote(), ":"+ref)
	return err
}

// Rejected returns the comments on a pull request that was closed without being merged,
// oldest first, with its submitted reviews and their comments on lines.
func (r Repo) Rejected(ctx context.Context, number int) (comments []run.PullComment, rejected bool, err error) {
	owner, name, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": name, "number": number, "comments": nil, "reviews": nil}
	var found []submitted
	for {
		var page struct {
			Viewer     account `json:"viewer"`
			Repository struct {
				Pull *struct {
					State    string `json:"state"`
					Comments struct {
						Page  pageInfo    `json:"pageInfo"`
						Nodes []datedText `json:"nodes"`
					} `json:"comments"`
					Reviews struct {
						Page  pageInfo          `json:"pageInfo"`
						Nodes []submittedReview `json:"nodes"`
					} `json:"reviews"`
				} `json:"pullRequest"`
			} `json:"repository"`
		}
		if err := r.query(ctx, rejectedQuery, variables, &page); err != nil {
			return nil, false, err
		}
		pull, viewer := page.Repository.Pull, page.Viewer.Login
		if pull == nil {
			return nil, false, errors.New("GitHub's answer holds no pull request")
		}
		if pull.State != "CLOSED" {
			return nil, false, nil
		}
		for _, c := range pull.Comments.Nodes {
			found = append(found, submitted{c.At, run.PullComment{Text: r.text(c.text, r.name, viewer)}})
		}
		for _, review := range pull.Reviews.Nodes {
			found = append(found, r.submitted(review, viewer)...)
		}
		if !pull.Comments.Page.More && !pull.Reviews.Page.More {
			break
		}
		// After its last page a list has no new end, and goes on being empty.
		for list, end := range map[string]string{"comments": pull.Comments.Page.End, "reviews": pull.Reviews.Page.End} {
			if end != "" {
				variables[list] = end
			}
		}
	}
	slices.SortStableFunc(found, func(a, b submitted) int { return a.at.Compare(b.at) })
	for _, s := range found {
		comments = append(comments, s.PullComment)
	}
	return comments, true, nil
}

type submitted struct {
	at time.Time
	run.PullComment
}

// submitted returns the texts of a review, or nothing of one that wasn't submitted.
func (r Repo) submitted(review submittedReview, viewer string) []submitted {
	if review.SubmittedAt == nil || review.State == "PENDING" {
		return nil
	}
	var all []submitted
	if strings.TrimSpace(review.Body) != "" { // a bare approval has none
		all = append(all, submitted{*review.SubmittedAt, run.PullComment{Text: r.text(review.text, r.name, viewer)}})
	}
	for _, c := range review.Comments.Nodes {
		comment := run.PullComment{Text: r.text(c.text, r.name, viewer), File: c.File, Diff: c.Diff}
		for _, line := range []*int{c.OriginalLine, c.Line} {
			if line != nil {
				comment.Line = *line
			}
		}
		all = append(all, submitted{*review.SubmittedAt, comment})
	}
	return all
}
