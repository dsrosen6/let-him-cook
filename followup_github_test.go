package main

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// readyLabel is what repo.toml in the tests calls that label.
const readyLabel = "ready-for-agent"

// firstPull is the number of the first pull request on the fake GitHub.
const firstPull = 100

// fakeComment is a comment on a pull request, or a review when it has a state. Each
// comes a minute after the one before.
type fakeComment struct {
	fakeText
	id    string // GitHub gives it one
	state string // such as COMMENTED
	lines []fakeText
	more  int // comments on lines that GitHub doesn't list
}

func (p *fakePull) add(comments ...fakeComment) {
	for _, c := range comments {
		n := len(p.comments)
		c.at = cmp.Or(c.at, fmt.Sprintf("2026-12-27T13:%02d:00Z", n))
		c.id = fmt.Sprintf("C_%d", n)
		if c.state != "" {
			c.id = fmt.Sprintf("R_%d", n)
		}
		p.comments = append(slices.Clone(p.comments), c)
	}
}

// fakeLabeling is an event in which somebody added a label to a pull request.
type fakeLabeling struct{ label, by, at string }

// label has somebody add a label, some seconds after the last comment.
func (p *fakePull) label(by, name string) {
	at := time.Date(2026, 12, 27, 12, 59+len(p.comments), 10+len(p.labelings), 0, time.UTC).Format(time.RFC3339)
	p.labels = append(slices.Clone(p.labels), name)
	p.labelings = append(slices.Clone(p.labelings), fakeLabeling{name, by, at})
}

// unlabel has somebody take a label off.
func (p *fakePull) unlabel(name string) {
	p.labels = slices.DeleteFunc(slices.Clone(p.labels), func(l string) bool { return strings.EqualFold(l, name) })
}

// changePull changes the first pull request.
func (g *fakeGitHub) changePull(f func(p *fakePull)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(&g.pulls[0])
}

// commentOnPull adds comments to the first pull request.
func (g *fakeGitHub) commentOnPull(comments ...fakeComment) {
	g.changePull(func(p *fakePull) { p.add(comments...) })
}

// handOver has the maintainer add comments to the first pull request, and then the ready
// label.
func (g *fakeGitHub) handOver(comments ...fakeComment) {
	g.changePull(func(p *fakePull) {
		p.add(comments...)
		p.unlabel(readyLabel)
		p.label("maintainer", readyLabel)
	})
}

// whenPullRead has f called each time that cook reads the first pull request, with the
// number of that time. It can change the pull request first.
func (g *fakeGitHub) whenPullRead(f func(time int, p *fakePull)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	times := 0
	g.readPull = func(p *fakePull) { times++; f(times, p) }
}

// fail has the fake GitHub fail so often at what the names in failing say.
func (g *fakeGitHub) fail(what string, times int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fails = map[string]int{what: times}
}

// failing answers in the place of a handler, which holds the lock.
func (g *fakeGitHub) failing(w http.ResponseWriter, what string) bool {
	if g.fails[what] == 0 {
		return false
	}
	g.fails[what]--
	respond(w, http.StatusBadGateway, map[string]string{"message": "Server Error"})
	return true
}

// losing takes a push, and answers as if it hadn't.
func (g *fakeGitHub) losing(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		if g.beforeGit != nil {
			g.beforeGit()
			g.beforeGit = nil
		}
		lose := r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") && g.fails["push, only the answer"] > 0
		g.mu.Unlock()
		if !lose {
			next.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(httptest.NewRecorder(), r)
		g.mu.Lock()
		defer g.mu.Unlock()
		g.failing(w, "push, only the answer")
	})
}

// tip returns the newest commit of a branch.
func (g *fakeGitHub) tip(branch string) string {
	out, _ := exec.Command("git", "-C", g.repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch).Output()
	return strings.TrimSpace(string(out)) // it can be gone
}

// pushAs adds a commit with one file to a branch, as somebody other than cook would.
func (g *fakeGitHub) pushAs(author, branch, file, text string) {
	g.t.Helper()
	dir := g.t.TempDir()
	g.git("", "clone", "-q", "--branch", branch, g.repo, dir)
	script := `mkdir -p "$(dirname "$1")" && printf %s "$2" >"$1" && git add -A &&
		git -c user.name="$3" -c user.email=a@example.com commit -q -m "by $3" && git push -q origin HEAD`
	cmd := exec.Command("sh", "-c", script, "sh", file, text, author)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		g.t.Errorf("pushing as %s: %v\n%s", author, err, out)
	}
}

// queryPull answers the query for one pull request. The answer has the shape that
// GitHub's had on 2026-12-28.
func (g *fakeGitHub) queryPull(w http.ResponseWriter, number int, commentsAfter, reviewsAfter *string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	i := number - firstPull
	if i < 0 || i >= len(g.pulls) {
		respond(w, http.StatusOK, map[string]any{
			"data": map[string]any{"repository": map[string]any{"pullRequest": nil}},
			"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []string{"repository", "pullRequest"},
				"message": fmt.Sprintf("Could not resolve to a PullRequest with the number of %d.", number)}},
		})
		return
	}
	if i == 0 && g.readPull != nil && commentsAfter == nil && reviewsAfter == nil {
		g.readPull(&g.pulls[0])
	}
	p := g.pulls[i]
	comments, reviews := []any{}, []any{}
	for _, c := range p.comments {
		found := g.text(c.fakeText)
		found["id"] = c.id
		if c.state == "" {
			comments = append(comments, found)
			continue
		}
		found["state"], found["submittedAt"] = c.state, c.at
		if c.state == "PENDING" {
			found["submittedAt"] = nil
		}
		lines := []any{}
		for _, line := range c.lines {
			text := g.text(line)
			text["path"], text["line"], text["originalLine"], text["diffHunk"] = "built.txt", nil, 1, "@@ -0,0 +1 @@\n+built"
			lines = append(lines, text)
		}
		found["comments"] = map[string]any{"totalCount": len(lines) + c.more, "nodes": lines}
		reviews = append(reviews, found)
	}
	labels, assignees := []any{}, []any{}
	for _, name := range p.labels {
		labels = append(labels, map[string]string{"name": name})
	}
	labelings := []any{}
	for _, event := range p.labelings {
		labelings = append(labelings, labeling(event.at, event.by, event.label))
	}
	for _, name := range p.assignees {
		assignees = append(assignees, account(name))
	}
	state := "OPEN"
	if p.closed {
		state = "CLOSED"
	}
	if p.merged {
		state = "MERGED"
	}
	renames := editsBy(p.renamedBy, "")
	found := g.text(fakeText{body: p.Body, by: cmp.Or(p.by, bot), editedBy: p.editedBy, at: "2026-12-27T12:30:00Z"})
	// Without a new end after the last page, as GitHub has it.
	page := func(all []any, after *string) map[string]any {
		made := onePage(all, after)
		if len(made["nodes"].([]any)) == 0 {
			made["pageInfo"] = map[string]any{"hasNextPage": false, "endCursor": nil}
		}
		return made
	}
	for name, value := range map[string]any{
		"url": p.Address, "title": p.Title, "state": state, "headRefName": p.Head, "headRefOid": g.tip(p.Head), "baseRefName": cmp.Or(p.Base, "main"), "headRepository": p.headRepo(),
		"renames":        map[string]any{"totalCount": len(renames), "nodes": renames},
		"labels":         map[string]any{"nodes": labels},
		"labelings":      map[string]any{"nodes": labelings},
		"assignedActors": map[string]any{"nodes": assignees},
		"comments":       page(comments, commentsAfter),
		"reviews":        page(reviews, reviewsAfter),
	} {
		found[name] = value
	}
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{
		"repository": map[string]any{"pullRequest": found},
	}})
}

// rewritePull changes only the title and the text of a pull request.
func (g *fakeGitHub) rewritePull(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return // cook hung up
	}
	var send struct {
		Title string `json:"title"`
		Body  string `json:"body"`
	}
	number, numberErr := strconv.Atoi(r.PathValue("number"))
	g.mu.Lock()
	defer g.mu.Unlock()
	i := number - firstPull
	if json.Unmarshal(body, &send, json.RejectUnknownMembers(true)) != nil || numberErr != nil || i < 0 || i >= len(g.pulls) {
		g.forbidden = append(g.forbidden, fmt.Sprintf("a request it doesn't know: PATCH %s %s", r.URL.Path, body))
		respond(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
		return
	}
	if g.failing(w, "rewrite") {
		return
	}
	g.pulls[i].Title, g.pulls[i].Body = send.Title, send.Body
	g.pulls[i].editedBy = append(slices.Clone(g.pulls[i].editedBy), bot)
	g.changes = append(g.changes, "rewrite")
	respond(w, http.StatusOK, g.pulls[i])
}
