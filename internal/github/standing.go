package github

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/run"
)

// standingFields are what decides whether an issue can be built. GitHub allows 50
// blockers for one issue.
const standingFields = `
fragment standing on Issue {
	title state
	labels(first: 100) { nodes { name } }
	blockedBy(first: 50) { nodes { number state repository { nameWithOwner } } }
	subIssuesSummary { total }
	closedByPullRequestsReferences(first: 1, includeClosedPrs: false) { nodes { url } }
}`

const standingQuery = standingFields + `
query($owner: String!, $name: String!, $number: Int!) {
	repository(owner: $owner, name: $name) { issue(number: $number) { ...standing } }
}`

// pullsQuery reads the open pull requests for the runner's hidden tag. One that builds
// only a part of an issue wouldn't close it, so the issue itself doesn't name it.
const pullsQuery = `
query($owner: String!, $name: String!, $after: String) {
	repository(owner: $owner, name: $name) {
		pullRequests(states: OPEN, first: 100, after: $after) {
			pageInfo { hasNextPage endCursor }
			nodes { number url body author { __typename login } headRepository { nameWithOwner } }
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

type pageInfo struct {
	More bool   `json:"hasNextPage"`
	End  string `json:"endCursor"`
}

type openPulls struct {
	Page  pageInfo `json:"pageInfo"`
	Nodes []struct {
		Number  int         `json:"number"`
		Address string      `json:"url"`
		Body    string      `json:"body"`
		Author  *account    `json:"author"`
		Head    *repository `json:"headRepository"` // null when it was deleted
	} `json:"nodes"`
}

// Standing returns what decides whether an issue can be built now.
func (r Repo) Standing(ctx context.Context, number int) (run.Standing, error) {
	owner, name, _ := strings.Cut(r.name, "/")
	var page struct {
		Repository struct {
			Issue *standing `json:"issue"`
		} `json:"repository"`
	}
	if err := r.query(ctx, standingQuery, map[string]any{"owner": owner, "name": name, "number": number}, &page); err != nil {
		return run.Standing{}, err
	}
	if page.Repository.Issue == nil {
		return run.Standing{}, errors.New("GitHub's answer holds no issue")
	}
	got := page.Repository.Issue.read()
	if got.PullRequest != "" {
		return got, nil
	}
	pulls, err := r.OwnPulls(ctx)
	if err != nil {
		return run.Standing{}, err
	}
	if i := slices.IndexFunc(pulls, func(p run.OwnPull) bool { return p.Issue == number }); i >= 0 {
		got.PullRequest = pulls[i].Address
	}
	return got, nil
}

// OwnPulls returns the open pull requests that the runner opened.
func (r Repo) OwnPulls(ctx context.Context) ([]run.OwnPull, error) {
	bot, err := r.bot(ctx)
	if err != nil {
		return nil, err
	}
	owner, name, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": name, "after": nil}
	var own []run.OwnPull
	for {
		var page struct {
			Repository struct {
				Pulls openPulls `json:"pullRequests"`
			} `json:"repository"`
		}
		if err := r.query(ctx, pullsQuery, variables, &page); err != nil {
			return nil, err
		}
		pulls := page.Repository.Pulls
		for _, pull := range pulls.Nodes {
			if pull.Head == nil {
				continue
			}
			if issue := run.BuiltFor(pull.Body, person(pull.Author, bot), pull.Head.Name, r.name); issue != 0 {
				own = append(own, run.OwnPull{Number: pull.Number, Issue: issue, Address: pull.Address})
			}
		}
		if !pulls.Page.More {
			return own, nil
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
