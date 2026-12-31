package e2e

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
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/github"
	"github.com/dsrosen6/let-him-cook/internal/token"
)

// This file is the part of the fake GitHub that knows the App as which the runner works.
// Its answers have the shape of GitHub's documentation on 2026-12-28.

const (
	clientID = "Iv23limadeup"
	// bot is the account of the App, by the name that these tests give it.
	bot = "cook-of-maintainer[bot]"
)

// newKey makes a private key as GitHub hands it out.
func newKey() (*rsa.PrivateKey, string) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
}

type appKey struct {
	key  *rsa.PrivateKey
	text string
}

// appsKey is the one that the fake GitHub knows.
var appsKey = sync.OnceValue(func() appKey {
	key, text := newKey()
	return appKey{key, text}
})

// inKey is a line from the middle of the private key, which must show up nowhere.
func inKey() string { return strings.Split(appsKey().text, "\n")[5] }

// fakeApp is the App on the fake GitHub, with its installation on the account owner.
type fakeApp struct {
	owner       map[string]string // the account that it belongs to
	missing     bool              // it isn't installed on the repo
	suspended   bool
	permissions map[string]string
	now         func() time.Time
	life        time.Duration // of a token, an hour as on GitHub unless it says otherwise
	tokens      map[string]fakeSignIn
	late        int             // how often GitHub refuses each new token first
	revoked     map[string]bool // tokens that ended before their time
}

type fakeSignIn struct {
	late        *int
	ends        time.Time
	permissions map[string]string
}

func newFakeApp() fakeApp {
	return fakeApp{
		owner:       map[string]string{"login": "maintainer", "type": "User"},
		permissions: map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "metadata": "read"},
		now:         time.Now,
		life:        time.Hour,
		tokens:      map[string]fakeSignIn{},
	}
}

// changeApp changes the App on GitHub.
func (g *fakeGitHub) changeApp(f func(app *fakeApp)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(&g.app)
}

// workflowsToo is the change that a person makes for the lifted limit.
func workflowsToo(app *fakeApp) { app.permissions["workflows"] = "write" }

// signIns returns every token that the App got.
func (g *fakeGitHub) signIns() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Collect(maps.Keys(g.app.tokens))
}

// revokeSignIns ends every token before its time.
func (g *fakeGitHub) revokeSignIns() {
	g.changeApp(func(app *fakeApp) {
		app.revoked = map[string]bool{}
		for token := range app.tokens {
			app.revoked[token] = true
		}
	})
}

// newSignIn makes a token, as long as GitHub's newer ones. The caller has the lock.
func (g *fakeGitHub) newSignIn(permissions map[string]string) (string, fakeSignIn) {
	made := fakeSignIn{new(g.app.late), g.app.now().Add(g.app.life).UTC(), permissions}
	text := "ghs_4711_" + rand.Text() + "." + strings.Repeat(rand.Text(), 15) + "-_"
	g.app.tokens[text] = made
	return text, made
}

// asApp returns GitHub's answer to the signature of an App: 200 when it is as GitHub wants
// it, 404 when there is no App with that Client ID, and 401 otherwise.
func (g *fakeGitHub) asApp(r *http.Request) int {
	signed, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(signed, ".")
	if !ok || len(parts) != 3 {
		return http.StatusUnauthorized
	}
	var head struct {
		Algorithm string `json:"alg"`
	}
	var claims struct {
		From  int64  `json:"iat"`
		Until int64  `json:"exp"`
		By    string `json:"iss"`
	}
	for i, into := range []any{&head, &claims} {
		text, err := base64.RawURLEncoding.DecodeString(parts[i])
		if err != nil || json.Unmarshal(text, into) != nil {
			return http.StatusUnauthorized
		}
	}
	if claims.By != clientID {
		return http.StatusNotFound
	}
	signature, err := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	now := g.app.now().Unix()
	if err != nil || rsa.VerifyPKCS1v15(&appsKey().key.PublicKey, crypto.SHA256, sum[:], signature) != nil ||
		head.Algorithm != "RS256" || claims.From > now || claims.Until <= now || claims.Until > now+600 {
		return http.StatusUnauthorized
	}
	return http.StatusOK
}

// signedIn lets only requests with a token of the App through, as for a private repo, and
// what is about the App only with its signature. The addresses that GitHub signs are at
// another company, which must never get a login.
func (g *fakeGitHub) signedIn(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		slow := g.slow
		g.mu.Unlock()
		if slow != nil {
			select {
			case <-slow:
			case <-time.After(20 * time.Second):
			}
		}
		r.URL.Path = strings.Replace(r.URL.Path, "/Owner/Repo", "/owner/repo", 1) // GitHub ignores case
		login := r.Header.Get("Authorization")
		if _, password, _ := r.BasicAuth(); g.person != nil && (password == personsToken || login == "Bearer "+personsToken) {
			g.person.ServeHTTP(w, r)
			return
		}
		g.mu.Lock()
		var accepted bool
		status := http.StatusUnauthorized
		switch path := r.URL.Path; {
		case strings.HasPrefix(path, "/signed/"), strings.Contains(path, "/dsrosen6/let-him-cook/releases"):
			if accepted = true; login != "" {
				g.forbidden = append(g.forbidden, "a login at a signed address")
			}
		case path == "/api/app", strings.HasPrefix(path, "/api/app/"), strings.HasSuffix(path, "/installation"):
			status = g.asApp(r)
			accepted = status == http.StatusOK
		default:
			user, password, basic := r.BasicAuth()
			if basic {
				login = user
			} else {
				password = strings.TrimPrefix(login, "Bearer ")
			}
			has, known := g.app.tokens[password]
			accepted = known && g.app.now().Before(has.ends) && !g.app.revoked[password]
			if accepted && *has.late > 0 {
				*has.late--
				accepted = false
			}
		}
		if !accepted {
			g.refusals = append(g.refusals, login)
		}
		g.mu.Unlock()
		if !accepted {
			w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
			respond(w, status, map[string]string{"message": http.StatusText(status)})
			return
		}
		if permission := needs(r); permission != "" && !g.permits(r, permission) {
			respond(w, http.StatusForbidden, map[string]string{"message": "Resource not accessible by integration"})
			return
		}
		next.ServeHTTP(w, r)
	})
}

// permits says whether the token of a request can change what a permission is for. What
// a person takes away counts at once.
func (g *fakeGitHub) permits(r *http.Request, permission string) bool {
	_, token, basic := r.BasicAuth()
	if !basic {
		token = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.app.tokens[token].permissions[permission] == "write" && g.app.permissions[permission] == "write"
}

// needs returns the permission that a request needs beside that to read, if any.
func needs(r *http.Request) string {
	switch path := r.URL.Path; {
	case strings.HasPrefix(path, "/owner/repo.git/"):
		return "contents"
	case r.Method == http.MethodGet:
		return ""
	case strings.HasPrefix(path, "/api/repos/owner/repo/git/"):
		return "contents"
	case strings.HasPrefix(path, "/api/repos/owner/repo/pulls"):
		return "pull_requests"
	case strings.HasPrefix(path, "/api/repos/owner/repo/issues"), strings.HasPrefix(path, "/api/repos/owner/repo/labels"):
		return "issues"
	}
	return ""
}

func (g *fakeGitHub) handleApp(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/app", func(w http.ResponseWriter, _ *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		respond(w, http.StatusOK, map[string]any{"id": 4711, "slug": strings.TrimSuffix(bot, "[bot]"), "owner": g.app.owner})
	})
	mux.HandleFunc("GET /api/repos/owner/{repo}/installation", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.app.missing || r.PathValue("repo") != "repo" {
			notFound(w)
			return
		}
		found := map[string]any{"id": 99, "app_slug": strings.TrimSuffix(bot, "[bot]"), "html_url": g.url + "/settings/installations/99",
			"permissions": g.app.permissions, "suspended_at": nil}
		if g.app.suspended {
			found["suspended_at"] = "2026-12-27T09:00:00Z"
		}
		respond(w, http.StatusOK, found)
	})
	mux.HandleFunc("POST /api/app/installations/99/access_tokens", func(w http.ResponseWriter, r *http.Request) {
		var asked struct {
			Repositories []string          `json:"repositories"`
			Permissions  map[string]string `json:"permissions"`
		}
		err := json.UnmarshalRead(r.Body, &asked, json.RejectUnknownMembers(true))
		g.mu.Lock()
		defer g.mu.Unlock()
		// A token that is good for more than the runner needs fails the test, and so does
		// one for less, unless the App lacks the rest.
		needed := map[string]string{"metadata": "read"}
		for _, name := range []string{"contents", "issues", "pull_requests", "workflows"} {
			_, too := asked.Permissions[name]
			if g.app.permissions[name] == "write" && (name != "workflows" || too) {
				needed[name] = "write"
			}
		}
		if err != nil || !slices.EqualFunc(asked.Repositories, []string{"repo"}, strings.EqualFold) || !maps.Equal(asked.Permissions, needed) {
			g.forbidden = append(g.forbidden, fmt.Sprintf("a request for a token for %q with %v (%v)", asked.Repositories, asked.Permissions, err))
		}
		for name, level := range asked.Permissions {
			if g.app.permissions[name] != level {
				respond(w, http.StatusUnprocessableEntity, map[string]string{"message": "The permissions requested are not granted to this installation."})
				return
			}
		}
		text, made := g.newSignIn(asked.Permissions)
		respond(w, http.StatusCreated, map[string]any{"token": text, "expires_at": made.ends.Format(time.RFC3339), "permissions": asked.Permissions})
	})
	mux.HandleFunc("GET /api/users/{login}", func(w http.ResponseWriter, r *http.Request) {
		switch r.PathValue("login") {
		case bot:
			respond(w, http.StatusOK, map[string]any{"id": 815, "login": bot, "name": nil, "type": "Bot"})
		case "maintainer":
			respond(w, http.StatusOK, map[string]any{"id": 4711, "login": "maintainer", "name": "The Maintainer", "type": "User"})
		default:
			notFound(w)
		}
	})
}

// newHub starts a fake GitHub that has the time of the made-up server.
func newHub(c clone) *fakeGitHub {
	c.t.Helper()
	g := newGitHub(c.t, c.dir)
	g.changeApp(func(app *fakeApp) { app.now = setClock{filepath.Join(c.madeUpServer.dir, "clock")}.Now })
	return g
}

// appFile is where the App and its key are.
func (c clone) appFile() string { return token.AppPath(c.home()) }

// putApp saves the App that the fake GitHub knows, as cook app does.
func (c clone) putApp() {
	c.t.Helper()
	c.saveApp(github.App{ClientID: clientID, Key: appsKey().text})
}

func (c clone) saveApp(app github.App) {
	c.t.Helper()
	putApp(c.t, c.appFile(), app)
}

func putApp(t *testing.T, path string, app github.App) {
	t.Helper()
	text, err := json.Marshal(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, text, 0o600); err != nil {
		t.Fatal(err)
	}
}
