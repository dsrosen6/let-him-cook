package github

import (
	"context"
	"errors"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/run"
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
	_, err := r.git(ctx, clone, false, "push", "--quiet", "--force-with-lease="+ref+":"+commit, r.remote(), ":"+ref)
	return err
}
