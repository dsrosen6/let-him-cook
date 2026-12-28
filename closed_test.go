package main

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
)

// queryClosed answers the queries about branches and closed pull requests, and says
// whether it was one. The answers have the shape that GitHub's had on 2026-12-28.
func (g *fakeGitHub) queryClosed(w http.ResponseWriter, query string, body []byte) bool {
	what := ""
	for part, name := range map[string]string{"open: pullRequests(": "open", "ref(qualifiedName: $ref)": "end"} {
		if strings.Contains(query, part) {
			what = name
		}
	}
	if what == "" {
		return false
	}
	g.mu.Lock()
	asking := g.asking
	g.mu.Unlock()
	if asking != nil && asking(what) {
		respond(w, http.StatusBadGateway, map[string]string{"message": "Server Error"})
		return true
	}
	var asked struct {
		Variables struct {
			Number int     `json:"number"`
			Ref    string  `json:"ref"`
			After  *string `json:"after"`
		} `json:"variables"`
	}
	if err := json.Unmarshal(body, &asked); err != nil {
		panic(err)
	}
	v := asked.Variables
	g.mu.Lock()
	defer g.mu.Unlock()
	repo := map[string]any{}
	switch what {
	case "open":
		open := []any{}
		for i := range g.pulls {
			if !g.pulls[i].closed {
				open = append(open, g.closedPull(i))
			}
		}
		repo["open"] = onePage(open, v.After)
	case "end":
		repo["pullRequest"], repo["ref"] = g.closedPull(v.Number-firstPull), nil
		if tip := g.tip(strings.TrimPrefix(v.Ref, "refs/heads/")); tip != "" {
			repo["ref"] = map[string]any{"target": map[string]any{"oid": tip}}
		}
		if g.answering != nil {
			g.answering()
		}
	}
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{"viewer": map[string]any{"login": "maintainer"}, "repository": repo}})
	return true
}

func (g *fakeGitHub) closedPull(i int) map[string]any {
	p := g.pulls[i]
	state, head := "OPEN", "owner/repo"
	if p.closed {
		state = "CLOSED"
	}
	if p.merged {
		state = "MERGED"
	}
	if p.fork {
		head = "stranger/repo"
	}
	return map[string]any{
		"number": firstPull + i, "state": state, "headRefName": p.Head, "baseRefName": p.Base,
		"headRefOid": cmp.Or(p.last, g.tip(p.Head)), "headRepository": map[string]any{"nameWithOwner": head},
	}
}

// closePull closes a pull request by its number, as a merge or a rejection.
func (g *fakeGitHub) closePull(number int, merged bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := &g.pulls[number-firstPull]
	p.closed, p.merged, p.last = true, merged, g.tip(p.Head)
}

func (g *fakeGitHub) reopenPull(number int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	p := &g.pulls[number-firstPull]
	p.closed, p.last = false, ""
}

// addPull adds a pull request that a person opened, and returns its number.
func (g *fakeGitHub) addPull(p fakePull) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	p.Number = firstPull + len(g.pulls)
	p.Address = fmt.Sprintf("%s/owner/repo/pull/%d", g.url, p.Number)
	g.pulls = append(g.pulls, p)
	return p.Number
}

// makeBranch has a branch end at a new commit on top of what a revision names.
func (g *fakeGitHub) makeBranch(name, on string) {
	g.t.Helper()
	commit := g.git(g.repo, "-c", "user.name=A", "-c", "user.email=a@example.com", "commit-tree", "-m", "by hand", "-p", on, on+"^{tree}")
	g.git(g.repo, "update-ref", "refs/heads/"+name, commit)
}

// change changes issue 12.
func (g *fakeGitHub) change(f func(*fakeIssue)) {
	issue := g.issue()
	f(&issue)
	g.set(map[string]fakeIssue{"owner/repo#12": issue})
}
