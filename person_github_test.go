package main

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

// This file is the part of the fake GitHub that a person uses, for the tests that also run
// on the scratch repo. Its answers have the shape of GitHub's documentation on 2026-12-29.

// personsToken is the maintainer's own, which the runner never gets.
const personsToken = "github_pat_madeup"

// firstOfPerson is the number of the first issue that the person opens.
const firstOfPerson = 20

const attachedID = "00000001-0000-4000-8000-000000000000"

// scratchState is what only a scratch repo has.
type scratchState struct {
	topics   []string
	public   bool
	opened   int
	requests []string // that change something
}

// letIn has the fake GitHub know the maintainer's token, and be a scratch repo.
func (g *fakeGitHub) letIn() *scratchState {
	s := &scratchState{topics: []string{scratchTopic}}
	g.attach(map[string]string{attachedID: "\x89PNG\r\n\x1a\nattached"})
	g.set(map[string]fakeIssue{fmt.Sprint("owner/repo#", firstOfPerson): {title: attachedTitle,
		fakeText: fakeText{body: "![](" + g.url + "/user-attachments/assets/" + attachedID + ")"}}})
	s.opened = 1

	mux := http.NewServeMux()
	const repo = "/api/repos/owner/repo"
	mux.HandleFunc("/owner/repo.git/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			g.mu.Lock()
			s.requests = append(s.requests, "a push")
			g.mu.Unlock()
		}
		g.serveGit(w, r, "COOK_PERSON=yes")
	})
	mux.HandleFunc("GET /api/user", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]string{"login": "maintainer"})
	})
	mux.HandleFunc("GET "+repo, func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusOK, map[string]any{"private": !s.public, "default_branch": "main", "topics": s.topics})
	})
	mux.HandleFunc("POST "+repo+"/labels", func(w http.ResponseWriter, _ *http.Request) {
		respond(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"}) // it has them all
	})

	// on answers a request about an issue or a pull request, whose number is 0 when the
	// address has none. The handler has the lock and what was sent.
	type sent struct {
		Title   string   `json:"title"`
		Body    string   `json:"body"`
		Labels  []string `json:"labels"`
		State   string   `json:"state"`
		SubID   int      `json:"sub_issue_id"`
		Event   string   `json:"event"`
		OnLines []struct {
			Path string `json:"path"`
			Line int    `json:"line"`
			Side string `json:"side"`
			Body string `json:"body"`
		} `json:"comments"`
	}
	on := func(pattern string, f func(number int, send sent) (status int, answer any)) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" "+repo+path, func(w http.ResponseWriter, r *http.Request) {
			var send sent
			if method != http.MethodGet && method != http.MethodDelete {
				if err := json.UnmarshalRead(r.Body, &send, json.RejectUnknownMembers(true)); err != nil {
					panic(err)
				}
			}
			number, _ := strconv.Atoi(r.PathValue("number"))
			g.mu.Lock()
			defer g.mu.Unlock()
			if method != http.MethodGet {
				s.requests = append(s.requests, r.Method+" "+r.URL.Path)
			}
			status, answer := f(number, send)
			respond(w, status, answer)
		})
	}
	name := func(number int) string { return fmt.Sprint("owner/repo#", number) }
	pull := func(number int) *fakePull {
		if i := number - firstPull; i >= 0 && i < len(g.pulls) {
			return &g.pulls[i]
		}
		return nil
	}
	user := func(login string) map[string]string { return map[string]string{"login": login} }
	labels := func(names []string) []any {
		all := []any{}
		for _, name := range names {
			all = append(all, map[string]string{"name": name})
		}
		return all
	}
	state := func(closed bool) string {
		if closed {
			return "closed"
		}
		return "open"
	}
	seen := func(number int) map[string]any {
		if p := pull(number); p != nil {
			return map[string]any{"id": idOf(number), "number": number, "title": p.Title, "body": p.Body, "state": state(p.closed), "labels": labels(p.labels),
				"pull_request": map[string]any{}, "user": user(bot), "draft": p.Draft,
				"head": map[string]string{"ref": p.Head, "sha": g.tip(p.Head)}, "base": map[string]string{"ref": p.Base}}
		}
		i := g.issues[name(number)]
		return map[string]any{"id": idOf(number), "number": number, "title": i.title, "body": i.body, "state": state(i.closed), "labels": labels(i.labels),
			"user": user("maintainer")}
	}
	// A comment has the number of its issue and its place there in its id.
	const perIssue = 1000
	comment := func(number, place int, by, body string) map[string]any {
		if by == "" {
			by = "maintainer"
		}
		return map[string]any{"id": number*perIssue + place, "body": body, "user": user(by)}
	}

	on("GET /issues", func(int, sent) (int, any) {
		all := []any{}
		for i, p := range g.listedPulls() {
			if !p.closed {
				all = append(all, seen(firstPull+i))
			}
		}
		for _, name := range slices.Sorted(maps.Keys(g.issues)) {
			if number, _ := strconv.Atoi(strings.TrimPrefix(name, "owner/repo#")); !g.issues[name].closed {
				all = append(all, seen(number))
			}
		}
		return http.StatusOK, all
	})
	on("POST /issues", func(_ int, send sent) (int, any) {
		number := firstOfPerson + s.opened
		s.opened++
		g.issues[name(number)] = fakeIssue{title: send.Title, fakeText: fakeText{body: send.Body}, labels: send.Labels}
		return http.StatusCreated, seen(number)
	})
	on("GET /issues/{number}", func(number int, _ sent) (int, any) {
		if _, there := g.issues[name(number)]; !there && pull(number) == nil {
			return http.StatusNotFound, map[string]string{"message": "Not Found"}
		}
		return http.StatusOK, seen(number)
	})
	on("GET /pulls/{number}", func(number int, _ sent) (int, any) { return http.StatusOK, seen(number) })
	on("PATCH /issues/{number}", func(number int, send sent) (int, any) {
		if send.State != "closed" {
			panic(fmt.Sprintf("a person only closes issues, and sent %+v", send))
		}
		if p := pull(number); p != nil {
			p.closed = true
		} else {
			issue := g.issues[name(number)]
			issue.closed = true
			g.issues[name(number)] = issue
		}
		return http.StatusOK, seen(number)
	})
	on("PUT /issues/{number}/labels", func(number int, send sent) (int, any) {
		issue := g.issues[name(number)]
		issue.labels = send.Labels
		g.issues[name(number)] = issue
		return http.StatusOK, labels(send.Labels)
	})
	on("POST /issues/{number}/labels", func(number int, send sent) (int, any) { // only of pull requests
		p := pull(number)
		for _, label := range send.Labels {
			p.label("maintainer", label)
		}
		return http.StatusOK, labels(p.labels)
	})
	on("POST /issues/{number}/sub_issues", func(number int, send sent) (int, any) {
		child := name(send.SubID - idOf(0))
		issue := g.issues[child]
		issue.parent = name(number)
		g.issues[child] = issue
		parent := g.issues[name(number)]
		parent.subIssues++
		g.issues[name(number)] = parent
		return http.StatusCreated, seen(number)
	})
	on("GET /issues/{number}/comments", func(number int, _ sent) (int, any) {
		all := []any{}
		if p := pull(number); p != nil {
			for i, c := range p.comments {
				if c.state == "" { // or it is a review
					all = append(all, comment(number, i, c.by, c.body))
				}
			}
			return http.StatusOK, all
		}
		for i, c := range g.issues[name(number)].comments {
			all = append(all, comment(number, i, c.by, c.body))
		}
		return http.StatusOK, all
	})
	on("POST /issues/{number}/comments", func(number int, send sent) (int, any) {
		if p := pull(number); p != nil {
			p.add(fakeComment{fakeText: fakeText{body: send.Body}})
			return http.StatusCreated, comment(number, len(p.comments)-1, "", send.Body)
		}
		issue := g.issues[name(number)]
		issue.comments = append(slices.Clone(issue.comments), fakeText{body: send.Body})
		g.issues[name(number)] = issue
		return http.StatusCreated, comment(number, len(issue.comments)-1, "", send.Body)
	})
	on("PATCH /issues/comments/{number}", func(id int, send sent) (int, any) {
		issue := g.issues[name(id/perIssue)]
		issue.comments = slices.Clone(issue.comments)
		c := &issue.comments[id%perIssue]
		c.body, c.editedBy = send.Body, append(slices.Clone(c.editedBy), "maintainer")
		g.issues[name(id/perIssue)] = issue
		return http.StatusOK, comment(id/perIssue, id%perIssue, c.by, c.body)
	})
	on("DELETE /issues/comments/{number}", func(id int, _ sent) (int, any) {
		// Only all of them are deleted, so the ids of the others don't matter.
		issue := g.issues[name(id/perIssue)]
		issue.comments = slices.Clone(issue.comments[:len(issue.comments)-1])
		g.issues[name(id/perIssue)] = issue
		return http.StatusOK, nil
	})
	on("POST /pulls/{number}/reviews", func(number int, send sent) (int, any) {
		if send.Event != "REQUEST_CHANGES" {
			panic(fmt.Sprintf("a person only asks for changes, and sent %+v", send))
		}
		review := fakeComment{state: "CHANGES_REQUESTED", fakeText: fakeText{body: send.Body}}
		for _, line := range send.OnLines {
			review.lines = append(review.lines, fakeText{body: line.Body})
		}
		pull(number).add(review)
		return http.StatusOK, map[string]string{"state": "CHANGES_REQUESTED"}
	})
	mux.HandleFunc("/", g.unknown)
	g.person = mux
	return s
}
