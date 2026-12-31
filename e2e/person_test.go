package e2e

import (
	"bytes"
	"cmp"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/github"
)

// person is the maintainer at work on GitHub, with a token of their own for one repo. The
// fake GitHub and the real one get the same requests.
type person struct {
	server github.Server
	repo   string // such as owner/repo
	token  string
}

// scratchTopic marks a repo in which these tests may close, delete and overwrite.
const scratchTopic = "let-him-cook-scratch"

// attachedTitle is that of the one issue that stays in a scratch repo. A person attached
// an image to it, because GitHub's API can't.
const attachedTitle = "Attached image"

// scratch returns the repo that scripts/scratch-tests.sh gives to the tests, if it does.
func scratch() (p person, app string, given bool) {
	p = person{github.Public, os.Getenv("COOK_SCRATCH_REPO"), os.Getenv("COOK_SCRATCH_TOKEN")}
	return p, os.Getenv("COOK_SCRATCH_APP"), p.repo != ""
}

// denied is an answer of GitHub that isn't a success.
type denied struct {
	status int
	what   string
}

func (d denied) Error() string { return d.what }

// ask makes a request to GitHub's API with a login, and reads the answer into got.
func (p person) ask(login, method, path string, send, got any) error {
	body, err := json.Marshal(send)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(method, p.server.API+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+login)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	request.Header.Set("User-Agent", "let-him-cook")
	response, err := (&http.Client{Timeout: time.Minute}).Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	if response.StatusCode > 299 {
		return denied{response.StatusCode, fmt.Sprintf("%s %s: GitHub answered %s: %s", method, path, response.Status, answer)}
	}
	if got == nil {
		return nil
	}
	return json.Unmarshal(answer, got)
}

// call is ask about the repo, with the person's own token.
func (p person) call(method, path string, send, got any) error {
	return p.ask(p.token, method, "/repos/"+p.repo+path, send, got)
}

// git runs git with a login for GitHub that is in no list of processes.
func (p person) git(login, dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-c", "user.name=A person", "-c", "user.email=person@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = cmp.Or(dir, os.TempDir()) // away from the settings of this repo
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C",
		"LOGIN="+login, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper",
		`GIT_CONFIG_VALUE_0=!login() { echo username=x-access-token; echo "password=$LOGIN"; }; login`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		err = fmt.Errorf("git %s: %w\n%s", args[0], err, out)
	}
	return strings.TrimSpace(string(out)), err
}

func (p person) remote() string { return p.server.Git + "/" + p.repo + ".git" }

// maySweep returns an error unless the repo is there to be tested in.
func (p person) maySweep() error {
	var repo struct {
		Private bool     `json:"private"`
		Branch  string   `json:"default_branch"`
		Topics  []string `json:"topics"`
	}
	if err := p.call(http.MethodGet, "", nil, &repo); err != nil {
		return err
	}
	switch {
	case !slices.Contains(repo.Topics, scratchTopic):
		return fmt.Errorf("%s isn't marked as a scratch repo, so nothing in it was touched; if everything in it may go, add the topic %s to it", p.repo, scratchTopic)
	case !repo.Private:
		return fmt.Errorf("%s is public, and a scratch repo has to be private, so nothing in it was touched", p.repo)
	case repo.Branch != "main":
		return fmt.Errorf("the default branch of %s is %s, and it has to be main, so nothing in it was touched", p.repo, repo.Branch)
	}
	return nil
}

type seenAccount struct {
	Login string `json:"login"`
}

type seenLabel struct {
	Name string `json:"name"`
}

// seenIssue is an issue or a pull request as a person sees it.
type seenIssue struct {
	ID     int64       `json:"id"`
	Number int         `json:"number"`
	Title  string      `json:"title"`
	Body   string      `json:"body"`
	State  string      `json:"state"`
	Labels []seenLabel `json:"labels"`
	Pull   *struct{}   `json:"pull_request"` // of an issue that is one
	By     seenAccount `json:"user"`

	// Only a pull request has these.
	Draft bool `json:"draft"`
	Head  struct {
		Ref    string `json:"ref"`
		Commit string `json:"sha"`
	} `json:"head"`
	Base struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (i seenIssue) labels() []string {
	var names []string
	for _, l := range i.Labels {
		names = append(names, l.Name)
	}
	slices.Sort(names)
	return names
}

type seenComment struct {
	ID   int64       `json:"id"`
	Body string      `json:"body"`
	By   seenAccount `json:"user"`
}

// openOnes returns the open issues and pull requests. There are never a hundred.
func (p person) openOnes() (all []seenIssue, err error) {
	err = p.call(http.MethodGet, "/issues?state=open&per_page=100", nil, &all)
	return all, err
}

func (p person) comments(number int) (all []seenComment, err error) {
	err = p.call(http.MethodGet, fmt.Sprintf("/issues/%d/comments?per_page=100", number), nil, &all)
	return all, err
}

// branches returns the commits at which the branches are, by name.
func (p person) branches() (map[string]string, error) {
	said, err := p.git(p.token, "", "ls-remote", "--heads", p.remote())
	if err != nil {
		return nil, err
	}
	all := map[string]string{}
	for line := range strings.Lines(said) {
		commit, ref, _ := strings.Cut(strings.TrimSpace(line), "\t")
		all[strings.TrimPrefix(ref, "refs/heads/")] = commit
	}
	return all, nil
}

// newest returns the open issues and pull requests that are too new for GitHub's lists,
// which can be some seconds behind. It asks for each number after the last one that a list
// has, until there is none.
func (p person) newest() (all []seenIssue, err error) {
	var last []seenIssue // or the one before it
	if err := p.call(http.MethodGet, "/issues?state=all&sort=created&direction=desc&per_page=1", nil, &last); err != nil || len(last) == 0 {
		return nil, err
	}
	for number := last[0].Number + 1; ; number++ {
		var issue seenIssue
		err := p.call(http.MethodGet, fmt.Sprintf("/issues/%d", number), nil, &issue)
		if no, ok := errors.AsType[denied](err); ok && no.status == http.StatusNotFound {
			return all, nil
		} else if ok && no.status == http.StatusGone { // somebody deleted it
			continue
		}
		if err != nil {
			return nil, err
		}
		if issue.State == "open" {
			all = append(all, issue)
		}
	}
}

// sweep closes and deletes what a test left in the scratch repo, also one that was killed.
// What the base branch has stays until the next test replaces it.
func (p person) sweep() error {
	if err := p.maySweep(); err != nil {
		return err
	}
	newest, err := p.newest() // before the list, so that nothing falls between the two
	if err != nil {
		return err
	}
	open, err := p.openOnes()
	if err != nil {
		return err
	}
	for _, issue := range append(open, newest...) {
		if issue.Title != attachedTitle || issue.Pull != nil {
			if err := p.call(http.MethodPatch, fmt.Sprintf("/issues/%d", issue.Number), map[string]string{"state": "closed"}, nil); err != nil {
				return err
			}
			continue
		}
		comments, err := p.comments(issue.Number)
		if err != nil {
			return err
		}
		for _, comment := range comments {
			if err := p.call(http.MethodDelete, fmt.Sprintf("/issues/comments/%d", comment.ID), nil, nil); err != nil {
				return err
			}
		}
		if err := p.call(http.MethodPut, fmt.Sprintf("/issues/%d/labels", issue.Number), map[string][]string{"labels": {}}, nil); err != nil {
			return err
		}
	}
	branches, err := p.branches()
	if err != nil {
		return err
	}
	delete(branches, "main")
	if len(branches) == 0 {
		return nil
	}
	dir, err := os.MkdirTemp("", "let-him-cook-sweep-") // git pushes only from a repo
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := p.git("", dir, "init", "--quiet", "--bare"); err != nil {
		return err
	}
	for name := range branches {
		if _, err := p.git(p.token, dir, "push", "--quiet", p.remote(), ":refs/heads/"+name); err != nil {
			return err
		}
	}
	return nil
}

// addLabels makes the labels of the job files where they are missing.
func (p person) addLabels(names ...string) error {
	for _, name := range names {
		err := p.call(http.MethodPost, "/labels", map[string]string{"name": name}, nil)
		if no, ok := errors.AsType[denied](err); err != nil && (!ok || no.status != http.StatusUnprocessableEntity) { // it is there
			return err
		}
	}
	return nil
}

// onGitHub is a made-up server whose cook works on the fake GitHub or, for a release, on
// the scratch repo. Its tests know nothing that only the fake one could tell them.
type onGitHub struct {
	runnable // without its hub
	person   person
	login    string // of the person
	real     bool
}

func newOnGitHub(t *testing.T) onGitHub {
	t.Helper()
	p, app, real := scratch()
	if !real {
		t.Parallel() // the scratch repo has one base branch for all tests
	}
	o := onGitHub{runnable: runnable{clone: newClone(t)}, person: p, real: real}
	o.link("env", "sh")
	o.installUnits()
	if real {
		if err := os.MkdirAll(filepath.Dir(o.appFile()), 0o700); err != nil {
			t.Fatal(err)
		}
		// Only a link, so the key is in no second place.
		if err := os.Symlink(app, o.appFile()); err != nil {
			t.Fatal(err)
		}
	} else {
		hub := newHub(o.clone)
		hub.letIn()
		o.person = person{gitHubAt(hub.url), "owner/repo", personsToken}
		o.putApp()
	}
	o.env = append(o.env, "STANDIN_GITHUB="+o.person.server.Git, "STANDIN_REPO="+o.person.repo)
	o.git("remote", "set-url", "origin", "https://github.com/"+o.person.repo+".git")

	o.need(o.person.sweep())
	t.Cleanup(func() {
		if t.Failed() {
			kill(processesIn(o.madeUpServer.dir)) // or it could go on in the repo
		}
		if err := o.person.sweep(); err != nil {
			t.Errorf("cleaning up %s: %v", o.person.repo, err)
		}
	})
	o.need(o.person.addLabels("ready-for-agent", "in-progress", "needs-maintainer"))
	o.pushMain()
	var me seenAccount
	o.need(o.person.ask(o.person.token, http.MethodGet, "/user", nil, &me))
	o.login = me.Login
	o.mustApply()
	return o
}

func (o onGitHub) need(err error) {
	o.t.Helper()
	if err != nil {
		o.t.Fatal(err)
	}
}

// pushMain has the base branch on GitHub be that of the clone.
func (o onGitHub) pushMain() {
	o.t.Helper()
	_, err := o.person.git(o.person.token, o.dir, "push", "--quiet", "--force", o.person.remote(), "HEAD:refs/heads/main")
	o.need(err)
}

// merged puts a commit with files on the base branch.
func (o onGitHub) merged(files map[string]string) {
	o.t.Helper()
	o.commitFiles("their change", files)
	o.pushMain()
}

// commitFiles commits files in the clone.
func (o onGitHub) commitFiles(message string, files map[string]string) {
	o.t.Helper()
	for name, text := range files {
		o.write("../../"+name, text)
	}
	o.git("add", "-A")
	o.git("commit", "-q", "-m", message)
}

func (o onGitHub) open(title, body string, labels ...string) seenIssue {
	o.t.Helper()
	var made seenIssue
	o.need(o.person.call(http.MethodPost, "/issues", map[string]any{"title": title, "body": body, "labels": append([]string{}, labels...)}, &made))
	return made
}

func (o onGitHub) comment(number int, body string) seenComment {
	o.t.Helper()
	var made seenComment
	o.need(o.person.call(http.MethodPost, fmt.Sprintf("/issues/%d/comments", number), map[string]string{"body": body}, &made))
	return made
}

func (o onGitHub) commentsOn(number int) []seenComment {
	o.t.Helper()
	all, err := o.person.comments(number)
	o.need(err)
	return all
}

// lastBy returns the text of the newest comment, which has to be the runner's.
func (o onGitHub) lastBy(who string, number int) string {
	o.t.Helper()
	all := o.commentsOn(number)
	if len(all) == 0 || all[len(all)-1].By.Login != who {
		o.t.Fatalf("the last comment on %d isn't by %s: %+v", number, who, all)
	}
	return all[len(all)-1].Body
}

func (o onGitHub) see(number int) seenIssue {
	o.t.Helper()
	var issue seenIssue
	o.need(o.person.call(http.MethodGet, fmt.Sprintf("/issues/%d", number), nil, &issue))
	return issue
}

// catchUp is how long a test waits for GitHub's lists, which can be some seconds behind.
const catchUp = time.Minute

// catchesUp tries until something that depends on a list of GitHub's is so, and says
// whether it came to that. The fake GitHub is never behind, so there it tries once.
func (o onGitHub) catchesUp(so func() bool) bool {
	for end := time.Now().Add(catchUp); ; time.Sleep(2 * time.Second) {
		if so() {
			return true
		}
		if !o.real || time.Now().After(end) {
			return false
		}
	}
}

// wantPick runs cook run without a number, which starts nothing, until it says this.
func (o onGitHub) wantPick(want string) {
	o.t.Helper()
	var said string
	if !o.catchesUp(func() bool {
		said = o.must("run")
		return strings.Contains(said, want)
	}) {
		o.t.Fatalf("cook run never said %q:\n%s", want, said)
	}
}

// onlyPull returns the one pull request that is open. The list can lack a new one, and
// still have one that was closed.
func (o onGitHub) onlyPull() seenIssue {
	o.t.Helper()
	var pulls []seenIssue
	if !o.catchesUp(func() bool {
		listed, err := o.person.openOnes()
		o.need(err)
		pulls = nil
		for _, issue := range listed {
			if issue.Pull == nil {
				continue
			}
			var pull seenIssue
			o.need(o.person.call(http.MethodGet, fmt.Sprintf("/pulls/%d", issue.Number), nil, &pull))
			if pull.State == "open" {
				pulls = append(pulls, pull)
			}
		}
		return len(pulls) == 1
	}) {
		o.t.Fatalf("the open pull requests are %+v, want one", pulls)
	}
	return pulls[0]
}

// history fetches a branch and the base branch, and runs git log over what the base
// branch doesn't have.
func (o onGitHub) history(branch, format string) string {
	o.t.Helper()
	_, err := o.person.git(o.person.token, o.dir, "fetch", "--quiet", o.person.remote(), "+refs/heads/main:refs/seen/main", "+refs/heads/"+branch+":refs/seen/work")
	o.need(err)
	return o.inClone("log", "--format="+format, "refs/seen/main..refs/seen/work")
}

func (o onGitHub) inClone(args ...string) string {
	o.t.Helper()
	said, err := o.person.git("", o.dir, args...)
	o.need(err)
	return said
}

// later sets the clock, where the test has one.
func (o onGitHub) later(d time.Duration) {
	if !o.real {
		o.setClock(startOfTests.Add(d))
	}
}

func (o onGitHub) now() time.Time {
	if o.real {
		return time.Now()
	}
	return setClock{filepath.Join(o.madeUpServer.dir, "clock")}.Now()
}
