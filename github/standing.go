package github

import (
	"context"
	"errors"
	"strings"

	"github.com/dsrosen6/let-him-cook/run"
)

// standingQuery reads what decides whether an issue can be built. A pull request that
// builds only a part of it wouldn't close it, so the open ones are read too, for the
// runner's hidden tag. GitHub allows 50 blockers for one issue.
const standingQuery = `
query($owner: String!, $name: String!, $number: Int!, $after: String) {
	viewer { login }
	repository(owner: $owner, name: $name) {
		issue(number: $number) {
			title state
			labels(first: 100) { nodes { name } }
			blockedBy(first: 50) { nodes { number state repository { nameWithOwner } } }
			subIssuesSummary { total }
			closedByPullRequestsReferences(first: 1, includeClosedPrs: false) { nodes { url } }
		}
		pullRequests(states: OPEN, first: 100, after: $after) {
			pageInfo { hasNextPage endCursor }
			nodes { url body author { __typename login } headRepository { nameWithOwner } }
		}
	}
}`

type repository struct {
	Name string `json:"nameWithOwner"`
}

type standing struct {
	Title  string `json:"title"`
	State  string `json:"state"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	BlockedBy struct {
		Nodes []struct {
			Number     int        `json:"number"`
			State      string     `json:"state"`
			Repository repository `json:"repository"`
		} `json:"nodes"`
	} `json:"blockedBy"`
	SubIssues struct {
		Total int `json:"total"`
	} `json:"subIssuesSummary"`
	ClosedBy struct {
		Nodes []struct {
			Address string `json:"url"`
		} `json:"nodes"`
	} `json:"closedByPullRequestsReferences"`
}

type openPulls struct {
	Page struct {
		More bool   `json:"hasNextPage"`
		End  string `json:"endCursor"`
	} `json:"pageInfo"`
	Nodes []struct {
		Address string      `json:"url"`
		Body    string      `json:"body"`
		Author  *account    `json:"author"`
		Head    *repository `json:"headRepository"` // null when it was deleted
	} `json:"nodes"`
}

// Standing returns what decides whether an issue can be built now.
func (r Repo) Standing(ctx context.Context, number int) (run.Standing, error) {
	owner, name, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": name, "number": number, "after": nil}
	var got run.Standing
	for first := true; ; first = false {
		var page struct {
			Viewer     account `json:"viewer"`
			Repository struct {
				Issue *standing `json:"issue"`
				Pulls openPulls `json:"pullRequests"`
			} `json:"repository"`
		}
		if err := r.query(ctx, standingQuery, variables, &page); err != nil {
			return run.Standing{}, err
		}
		found := page.Repository.Issue
		if found == nil {
			return run.Standing{}, errors.New("GitHub's answer holds no issue")
		}
		if first {
			got = found.read()
		}
		pulls := page.Repository.Pulls
		for _, pull := range pulls.Nodes {
			if pull.Head != nil && got.PullRequest == "" &&
				run.BuiltFor(pull.Body, person(pull.Author, page.Viewer.Login), pull.Head.Name, r.name) == number {
				got.PullRequest = pull.Address
			}
		}
		if got.PullRequest != "" || !pulls.Page.More {
			return got, nil
		}
		variables["after"] = pulls.Page.End
	}
}

func (s *standing) read() run.Standing {
	got := run.Standing{Title: s.Title, SubIssues: s.SubIssues.Total}
	got.Open = s.State == "OPEN"
	for _, label := range s.Labels.Nodes {
		got.Labels = append(got.Labels, label.Name)
	}
	for _, blocker := range s.BlockedBy.Nodes {
		if blocker.State == "OPEN" {
			got.BlockedBy = append(got.BlockedBy, run.Ref{Repo: blocker.Repository.Name, Number: blocker.Number})
		}
	}
	if len(s.ClosedBy.Nodes) > 0 {
		got.PullRequest = s.ClosedBy.Nodes[0].Address
	}
	return got
}
