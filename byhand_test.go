package main

import (
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// queryStanding answers the query about whether an issue can be built. The answer has
// the shape that GitHub's had on 2026-12-27.
func (g *fakeGitHub) queryStanding(w http.ResponseWriter, number int, after *string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	issue, ok := g.issues[fmt.Sprintf("owner/repo#%d", number)]
	if !ok {
		respond(w, http.StatusOK, map[string]any{
			"data": map[string]any{"repository": map[string]any{"issue": nil}},
			"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []string{"repository", "issue"},
				"message": fmt.Sprintf("Could not resolve to an Issue with the number of %d.", number)}},
		})
		return
	}
	state := func(closed bool) string {
		if closed {
			return "CLOSED"
		}
		return "OPEN"
	}
	labels, blockers, closers, pulls := []any{}, []any{}, []any{}, []any{}
	for _, name := range issue.labels {
		labels = append(labels, map[string]string{"name": name})
	}
	for _, blocker := range issue.blockedBy {
		blockers = append(blockers, map[string]any{"number": blocker, "state": state(g.issues[fmt.Sprintf("owner/repo#%d", blocker)].closed),
			"repository": map[string]string{"nameWithOwner": "owner/repo"}})
	}
	for _, p := range g.pulls {
		if p.closed {
			continue
		}
		if strings.HasPrefix(p.Body, fmt.Sprintf("Closes #%d\n", number)) {
			closers = append(closers, map[string]string{"url": p.Address})
		}
		var head any = map[string]string{"nameWithOwner": "owner/repo"}
		if p.fork {
			head = map[string]string{"nameWithOwner": "stranger/repo"}
		}
		pulls = append(pulls, map[string]any{"url": p.Address, "body": p.Body, "author": account(cmp.Or(p.by, "maintainer")), "headRepository": head})
	}
	const page = 2
	start := 0
	if after != nil {
		start, _ = strconv.Atoi(*after)
	}
	end := min(start+page, len(pulls))
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{
		"viewer": map[string]any{"login": "maintainer"},
		"repository": map[string]any{
			"issue": map[string]any{
				"title": issue.title, "state": state(issue.closed),
				"labels":                         map[string]any{"nodes": labels},
				"blockedBy":                      map[string]any{"nodes": blockers},
				"subIssuesSummary":               map[string]any{"total": issue.subIssues},
				"closedByPullRequestsReferences": map[string]any{"nodes": closers[:min(1, len(closers))]},
			},
			"pullRequests": map[string]any{
				"nodes":    pulls[start:end],
				"pageInfo": map[string]any{"hasNextPage": end < len(pulls), "endCursor": strconv.Itoa(end)},
			},
		},
	}})
}

// closePulls closes every pull request, so that its issue can be built again.
func (g *fakeGitHub) closePulls() {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.pulls {
		g.pulls[i].closed = true
	}
}

// changed returns what cook changed on issues, but for the in progress label.
func (g *fakeGitHub) changed() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(g.changes), func(change string) bool { return change[1:] == "in-progress" })
}

// state is a path in what the server keeps for owner/repo.
func (c clone) state(name string) string {
	return filepath.Join(c.home(), ".local/state/let-him-cook/repos/owner/repo", name)
}

// process returns the one that carries out the run of an issue, once there is one.
func (r runnable) process(issue int) *os.Process {
	r.t.Helper()
	for range 1000 {
		var h struct{ PID int }
		text, err := os.ReadFile(r.state(fmt.Sprint("claims/", issue)))
		if err == nil && json.Unmarshal(text, &h, json.MatchCaseInsensitiveNames(true)) == nil && h.PID > 0 {
			process, err := os.FindProcess(h.PID)
			if err != nil {
				r.t.Fatal(err)
			}
			return process
		}
		time.Sleep(10 * time.Millisecond)
	}
	r.t.Fatalf("nothing carries out a run of issue %d", issue)
	return nil
}

func (r runnable) signal(issue int, s os.Signal) {
	r.t.Helper()
	if err := r.process(issue).Signal(s); err != nil {
		r.t.Fatal(err)
	}
}

// endAll ends what a failed test left going in the background.
func (r runnable) endAll() {
	claims, err := filepath.Glob(r.state("claims/*"))
	if err != nil {
		r.t.Error(err)
	}
	for _, claim := range claims {
		var h struct{ PID int }
		text, err := os.ReadFile(claim)
		if err != nil || json.Unmarshal(text, &h, json.MatchCaseInsensitiveNames(true)) != nil || h.PID == 0 {
			continue
		}
		// Another process may have the number by now.
		command, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", h.PID))
		if strings.HasPrefix(string(command), "cook\x00carry-out\x00") {
			_ = syscall.Kill(h.PID, syscall.SIGTERM)
			for range 1000 {
				if errors.Is(syscall.Kill(h.PID, 0), syscall.ESRCH) {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
	}
}

// do runs another command of cook in the clone.
func (r runnable) do(args ...string) (string, error) {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), filepath.Join(r.madeUpServer.dir, "bin", "cook"), args...)
	cmd.Dir, cmd.Env = r.dir, r.env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r runnable) must(args ...string) string {
	r.t.Helper()
	out, err := r.do(args...)
	if err != nil {
		r.t.Fatalf("cook %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}
