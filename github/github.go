// Package github is the only part of the program that talks to GitHub. It has no
// way to merge, approve or force-push, and everything it sends goes through the
// check in package limit first.
package github

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/limit"
	"github.com/dsrosen6/let-him-cook/run"
	"github.com/dsrosen6/let-him-cook/workspace"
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
	client *http.Client
	check  *limit.Check
}

// Repo returns the repo with a name such as owner/repo.
func (s Server) Repo(name string, check *limit.Check) Repo {
	return Repo{s, name, &http.Client{Timeout: time.Minute}, check}
}

// OpenPullRequest opens a pull request and returns its address.
func (r Repo) OpenPullRequest(ctx context.Context, p run.PullRequest) (string, error) {
	send := struct {
		Title string `json:"title"`
		Body  string `json:"body"`
		Head  string `json:"head"`
		Base  string `json:"base"`
	}(p)
	var opened struct {
		Address string `json:"html_url"`
	}
	if err := r.call(ctx, http.MethodPost, "/pulls", send, &opened); err != nil {
		return "", err
	}
	return opened.Address, nil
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

// request makes one request to GitHub's API and reads the answer into got. Every
// request but those for images is made here, so none gets past the check.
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
	request, err := http.NewRequestWithContext(ctx, method, address, bytes.NewReader(body))
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("X-GitHub-Api-Version", "2026-03-10")
	request.Header.Set("User-Agent", "let-him-cook")
	response, err := r.client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, maxAnswer))
	if err != nil {
		return fmt.Errorf("reading GitHub's answer: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var said struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(answer, &said) // a proxy in between may answer in HTML
		return &refusal{response.StatusCode, response.Status, job.Printable(said.Message)}
	}
	if err := json.Unmarshal(answer, got); err != nil {
		return fmt.Errorf("reading GitHub's answer: %w", err)
	}
	return nil
}

// Fetch brings a branch into the runner's clone and returns its newest commit.
func (r Repo) Fetch(ctx context.Context, clone, branch string) (string, error) {
	kept := fetched(branch)
	if _, err := workspace.Git(ctx, clone, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		r.remote(), "+refs/heads/"+branch+":"+kept); err != nil {
		return "", err
	}
	return workspace.Git(ctx, clone, "rev-parse", "--verify", kept+"^{commit}")
}

// fetched is the ref in the runner's clone for a branch as it was on GitHub.
func fetched(branch string) string { return "refs/let-him-cook/base/" + branch }

// Push makes a new branch on GitHub that ends at a commit of the runner's clone,
// unless the push breaks a hard limit. Without force, git refuses to replace
// commits that are there.
func (r Repo) Push(ctx context.Context, p limit.Push) error {
	base, err := workspace.Git(ctx, p.Clone, "rev-parse", "--verify", fetched(p.Base)+"^{commit}")
	if err != nil {
		return err
	}
	if err := r.check.Push(ctx, p, base); err != nil {
		return err
	}
	_, err = workspace.Git(ctx, p.Clone, "push", "--quiet", r.remote(), p.Commit+":refs/heads/"+p.Branch)
	return err
}

func (r Repo) remote() string {
	return strings.TrimSuffix(r.server.Git, "/") + "/" + r.name + ".git"
}
