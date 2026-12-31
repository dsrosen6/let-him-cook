package github

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/run"
)

// ownIssuesQuery reads the open issues, newest first, to find one by its hidden tag.
const ownIssuesQuery = `
query($owner: String!, $name: String!, $after: String) {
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
// in label(name:), but not where a label is added or looked for. An empty base isn't
// looked for.
func (r Repo) Setup(ctx context.Context, base string, names ...string) (run.Setup, error) {
	owner, repo, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": repo}
	declared, asked := "", ""
	if base != "" {
		variables["ref"] = "refs/heads/" + base
		declared, asked = ", $ref: String!", "\n\t\tbase: ref(qualifiedName: $ref) { name }"
	}
	for i, name := range names {
		variables[fmt.Sprint("label", i)] = name
		declared += fmt.Sprintf(", $label%d: String!", i)
		asked += fmt.Sprintf("\n\t\tlabel%d: labels(first: 100, query: $label%d) { nodes { name } }", i, i)
	}
	query := "query($owner: String!, $name: String!" + declared + `) {
	repository(owner: $owner, name: $name) {
		hasIssuesEnabled` + asked + `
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
	err := r.reporting().query(ctx, query, variables, &page)
	if errors.Is(err, run.ErrNoAccess) {
		err = refused(fmt.Errorf("%w; the GitHub App can't read %s, and cook install says why", err, r.name))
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

// SaveLabel saves a label with the color that it has. That changes nothing, and GitHub
// takes it only from who can write.
func (r Repo) SaveLabel(ctx context.Context, name string) error {
	path := "/labels/" + url.PathEscape(name)
	var is struct {
		Color string `json:"color"`
	}
	err := r.call(ctx, http.MethodGet, path, nil, &is)
	if err == nil {
		err = r.call(ctx, http.MethodPatch, path, is, new(jsontext.Value))
	}
	if err != nil {
		return fmt.Errorf("saving the label %s unchanged: %w", name, err)
	}
	return nil
}

// CheckApp returns a run.BrokenError when the App can't work on the repo or lacks a
// permission. It signs in again, so that what a person changed since counts.
func (r Repo) CheckApp(ctx context.Context, workflows bool) error {
	r.forget()
	if _, err := r.signIn(ctx, false); err != nil || !workflows {
		return err
	}
	app, err := r.app()
	if err != nil {
		return err
	}
	found, err := r.server.installation(ctx, app, r.name, r.signIns.now())
	if err != nil {
		return err
	}
	return found.lacks(true)
}

// refused marks an error that a person has to end, with the App on GitHub or with its
// key on the server.
func refused(err error) error { return run.BrokenError{Cause: run.GitHubApp, Err: err} }

// reporting returns the repo for a report about a broken job, which has to get through
// also when the App lacks another permission than the one for issues.
func (r Repo) reporting() Repo {
	r.reports = true
	return r
}

// FindIssue returns the open issue of the runner's own whose text starts with the tag,
// or 0. Anyone can write a tag, so whose issue it is counts too.
func (r Repo) FindIssue(ctx context.Context, tag string) (int, error) {
	r = r.reporting()
	bot, err := r.bot(ctx)
	if err != nil {
		return 0, err
	}
	owner, name, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": name, "after": nil}
	for {
		var page struct {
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
			if person(issue.Author, bot).Own && strings.HasPrefix(issue.Body, tag) {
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
	if err := r.reporting().call(ctx, http.MethodPost, "/issues", send, &opened); err != nil {
		return 0, fmt.Errorf("opening an issue: %w", err)
	}
	return opened.Number, nil
}

// ReopenIssue gives an issue another text, and opens it again if it is closed.
func (r Repo) ReopenIssue(ctx context.Context, number int, body string) error {
	return r.reporting().changeIssue(ctx, number, map[string]string{"state": "open", "body": body})
}

// CloseIssue closes an issue as done.
func (r Repo) CloseIssue(ctx context.Context, number int) error {
	return r.changeIssue(ctx, number, map[string]string{"state": "closed", "state_reason": "completed"})
}

func (r Repo) changeIssue(ctx context.Context, number int, change map[string]string) error {
	return r.call(ctx, http.MethodPatch, fmt.Sprintf("/issues/%d", number), change, new(jsontext.Value))
}
