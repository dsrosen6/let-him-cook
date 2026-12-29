package main

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// This file is the part of the fake GitHub that the report of a broken job needs. Its
// answers have the shape that GitHub's had on 2026-12-28.

// firstReport is the number of the first issue that cook opens on the fake GitHub.
const firstReport = 500

// queryBroken answers what cook asks about the setup of the repo and its own issues. The
// token may be one that can't read the contents of the repo.
func (g *fakeGitHub) queryBroken(w http.ResponseWriter, query string, body []byte, contents bool) bool {
	setup := strings.Contains(query, "hasIssuesEnabled")
	if !setup && !strings.Contains(query, "all: issues(states: OPEN") {
		return false
	}
	var asked struct {
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(body, &asked); err != nil {
		panic(err)
	}
	v := asked.Variables
	g.mu.Lock()
	defer g.mu.Unlock()
	if setup && g.failing(w, "setup") || !setup && g.failing(w, "find") {
		return true
	}
	repo := map[string]any{}
	if setup {
		repo["hasIssuesEnabled"], repo["base"] = !g.issuesOff, nil
		if ref, asked := v["ref"].(string); asked {
			if !contents {
				respond(w, http.StatusOK, map[string]any{"data": nil, "errors": []any{map[string]any{
					"type": "FORBIDDEN", "message": "Resource not accessible by integration"}}})
				return true
			}
			if branch := strings.TrimPrefix(ref, "refs/heads/"); g.tip(branch) != "" {
				repo["base"] = map[string]any{"name": branch}
			}
		}
		for i := 0; v[fmt.Sprint("label", i)] != nil; i++ {
			name := v[fmt.Sprint("label", i)].(string)
			found := []any{map[string]string{"name": name + "-not"}} // it finds similar ones too
			if !slices.Contains(g.noLabels, name) {
				found = append(found, map[string]string{"name": strings.ToUpper(name)})
			}
			repo[fmt.Sprint("label", i)] = map[string]any{"nodes": found}
		}
	} else {
		all := []any{}
		for _, name := range slices.Backward(slices.Sorted(maps.Keys(g.issues))) {
			_, number, _ := strings.Cut(name, "#")
			n, _ := strconv.Atoi(number)
			if issue := g.issues[name]; !issue.closed {
				text := g.text(issue.fakeText)
				all = append(all, map[string]any{"number": n, "body": issue.body, "author": text["author"]})
			}
		}
		var after *string
		if end, there := v["after"].(string); there {
			after = &end
		}
		repo["all"] = onePage(all, after)
	}
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{"repository": repo}})
	return true
}

func (g *fakeGitHub) openIssue(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return // cook hung up
	}
	var send struct {
		Title  string   `json:"title"`
		Body   string   `json:"body"`
		Labels []string `json:"labels"`
	}
	err = json.Unmarshal(body, &send, json.RejectUnknownMembers(true))
	g.mu.Lock()
	defer g.mu.Unlock()
	if err != nil {
		g.forbidden = append(g.forbidden, fmt.Sprintf("an issue it can't read: %s", body))
	}
	if g.issuesOff {
		respond(w, http.StatusGone, map[string]string{"message": "Issues has been disabled in this repository."})
		return
	}
	for _, label := range send.Labels {
		if slices.Contains(g.noLabels, label) {
			g.forbidden = append(g.forbidden, "an issue with the label "+label+", which GitHub would make")
		}
	}
	if g.failing(w, "open") {
		return
	}
	number := firstReport + g.opened
	g.opened++
	g.issues[fmt.Sprint("owner/repo#", number)] = fakeIssue{title: send.Title, fakeText: fakeText{body: send.Body, by: bot}, labels: send.Labels}
	if g.failing(w, "open, only the answer") {
		return
	}
	respond(w, http.StatusCreated, map[string]any{"number": number})
}

// changeIssue closes an issue, or opens it again with another text.
func (g *fakeGitHub) changeIssue(w http.ResponseWriter, r *http.Request) {
	var send struct {
		State  string `json:"state"`
		Reason string `json:"state_reason"`
		Body   string `json:"body"`
	}
	err := json.UnmarshalRead(r.Body, &send, json.RejectUnknownMembers(true))
	name := "owner/repo#" + r.PathValue("number")
	g.mu.Lock()
	defer g.mu.Unlock()
	issue, found := g.issues[name]
	switch {
	case err != nil, send.State == "closed" && (send.Reason != "completed" || send.Body != ""), send.State == "open" && send.Body == "":
		g.forbidden = append(g.forbidden, fmt.Sprintf("a change of %s that it doesn't know: %+v (%v)", name, send, err))
	case !found:
		respond(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	if g.failing(w, "change") {
		return
	}
	issue.closed = send.State == "closed"
	if send.Body != "" {
		issue.body = send.Body
	}
	g.issues[name] = issue
	respond(w, http.StatusOK, map[string]any{"state": send.State})
}

// reports returns the issues that cook opened, in order.
func (g *fakeGitHub) reports() []fakeIssue {
	g.mu.Lock()
	defer g.mu.Unlock()
	var all []fakeIssue
	for i := range g.opened {
		if issue, there := g.issues[fmt.Sprint("owner/repo#", firstReport+i)]; there {
			all = append(all, issue)
		}
	}
	return all
}

// lack has the repo be without these labels, and with every other one.
func (g *fakeGitHub) lack(labels ...string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.noLabels = labels
}

func (g *fakeGitHub) turnIssues(on bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.issuesOff = !on
}

// label gives a label of the repo, or saves it. A change fails the test.
func (g *fakeGitHub) label(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	name := r.PathValue("name")
	if slices.Contains(g.noLabels, name) {
		respond(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	is := map[string]any{"name": name, "color": "d73a4a", "description": "Of the maintainer", "default": false}
	if r.Method == http.MethodPatch {
		var sent map[string]any
		if err := json.UnmarshalRead(r.Body, &sent); err != nil || !maps.Equal(sent, map[string]any{"color": is["color"]}) {
			g.forbidden = append(g.forbidden, fmt.Sprintf("a change of the label %s: %v (%v)", name, sent, err))
		}
		g.saved = append(g.saved, name)
	}
	respond(w, http.StatusOK, is)
}
