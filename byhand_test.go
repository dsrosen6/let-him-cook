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
)

// queryStanding answers the query about whether an issue can be built. The answer has
// the shape that GitHub's had on 2026-12-27.
func (g *fakeGitHub) queryStanding(w http.ResponseWriter, number int) {
	g.mu.Lock()
	stood := g.stood
	g.mu.Unlock()
	if stood != nil {
		stood(number)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.failing(w, "standing") {
		return
	}
	issue, ok := g.issues[fmt.Sprintf("owner/repo#%d", number)]
	if !ok {
		respond(w, http.StatusOK, map[string]any{
			"data": map[string]any{"repository": map[string]any{"issue": nil}},
			"errors": []any{map[string]any{"type": "NOT_FOUND", "path": []string{"repository", "issue"},
				"message": fmt.Sprintf("Could not resolve to an Issue with the number of %d.", number)}},
		})
		return
	}
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{
		"repository": map[string]any{"issue": g.standing(number, issue)},
	}})
}

// standing is what an answer holds about whether an issue can be built.
func (g *fakeGitHub) standing(number int, issue fakeIssue) map[string]any {
	state := func(closed bool) string {
		if closed {
			return "CLOSED"
		}
		return "OPEN"
	}
	labels, blockers, closers := []any{}, []any{}, []any{}
	for _, name := range issue.labels {
		labels = append(labels, map[string]string{"name": name})
	}
	for _, blocker := range issue.blockedBy {
		blockers = append(blockers, map[string]any{"number": blocker, "state": state(g.issues[fmt.Sprintf("owner/repo#%d", blocker)].closed),
			"repository": map[string]string{"nameWithOwner": "owner/repo"}})
	}
	for _, p := range g.listedPulls() {
		if !p.closed && strings.HasPrefix(p.Body, fmt.Sprintf("Closes #%d\n", number)) {
			closers = append(closers, map[string]string{"url": p.Address})
		}
	}
	return map[string]any{
		"title": issue.title, "state": state(issue.closed),
		"labels":                         map[string]any{"nodes": labels},
		"blockedBy":                      map[string]any{"nodes": blockers},
		"subIssuesSummary":               map[string]any{"total": issue.subIssues},
		"closedByPullRequestsReferences": map[string]any{"nodes": closers[:min(1, len(closers))]},
	}
}

// onePage returns a page of a list as GraphQL has it.
func onePage(all []any, after *string) map[string]any {
	const page = 2
	start := 0
	if after != nil {
		start, _ = strconv.Atoi(*after)
	}
	end := min(start+page, len(all))
	return map[string]any{
		"nodes":    all[start:end],
		"pageInfo": map[string]any{"hasNextPage": end < len(all), "endCursor": strconv.Itoa(end)},
	}
}

func (p fakePull) headRepo() any {
	if p.fork {
		return map[string]string{"nameWithOwner": "stranger/repo"}
	}
	return map[string]string{"nameWithOwner": "owner/repo"}
}

// queryPulls answers the query for the open pull requests.
func (g *fakeGitHub) queryPulls(w http.ResponseWriter, after *string) {
	g.mu.Lock()
	listed := g.listed
	g.listed = nil
	g.mu.Unlock()
	if listed != nil {
		listed()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	pulls := []any{}
	for i, p := range g.listedPulls() {
		if p.closed {
			continue
		}
		pulls = append(pulls, map[string]any{"number": firstPull + i, "url": p.Address, "body": p.Body,
			"author": account(cmp.Or(p.by, bot)), "headRepository": p.headRepo()})
	}
	respond(w, http.StatusOK, map[string]any{"data": map[string]any{
		"repository": map[string]any{"pullRequests": onePage(pulls, after)},
	}})
}

// listedPulls returns the pull requests that the lists have. The caller has the lock.
func (g *fakeGitHub) listedPulls() []fakePull {
	if g.late {
		return g.pulls[:max(0, len(g.pulls)-1)]
	}
	return g.pulls
}

// fallBehind has the lists lack the newest pull request, as GitHub's can for some seconds.
func (g *fakeGitHub) fallBehind() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.late = true
}

// whenPulls has f called when cook next lists the pull requests. When it picks work,
// that comes after it read the issues.
func (g *fakeGitHub) whenPulls(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.listed = f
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
	var h struct{ PID int }
	eventually(r.t, fmt.Sprint("something carries out a run of issue ", issue), func() bool {
		text, err := os.ReadFile(r.state(fmt.Sprint("claims/", issue)))
		return err == nil && json.Unmarshal(text, &h, json.MatchCaseInsensitiveNames(true)) == nil && h.PID > 0
	})
	process, err := os.FindProcess(h.PID)
	if err != nil {
		r.t.Fatal(err)
	}
	return process
}

func (r runnable) signal(issue int, s os.Signal) {
	r.t.Helper()
	if s == syscall.SIGKILL {
		r.leavesUnits()
	}
	if err := r.process(issue).Signal(s); err != nil {
		r.t.Fatal(err)
	}
}

// endAll ends what a failed test left going in the background. The fake GitHub is still
// there for it.
func (r runnable) endAll() {
	if !r.t.Failed() {
		return // so one that is still going fails the test
	}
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
			comes(func() bool { return errors.Is(syscall.Kill(h.PID, 0), syscall.ESRCH) })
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
