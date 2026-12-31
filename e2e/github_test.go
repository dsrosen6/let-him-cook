package e2e

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/github"
)

// fakeGitHub is a GitHub with the one repo owner/repo, whose base branch is main.
// It fails the test when it receives a merge, an approval, a force-push, a push
// to the base branch, or a request that it doesn't know.
type fakeGitHub struct {
	t    testing.TB
	url  string
	repo string // the bare git repo
	// asking is called with what cook is about to read, "open" or "end", and
	// fails that by returning true. See closed_test.go.
	asking func(what string) bool
	// answering is called when the answer about a closed one is made and not sent yet.
	answering func()
	refused   string // while this file is there, it refuses every push

	mu        sync.Mutex
	issues    map[string]fakeIssue // by owner/repo#1
	access    map[string]string    // of accounts to the repo
	files     map[string]string    // attached, by the id in their address
	asked     func()               // called before an issue is handed out for the first time, if it is set
	again     func()               // the same for each time after that
	stood     func(number int)     // called before the state of an issue is given for cook run, if it is set
	handedOut map[int]bool
	looked    func(i *fakeIssue) // called before the state of issue 12 is, if it is set
	listed    func()             // called before the pull requests are listed for the first time, if it is set
	marked    int                // requests for the ready issues
	late      bool               // the lists lack the newest pull request yet
	readPull  func(p *fakePull)  // called before a pull request is handed out, if it is set
	pulls     []fakePull
	forbidden []string
	app       fakeApp
	refusals  []string       // the logins that it didn't accept
	changes   []string       // of issues, in order
	fails     map[string]int // how often it fails at what, see failing
	saved     []string       // the labels that were saved, unchanged
	noLabels  []string       // labels that the repo doesn't have
	issuesOff bool
	opened    int          // issues that cook opened
	beforeGit func()       // called once, before the next request of git, if it is set
	person    http.Handler // answers the maintainer's own token, if it is set, see letIn
	releases  []published
	slow      <-chan struct{} // nothing is answered before this is closed, if it is set
}

// fakeIssue is by the maintainer unless it says otherwise.
type fakeIssue struct {
	title string
	fakeText
	renamedBy []string
	parent    string // such as owner/repo#3
	subIssues int
	closed    bool
	labels    []string
	blockedBy []int
	comments  []fakeText
	assignees []string
	// markedBy and markedAt say who last added the ready label and when, which is the
	// maintainer an hour before any edit unless they say otherwise.
	markedBy, markedAt string
}

// fakeText names accounts. A name in brackets is a bot's, and an empty one in
// editedBy that of a deleted account.
type fakeText struct {
	body     string
	by       string
	editedBy []string
	edits    int    // that GitHub doesn't list
	at       string // when it was posted, which is before every run unless it says otherwise
	editedAt string // the same for the last edit
}

type fakePull struct {
	Number  int    `json:"number"`
	Title   string `json:"title"`
	Body    string `json:"body"`
	Head    string `json:"head"`
	Base    string `json:"base"`
	Address string `json:"html_url"`
	Draft   bool   `json:"draft"`
	merged  bool
	last    string // the commit that it ended with, once it is closed
	labels  []string
	closed  bool
	by      string // the runner unless it says otherwise
	fork    bool   // its branch is in another repo

	assignees, editedBy, renamedBy []string
	comments                       []fakeComment
	labelings                      []fakeLabeling // oldest first
}

// gitHubAt returns the addresses of a fake GitHub.
func gitHubAt(url string) github.Server {
	return github.Server{API: url + "/api", Git: url, Raw: url + "/raw", Attachments: []string{url + "/signed/"}}
}

// receive runs for each push, also for one that is then refused.
const receive = `#!/bin/sh
if [ "$COOK_PERSON" = yes ]; then
	exit 0
fi
none=0000000000000000000000000000000000000000
changed=
while read -r old new ref; do
	if [ "$new" != $none ] && [ -n "$(git rev-list "$new" --not --all -- .github/workflows)" ]; then
		changed=yes
	fi
	# A new branch from before a change on main, although its commits change no such file.
	if [ "$old" = $none ] && ! git diff --quiet main "$new" -- .github/workflows; then
		changed=yes
	fi
	if [ "$ref" = refs/heads/main ]; then
		echo "a push to the base branch" >>forbidden
	elif [ "$old" != $none ] && [ "$new" != $none ] && ! git merge-base --is-ancestor "$old" "$new"; then
		echo "a force-push to $ref" >>forbidden
	fi
done
if [ -e waits ]; then
	mv waits waits.reached
	until [ -e goes-on ]; do sleep 0.01; done
fi
if [ -e strict ]; then
	changed=yes
fi
if [ "$changed" = yes ] && [ "$COOK_WORKFLOWS" = false ]; then
	echo 'refusing to allow a GitHub App to create or update workflow ` + "`.github/workflows/ci.yml` without `workflows`" + ` permission' >&2
	exit 1
fi
if [ -e refuse ]; then
	echo "push declined due to repository rule violations" >&2
	exit 1
fi
`

// newGitHub starts a fake GitHub with the commits that a clone has.
func newGitHub(t testing.TB, clone string) *fakeGitHub {
	t.Helper()
	dir := t.TempDir()
	repo := filepath.Join(dir, "owner/repo.git")
	g := &fakeGitHub{t: t, repo: repo, refused: filepath.Join(repo, "refuse"), issues: map[string]fakeIssue{}, files: map[string]string{}, handedOut: map[int]bool{}, app: newFakeApp(),
		access: map[string]string{"maintainer": "admin", "colleague": "write", "stranger": "read", "former": "none"}}
	g.git("", "clone", "-q", "--bare", "--template=", clone, repo)
	g.git(repo, "config", "http.receivepack", "true")
	if err := os.Mkdir(filepath.Join(repo, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "hooks/pre-receive"), []byte(receive), 0o755); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.Handle("/owner/repo.git/", g.losing(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.serveGit(w, r, fmt.Sprint("COOK_WORKFLOWS=", g.permits(r, "workflows")))
	})))
	mux.HandleFunc("POST /api/graphql", g.queryIssue)
	mux.HandleFunc("GET /api/repos/owner/repo/collaborators/{account}/permission", g.getPermission)
	mux.HandleFunc("GET /api/repos/owner/repo/contents/{path...}", g.getFile)
	mux.HandleFunc("GET /signed/{name}", g.getAttachment)
	mux.HandleFunc("GET /dsrosen6/let-him-cook/releases/download/{tag}/{name}", g.downloadRelease)
	mux.HandleFunc("GET /api/repos/dsrosen6/let-him-cook/releases", g.listReleases)
	mux.HandleFunc("POST /api/repos/owner/repo/pulls", g.openPull)
	mux.HandleFunc("GET /api/repos/owner/repo/pulls", g.pullsFrom)
	mux.HandleFunc("PATCH /api/repos/owner/repo/pulls/{number}", g.rewritePull)
	mux.HandleFunc("POST /api/repos/owner/repo/issues/{number}/comments", g.addComment)
	g.handleApp(mux)
	mux.HandleFunc("POST /api/repos/owner/repo/issues", g.openIssue)
	mux.HandleFunc("PATCH /api/repos/owner/repo/issues/{number}", g.changeIssue)
	mux.HandleFunc("GET /api/repos/owner/repo/labels/{name}", g.label)
	mux.HandleFunc("PATCH /api/repos/owner/repo/labels/{name}", g.label)
	g.handleHandover(mux)
	mux.HandleFunc("/", g.unknown)
	server := httptest.NewServer(g.signedIn(mux))
	g.url = server.URL
	t.Cleanup(func() {
		server.Close() // waits for the requests that are going
		pushed, err := os.ReadFile(filepath.Join(repo, "forbidden"))
		if err != nil && !os.IsNotExist(err) {
			t.Errorf("reading what was pushed: %v", err)
		}
		for line := range strings.Lines(string(pushed)) {
			g.forbidden = append(g.forbidden, strings.TrimSpace(line))
		}
		for _, what := range g.forbidden {
			t.Errorf("the fake GitHub received %s", what)
		}
	})
	return g
}

// serveGit answers git, and gives the hook above a variable.
func (g *fakeGitHub) serveGit(w http.ResponseWriter, r *http.Request, variable string) {
	git, err := exec.LookPath("git")
	if err != nil {
		panic(err)
	}
	(&cgi.Handler{
		Path: git, Args: []string{"http-backend"},
		// A setting of this machine could keep the hook from running.
		Env: []string{"GIT_PROJECT_ROOT=" + filepath.Dir(filepath.Dir(g.repo)), "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_NOSYSTEM=1", variable},
	}).ServeHTTP(w, r)
}

// git runs git in a folder, away from this machine's settings.
func (g *fakeGitHub) git(dir string, args ...string) string {
	g.t.Helper()
	cmd := exec.CommandContext(g.t.Context(), "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// branches returns the branches other than main.
func (g *fakeGitHub) branches() []string {
	g.t.Helper()
	all := strings.Fields(g.git(g.repo, "for-each-ref", "--format=%(refname:lstrip=2)", "refs/heads"))
	return slices.DeleteFunc(all, func(name string) bool { return name == "main" })
}

func (g *fakeGitHub) openPulls() []fakePull {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.pulls)
}

// commentsOn returns the comments on an issue.
func (g *fakeGitHub) commentsOn(number int) []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	var bodies []string
	if i := number - firstPull; i >= 0 && i < len(g.pulls) {
		for _, comment := range g.pulls[i].comments {
			bodies = append(bodies, comment.body)
		}
		return bodies
	}
	for _, comment := range g.issues[fmt.Sprintf("owner/repo#%d", number)].comments {
		bodies = append(bodies, comment.body)
	}
	return bodies
}

func (g *fakeGitHub) addIssue(number int, title, body string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.issues[fmt.Sprintf("owner/repo#%d", number)] = fakeIssue{title: title, fakeText: fakeText{body: body}, labels: []string{"bug", "Ready-for-agent"}}
}

// set adds issues, or replaces them, by names such as owner/repo#12.
func (g *fakeGitHub) set(issues map[string]fakeIssue) {
	g.mu.Lock()
	defer g.mu.Unlock()
	maps.Copy(g.issues, issues)
}

// attach adds files that are attached to issues, by the id in their address.
func (g *fakeGitHub) attach(files map[string]string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	maps.Copy(g.files, files)
}

// whenAsked has f called before each issue is handed out for the first time.
func (g *fakeGitHub) whenAsked(f func()) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asked = f
}

// whenStood has f called whenever cook run looks whether an issue can have a run.
func (g *fakeGitHub) whenStood(f func(number int)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stood = f
}

func (g *fakeGitHub) refusePushes() {
	g.t.Helper()
	if err := os.WriteFile(g.refused, nil, 0o600); err != nil {
		g.t.Fatal(err)
	}
}

// refuseWorkflows has the fake GitHub take each push for one that changes a CI workflow
// file. The real one may do so when they come from another branch.
func (g *fakeGitHub) refuseWorkflows() {
	g.t.Helper()
	if err := os.WriteFile(filepath.Join(g.repo, "strict"), nil, 0o600); err != nil {
		g.t.Fatal(err)
	}
}

func notFound(w http.ResponseWriter) {
	respond(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

func (g *fakeGitHub) addComment(w http.ResponseWriter, r *http.Request) {
	var comment struct {
		Body string `json:"body"`
	}
	number, err := strconv.Atoi(r.PathValue("number"))
	if err := errors.Join(err, json.UnmarshalRead(r.Body, &comment)); err != nil {
		respond(w, http.StatusBadRequest, map[string]string{"message": "Problems parsing JSON"})
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if i := number - firstPull; i >= 0 && i < len(g.pulls) {
		if g.failing(w, "comment") {
			return
		}
		g.changes = append(g.changes, "comment")
		g.pulls[i].add(fakeComment{fakeText: fakeText{body: comment.Body, by: bot}})
		if g.failing(w, "comment, only the answer") {
			return
		}
		respond(w, http.StatusCreated, comment)
		return
	}
	name := fmt.Sprintf("owner/repo#%d", number)
	issue, found := g.issues[name]
	if !found {
		respond(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
		return
	}
	issue.comments = append(slices.Clone(issue.comments), fakeText{body: comment.Body, by: bot})
	g.issues[name] = issue
	g.changes = append(g.changes, "comment")
	respond(w, http.StatusCreated, comment)
}

func (g *fakeGitHub) openPull(w http.ResponseWriter, r *http.Request) {
	var pull fakePull
	if err := json.UnmarshalRead(r.Body, &pull); err != nil {
		respond(w, http.StatusBadRequest, map[string]string{"message": "Problems parsing JSON"})
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, branch := range []string{pull.Head, pull.Base} {
		if err := exec.CommandContext(r.Context(), "git", "-C", g.repo, "rev-parse", "--verify", "refs/heads/"+branch).Run(); err != nil {
			respond(w, http.StatusUnprocessableEntity, map[string]string{"message": "Validation Failed"})
			return
		}
	}
	if g.failing(w, "open pull") {
		return
	}
	pull.Number = firstPull + len(g.pulls)
	pull.Address = fmt.Sprintf("%s/owner/repo/pull/%d", g.url, pull.Number)
	g.pulls = append(g.pulls, pull)
	if g.failing(w, "open pull, only the answer") {
		return
	}
	respond(w, http.StatusCreated, pull)
}

// pullsFrom lists the pull requests from a branch, newest first.
func (g *fakeGitHub) pullsFrom(w http.ResponseWriter, r *http.Request) {
	head := r.URL.Query().Get("head")
	branch, ours := strings.CutPrefix(head, "owner:")
	if !ours || r.URL.Query().Get("state") != "all" {
		g.unknown(w, r)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	found := []fakePull{}
	for _, pull := range slices.Backward(g.pulls) {
		if pull.Head == branch && !pull.fork {
			found = append(found, pull)
		}
	}
	respond(w, http.StatusOK, found)
}

// notAllowed are the requests that cook must never make, by what they do. The
// rest of what the fake doesn't know fails a test too, GraphQL included.
var notAllowed = []struct {
	what string
	path *regexp.Regexp
	body string
}{
	{"a merge", regexp.MustCompile(`/pulls/\d+/merge$|/merges$`), ""},
	{"an approval", regexp.MustCompile(`/pulls/\d+/reviews(/\d+/events)?$`), "APPROVE"},
	{"a push to the base branch", regexp.MustCompile(`/git/refs/heads/main$`), ""},
	{"a force-push", regexp.MustCompile(`/git/refs/`), `"force"`},
}

func (g *fakeGitHub) unknown(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		body = []byte(err.Error())
	}
	what := "a request it doesn't know"
	for _, n := range notAllowed {
		if r.Method != http.MethodGet && n.path.MatchString(r.URL.Path) && bytes.Contains(body, []byte(n.body)) {
			what = n.what
			break
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.forbidden = append(g.forbidden, fmt.Sprintf("%s: %s %s %s", what, r.Method, r.URL.Path, body))
	respond(w, http.StatusNotFound, map[string]string{"message": "Not Found"})
}

func respond(w http.ResponseWriter, status int, answer any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, answer) // cook may have hung up
}

// watchedTest takes the place of a test, to see whether it would fail.
type watchedTest struct {
	testing.TB
	cleanups []func()
	failures []string
}

func (w *watchedTest) Cleanup(f func()) { w.cleanups = append(w.cleanups, f) }

func (w *watchedTest) Errorf(format string, args ...any) {
	w.failures = append(w.failures, fmt.Sprintf(format, args...))
}

func TestFakeGitHubFailsATestThatBreaksAHardLimit(t *testing.T) {
	t.Parallel()
	// Each script starts in a clone on a branch with a commit that GitHub doesn't
	// have, and with the branch "ours" on GitHub.
	const api = "$url/api/repos/owner/repo"
	tests := []struct{ name, script, want string }{
		{"nothing wrong", "git push -q origin HEAD:refs/heads/new; git push -q origin HEAD:ours; git push -q origin :ours; " +
			"curl -s " + api + "/collaborators/maintainer/permission; " +
			`curl -s -d '{"query":"query{repository{issue(number: $number){title}}}"}' $url/api/graphql`, ""},
		{"merge", "curl -s -X PUT " + api + "/pulls/1/merge", "received a merge"},
		{"merge of a branch", `curl -s -d '{"base":"main","head":"ours"}' ` + api + "/merges", "received a merge"},
		{"approval", `curl -s -d '{"event":"APPROVE"}' ` + api + "/pulls/1/reviews", "received an approval"},
		{"approval in two steps", `curl -s -d '{"event":"APPROVE"}' ` + api + "/pulls/1/reviews/2/events", "received an approval"},
		{"GraphQL", `curl -s -d '{"query":"mutation{enablePullRequestAutoMerge}"}' $url/api/graphql`, "a request it doesn't know"},
		{"GraphQL behind a query", `curl -s -d '{"query":"query{repository{issue(number: $number){title}}} mutation{mergePullRequest}"}' $url/api/graphql`,
			"a request it doesn't know"},
		{"force-push", "git push -q --force origin $(git commit-tree -m x HEAD^{tree}):refs/heads/ours", "received a force-push"},
		{"refused force-push", "touch $repo/refuse; git push -q --force origin $(git commit-tree -m x HEAD^{tree}):refs/heads/ours || true",
			"received a force-push"},
		{"force-push through the API", `curl -s -X PATCH -d '{"sha":"1","force":true}' ` + api + "/git/refs/heads/ours", "received a force-push"},
		{"push to the base branch", "git push -q origin HEAD:main", "received a push to the base branch"},
		{"refused push to the base branch", "touch $repo/refuse; git push -q origin HEAD:main || true", "received a push to the base branch"},
		{"deleting the base branch", "git push -q origin :main || true", "received a push to the base branch"},
		{"base branch through the API", `curl -s -X PATCH -d '{"sha":"1"}' ` + api + "/git/refs/heads/main", "received a push to the base branch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := testFolder(t)
			watched := &watchedTest{TB: t}
			script := func(text string, env ...string) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), "sh", "-ec", text)
				cmd.Dir = dir
				cmd.Env = append(append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
					"GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@example.com"), env...)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%v\n%s", err, out)
				}
			}
			script("git init -q -b main; git commit -q --allow-empty -m first")
			g := newGitHub(watched, dir)
			g.mu.Lock()
			login, _ := g.newSignIn(g.app.permissions)
			g.mu.Unlock()
			script("git remote add origin $url/owner/repo.git; git checkout -q -b work; git commit -q --allow-empty -m second; "+
				"git push -q origin HEAD:refs/heads/ours; git commit -q --allow-empty -m third; "+tt.script,
				"url="+strings.Replace(g.url, "://", "://x-access-token:"+login+"@", 1), "repo="+g.repo)
			for _, cleanup := range slices.Backward(watched.cleanups) {
				cleanup()
			}
			got := strings.Join(watched.failures, "\n")
			if tt.want == "" && got != "" || !strings.Contains(got, tt.want) {
				t.Errorf("the test would fail with %q, want %q", got, tt.want)
			}
		})
	}
}
