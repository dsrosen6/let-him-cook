package github

import (
	"cmp"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
	"golang.org/x/sys/unix"
)

// homepage is what GitHub asks for on the page of a new App.
const homepage = "https://github.com/dsrosen6/let-him-cook"

// spare is how much longer a token has to be good for when something starts with it,
// such as a push.
const spare = 15 * time.Minute

// waits are those before each new try with a new token. GitHub can refuse one for some
// seconds after it made it.
var waits = []time.Duration{0, time.Second, 2 * time.Second, 3 * time.Second}

// NotReady is an error that a person ends on GitHub alone. The key of the App is fine.
type NotReady struct{ text string }

func (e NotReady) Error() string { return e.text }

// permission is one that the runner needs to write with.
type permission struct {
	name string // on GitHub's pages
	key  string // in its API, and in a link
}

// permissions are all that the runner uses. GitHub adds one to read what is public about
// a repo to each App. Workflows is needed only where a person lifted that limit.
func permissions(workflows bool) []permission {
	all := []permission{{"Contents", "contents"}, {"Issues", "issues"}, {"Pull requests", "pull_requests"}}
	if workflows {
		all = append(all, permission{"Workflows", "workflows"})
	}
	return all
}

const metadata = "metadata"

func names(all []permission) string {
	var names []string
	for _, p := range all {
		names = append(names, p.name)
	}
	return strings.Join(names, ", ")
}

// Needs names the permissions with which the runner writes.
func Needs(workflows bool) string { return names(permissions(workflows)) }

// App is the GitHub App as which the runner works. Its key makes tokens for every repo
// that it is installed on, so the key stays in the maintainer's file and in this process.
type App struct {
	ClientID string `json:"client_id"`
	Key      string `json:"private_key"` // as GitHub's file has it
}

// Problem says why this can't be an App, or nothing. No part of the key is in it.
func (a App) Problem() string {
	if rest, ok := strings.CutPrefix(a.ClientID, "Iv"); !ok || rest == "" || strings.ContainsAny(rest, " \t/:") {
		return "that isn't the Client ID of a GitHub App, which starts with Iv"
	}
	if _, err := a.key(); err != nil {
		return err.Error()
	}
	return ""
}

func (a App) key() (*rsa.PrivateKey, error) {
	const start = "-----BEGIN RSA PRIVATE KEY-----"
	if !strings.HasPrefix(strings.TrimSpace(a.Key), start) {
		return nil, errors.New("that isn't the private key of a GitHub App, which starts with " + start)
	}
	if block, _ := pem.Decode([]byte(a.Key)); block != nil {
		if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
			return key, nil
		}
	}
	return nil, errors.New("that private key is damaged; copy the whole file that GitHub gave you")
}

// signature returns what the App itself signs in with, which GitHub calls a JWT. It is
// good for some minutes, and only to ask about the App and to make tokens.
func (a App) signature(now time.Time) (string, error) {
	key, err := a.key()
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(struct {
		From  int64  `json:"iat"`
		Until int64  `json:"exp"`
		By    string `json:"iss"`
	}{now.Add(-time.Minute).Unix(), now.Add(9 * time.Minute).Unix(), a.ClientID}) // GitHub allows ten, and clocks differ
	if err != nil {
		return "", err
	}
	text := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + base64.RawURLEncoding.EncodeToString(claims)
	sum := sha256.Sum256([]byte(text))
	signed, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("the GitHub App's private key can't sign; enter it again with: cook app")
	}
	return text + "." + base64.RawURLEncoding.EncodeToString(signed), nil
}

// NewAppLink returns the address of GitHub's page for a new App, with everything filled in.
func (s Server) NewAppLink(repo string, workflows bool) string {
	owner, _, _ := strings.Cut(repo, "/")
	const longest = 34 // that GitHub accepts
	name := "let-him-cook-" + owner
	fields := url.Values{
		"name":           {strings.TrimRight(name[:min(len(name), longest)], "-")},
		"description":    {"Builds ready issues with cook: pushes branches, opens pull requests and writes on issues."},
		"url":            {homepage},
		"public":         {"false"},
		"webhook_active": {"false"},
		metadata:         {"read"},
	}
	for _, p := range permissions(workflows) {
		fields.Set(p.key, "write")
	}
	return s.Git + "/settings/apps/new?" + fields.Encode()
}

// owner is the account that an App belongs to. An enterprise has no login.
type owner struct {
	Login string `json:"login"`
	Type  string `json:"type"`
}

// appAnswer is what GitHub says about an App.
type appAnswer struct {
	Slug  string `json:"slug"` // its name in addresses, and that of its bot
	Owner owner  `json:"owner"`
}

// asApp makes a request with the signature of the App.
func (s Server) asApp(ctx context.Context, app App, now time.Time, method, path string, body []byte, got any) error {
	signature, err := app.signature(now)
	if err != nil {
		return err
	}
	answer, err := ask(ctx, signature, method, s.API+path, body)
	// With the ID of no App, it finds nothing at the App's own address.
	if answered(err, http.StatusUnauthorized) || path == "/app" && answered(err, http.StatusNotFound) {
		return refused(fmt.Errorf("%w; GitHub doesn't accept the Client ID with this private key. If this server's clock is right, "+
			"the key was deleted or belongs to another App, so enter both again with: cook app", err))
	}
	if err != nil {
		return err
	}
	if json.Unmarshal(answer, got) != nil {
		return errors.New("GitHub's answer about the App can't be read") // the answer can hold a token
	}
	return nil
}

func (s Server) about(ctx context.Context, app App, now time.Time) (appAnswer, error) {
	var got appAnswer
	err := s.asApp(ctx, app, now, http.MethodGet, "/app", nil, &got)
	if err == nil && got.Slug == "" {
		err = errors.New("GitHub's answer doesn't name the App")
	}
	return got, err
}

// CheckApp returns an error unless GitHub knows the App by its key.
func (s Server) CheckApp(ctx context.Context, app App, now time.Time) error {
	_, err := s.about(ctx, app, now)
	return err
}

// signIn is a token of the App for one repo. GitHub ends it after an hour.
type signIn struct {
	token string
	ends  time.Time
	bot   string   // the name of the App's account, as GraphQL has it
	more  []string // permissions that the App has and the runner never uses
	lacks error    // says which permissions a person still has to give the App
}

// installation is what GitHub says about the App's place on a repo.
type installation struct {
	ID          int64             `json:"id"`
	Slug        string            `json:"app_slug"`
	Address     string            `json:"html_url"`
	Permissions map[string]string `json:"permissions"`
	SuspendedAt *time.Time        `json:"suspended_at"`
}

// lacks says which permissions a person still has to give the App, or nothing.
func (i installation) lacks(workflows bool) error {
	needed := permissions(workflows)
	missing := slices.DeleteFunc(slices.Clone(needed), func(p permission) bool { return i.Permissions[p.key] == "write" })
	if len(missing) == 0 {
		return nil
	}
	return refused(NotReady{fmt.Sprintf("the GitHub App %s has no write access to: %s\nThe runner needs write access to: %s\n"+
		"Change that in the App's settings, under \"Permissions & events\". "+
		"GitHub then asks whoever installed the App to accept the change, at %s",
		i.Slug, names(missing), names(needed), i.Address)})
}

func (s Server) installation(ctx context.Context, app App, repo string, now time.Time) (installation, error) {
	var found installation
	err := s.asApp(ctx, app, now, http.MethodGet, "/repos/"+repo+"/installation", nil, &found)
	switch {
	case answered(err, http.StatusNotFound):
		return installation{}, s.notInstalled(ctx, app, repo, now)
	case err != nil:
		return installation{}, err
	case found.Slug == "":
		return installation{}, errors.New("GitHub's answer doesn't name the App")
	case found.SuspendedAt != nil:
		return installation{}, refused(NotReady{fmt.Sprintf("the GitHub App %s is suspended for %s; end that at %s", found.Slug, repo, found.Address)})
	}
	return found, nil
}

// signIn makes a token that is good only for the repo and for what the runner does. It
// makes one also when the App lacks a permission, which is then in lacks.
func (s Server) signIn(ctx context.Context, app App, repo string, workflows bool, now time.Time) (signIn, error) {
	found, err := s.installation(ctx, app, repo, now)
	if err != nil {
		return signIn{}, err
	}
	wanted := map[string]string{metadata: "read"}
	for _, p := range permissions(workflows) {
		if found.Permissions[p.key] == "write" {
			wanted[p.key] = "write"
		}
	}
	_, name, _ := strings.Cut(repo, "/")
	body, err := json.Marshal(map[string]any{"repositories": []string{name}, "permissions": wanted})
	if err != nil {
		return signIn{}, err
	}
	var made struct {
		Token string    `json:"token"`
		Ends  time.Time `json:"expires_at"`
	}
	if err := s.asApp(ctx, app, now, http.MethodPost, fmt.Sprintf("/app/installations/%d/access_tokens", found.ID), body, &made); err != nil {
		err = fmt.Errorf("making a token for %s: %w", repo, err)
		if answered(err, http.StatusUnprocessableEntity) { // a permission or the repo was taken away just now
			err = refused(fmt.Errorf("%w; cook install says what the App lacks, unless the repo has another name now", err))
		}
		return signIn{}, err
	}
	if made.Token == "" || strings.ContainsAny(made.Token, "\r\n") {
		return signIn{}, errors.New("GitHub's answer holds no token")
	}
	// One for another repo's lifted limit isn't too much.
	known := permissions(true)
	var more []string
	for _, key := range slices.Sorted(maps.Keys(found.Permissions)) {
		if key != metadata && !slices.ContainsFunc(known, func(p permission) bool { return p.key == key }) {
			more = append(more, strings.ReplaceAll(key, "_", " "))
		}
	}
	return signIn{made.Token, made.Ends, botName(found.Slug), more, found.lacks(workflows)}, nil
}

// botName is the name of a bot without the ending that only some answers of GitHub have.
func botName(login string) string { return strings.TrimSuffix(login, "[bot]") }

// notInstalled says what a person has to do so that the App can work on the repo.
func (s Server) notInstalled(ctx context.Context, app App, repo string, now time.Time) error {
	about, err := s.about(ctx, app, now)
	if err != nil {
		return err
	}
	name, _, _ := strings.Cut(repo, "/")
	text := fmt.Sprintf("the GitHub App %s isn't installed on %s, or that repo doesn't exist; install it for that repo at %s/apps/%s/installations/new",
		about.Slug, repo, s.Git, about.Slug)
	if !strings.EqualFold(about.Owner.Login, name) {
		text += fmt.Sprintf("\nThe App belongs to %s and the repo to %s. So first make the App public, in its settings under \"Advanced\". "+
			"If %s is an organization, one of its owners or an admin of the repo has to install the App. "+
			"The owners can turn that off for admins. Whoever can't install it can ask for it on that page.",
			cmp.Or(about.Owner.Login, "an enterprise"), name, name)
	}
	return refused(NotReady{text})
}

// CheckInstalled returns an error that says what a person has to do before the App can
// work on the repo. Otherwise it returns the App's name and the permissions that it has
// and the runner never uses. It changes nothing on GitHub.
func (s Server) CheckInstalled(ctx context.Context, app App, repo string, workflows bool, now time.Time) (name string, more []string, err error) {
	got, err := s.signIn(ctx, app, repo, workflows, now)
	return got.bot, got.more, cmp.Or(err, got.lacks)
}

// signIns holds the tokens that are good now. They are nowhere but in this process.
type signIns struct {
	appFile string // read for each new token, so an App that a person replaces counts soon
	now     func() time.Time

	mu   sync.Mutex
	have map[bool]signIn // the one with the permission Workflows, and the one without
}

func (r Repo) app() (App, error) {
	text, err := os.ReadFile(r.signIns.appFile)
	if errors.Is(err, fs.ErrNotExist) {
		return App{}, refused(errors.New("this server has no GitHub App yet; enter one with: cook app"))
	}
	if err != nil {
		return App{}, fmt.Errorf("reading the GitHub App: %w", err)
	}
	var app App
	if json.Unmarshal(text, &app) != nil { // whose error can quote the key
		return App{}, refused(fmt.Errorf("%s is damaged; enter the GitHub App again with: cook app", r.signIns.appFile))
	}
	return app, nil
}

// signIn returns a token that is good for a while, and an error when the App lacks a
// permission.
func (r Repo) signIn(ctx context.Context, workflows bool) (signIn, error) {
	in, err := r.kept(ctx, workflows)
	if err == nil && in.lacks != nil && !r.reports {
		return signIn{}, in.lacks
	}
	return in, err
}

// kept returns a token that is good for a while, and makes one if there is none.
func (r Repo) kept(ctx context.Context, workflows bool) (signIn, error) {
	s := r.signIns
	s.mu.Lock()
	defer s.mu.Unlock()
	in, ok := s.have[workflows]
	if !ok || !s.now().Add(spare).Before(in.ends) {
		app, err := r.app()
		if err != nil {
			return signIn{}, err
		}
		if in, err = r.server.signIn(ctx, app, r.name, workflows, s.now()); err != nil {
			return signIn{}, fmt.Errorf("signing in to GitHub: %w", err)
		}
		s.have[workflows] = in
	}
	return in, nil
}

// signedIn has do work with a token, and once more with a new one if GitHub refuses it.
// GitHub does nothing for a refused token, so what do does can be done again.
func (r Repo) signedIn(ctx context.Context, workflows bool, do func(token string) error) error {
	in, err := r.signIn(ctx, workflows)
	if err != nil {
		return err
	}
	err = do(in.token)
	for i, wait := range waits {
		if !answered(err, http.StatusUnauthorized) && (err == nil || !strings.Contains(err.Error(), "Authentication failed")) { // which git says
			break
		}
		if i == 0 {
			r.forget()
			if in, err = r.signIn(ctx, workflows); err != nil {
				return err
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		err = do(in.token)
	}
	return err
}

// forget drops the tokens after GitHub refused one before its time.
func (s *signIns) forget() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.have)
}

// bot returns the name of the runner's account.
func (r Repo) bot(ctx context.Context) (string, error) {
	in, err := r.signIn(ctx, false)
	return in.bot, err
}

// Authors returns the App's bot and the person that the App belongs to, with the
// addresses that GitHub gives them for commits. Those show no real one.
func (r Repo) Authors(ctx context.Context) (run.Authors, error) {
	app, err := r.app()
	if err != nil {
		return run.Authors{}, err
	}
	about, err := r.server.about(ctx, app, r.signIns.now())
	if err != nil {
		return run.Authors{}, err
	}
	var authors run.Authors
	if authors.Bot, err = r.author(ctx, botName(about.Slug)+"[bot]"); err != nil {
		return run.Authors{}, err
	}
	if about.Owner.Type == "User" {
		authors.Maintainer, err = r.author(ctx, about.Owner.Login)
	}
	return authors, err
}

func (r Repo) author(ctx context.Context, login string) (workspace.Author, error) {
	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
		Name  string `json:"name"` // null for a bot, and for whoever gave none
	}
	if err := r.request(ctx, http.MethodGet, r.server.API+"/users/"+url.PathEscape(login), nil, &user); err != nil {
		return workspace.Author{}, fmt.Errorf("looking up the account %s: %w", login, err)
	}
	return workspace.Author{
		Name:  cmp.Or(user.Name, user.Login),
		Email: fmt.Sprintf("%d+%s@users.noreply.github.com", user.ID, user.Login),
	}, nil
}

// git runs git in the runner's clone, signed in as the App and with no other login of
// the maintainer. Git reads the token from memory that only its processes share, so it
// is in no file, no list of processes and no error.
func (r Repo) git(ctx context.Context, clone string, workflows bool, args ...string) (said string, err error) {
	err = r.signedIn(ctx, workflows, func(token string) (err error) {
		said, err = gitWith(ctx, token, clone, args...)
		return err
	})
	return said, err
}

func gitWith(ctx context.Context, token, clone string, args ...string) (string, error) {
	secret, err := inMemory(token + "\n")
	if err != nil {
		return "", fmt.Errorf("handing git its login: %w", err)
	}
	defer secret.Close()
	// Opened again each time, because git can ask more than once.
	const helper = `!signin() { read -r token </proc/self/fd/3; echo username=x-access-token; echo "password=$token"; }; signin`
	env := []string{
		"LC_ALL=C",          // signedIn reads what it says
		"HOME=/nonexistent", // git would sign in with ~/.netrc before it asks for anything
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=" + helper,
		// From git 2.46 on, it signs in also where a public repo doesn't ask for it.
		"GIT_CONFIG_KEY_1=http.proactiveAuth", "GIT_CONFIG_VALUE_1=basic",
	}
	return workspace.GitWith(ctx, clone, env, secret, args...)
}

// inMemory returns a file that is on no disk.
func inMemory(text string) (*os.File, error) {
	// Some servers allow only one that can't be run as a program. Old kernels don't know that.
	fd, err := unix.MemfdCreate("sign-in", unix.MFD_CLOEXEC|unix.MFD_NOEXEC_SEAL)
	if errors.Is(err, unix.EINVAL) {
		fd, err = unix.MemfdCreate("sign-in", unix.MFD_CLOEXEC)
	}
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "sign-in")
	if _, err := file.WriteString(text); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}
