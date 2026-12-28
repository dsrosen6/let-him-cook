package github

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/dsrosen6/let-him-cook/workspace"
)

// permissions are what the runner needs. An empty request shows whether a token has
// one: GitHub looks at the permission first, and then refuses the request because
// everything is missing from it. So it never changes anything.
var permissions = []struct {
	name, parameter string // on GitHub's page, and in a link to it
	method, path    string
	lifted          bool // needed only with a lifted limit
}{
	{"Contents", "contents", http.MethodPost, "/git/refs", false},
	{"Issues", "issues", http.MethodPost, "/issues", false},
	{"Pull requests", "pull_requests", http.MethodPost, "/pulls", false},
	{"Workflows", "workflows", http.MethodPut, "/contents/.github/workflows/let-him-cook.yml", true},
}

// TokenLink returns the address of GitHub's page for a new token, with everything
// filled in except the repo, for which there is no parameter.
func (s Server) TokenLink(repo string, workflows bool) string {
	owner, name, _ := strings.Cut(repo, "/")
	const longest = 40 // that GitHub accepts
	title := "let-him-cook " + name
	fields := url.Values{
		"name":        {title[:min(len(title), longest)]},
		"description": {"Lets cook push branches, open pull requests and write on issues in " + repo + "."},
		"target_name": {owner},
		"expires_in":  {"none"},
	}
	for _, p := range permissions {
		if workflows || !p.lifted {
			fields.Set(p.parameter, "write")
		}
	}
	return s.Git + "/settings/personal-access-tokens/new?" + fields.Encode()
}

// CheckToken returns an error that says what a token lacks for the repo. It changes
// nothing on GitHub.
func (s Server) CheckToken(ctx context.Context, repo, token string, workflows bool) error {
	_, err := ask(ctx, token, http.MethodGet, s.API+"/repos/"+repo, nil)
	if no, ok := errors.AsType[*refusal](err); ok {
		switch no.status {
		case http.StatusUnauthorized:
			return refused(errors.New("GitHub doesn't accept this token; copy the whole token, or make a new one"))
		case http.StatusNotFound:
			return refused(fmt.Errorf("this token can't reach %s; make one with that repo chosen under \"Only select repositories\"", repo))
		}
	}
	if err != nil {
		return err
	}

	var needed, missing []string
	for _, p := range permissions {
		if p.lifted && !workflows {
			continue
		}
		needed = append(needed, p.name)
		_, err := ask(ctx, token, p.method, s.API+"/repos/"+repo+p.path, []byte("{}"))
		no, ok := errors.AsType[*refusal](err)
		switch {
		case ok && no.status == http.StatusUnprocessableEntity:
		case ok && (no.status == http.StatusNotFound || no.lacksPermission()):
			missing = append(missing, p.name)
		default:
			return fmt.Errorf("asking GitHub about the permission %s: %w", p.name,
				cmp.Or(err, errors.New("GitHub accepted a request that it should refuse")))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	hint := ""
	if len(missing) == len(needed) {
		hint = ", and that it is for " + repo
	}
	return refused(fmt.Errorf("this token has no write access to: %s\nThe runner needs write access to: %s\n"+
		"Check that the token has it%s, at %s/settings/personal-access-tokens",
		strings.Join(missing, ", "), strings.Join(needed, ", "), hint, s.Git))
}

func (r Repo) token() (string, error) {
	text, err := os.ReadFile(r.tokenFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", refused(fmt.Errorf("there is no GitHub token for %s; enter one with: cook token github", r.name))
	}
	if err != nil {
		return "", fmt.Errorf("reading the GitHub token: %w", err)
	}
	return strings.TrimSpace(string(text)), nil
}

// git runs git in the runner's clone, signed in with the token and with no other
// login of the maintainer. Git gets the token from the file by itself, so it is in
// no list of processes and in no error.
func (r Repo) git(ctx context.Context, clone string, args ...string) (string, error) {
	if _, err := r.token(); err != nil {
		return "", err
	}
	file := "'" + strings.ReplaceAll(r.tokenFile, "'", `'\''`) + "'"
	helper := "!signin() { read -r token <" + file + `; echo username=x-access-token; echo "password=$token"; }; signin`
	env := []string{
		"HOME=/nonexistent", // git would sign in with ~/.netrc before it asks for anything
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=" + helper,
		// From git 2.46 on, it signs in also where a public repo doesn't ask for it.
		"GIT_CONFIG_KEY_1=http.proactiveAuth", "GIT_CONFIG_VALUE_1=basic",
	}
	return workspace.GitWith(ctx, clone, env, args...)
}
