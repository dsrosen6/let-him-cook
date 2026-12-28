package github

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/run"
)

// ownIssuesQuery reads the open issues, newest first, to find one by its hidden tag.
const ownIssuesQuery = `
query($owner: String!, $name: String!, $after: String) {
	viewer { login }
	repository(owner: $owner, name: $name) {
		all: issues(states: OPEN, first: 100, after: $after, orderBy: { field: CREATED_AT, direction: DESC }) {
			pageInfo { hasNextPage endCursor }
			nodes { number body author { __typename login } }
		}
	}
}`

type label struct {
	Name string `json:"name"`
}

type labels struct {
	Nodes []label `json:"nodes"`
}

// Setup returns what the repo has of what a job needs. GitHub minds the case of a name
// in label(name:), but not where a label is added or looked for.
func (r Repo) Setup(ctx context.Context, base string, names ...string) (run.Setup, error) {
	owner, repo, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": repo, "ref": "refs/heads/" + base}
	declared, asked := "", ""
	for i, name := range names {
		variables[fmt.Sprint("label", i)] = name
		declared += fmt.Sprintf(", $label%d: String!", i)
		asked += fmt.Sprintf("\n\t\tlabel%d: labels(first: 100, query: $label%d) { nodes { name } }", i, i)
	}
	query := "query($owner: String!, $name: String!, $ref: String!" + declared + `) {
	repository(owner: $owner, name: $name) {
		hasIssuesEnabled
		base: ref(qualifiedName: $ref) { name }` + asked + `
	}
}`
	var page struct {
		Repository struct {
			Issues bool      `json:"hasIssuesEnabled"`
			Base   *struct{} `json:"base"` // null when it is gone
			// Labels are the rest, by the names given above.
			Labels map[string]labels `json:",embed"`
		} `json:"repository"`
	}
	err := r.query(ctx, query, variables, &page)
	if errors.Is(err, run.ErrNoAccess) {
		err = refused(fmt.Errorf("%w; the GitHub token can't read %s, so replace it with: cook token github", err, r.name))
	}
	if err != nil {
		return run.Setup{}, err
	}
	setup := run.Setup{Issues: page.Repository.Issues, Base: page.Repository.Base != nil}
	for i, name := range names {
		found := page.Repository.Labels[fmt.Sprint("label", i)].Nodes
		if !slices.ContainsFunc(found, func(l label) bool { return strings.EqualFold(l.Name, name) }) {
			setup.Missing = append(setup.Missing, name)
		}
	}
	return setup, nil
}

// CheckToken returns a run.BrokenError when the saved token lacks something.
func (r Repo) CheckToken(ctx context.Context, workflows bool) error {
	token, err := r.token()
	if err != nil {
		return err
	}
	if err := r.server.CheckToken(ctx, r.name, token, workflows); err != nil {
		return fmt.Errorf("checking the GitHub token: %w; replace it with: cook token github", err)
	}
	return nil
}

// refused marks an error that only another token, or more permissions, can end.
func refused(err error) error { return run.BrokenError{Cause: run.GitHubToken, Err: err} }

// FindIssue returns the open issue of the runner's own whose text starts with the tag,
// or 0. Anyone can write a tag, so whose issue it is counts too.
func (r Repo) FindIssue(ctx context.Context, tag string) (int, error) {
	owner, name, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": name, "after": nil}
	for {
		var page struct {
			Viewer     account `json:"viewer"`
			Repository struct {
				All struct {
					Page  pageInfo `json:"pageInfo"`
					Nodes []struct {
						Number int      `json:"number"`
						Body   string   `json:"body"`
						Author *account `json:"author"`
					} `json:"nodes"`
				} `json:"all"`
			} `json:"repository"`
		}
		if err := r.query(ctx, ownIssuesQuery, variables, &page); err != nil {
			return 0, err
		}
		all := page.Repository.All
		for _, issue := range all.Nodes {
			if person(issue.Author, page.Viewer.Login).Own && strings.HasPrefix(issue.Body, tag) {
				return issue.Number, nil
			}
		}
		if !all.Page.More {
			return 0, nil
		}
		variables["after"] = all.Page.End
	}
}

// OpenIssue opens an issue and returns its number.
func (r Repo) OpenIssue(ctx context.Context, title, body string, labels []string) (int, error) {
	send := struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels"`
	}{title, body, labels}
	var opened struct {
		Number int `json:"number"`
	}
	if err := r.call(ctx, http.MethodPost, "/issues", send, &opened); err != nil {
		return 0, fmt.Errorf("opening an issue: %w", err)
	}
	return opened.Number, nil
}

// ReopenIssue gives an issue another text, and opens it again if it is closed.
func (r Repo) ReopenIssue(ctx context.Context, number int, body string) error {
	return r.changeIssue(ctx, number, map[string]string{"state": "open", "body": body})
}

// CloseIssue closes an issue as done.
func (r Repo) CloseIssue(ctx context.Context, number int) error {
	return r.changeIssue(ctx, number, map[string]string{"state": "closed", "state_reason": "completed"})
}

func (r Repo) changeIssue(ctx context.Context, number int, change map[string]string) error {
	return r.call(ctx, http.MethodPatch, fmt.Sprintf("/issues/%d", number), change, new(jsontext.Value))
}
