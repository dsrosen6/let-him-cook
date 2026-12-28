package github

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/run"
	"golang.org/x/net/html"
)

// maxImage is the largest image that GitHub accepts in an issue.
const maxImage = 10 << 20

// issueQuery reads an issue and one page of its comments. Only GraphQL says who
// edited a text. The rendered HTML holds the only address at which an image of a
// private repo can be fetched, and says which issues a text mentions.
const issueQuery = `
fragment account on Actor { __typename login }
fragment text on Comment {
	body bodyHTML
	author { ...account }
	editor { ...account }
	lastEditedAt
}
fragment edits on UserContentEditConnection { totalCount nodes { editor { ...account } } }
query($owner: String!, $name: String!, $number: Int!, $after: String) {
	viewer { login }
	repository(owner: $owner, name: $name) {
		issue(number: $number) {
			title
			...text
			userContentEdits(first: 100) { ...edits }
			timelineItems(itemTypes: [RENAMED_TITLE_EVENT], first: 100) {
				totalCount
				nodes { ... on RenamedTitleEvent { actor { ...account } } }
			}
			parent { number repository { nameWithOwner } }
			comments(first: 50, after: $after) {
				pageInfo { hasNextPage endCursor }
				nodes { ...text userContentEdits(first: 100) { ...edits } }
			}
		}
	}
}`

// account is null for one that was deleted.
type account struct {
	Type  string `json:"__typename"`
	Login string `json:"login"`
}

type text struct {
	Body         string     `json:"body"`
	HTML         string     `json:"bodyHTML"`
	Author       *account   `json:"author"`
	Editor       *account   `json:"editor"` // the last one
	LastEditedAt *time.Time `json:"lastEditedAt"`
	Edits        struct {
		Total int `json:"totalCount"`
		Nodes []struct {
			Editor *account `json:"editor"`
		} `json:"nodes"`
	} `json:"userContentEdits"`
}

type issue struct {
	Title string `json:"title"`
	text  `json:",inline"`
	// Renames are the changes of the title.
	Renames struct {
		Total int `json:"totalCount"`
		Nodes []struct {
			Actor *account `json:"actor"`
		} `json:"nodes"`
	} `json:"timelineItems"`
	Parent *struct {
		Number     int `json:"number"`
		Repository struct {
			Name string `json:"nameWithOwner"`
		} `json:"repository"`
	} `json:"parent"`
	Comments struct {
		Page struct {
			More bool   `json:"hasNextPage"`
			End  string `json:"endCursor"`
		} `json:"pageInfo"`
		Nodes []text `json:"nodes"`
	} `json:"comments"`
}

// Issue returns an issue as it is now, also one of another repo, with all its
// comments.
func (r Repo) Issue(ctx context.Context, ref run.Ref) (run.Issue, error) {
	owner, name, _ := strings.Cut(ref.Repo, "/")
	variables := map[string]any{"owner": owner, "name": name, "number": ref.Number, "after": nil}
	var got run.Issue
	for first := true; ; first = false {
		var page struct {
			Viewer     account `json:"viewer"`
			Repository struct {
				Issue *issue `json:"issue"`
			} `json:"repository"`
		}
		if err := r.query(ctx, issueQuery, variables, &page); err != nil {
			return run.Issue{}, err
		}
		found := page.Repository.Issue
		if found == nil {
			return run.Issue{}, errors.New("GitHub's answer holds no issue")
		}
		if first {
			got = run.Issue{Ref: ref, Title: found.Title, Body: r.text(found.text, ref.Repo, page.Viewer.Login)}
			for _, rename := range found.Renames.Nodes {
				got.Body.Editors = append(got.Body.Editors, person(rename.Actor, page.Viewer.Login))
			}
			if found.Renames.Total > len(found.Renames.Nodes) {
				got.Body.Editors = append(got.Body.Editors, run.Account{})
			}
			if p := found.Parent; p != nil {
				got.Parent = &run.Ref{Repo: p.Repository.Name, Number: p.Number}
			}
		}
		for _, comment := range found.Comments.Nodes {
			got.Comments = append(got.Comments, r.text(comment, ref.Repo, page.Viewer.Login))
		}
		if !found.Comments.Page.More {
			return got, nil
		}
		variables["after"] = found.Comments.Page.End
	}
}

// text returns a text of an issue in repo. An editor that GitHub doesn't name is
// an account that nothing is known of.
func (r Repo) text(t text, repo, viewer string) run.Text {
	got := run.Text{Body: t.Body, Author: person(t.Author, viewer)}
	for _, edit := range t.Edits.Nodes {
		got.Editors = append(got.Editors, person(edit.Editor, viewer))
	}
	if t.Edits.Total > len(t.Edits.Nodes) {
		got.Editors = append(got.Editors, run.Account{})
	}
	if t.LastEditedAt != nil {
		got.Editors = append(got.Editors, person(t.Editor, viewer))
	}
	got.Mentions, got.Images = r.links(t.HTML, repo)
	return got
}

func person(a *account, viewer string) run.Account {
	if a == nil {
		return run.Account{}
	}
	return run.Account{Name: a.Login, Person: a.Type == "User", Own: a.Type == "User" && a.Login == viewer}
}

// links returns the issues that a rendered text mentions, and the images in it
// that are attached or committed to its own repo.
func (r Repo) links(rendered, repo string) (mentions []run.Ref, images []run.Image) {
	tokens := html.NewTokenizer(strings.NewReader(rendered))
	for {
		switch tokens.Next() {
		case html.ErrorToken: // the end
			return mentions, images
		case html.StartTagToken, html.SelfClosingTagToken:
		default:
			continue
		}
		token := tokens.Token()
		attribute := func(name string) string {
			i := slices.IndexFunc(token.Attr, func(a html.Attribute) bool { return a.Key == name })
			if i < 0 {
				return ""
			}
			return token.Attr[i].Val
		}
		switch token.Data {
		case "a":
			if ref, ok := r.server.ref(attribute("href")); ok {
				mentions = append(mentions, ref)
			}
		case "img":
			if image, ok := r.server.image(attribute("src"), repo); ok {
				images = append(images, image)
			}
		}
	}
}

var issuePath = regexp.MustCompile(`^/([\w.-]+/[\w.-]+)/issues/(\d+)(?:[?#].*)?$`)

// ref reads the address of an issue. That of a pull request says "pull".
func (s Server) ref(address string) (run.Ref, bool) {
	rest, ok := strings.CutPrefix(address, s.Git)
	parts := issuePath.FindStringSubmatch(rest)
	if !ok || parts == nil {
		return run.Ref{}, false
	}
	number, err := strconv.Atoi(parts[2])
	return run.Ref{Repo: parts[1], Number: number}, err == nil
}

// signed is the name of a file at the address that GitHub signs for some minutes.
// It ends in the id that the address in the issue's text has.
var signed = regexp.MustCompile(`^\d+-([0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12})\.\w+$`)

// image says where to fetch an image, if it is attached or in the repo. One from
// anywhere else stays a link.
func (s Server) image(source, repo string) (run.Image, bool) {
	u, err := url.Parse(source)
	if err != nil {
		return run.Image{}, false
	}
	whole := *u
	u.RawQuery, u.Fragment = "", ""
	link := u.String()
	if slices.ContainsFunc(s.Attachments, func(start string) bool { return strings.HasPrefix(link, start) }) {
		if id := signed.FindStringSubmatch(path.Base(u.Path)); id != nil {
			link = s.Git + "/user-attachments/assets/" + id[1]
		}
		return run.Image{Link: link, Address: whole.String()}, true
	}
	for _, start := range []string{s.Git + "/" + repo + "/blob/", s.Git + "/" + repo + "/raw/", s.Raw + "/" + repo + "/"} {
		if rest, ok := strings.CutPrefix(link, start); ok {
			return s.committed(link, repo, rest)
		}
	}
	return run.Image{}, false
}

// committed returns an image in the repo by what follows the repo in its address.
// A branch with a slash in its short name is taken for a folder, and not found.
func (s Server) committed(link, repo, rest string) (run.Image, bool) {
	full := ""
	for _, kind := range []string{"refs/heads/", "refs/tags/"} {
		if after, ok := strings.CutPrefix(rest, kind); ok {
			full, rest = kind, after
		}
	}
	version, file, ok := strings.Cut(rest, "/")
	version, err := url.PathUnescape(version)
	if !ok || err != nil || slices.Contains(strings.Split(file, "/"), "..") {
		return run.Image{}, false
	}
	return run.Image{
		Link:    link,
		Address: s.API + "/repos/" + repo + "/contents/" + file + "?ref=" + url.QueryEscape(full+version),
	}, true
}

// Image fetches an image that Issue found.
func (r Repo) Image(ctx context.Context, image run.Image) ([]byte, error) {
	if err := r.check.Texts(image.Address); err != nil {
		return nil, err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, image.Address, nil)
	if err != nil {
		return nil, err
	}
	// GitHub's API sends the file itself only when it is asked for. Only the API
	// gets the token: the other addresses are signed or public.
	if strings.HasPrefix(image.Address, r.server.API+"/") {
		token, err := r.token()
		if err != nil {
			return nil, err
		}
		request.Header.Set("Authorization", "Bearer "+token)
	}
	request.Header.Set("Accept", "application/vnd.github.raw+json")
	request.Header.Set("User-Agent", "let-him-cook")
	response, err := client.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub answered %s", response.Status)
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, maxImage+1))
	if err != nil {
		return nil, err
	}
	if len(content) > maxImage {
		return nil, fmt.Errorf("it is larger than %d MiB", maxImage>>20)
	}
	return content, nil
}

// CanWrite says whether an account can push to the repo.
func (r Repo) CanWrite(ctx context.Context, account string) (bool, error) {
	var access struct {
		// GitHub counts "maintain" as write here, and "triage" as read.
		Permission string `json:"permission"`
	}
	err := r.call(ctx, http.MethodGet, "/collaborators/"+url.PathEscape(account)+"/permission", nil, &access)
	if refused, ok := errors.AsType[*refusal](err); ok && refused.status == http.StatusNotFound {
		return false, nil // the account is gone
	}
	return access.Permission == "admin" || access.Permission == "write", err
}

// query asks GitHub's GraphQL API. Nothing in this program changes anything
// through it. An answer that lacks a part is an error, because the part could be
// who edited a text.
func (r Repo) query(ctx context.Context, query string, variables map[string]any, got any) error {
	send := map[string]any{"query": query, "variables": variables}
	var answer struct {
		Data   jsontext.Value `json:"data"`
		Errors []struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := r.request(ctx, http.MethodPost, r.server.API+"/graphql", send, &answer); err != nil {
		return err
	}
	for _, e := range answer.Errors {
		err := fmt.Errorf("GitHub answered: %s", job.Printable(e.Message))
		if e.Type == "NOT_FOUND" || e.Type == "FORBIDDEN" {
			err = fmt.Errorf("%w: %w", run.ErrNoAccess, err)
		}
		return err
	}
	return json.Unmarshal(answer.Data, got)
}
