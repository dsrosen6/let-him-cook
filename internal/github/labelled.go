package github

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/run"
)

// labelledQueries read the open issues and the open pull requests with a label. GitHub
// has a cursor for each, so they are two.
var labelledQueries = map[bool]string{
	false: labelledQuery("issues"),
	true:  labelledQuery("pullRequests"),
}

func labelledQuery(kind string) string {
	return `
query($owner: String!, $name: String!, $label: String!, $after: String) {
	repository(owner: $owner, name: $name) {
		labelled: ` + kind + `(states: OPEN, labels: [$label], first: 100, after: $after) {
			pageInfo { hasNextPage endCursor }
			nodes { number title url }
		}
	}
}`
}

// Labelled returns the open issues and pull requests with a label, lowest number first.
func (r Repo) Labelled(ctx context.Context, label string) ([]run.Labelled, error) {
	owner, name, _ := strings.Cut(r.name, "/")
	var all []run.Labelled
	for pull, query := range labelledQueries {
		variables := map[string]any{"owner": owner, "name": name, "label": label, "after": nil}
		for {
			var page struct {
				Repository struct {
					Labelled struct {
						Page  pageInfo `json:"pageInfo"`
						Nodes []struct {
							Number  int    `json:"number"`
							Title   string `json:"title"`
							Address string `json:"url"`
						} `json:"nodes"`
					} `json:"labelled"`
				} `json:"repository"`
			}
			if err := r.query(ctx, query, variables, &page); err != nil {
				return nil, err
			}
			found := page.Repository.Labelled
			for _, node := range found.Nodes {
				all = append(all, run.Labelled{Number: node.Number, Title: node.Title, Address: node.Address, Pull: pull})
			}
			if !found.Page.More {
				break
			}
			variables["after"] = found.Page.End
		}
	}
	slices.SortFunc(all, func(a, b run.Labelled) int { return cmp.Compare(a.Number, b.Number) })
	return all, nil
}
