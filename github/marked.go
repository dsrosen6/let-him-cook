package github

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/run"
)

// markedQuery reads the open issues with a label, and who added labels to them and
// edited them. The newest edits come first and the newest events last.
const markedQuery = standingFields + `
fragment account on Actor { __typename login }
query($owner: String!, $name: String!, $label: String!, $after: String) {
	viewer { login }
	repository(owner: $owner, name: $name) {
		issues(states: OPEN, labels: [$label], first: 20, after: $after, orderBy: { field: CREATED_AT, direction: ASC }) {
			pageInfo { hasNextPage endCursor }
			nodes {
				number
				...standing
				assignedActors(first: 10) { nodes { ...account } }
				labelings: timelineItems(itemTypes: [LABELED_EVENT], last: 100) {
					nodes { ... on LabeledEvent { createdAt actor { ...account } label { name } } }
				}
				renames: timelineItems(itemTypes: [RENAMED_TITLE_EVENT], last: 100) {
					totalCount
					nodes { ... on RenamedTitleEvent { at: createdAt by: actor { ...account } } }
				}
				userContentEdits(first: 100) { totalCount nodes { at: editedAt by: editor { ...account } } }
				editor { ...account }
				lastEditedAt
			}
		}
	}
}`

type edit struct {
	At time.Time `json:"at"`
	By *account  `json:"by"`
}

type edits struct {
	Total int    `json:"totalCount"`
	Nodes []edit `json:"nodes"`
}

// read returns the edits. Those that GitHub didn't list are older. Nothing is known of who
// made them, and one can have come as late as the oldest that is listed.
func (e edits) read(viewer string) []run.Edit {
	var all []run.Edit
	var oldest time.Time
	for _, node := range e.Nodes {
		all = append(all, run.Edit{By: person(node.By, viewer), At: node.At})
		if oldest.IsZero() || node.At.Before(oldest) {
			oldest = node.At
		}
	}
	if e.Total > len(e.Nodes) {
		all = append(all, run.Edit{At: oldest})
	}
	return all
}

type marked struct {
	Number    int `json:"number"`
	standing  `json:",inline"`
	Assignees struct {
		Nodes []account `json:"nodes"`
	} `json:"assignedActors"`
	Labelings struct {
		Nodes []struct {
			At    time.Time `json:"createdAt"`
			By    *account  `json:"actor"`
			Label struct {
				Name string `json:"name"`
			} `json:"label"`
		} `json:"nodes"`
	} `json:"labelings"`
	Renames      edits      `json:"renames"`
	Edits        edits      `json:"userContentEdits"`
	Editor       *account   `json:"editor"` // the last one
	LastEditedAt *time.Time `json:"lastEditedAt"`
}

// Marked returns the open issues with a label.
func (r Repo) Marked(ctx context.Context, label string) ([]run.Marked, error) {
	owner, name, _ := strings.Cut(r.name, "/")
	variables := map[string]any{"owner": owner, "name": name, "label": label, "after": nil}
	var all []run.Marked
	for {
		var page struct {
			Viewer     account `json:"viewer"`
			Repository struct {
				Issues struct {
					Page  pageInfo `json:"pageInfo"`
					Nodes []marked `json:"nodes"`
				} `json:"issues"`
			} `json:"repository"`
		}
		if err := r.query(ctx, markedQuery, variables, &page); err != nil {
			return nil, err
		}
		issues := page.Repository.Issues
		for _, issue := range issues.Nodes {
			all = append(all, issue.read(label, page.Viewer.Login))
		}
		if !issues.Page.More {
			return all, nil
		}
		variables["after"] = issues.Page.End
	}
}

// read returns the issue. Without an event for the label, such as after more than a
// hundred others, nothing is known of who added it.
func (m *marked) read(label, viewer string) run.Marked {
	got := run.Marked{Number: m.Number, Standing: m.standing.read()}
	for _, assignee := range m.Assignees.Nodes {
		got.Assignees = append(got.Assignees, assignee.Login)
	}
	for _, event := range m.Labelings.Nodes {
		if strings.EqualFold(event.Label.Name, label) {
			got.ReadyBy, got.ReadyAt = person(event.By, viewer), event.At
		}
	}
	got.Edits = slices.Concat(m.Renames.read(viewer), m.Edits.read(viewer))
	if m.LastEditedAt != nil {
		got.Edits = append(got.Edits, run.Edit{By: person(m.Editor, viewer), At: *m.LastEditedAt})
	}
	return got
}
