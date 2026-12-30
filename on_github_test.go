package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/github"
)

// The tests here run on the fake GitHub every day, and before a release on the scratch
// repo, with the same expectations. So one that passes on the fake one and fails on the
// real one shows where the two differ. All other tests need what only a fake can do, such
// as another person, a fault or another time.

const ciFile = ".github/workflows/ci.yml"

// ciText is a workflow that never starts by itself.
func ciText(name string) string {
	return "name: " + name + "\non: workflow_dispatch\njobs:\n  none:\n    runs-on: ubuntu-latest\n    steps:\n      - run: true\n"
}

// seenInstallation is the App's place on the repo.
type seenInstallation struct {
	ID   int64  `json:"id"`
	Slug string `json:"app_slug"`
}

func (o onGitHub) installed() (found seenInstallation) {
	o.t.Helper()
	o.need(o.person.ask(o.signature(), http.MethodGet, "/repos/"+o.person.repo+"/installation", nil, &found))
	return found
}

// bot returns the account of the App.
func (o onGitHub) bot() string {
	o.t.Helper()
	return o.installed().Slug + "[bot]"
}

// signature is what the App signs in with itself, made without the code that is tested.
func (o onGitHub) signature() string {
	o.t.Helper()
	text, err := os.ReadFile(o.appFile())
	o.need(err)
	var app github.App
	if json.Unmarshal(text, &app) != nil { // whose error can quote the key
		o.t.Fatal("the file with the App can't be read")
	}
	block, _ := pem.Decode([]byte(app.Key))
	if block == nil {
		o.t.Fatal("the file with the App has no key")
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	o.need(err)
	now := o.now().Unix()
	encode := base64.RawURLEncoding.EncodeToString
	signed := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." +
		encode(fmt.Appendf(nil, `{"iat":%d,"exp":%d,"iss":%q}`, now-60, now+300, app.ClientID))
	sum := sha256.Sum256([]byte(signed))
	signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	o.need(err)
	return signed + "." + encode(signature)
}

// withoutWorkflows returns a token as the runner has it for most pushes, whatever else the
// App may do.
func (o onGitHub) withoutWorkflows() string {
	o.t.Helper()
	_, name, _ := strings.Cut(o.person.repo, "/")
	var made struct {
		Token string `json:"token"`
	}
	o.need(o.person.ask(o.signature(), http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", o.installed().ID), map[string]any{
		"repositories": []string{name},
		"permissions":  map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "metadata": "read"},
	}, &made))
	return made.Token
}

// request is message for any issue.
func (o onGitHub) request() string {
	o.t.Helper()
	return regexp.MustCompile(`(<[^>\s]*?)-\w+([ >])`).ReplaceAllString(o.left("claude.message"), "$1-X$2")
}

func TestOnGitHubAnIssueBecomesAPullRequest(t *testing.T) {
	o := newOnGitHub(t)
	plan := o.open("The plan", "The plan's text.")
	lists := o.open("Lists", "The text about lists.")
	issue := o.open("Export the list", fmt.Sprintf("As CSV, see #%d.", lists.Number), "ready-for-agent")
	o.need(o.person.call(http.MethodPost, fmt.Sprintf("/issues/%d/sub_issues", plan.Number), map[string]int64{"sub_issue_id": issue.ID}, nil))
	first := o.comment(issue.Number, "Sort it.")
	o.need(o.person.call(http.MethodPatch, fmt.Sprintf("/issues/comments/%d", first.ID), map[string]string{"body": "Sort it by date."}, nil))
	number := strconv.Itoa(issue.Number)

	// GitHub's lists can be some seconds behind.
	next := fmt.Sprintf("Next in %s is issue %s: Export the list", o.person.repo, number)
	var said string
	if !comes(func() bool {
		if said != "" && o.real {
			time.Sleep(2 * time.Second)
		}
		said = o.must("run")
		return strings.Contains(said, next)
	}) {
		t.Fatalf("cook run never said %q:\n%s", next, said)
	}
	contains(t, o.mustRun("builds", number), "Opened "+o.person.server.Git+"/"+o.person.repo+"/pull/")

	contains(t, o.request(), fmt.Sprintf("<issue-X number=%q>\n# Export the list\n\nAs CSV, see #%d.\n", number, lists.Number),
		"<comment-X by=\""+o.login+"\">\nSort it by date.\n</comment-X>",
		fmt.Sprintf("<background-X issue=\"%s#%d\" is=\"parent\">\n# The plan\n\nThe plan's text.\n", o.person.repo, plan.Number),
		fmt.Sprintf("<background-X issue=\"%s#%d\" is=\"mentioned\">\n# Lists\n\nThe text about lists.\n", o.person.repo, lists.Number))
	lacks(t, o.request(), "Left out", "couldn't")

	p, bot := o.onlyPull(), o.bot()
	if p.Title != "Add an export" || p.By.Login != bot || p.Base.Ref != "main" || p.Draft || !strings.HasPrefix(p.Head.Ref, "let-him-cook/"+number+"-") {
		t.Errorf("the pull request is %+v", p)
	}
	if line, _, _ := strings.Cut(p.Body, "\n"); strings.TrimSpace(line) != "Closes #"+number {
		t.Errorf("the pull request starts with %q", line)
	}
	if want := []string{"needs-maintainer"}; !slices.Equal(p.labels(), want) {
		t.Errorf("the pull request has the labels %q, want %q", p.labels(), want)
	}
	if got := o.history(p.Head.Ref, "%s, %an"); got != "build it, "+bot {
		t.Errorf("the branch adds %q", got)
	}
	contains(t, o.mustFailFor(number), "has an open pull request")
}

func TestOnGitHubImagesOfAPrivateRepo(t *testing.T) {
	o := newOnGitHub(t)
	const gif = "GIF89a committed"
	o.merged(map[string]string{"docs/a list.gif": gif})
	open, err := o.person.openOnes()
	o.need(err)
	i := slices.IndexFunc(open, func(i seenIssue) bool { return i.Title == attachedTitle })
	if i < 0 {
		t.Fatalf("%s has no open issue with the title %q; open one and attach an image to its text", o.person.repo, attachedTitle)
	}
	attached := regexp.MustCompile(regexp.QuoteMeta(o.person.server.Git) + `/user-attachments/assets/[0-9a-f-]{36}`).FindString(open[i].Body)
	if attached == "" {
		t.Fatalf("issue %d has no attached image in its text:\n%s", open[i].Number, open[i].Body)
	}
	committed := []string{
		o.person.server.Git + "/" + o.person.repo + "/blob/main/docs/a%20list.gif",
		o.person.server.Git + "/" + o.person.repo + "/raw/refs/heads/main/docs/a%20list.gif",
	}
	o.comment(open[i].Number, "![]("+committed[0]+"?raw=true)\n\n![]("+committed[1]+")")
	o.mustRun("builds", strconv.Itoa(open[i].Number))

	var got map[string][]byte
	o.need(json.Unmarshal([]byte(o.left("claude.images")), &got))
	if len(got) != 3 || len(got[attached]) < len(".png ")+8 {
		t.Errorf("the session got %d images, and of the attached one %d bytes; want 3 with %s", len(got), len(got[attached]), attached)
	}
	for _, link := range committed {
		if string(got[link]) != ".gif "+gif {
			t.Errorf("the session got %q for %s", got[link], link)
		}
	}
	lacks(t, o.request(), "couldn't be fetched")
}

func TestOnGitHubAQuestionAndItsAnswer(t *testing.T) {
	o := newOnGitHub(t)
	issue := o.open("Export the list", "As CSV, please.", "ready-for-agent")
	number := strconv.Itoa(issue.Number)
	if out, err := o.run("asks", number); err == nil {
		t.Fatalf("cook run succeeded:\n%s", out)
	}
	contains(t, o.lastBy(o.bot(), issue.Number), "Which list?")
	if got, want := o.see(issue.Number).labels(), []string{"needs-maintainer"}; !slices.Equal(got, want) {
		t.Errorf("the issue has the labels %q, want %q", got, want)
	}

	o.comment(issue.Number, "The long one.")
	o.later(hour)
	o.mustRun("builds", number)
	contains(t, o.request(), `<comment-X by="the runner, with a question from an earlier session">`, "Which list?",
		"<comment-X by=\""+o.login+"\">\nThe long one.\n")
}

func TestOnGitHubABlocker(t *testing.T) {
	o := newOnGitHub(t)
	first := o.open("Lists", "They come first.")
	issue := o.open("Export the list", "As CSV, please.", "ready-for-agent")
	if out, err := o.run(fmt.Sprint("waits for ", first.Number), strconv.Itoa(issue.Number)); err == nil {
		t.Fatalf("cook run succeeded:\n%s", out)
	}
	contains(t, o.lastBy(o.bot(), issue.Number), fmt.Sprintf("Finish and close #%d.", first.Number))
	var blockers []seenIssue
	o.need(o.person.ask(o.withoutWorkflows(), http.MethodGet, fmt.Sprintf("/repos/%s/issues/%d/dependencies/blocked_by", o.person.repo, issue.Number), nil, &blockers))
	if len(blockers) != 1 || blockers[0].Number != first.Number {
		t.Errorf("the issue is blocked by %+v, want %d", blockers, first.Number)
	}
	o.answer = "n\n"
	contains(t, o.mustFailFor(strconv.Itoa(issue.Number)), fmt.Sprintf("#%d", first.Number), "nothing was started")
}

func TestOnGitHubCommentsOnAPullRequest(t *testing.T) {
	o := newOnGitHub(t)
	issue := o.open("Export the list", "As CSV, please.")
	o.says("build it", nil)
	o.mustRun("says", strconv.Itoa(issue.Number))
	p := o.onlyPull()
	o.comment(p.Number, "Add more.")
	o.need(o.person.call(http.MethodPost, fmt.Sprintf("/pulls/%d/reviews", p.Number), map[string]any{"event": "REQUEST_CHANGES", "body": "See the line.",
		"comments": []any{map[string]any{"path": "built.txt", "line": 1, "side": "RIGHT", "body": "Rename this."}}}, nil))

	o.later(hour)
	o.answers(map[string]any{"title": "Add more", "reply": "All done."})
	o.mustRun("continues", strconv.Itoa(p.Number))
	contains(t, o.request(), "Add more.", `by="`+o.login+`" is="comment"`, `is="review, changes requested"`, "See the line.",
		`file="built.txt" line="1"`, "+built", "Rename this.")
	reply := o.lastBy(o.bot(), p.Number)
	contains(t, reply, "<!-- let-him-cook: replied to ", "All done.")
	after := o.onlyPull()
	if after.Title != "Add more" || !slices.Equal(after.labels(), []string{"needs-maintainer"}) {
		t.Errorf("the pull request is %+v", after)
	}
	if got := o.history(p.Head.Ref, "%s"); got != "do more\nbuild it" {
		t.Errorf("the branch adds the commits %q", got)
	}
	contains(t, o.mustFailFor(strconv.Itoa(p.Number)), "has no comment that waits for an answer")

	// What a person hands over with the label is picked, and nothing without it.
	number := strconv.Itoa(p.Number)
	o.comment(p.Number, "Why?")
	contains(t, o.must("run"), number+": Add more\n     It has new comments. To have cook answer them, add the label ready-for-agent.")
	o.need(o.person.call(http.MethodPost, "/issues/"+number+"/labels", map[string]any{"labels": []string{"ready-for-agent"}}, nil))
	contains(t, o.must("run"), "Next in "+o.person.repo+" is pull request "+number+": Add more, because it has new comments")
	o.later(hour)
	o.answers(map[string]any{"reply": "Because."})
	o.mustRun("replies", number)
	if got := o.onlyPull().labels(); !slices.Equal(got, []string{"needs-maintainer"}) {
		t.Errorf("the pull request has the labels %q", got)
	}
}

// The base branch's own changes to workflow files come in with the merge.
func TestOnGitHubAConflictWithWorkflowChanges(t *testing.T) {
	o := newOnGitHub(t)
	o.merged(map[string]string{ciFile: ciText("old")})
	issue := o.open("Export the list", "As CSV, please.")
	o.says("build it", nil)
	o.mustRun("says", strconv.Itoa(issue.Number))
	p := o.onlyPull()
	o.merged(map[string]string{theirs: "theirs\n", ciFile: ciText("new")})

	o.later(hour)
	o.answers(nil)
	o.mustRun("merges", strconv.Itoa(p.Number))
	contains(t, o.lastBy(o.bot(), p.Number), "The conflict with `main` is resolved.")
	if got := o.history(p.Head.Ref, "%s"); got != "Merge branch 'main'\nbuild it" {
		t.Errorf("the branch adds the commits %q", got)
	}
	if got := o.inClone("show", "refs/seen/work:"+ciFile); got+"\n" != ciText("new") {
		t.Errorf("the workflow has %q", got)
	}
}

// The runner goes by what GitHub says here, see Repo.Push.
func TestOnGitHubAPushOfWorkflowChangesWithoutThePermission(t *testing.T) {
	o := newOnGitHub(t)
	o.merged(map[string]string{ciFile: ciText("old")})
	token := o.withoutWorkflows()
	push := func(branch string) error {
		_, err := o.person.git(token, o.dir, "push", "--quiet", o.person.remote(), "HEAD:refs/heads/"+branch)
		return err
	}
	o.git("checkout", "-q", "-b", "work")
	o.commitFiles("our workflow", map[string]string{ciFile: ciText("ours")})
	err := push("refused")
	if err == nil {
		t.Fatal("GitHub took a change of a workflow without the permission for it")
	}
	contains(t, err.Error(), "[remote rejected]", "refusing to allow a GitHub App to create or update workflow `"+ciFile+"` without `workflows` permission")

	// The same file from the base branch needs none.
	o.git("reset", "-q", "--hard", "main")
	o.commitFiles("our change", map[string]string{"ours.txt": "ours\n"})
	o.git("checkout", "-q", "main")
	o.merged(map[string]string{ciFile: ciText("new")})
	o.git("checkout", "-q", "work")

	// But a new branch from before that is refused, although it changes no workflow.
	if err := push("behind"); err == nil {
		t.Error("GitHub took a new branch with the workflow from before a change on main")
	} else {
		contains(t, err.Error(), "[remote rejected]", "without `workflows` permission")
	}
	o.git("merge", "-q", "--no-edit", "main")
	if err := push("merged"); err != nil {
		t.Errorf("GitHub refused a merge of the base branch, which cook run then says too: %v", err)
	}
	branches, err := o.person.branches()
	o.need(err)
	if _, there := branches["refused"]; there || branches["merged"] == "" {
		t.Errorf("GitHub has the branches %v", branches)
	}
}

func TestOnGitHubARehearsal(t *testing.T) {
	o := newOnGitHub(t)
	before, err := o.person.branches()
	o.need(err)
	contains(t, o.must("rehearse"), "The rehearsal passed")
	after, err := o.person.branches()
	o.need(err)
	if len(after) != 1 || after["main"] != before["main"] {
		t.Errorf("the branches are %v, and were %v", after, before)
	}
}

func TestScratchRepoIsSwept(t *testing.T) {
	t.Parallel()
	c := newClone(t)
	hub := newHub(c)
	hub.letIn()
	p := person{gitHubAt(hub.url), "owner/repo", personsToken}
	hub.git(hub.repo, "branch", "let-him-cook/1", "main")
	hub.set(map[string]fakeIssue{
		"owner/repo#1":                           {title: "Left"},
		fmt.Sprint("owner/repo#", firstOfPerson): {title: attachedTitle, labels: []string{"in-progress"}, comments: []fakeText{{body: "One"}, {body: "Two", by: bot}}},
	})
	hub.setPulls(fakePull{Title: "Left", Head: "let-him-cook/1", Base: "main"})
	if err := p.sweep(); err != nil {
		t.Fatal(err)
	}
	open, err := p.openOnes()
	if err != nil || len(open) != 1 || open[0].Title != attachedTitle || len(open[0].Labels) > 0 {
		t.Errorf("these are still open: %+v (%v)", open, err)
	}
	if comments, err := p.comments(firstOfPerson); err != nil || len(comments) > 0 {
		t.Errorf("these comments are left: %+v (%v)", comments, err)
	}
	if left := hub.branches(); len(left) > 0 {
		t.Errorf("these branches are left: %q", left)
	}
}

func TestOnlyAMarkedRepoIsSwept(t *testing.T) {
	t.Parallel()
	for want, change := range map[string]func(s *scratchState){
		"isn't marked as a scratch repo": func(s *scratchState) { s.topics = []string{"cooking"} },
		"has to be private":              func(s *scratchState) { s.public = true },
	} {
		t.Run(want, func(t *testing.T) {
			t.Parallel()
			hub := newHub(newClone(t))
			s := hub.letIn()
			change(s)
			hub.set(map[string]fakeIssue{"owner/repo#1": {title: "Precious"}})
			err := person{gitHubAt(hub.url), "owner/repo", personsToken}.sweep()
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("sweep ended with %v", err)
			}
			if len(s.requests) > 0 {
				t.Errorf("it changed the repo: %q", s.requests)
			}
		})
	}
}
