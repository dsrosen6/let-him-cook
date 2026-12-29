package main

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"fmt"
	"html"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
)

// This file is the part of the fake GitHub that reads issues. Its answers have the
// shape that GitHub's had on 2026-12-27.

// queryIssue answers the GraphQL queries that cook makes. Anything else is a
// request that the fake doesn't know, above all a mutation.
func (g *fakeGitHub) queryIssue(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return // cook hung up
	}
	var asked struct {
		Query     string `json:"query"`
		Variables struct {
			Label  string  `json:"label"`
			Owner  string  `json:"owner"`
			Name   string  `json:"name"`
			Number int     `json:"number"`
			After  *string `json:"after"`

			Comments *string `json:"comments"`
			Reviews  *string `json:"reviews"`
		} `json:"variables"`
	}
	err = json.Unmarshal(body, &asked)
	v := asked.Variables
	known := err == nil && !strings.Contains(asked.Query, "mutation")
	if known && (g.queryBroken(w, asked.Query, body, g.permits(r, "contents")) || g.queryClosed(w, asked.Query, body)) {
		return
	}
	switch {
	case known && strings.Contains(asked.Query, "labelled: "):
		g.queryLabelled(w, strings.Contains(asked.Query, "pullRequests("), v.Label, v.After)
		return
	case known && strings.Contains(asked.Query, "pullRequests(states: OPEN"):
		g.queryPulls(w, v.After)
		return
	case known && strings.Contains(asked.Query, "pullRequest(number: $number)"):
		g.queryPull(w, v.Number, v.Comments, v.Reviews)
		return
	case known && strings.Contains(asked.Query, "issues(states: OPEN"):
		g.queryMarked(w, v.Label, v.After)
		return
	case !known || !strings.Contains(asked.Query, "issue(number: $number)"):
		r.Body = io.NopCloser(bytes.NewReader(body))
		g.unknown(w, r)
		return
	}
	if strings.Contains(asked.Query, "closedByPullRequestsReferences") {
		g.queryStanding(w, v.Number)
		return
	}
	g.mu.Lock()
	before := g.asked
	if g.handedOut[v.Number] {
		before = g.again
	}
	g.handedOut[v.Number] = true
	g.mu.Unlock()
	if before != nil {
		before()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	issue, ok := g.issues[fmt.Sprintf("%s/%s#%d", v.Owner, v.Name, v.Number)]
	if !ok {
		respond(w, http.StatusOK, map[string]any{
			"data": map[string]any{"repository": map[string]any{"issue": nil}},
			"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []string{"repository", "issue"},
				"message": fmt.Sprintf("Could not resolve to an Issue with the number of %d.", v.Number)}},
		})
		return
	}

	const page = 2
	start := 0
	if v.After != nil {
		start, _ = strconv.Atoi(*v.After)
	}
	end := min(start+page, len(issue.comments))
	comments := []any{}
	for _, comment := range issue.comments[start:end] {
		comments = append(comments, g.text(comment))
	}
	found := g.text(issue.fakeText)
	found["title"] = issue.title
	found["comments"] = map[string]any{
		"nodes":    comments,
		"pageInfo": map[string]any{"hasNextPage": end < len(issue.comments), "endCursor": strconv.Itoa(end)},
	}
	renames := editsBy(issue.renamedBy, "")
	found["renames"] = map[string]any{"totalCount": len(renames), "nodes": renames}
	found["parent"] = nil
	if repo, number, ok := strings.Cut(issue.parent, "#"); ok {
		n, _ := strconv.Atoi(number)
		found["parent"] = map[string]any{"number": n, "repository": map[string]any{"nameWithOwner": repo}}
	}
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{
		"repository": map[string]any{"issue": found},
	}})
}

func (g *fakeGitHub) text(t fakeText) map[string]any {
	if t.by == "" {
		t.by = "maintainer"
	}
	edits := editsBy(t.editedBy, t.editedAt)
	text := map[string]any{
		"createdAt": cmp.Or(t.at, "2026-12-27T10:30:00Z"),
		"body":      t.body, "bodyHTML": g.render(t.body), "author": account(t.by), "editor": nil, "lastEditedAt": nil,
		"userContentEdits": map[string]any{"totalCount": len(edits) + t.edits, "nodes": edits},
	}
	if len(t.editedBy) > 0 {
		text["editor"], text["lastEditedAt"] = account(t.editedBy[len(t.editedBy)-1]), cmp.Or(t.editedAt, editTime)
	}
	return text
}

const editTime = "2026-12-27T11:00:00Z"

// editsBy lists an edit by each account.
func editsBy(names []string, at string) []any {
	edits := []any{}
	for _, name := range names {
		edits = append(edits, map[string]any{"at": cmp.Or(at, editTime), "by": account(name)})
	}
	return edits
}

func account(name string) any {
	if name == "" || name == "deleted" {
		return nil
	}
	if bot, ok := strings.CutSuffix(name, "[bot]"); ok {
		return map[string]any{"__typename": "Bot", "login": bot}
	}
	return map[string]any{"__typename": "User", "login": name}
}

var rendered = regexp.MustCompile(`!\[\]\((\S+)\)|([\w-]+/[\w-]+)?(#|PR |link to )(\d+)`)

// render turns images and mentions into HTML, as far as cook reads it.
func (g *fakeGitHub) render(markdown string) string {
	var b strings.Builder
	rest := 0
	for _, m := range rendered.FindAllStringSubmatchIndex(markdown, -1) {
		b.WriteString(html.EscapeString(markdown[rest:m[0]]))
		rest = m[1]
		if m[2] >= 0 {
			src := markdown[m[2]:m[3]]
			if id, ok := strings.CutPrefix(src, g.url+"/user-attachments/assets/"); ok {
				src = g.url + "/signed/755061889-" + id + ".png?jwt=made-up"
			}
			fmt.Fprintf(&b, `<img width="8" alt="image" src="%s" style="max-width: 100%%;">`, html.EscapeString(src))
			continue
		}
		repo, kind, class := "owner/repo", "issues", "issue-link js-issue-link"
		if m[4] >= 0 {
			repo = markdown[m[4]:m[5]]
		}
		number := markdown[m[8]:m[9]]
		switch markdown[m[6]:m[7]] {
		case "PR ":
			kind = "pull"
		case "link to ": // with a text of its own, and to a comment
			class, number = "", number+"#issuecomment-1"
		}
		fmt.Fprintf(&b, `<a class="%s" href="%s/%s/%s/%s">%s</a>`,
			class, g.url, repo, kind, number, html.EscapeString(markdown[m[0]:m[1]]))
	}
	b.WriteString(html.EscapeString(markdown[rest:]))
	return b.String()
}

func (g *fakeGitHub) getPermission(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	permission, ok := g.access[r.PathValue("account")]
	if !ok {
		respond(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	respond(w, http.StatusOK, map[string]string{"permission": permission})
}

// getAttachment serves only an address that GitHub signed.
func (g *fakeGitHub) getAttachment(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, id, _ := strings.Cut(strings.TrimSuffix(r.PathValue("name"), ".png"), "-")
	content, ok := g.files[id]
	if !ok || r.URL.Query().Get("jwt") != "made-up" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, _ = io.WriteString(w, content) // cook may have hung up
}

// getFile serves a file of the repo at a branch, and only as itself.
func (g *fakeGitHub) getFile(w http.ResponseWriter, r *http.Request) {
	file := r.URL.Query().Get("ref") + ":" + r.PathValue("path")
	content, err := exec.CommandContext(r.Context(), "git", "-C", g.repo, "show", file).Output()
	if err != nil || r.Header.Get("Accept") != "application/vnd.github.raw+json" {
		respond(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	_, _ = w.Write(content) // cook may have hung up
}
