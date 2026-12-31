// Package github is the only part of the program that talks to GitHub. It has no
// way to merge, approve or force-push, and everything it sends goes through the
// check in package limit first.
package github

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/limit"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// maxAnswer bounds what one request can bring back.
const maxAnswer = 32 << 20

// Server is a GitHub, by its addresses.
type Server struct {
	API string // such as https://api.github.com
	Git string // such as https://github.com
	Raw string // has the files of public repos
	// Attachments are what the address of an attached image can start with.
	Attachments []string
}

// Public is github.com.
var Public = Server{
	API: "https://api.github.com",
	Git: "https://github.com",
	Raw: "https://raw.githubusercontent.com",
	Attachments: []string{
		"https://private-user-images.githubusercontent.com/",
		"https://user-images.githubusercontent.com/", // until 2023
		"https://github.com/user-attachments/assets/",
	},
}

// Repo is one repo on GitHub.
type Repo struct {
	server Server
	name   string // such as owner/repo
	check  *limit.Check
	*signIns
	reports bool // see reporting
}

// Repo returns the repo with a name such as owner/repo. The runner signs in as the App
// in the file.
func (s Server) Repo(name string, check *limit.Check, appFile string, now func() time.Time) Repo {
	return Repo{s, name, check, &signIns{appFile: appFile, now: now, have: map[bool]signIn{}}, false}
}

var client = &http.Client{Timeout: time.Minute}

// Address is the page of an issue. GitHub leads on from there to a pull request.
func (r Repo) Address(number int) string {
	return fmt.Sprintf("%s/%s/issues/%d", r.server.Git, r.name, number)
}

// OpenPullRequest opens a pull request, which isn't a draft.
func (r Repo) OpenPullRequest(ctx context.Context, p run.PullRequest) (run.Opened, error) {
	send := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
	}(p)
	var opened struct {
		Number  int    `json:"number"`
		Address string `json:"html_url"`
	}
	if err := r.call(ctx, http.MethodPost, "/pulls", send, &opened); err != nil {
		return run.Opened{}, err
	}
	return run.Opened(opened), nil
}

// PullFrom returns the newest pull request from a branch of the repo, open or not, or
// one without a number.
func (r Repo) PullFrom(ctx context.Context, branch string) (run.Opened, error) {
	owner, _, _ := strings.Cut(r.name, "/")
	var found []struct {
		Number  int    `json:"number"`
		Address string `json:"html_url"`
	}
	// GitHub lists the newest first.
	query := url.Values{"state": {"all"}, "per_page": {"1"}, "head": {owner + ":" + branch}}
	if err := r.call(ctx, http.MethodGet, "/pulls?"+query.Encode(), nil, &found); err != nil || len(found) == 0 {
		return run.Opened{}, err
	}
	return run.Opened(found[0]), nil
}

// Comment adds a comment to an issue or a pull request.
func (r Repo) Comment(ctx context.Context, number int, text string) error {
	send := struct {
		Body string `json:"body"`
	}{text}
	return r.call(ctx, http.MethodPost, fmt.Sprintf("/issues/%d/comments", number), send, new(struct{}))
}

// call makes one request about the repo and reads the answer into got.
func (r Repo) call(ctx context.Context, method, path string, send, got any) error {
	return r.request(ctx, method, r.server.API+"/repos/"+r.name+path, send, got)
}

// refusal is an answer of GitHub's API that isn't a success.
type refusal struct {
	status       int
	text, reason string
}

func (r *refusal) Error() string { return fmt.Sprintf("GitHub answered %s: %s", r.text, r.reason) }

// lacksPermission tells a permission that the App doesn't have from other refusals with
// the same status, such as too many requests.
func (r *refusal) lacksPermission() bool {
	return strings.HasPrefix(r.reason, "Resource not accessible")
}

// request makes one request to GitHub's API and reads the answer into got. Every
// request with something from a run in it is made here, so none gets past the check.
func (r Repo) request(ctx context.Context, method, address string, send, got any) error {
	var body []byte
	if send != nil {
		var err error
		if body, err = json.Marshal(send); err != nil {
			return err
		}
	}
	if err := r.check.Texts(address, string(body)); err != nil {
		return err
	}
	var answer []byte
	err := r.signedIn(ctx, false, func(token string) (err error) {
		answer, err = ask(ctx, token, method, address, body)
		return err
	})
	if no, ok := errors.AsType[*refusal](err); ok {
		switch {
		case no.status == http.StatusUnauthorized:
			return refused(fmt.Errorf("%w; GitHub doesn't accept a new token of the App either", err))
		case no.lacksPermission():
			return refused(fmt.Errorf("%w; the GitHub App lacks a permission for %s, and cook install says which", err, r.name))
		}
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(answer, got); err != nil {
		return fmt.Errorf("reading GitHub's answer: %w", err)
	}
	return nil
}

// ask makes one request to GitHub's API and returns the answer.
func ask(ctx context.Context, token, method, address string, body []byte) ([]byte, error) {
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	request.Header.Set("User-Agent", "let-him-cook")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err != nil {
		return nil, fmt.Errorf("reading GitHub's answer: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var said struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(answer, &said) // a proxy in between may answer in HTML
		return nil, &refusal{response.StatusCode, response.Status, job.Printable(said.Message)}
	}
	return answer, nil
}

// Fetch brings a branch into the runner's clone and returns its newest commit.
func (r Repo) Fetch(ctx context.Context, clone, branch string) (string, error) {
	kept := fetched(branch)
	if _, err := r.git(ctx, clone, false, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		r.remote(), "+refs/heads/"+branch+":"+kept); err != nil {
		return "", err
	}
	return workspace.Git(ctx, clone, "rev-parse", "--verify", kept+"^{commit}")
}

// fetched is the ref in the runner's clone for a branch as it was on GitHub.
func fetched(branch string) string { return "refs/let-him-cook/base/" + branch }

// Push has a branch on GitHub end at a commit of the runner's clone, unless the push
// breaks a hard limit. Without force, git refuses to replace commits that are there.
func (r Repo) Push(ctx context.Context, p limit.Push) error {
	if p.Commit == "" {
		return r.check.Texts(p.Texts...)
	}
	base, err := workspace.Git(ctx, p.Clone, "rev-parse", "--verify", cmp.Or(p.From, fetched(p.Base))+"^{commit}")
	if err != nil {
		return err
	}
	workflows, err := r.check.Push(ctx, p, base)
	if err != nil {
		return err
	}
	if p.From != "" {
		// Git would make the branch again after a merge that deleted it.
		at, err := r.git(ctx, p.Clone, false, "ls-remote", r.remote(), "refs/heads/"+p.Branch)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(at, p.From) {
			return fmt.Errorf("the branch %s changed or is gone", p.Branch)
		}
	}
	push := func(withWorkflows bool) error {
		_, err := r.git(ctx, p.Clone, withWorkflows, "push", "--quiet", r.remote(), p.Commit+":refs/heads/"+p.Branch)
		return err
	}
	err = push(workflows == limit.Changed)
	if err != nil && workflows != limit.Changed && strings.Contains(err.Error(), "without `workflows` permission") {
		// GitHub also says that when the files are only those of the base branch, or older
		// ones of it. The check above found no change of the job's, so the permission
		// lets nothing through that a person didn't put there.
		in, keptErr := r.kept(ctx, true)
		switch {
		case keptErr != nil:
			return errors.Join(keptErr, err)
		case in.lacks == nil:
			err = push(true)
		case workflows == limit.FromBase:
			return errors.Join(limit.NeedsWorkflows(p.Base), err)
		default:
			return run.BrokenError{Cause: run.PushRefused, Names: []string{run.Workflows}, Err: fmt.Errorf(
				"GitHub refuses the push, although the work changes no CI workflow file. That happens when one changed on %s since the work began. "+
					"Give the GitHub App write access to Workflows and accept that for %s, and the next start pushes the work: %w", p.Base, r.name, err)}
		}
	}
	if err != nil && refusesPush(err.Error()) {
		return run.BrokenError{Cause: run.PushRefused, Err: fmt.Errorf("GitHub refuses the push: %w", err)}
	}
	return err
}

// TryPush has git ask GitHub whether it takes a new branch, and stop before it sends
// anything. A rule of the repo shows only in a real push.
func (r Repo) TryPush(ctx context.Context, clone, commit, branch string) error {
	if err := r.check.Texts(branch); err != nil {
		return err
	}
	_, err := r.git(ctx, clone, false, "push", "--dry-run", "--quiet", r.remote(), commit+":refs/heads/"+branch)
	if err != nil && refusesPush(err.Error()) {
		return run.BrokenError{Cause: run.PushRefused, Err: fmt.Errorf("GitHub refuses the push: %w", err)}
	}
	return err
}

// refusesPush tells from what git printed whether GitHub took the request and said no,
// such as because of a rule of the repo. A lost network isn't that, a fault of GitHub's
// isn't, and neither is a branch that got other commits, which git calls "[rejected]".
func refusesPush(said string) bool {
	return strings.Contains(said, "[remote rejected]") && !strings.Contains(said, "Internal Server Error") ||
		strings.Contains(said, "The requested URL returned error: 403")
}

func (r Repo) remote() string {
	return strings.TrimSuffix(r.server.Git, "/") + "/" + r.name + ".git"
}
