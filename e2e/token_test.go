package e2e

import (
	"encoding/json/v2"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/github"
)

// installation is a clone on a made-up server that has nothing of cook yet.
type installation struct {
	clone
	hub *fakeGitHub
}

func newInstall(t *testing.T, systemd, unit string) installation {
	t.Helper()
	s := newServer(t, systemd, unit)
	s.link("git", "env", "sh")
	c := cloneOn(s)
	i := installation{c, newHub(c)}
	i.env = append(i.env, "STANDIN_GITHUB="+i.hub.url)
	return i
}

func (i installation) command(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(i.t.Context(), filepath.Join(i.madeUpServer.dir, "bin", "cook"), args...)
	cmd.Dir, cmd.Env = i.dir, i.env
	return cmd
}

// answers types the answer to cook install's question, and the App and the Claude token
// where they are asked for.
func answers(yes string, app github.App, forClaude string) func(said string) string {
	return func(said string) string {
		switch {
		case strings.HasSuffix(said, "Run them? [y/N] "):
			return yes
		case strings.HasSuffix(said, "Client ID: "):
			return "  " + app.ClientID + " \n"
		case strings.HasSuffix(said, "with the private key. It isn't shown: "):
			return app.Key
		case strings.HasSuffix(said, "Paste it here. It isn't shown: "):
			return forClaude
		}
		return ""
	}
}

// install runs cook install in a terminal, with an App and a token that work.
func (i installation) install(yes string) (string, error) {
	i.t.Helper()
	return converse(i.t, i.command("install"), answers(yes, github.App{ClientID: clientID, Key: appsKey().text}, madeUpToken+"\n"))
}

// enterApp runs cook app in a terminal.
func (i installation) enterApp(app github.App) (string, error) {
	i.t.Helper()
	return converse(i.t, i.command("app"), answers("", app, ""))
}

// enterClaude runs cook token claude in a terminal.
func (i installation) enterClaude(typed string) (string, error) {
	i.t.Helper()
	return converse(i.t, i.command("token", "claude"), answers("", github.App{}, typed))
}

// piped runs cook with something other than a terminal as its input.
func (i installation) piped(input string, args ...string) (string, error) {
	i.t.Helper()
	cmd := i.command(args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (i installation) claudeTokenFile() string {
	return filepath.Join(i.madeUpServer.dir, "state/claude-token")
}

// saved returns what a file holds, or nothing when it isn't there.
func (i installation) saved(path string) string {
	i.t.Helper()
	text, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		i.t.Fatal(err)
	}
	return string(text)
}

// holding returns the files on the made-up server that hold a text. The program isn't one
// of them, because it is this test program, with the made-up secrets in it.
func (s madeUpServer) holding(text string) []string {
	s.t.Helper()
	var found []string
	if err := filepath.WalkDir(s.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || path == filepath.Join(s.dir, "bin", "cook") {
			return err
		}
		content, err := os.ReadFile(path)
		if strings.Contains(string(content), text) {
			found = append(found, path)
		}
		return err
	}); err != nil {
		s.t.Fatal(err)
	}
	return found
}

func TestInstallAsksForTheAppAndTheClaudeToken(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	// What the maintainer has set up for Claude must not take the token's place.
	i.env = append(i.env, "ANTHROPIC_API_KEY=sk-ant-api03-stray", "ANTHROPIC_BASE_URL=http://example.com", "CLAUDE_CODE_USE_BEDROCK=1")
	out, err := i.install("y\n")
	if err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	lacks(t, out, inKey(), madeUpToken)
	contains(t, out, "The App cook-of-maintainer is installed on owner/repo, with all the permissions that the runner needs.")
	lacks(t, out, "never uses")
	// One year from the day that the clock shows.
	contains(t, out, "claude setup-token", "It ends on 2027-12-27")

	for path, want := range map[string]string{i.appFile(): inKey(), i.claudeTokenFile(): madeUpToken + "\n"} {
		if got := i.saved(path); !strings.Contains(got, want) {
			t.Errorf("%s doesn't hold what was entered", path)
		}
		about, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if about.Mode().Perm() != 0o600 {
			t.Errorf("%s has the mode %s", path, about.Mode())
		}
	}
	if found := i.holding(inKey()); !slices.Equal(found, []string{i.appFile()}) {
		t.Errorf("the App's private key is in %q", found)
	}

	// The token was checked, away from the maintainer's settings and out of sight.
	var asked []string
	if err := json.Unmarshal([]byte(i.saved(filepath.Join(i.madeUpServer.dir, "check.json"))), &asked); err != nil {
		t.Fatal(err)
	}
	lacks(t, strings.Join(asked, " "), madeUpToken)
	env := i.saved(filepath.Join(i.madeUpServer.dir, "check.env"))
	contains(t, env, "CLAUDE_CODE_OAUTH_TOKEN="+madeUpToken)
	lacks(t, env, "ANTHROPIC_", "CLAUDE_CODE_USE_BEDROCK", "HOME="+i.home())

	// Again, there is nothing to type, so no terminal is needed.
	out, err = i.piped("y\n", "install")
	if err != nil {
		t.Fatalf("cook install again: %v\n%s", err, out)
	}
	contains(t, out, "has the GitHub App already", "cook app", "The App cook-of-maintainer is installed on owner/repo",
		"has the Claude token already", "cook token claude", "It ends on 2027-12-27")
	lacks(t, out, "Paste", inKey(), madeUpToken)
	i.setClock(startOfTests.AddDate(1, 0, 1))
	if out, err = i.piped("y\n", "install"); err != nil {
		t.Fatalf("cook install a year later: %v\n%s", err, out)
	}
	contains(t, out, "It ended on 2027-12-27")
}

func TestAppIsCreatedWithAFilledInLink(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	link := func(app string, says ...string) url.Values {
		t.Helper()
		out, _ := i.enterApp(github.App{ClientID: app, Key: "\n"})
		contains(t, out, says...)
		for line := range strings.Lines(out) {
			if address, found := strings.CutPrefix(strings.TrimSpace(line), i.hub.url+"/settings/apps/new?"); found {
				fields, err := url.ParseQuery(address)
				if err != nil {
					t.Fatal(err)
				}
				return fields
			}
		}
		t.Fatalf("there is no link:\n%s", out)
		return nil
	}
	want := url.Values{
		"name": {"let-him-cook-owner"}, "url": {"https://github.com/dsrosen6/let-him-cook"}, "public": {"false"}, "webhook_active": {"false"},
		"description": {"Builds ready issues with cook: pushes branches, opens pull requests and writes on issues."},
		"contents":    {"write"}, "issues": {"write"}, "pull_requests": {"write"}, "metadata": {"read"},
	}
	if got := link("none", "write access to: Contents, Issues, Pull requests\n", `choose "Credentials", then "Key pairs", then "New key"`,
		`"Only select repositories", and choose owner/repo.`); got.Encode() != want.Encode() {
		t.Errorf("the link fills in %v, want %v", got, want)
	}
	i.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
	i.commit()
	if link("none").Has("workflows") {
		t.Error("the link asks for Workflows, and nobody applied the lift")
	}
	contains(t, i.mustApply(), "the permission Workflows")
	if got := link("none", "Contents, Issues, Pull requests, Workflows").Get("workflows"); got != "write" {
		t.Errorf("with the lift, the link fills in workflows=%q", got)
	}
}

func TestSecretsHaveToBeTypedInATerminal(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	for typed, args := range map[string][]string{
		"y\n" + clientID + "\n" + appsKey().text + madeUpToken + "\n": {"install"},
		clientID + "\n" + appsKey().text:                              {"app"},
		madeUpToken + "\n":                                            {"token", "claude"},
	} {
		out, err := i.piped(typed, args...)
		if err == nil {
			t.Errorf("cook %s took a secret without a terminal", args)
		}
		contains(t, out, "in your own terminal")
		lacks(t, out, inKey(), madeUpToken)
	}
	if ran := i.asRoot(); ran != "" {
		t.Errorf("root commands ran:\n%s", ran)
	}
	if found := append(i.holding(inKey()), i.holding(madeUpToken)...); len(found) > 0 {
		t.Errorf("a secret was saved in %q", found)
	}
	// Nor is there a place on the command line for one, or the old way.
	for _, args := range [][]string{{"app", clientID}, {"token", "github"}} {
		if out, err := i.piped("", args...); err == nil && !strings.Contains(out, "Usage:") {
			t.Errorf("cook %s did something:\n%s", args, out)
		}
	}
}

func TestAppIsCheckedBeforeItIsSaved(t *testing.T) {
	t.Parallel()
	_, other := newKey()
	right := appsKey().text
	cut := right[:len(right)/2] + "\n-----END RSA PRIVATE KEY-----\n"
	for name, tt := range map[string]struct {
		app  github.App
		want string
	}{
		"another App's key": {github.App{ClientID: clientID, Key: other}, "GitHub doesn't accept the Client ID with this private key"},
		"another Client ID": {github.App{ClientID: "Iv23another", Key: right}, "GitHub doesn't accept the Client ID with this private key"},
		"an App ID":         {github.App{ClientID: "4711", Key: right}, "that isn't the Client ID of a GitHub App"},
		"a damaged key":     {github.App{ClientID: clientID, Key: cut}, "copy the whole file"},
		"the old token":     {github.App{ClientID: clientID, Key: "github_pat_madeup\n"}, "that isn't the private key of a GitHub App"},
		"the Claude token":  {github.App{ClientID: clientID, Key: madeUpToken + "\n"}, "that isn't the private key of a GitHub App"},
		"nothing":           {github.App{ClientID: clientID, Key: "\x04"}, "that isn't the private key of a GitHub App"},
		"Ctrl-C":            {github.App{ClientID: clientID, Key: right[:200] + "\n\x03"}, "it was interrupted"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := newInstall(t, "259", "holds")
			out, err := i.enterApp(tt.app)
			if err == nil {
				t.Error("cook app succeeded")
			}
			contains(t, out, "nothing was saved", tt.want, "cook app")
			lacks(t, out, inKey(), strings.Split(other, "\n")[5], "github_pat", madeUpToken)
			if _, err := os.Stat(i.appFile()); err == nil {
				t.Error("the App was saved")
			}
		})
	}
}

// Each of these is for a person to correct on GitHub, maybe for another person. So the
// App is saved, and cook install says later whether that was done.
func TestInstallSaysWhatTheAppLacks(t *testing.T) {
	t.Parallel()
	const needs = "The runner needs write access to: Contents, Issues, Pull requests"
	for name, tt := range map[string]struct {
		change func(app *fakeApp)
		lifted bool
		repo   string
		want   []string // empty when nothing is wrong
		lacks  string
	}{
		"nothing":                               {},
		"nothing with the lift":                 {workflowsToo, true, "", nil, "never uses"},
		"nothing, but the lift of another repo": {workflowsToo, false, "", nil, "never uses"},
		"not installed": {func(app *fakeApp) { app.missing = true }, false, "",
			[]string{"isn't installed on owner/repo", "/apps/cook-of-maintainer/installations/new", "The App belongs to maintainer and the repo to owner", "one of its owners or an admin of the repo has to install the App"}, ""},
		"not installed, and it is the owner's": {func(app *fakeApp) { app.missing, app.owner = true, map[string]string{"login": "Owner", "type": "User"} }, false, "",
			[]string{"isn't installed on owner/repo"}, "make the App public, in"},
		"another repo": {nil, false, "owner/other", []string{"isn't installed on owner/other"}, ""},
		"suspended":    {func(app *fakeApp) { app.suspended = true }, false, "", []string{"is suspended for owner/repo", "/settings/installations/99"}, ""},
		"only reading": {func(app *fakeApp) { app.permissions["contents"] = "read" }, false, "", []string{"no write access to: Contents\n", needs, "accept the change"}, ""},
		"two missing":  {func(app *fakeApp) { delete(app.permissions, "issues"); delete(app.permissions, "pull_requests") }, false, "", []string{"no write access to: Issues, Pull requests\n"}, ""},
		"no workflows": {nil, true, "", []string{"no write access to: Workflows\n", needs + ", Workflows"}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := newInstall(t, "259", "holds")
			if tt.lifted {
				i.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
				i.commit()
				i.mustApply()
			}
			if tt.repo != "" {
				i.git("remote", "set-url", "origin", "git@github.com:"+tt.repo+".git")
			}
			if tt.change != nil {
				i.hub.changeApp(tt.change)
			}
			out, err := i.install("y\n")
			if (err == nil) != (tt.want == nil) {
				t.Errorf("cook install ended with: %v\n%s", err, out)
			}
			contains(t, out, tt.want...)
			lacks(t, out, inKey())
			if tt.lacks != "" {
				lacks(t, out, tt.lacks)
			}
			if !strings.Contains(i.saved(i.appFile()), inKey()) {
				t.Error("the App wasn't saved")
			}
			if tt.want == nil {
				return
			}
			contains(t, out, "nothing has to be entered again", "cook install")
			// Once a person did it, the rest follows without the key.
			i.git("remote", "set-url", "origin", "git@github.com:owner/repo.git")
			i.hub.changeApp(func(app *fakeApp) {
				was := *app
				*app = newFakeApp()
				app.now, app.permissions["workflows"] = was.now, "write"
			})
			out, err = converse(t, i.command("install"), answers("y\n", github.App{}, madeUpToken+"\n"))
			if err != nil {
				t.Errorf("cook install again: %v\n%s", err, out)
			}
			contains(t, out, "has the GitHub App already", "is installed on owner/repo")
		})
	}
}

// The key that is saved can be deleted on GitHub, or its App.
func TestInstallAsksForAnotherKeyOnceTheOldOneIsRefused(t *testing.T) {
	t.Parallel()
	_, other := newKey()
	for _, app := range []github.App{{ClientID: clientID, Key: other}, {ClientID: "Iv23another", Key: appsKey().text}} {
		i := newInstall(t, "259", "holds")
		i.saveApp(app)
		out, err := i.install("y\n")
		if err == nil {
			t.Error("cook install succeeded")
		}
		contains(t, out, "GitHub doesn't accept the Client ID with this private key", "enter both again with: cook app")
		lacks(t, out, "nothing has to be entered again", inKey(), strings.Split(other, "\n")[5])
		out, err = i.enterApp(github.App{ClientID: clientID, Key: appsKey().text})
		if err != nil {
			t.Errorf("cook app: %v\n%s", err, out)
		}
		contains(t, out, "Another one takes its place for every repo on this server", "is installed on owner/repo")
	}
}

func TestInstallNamesPermissionsThatNobodyUses(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	i.hub.changeApp(func(app *fakeApp) {
		app.permissions["administration"], app.permissions["repository_hooks"] = "write", "read"
	})
	out, err := i.install("y\n")
	if err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	contains(t, out, "the runner never uses, so take them away in the App's settings: administration, repository hooks\n")
}

func TestClaudeTokenIsCheckedBeforeItIsSaved(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	if out, err := i.enterClaude(madeUpToken + "\n"); err == nil {
		t.Errorf("the token was saved before cook install:\n%s", out)
	} else {
		contains(t, out, "cook install")
	}
	if out, err := i.install("y\n"); err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	i.setClock(startOfTests.Add(48 * time.Hour))
	for typed, want := range map[string]string{
		"sk-ant-oat01-ended\n":   "Claude doesn't accept this token",
		"sk-ant-oat01-offline\n": "Can't connect with (the token)",
		"sk-ant-oat01-crashes\n": "Claude Code gave no answer",
		"sk-ant-api03-key\n":     "that isn't a token from claude setup-token",
		"\n":                     "that isn't a token from claude setup-token",
		"\x04":                   "that isn't a token from claude setup-token", // the end of input
		"sk-ant-oat01-ha\x03":    "it was interrupted",                         // Ctrl-C
	} {
		out, err := i.enterClaude(typed)
		if err == nil {
			t.Errorf("cook token claude accepted %q", typed)
		}
		contains(t, out, "nothing was saved", want)
		lacks(t, out, "oat01", "api03")
		if got := i.saved(i.claudeTokenFile()); got != madeUpToken+"\n" {
			t.Errorf("after %q, the saved token is %q", typed, got)
		}
	}
	if out, _ := i.piped("y\n", "install"); !strings.Contains(out, "It ends on 2027-12-27") {
		t.Errorf("the end date changed, and the token didn't:\n%s", out)
	}

	// Only an accepted token can be at its limit. This one is also shorter. It may be
	// another account's, so the figures of the last one say nothing.
	usage := filepath.Join(i.home(), ".local/state/let-him-cook/usage.json")
	if err := os.WriteFile(usage, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := i.enterClaude("sk-ant-oat01-used-up\n")
	if err != nil {
		t.Fatalf("cook token claude: %v\n%s", err, out)
	}
	contains(t, out, "It ends on 2027-12-29")
	if _, err := os.Stat(usage); !os.IsNotExist(err) {
		t.Errorf("the usage of the last token is still kept (%v)", err)
	}
	if got := i.saved(i.claudeTokenFile()); got != "sk-ant-oat01-used-up\n" {
		t.Errorf("the saved token is %q", got)
	}
}

func TestTerminalShowsNoToken(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	i.link("stty", "timeout", "cat")
	if out, err := i.install("y\n"); err != nil { // which makes the place for the token
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	for name, typed := range map[string]string{
		"a token on two lines": "sk-ant-api_first\n" + pause + "second_half\n",
		"an unfinished line":   "sk-ant-api_first\n" + pause + "second_half",
		"Ctrl-C":               "sk-ant-api_first\x03",
	} {
		// What comes after stands for the shell that the person goes back to.
		cmd := exec.CommandContext(t.Context(), filepath.Join(i.madeUpServer.dir, "bin", "sh"), "-c",
			"trap : INT; cook token claude; stty -a; timeout --foreground 0.5 cat; exit 0")
		cmd.Dir, cmd.Env = i.dir, i.env
		out, err := converse(t, cmd, answers("", github.App{}, typed))
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		contains(t, out, "nothing was saved")
		lacks(t, out, "sk-ant-api_first", "second_half")
		// Some versions of stty write one setting on each line, and others several.
		if settings := strings.Fields(out); !slices.Contains(settings, "echo") || slices.Contains(settings, "-echo") {
			t.Errorf("%s: the terminal doesn't show what is typed any more:\n%s", name, out)
		}
	}
}

// Whatever the maintainer uses for git, the runner signs in as the App. The fake GitHub
// knows no other login.
func TestRunSignsInOnlyAsTheApp(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	host, _, _ := strings.Cut(strings.TrimPrefix(r.hub.url, "http://"), ":")
	for name, text := range map[string]string{
		".netrc": "machine " + host + " login maintainer password wrong\n",
		".gitconfig": fmt.Sprintf("[url %q]\n\tinsteadOf = %s\n[credential]\n\thelper = \"!echo username=maintainer; echo password=wrong; :\"\n",
			"ssh://git@example.com/", r.hub.url+"/"),
	} {
		if err := os.WriteFile(filepath.Join(r.home(), name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.git("remote", "set-url", "origin", "ssh://git@github.com/owner/repo")

	// Every git that cook starts leaves what a list of processes would show.
	git := filepath.Join(r.madeUpServer.dir, "bin/git")
	real, err := os.Readlink(git)
	if err != nil {
		t.Fatal(err)
	}
	shown := filepath.Join(r.madeUpServer.dir, "git.log")
	if err := os.Remove(git); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(git, []byte(fmt.Sprintf("#!/bin/sh\n{ echo \"$@\"; env; } >>%q\nexec %q \"$@\"\n", shown, real)), 0o755); err != nil {
		t.Fatal(err)
	}

	out := r.mustRun("builds", "12")
	contains(t, r.left("git.log"), "fetch", "push")
	// Older versions of git ask without any login first.
	if tried := strings.Join(r.hub.refusals, ""); tried != "" {
		t.Errorf("git tried the login %q", tried)
	}
	// Neither git's log nor what the session was given, nor the runner's clone or logs.
	if found := r.holding(inKey()); !slices.Equal(found, []string{r.appFile()}) {
		t.Errorf("the App's private key is in %q", found)
	}
	tokens := r.hub.signIns()
	if len(tokens) == 0 {
		t.Error("the App got no token")
	}
	for _, token := range tokens {
		lacks(t, out, token)
		if found := r.holding(token); len(found) > 0 {
			t.Errorf("a token of the App is in %q", found)
		}
	}
	lacks(t, out, inKey())
}

// A token ends after an hour, and a run can take longer. The runner notices in time, and
// also when GitHub ends one early.
func TestRunOutlivesTheAppsTokens(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]func(r runnable){
		"over":          func(r runnable) { r.setClock(startOfTests.Add(65 * time.Minute)) },
		"nearly over":   func(r runnable) { r.setClock(startOfTests.Add(50 * time.Minute)) },
		"revoked early": func(r runnable) { r.hub.revokeSignIns() },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			first := 0
			r.hub.whenLooked(func(look int, _ *fakeIssue) {
				if look == 1 {
					first = len(r.hub.app.tokens)
					r.hub.mu.Unlock()
					end(r)
					r.hub.mu.Lock()
				}
			})
			out := r.mustRun("builds", "12")
			contains(t, out, "Opened ")
			if tokens := r.hub.signIns(); len(tokens) <= first {
				t.Errorf("the runner made %d tokens, and had %d before they ended", len(tokens), first)
			}
			// Older versions of git ask without any login first.
			tried := 0
			for _, login := range r.hub.refusals {
				if login != "" {
					tried++
				}
			}
			if want := map[bool]int{true: 1}[name == "revoked early"]; tried != want {
				t.Errorf("GitHub refused %d requests, want %d", tried, want)
			}
		})
	}
}

// GitHub can refuse a token for some seconds after it made it, also when git comes with it.
func TestRunWaitsUntilGitHubKnowsAToken(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
	r.commit()
	r.mustApply()
	r.hub.changeApp(func(app *fakeApp) { workflowsToo(app); app.late = 2 })
	contains(t, r.mustRun("changes a CI workflow", "12"), "Opened ")
	if got := len(r.hub.refusals); got < 6 {
		t.Errorf("GitHub refused %d requests, so the push came without a new token", got)
	}
}

// The runner asks for that permission only when a push needs it.
func TestOnlyAPushOfWorkflowsMayChangeThem(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
	r.commit()
	r.mustApply()
	workflows := func() (with int) {
		r.hub.mu.Lock()
		defer r.hub.mu.Unlock()
		for _, token := range r.hub.app.tokens {
			if token.permissions["workflows"] != "" {
				with++
			}
		}
		return with
	}
	r.mustRun("builds", "12") // which the App can do without the permission
	r.hub.closePulls()
	r.setClock(startOfTests.Add(time.Hour))
	contains(t, r.mustFail("changes a CI workflow"), "no write access to: Workflows")
	r.waiting(1)
	r.must("stop", "12") // otherwise the next run would push that first

	r.hub.changeApp(workflowsToo)
	r.setClock(startOfTests.Add(2 * time.Hour))
	r.mustRun("builds", "12")
	if got := workflows(); got != 0 {
		t.Errorf("%d tokens can change workflows, and no push did", got)
	}
	r.hub.closePulls()
	r.setClock(startOfTests.Add(3 * time.Hour))
	r.mustRun("changes a CI workflow", "12")
	if got := workflows(); got != 1 {
		t.Errorf("%d tokens can change workflows, want only that of the push", got)
	}
}

func TestRunNeedsTheApp(t *testing.T) {
	t.Parallel()
	_, other := newKey()
	for name, tt := range map[string]struct {
		change func(r runnable)
		want   string
	}{
		"none":          {func(r runnable) { os.Remove(r.appFile()) }, "this server has no GitHub App yet; enter one with: cook app"},
		"a damaged one": {func(r runnable) { os.WriteFile(r.appFile(), []byte(inKey()), 0o600) }, "is damaged; enter the GitHub App again with: cook app"},
		"a deleted key": {func(r runnable) { r.saveApp(github.App{ClientID: clientID, Key: other}) }, "so enter both again with: cook app"},
		"not installed": {func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.missing = true }) }, "isn't installed on owner/repo"},
		"taken away":    {func(r runnable) { r.hub.changeApp(func(app *fakeApp) { app.permissions["issues"] = "read" }) }, "no write access to: Issues"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			tt.change(r)
			out, err := r.run("builds", "12")
			if err == nil {
				t.Error("cook run succeeded")
			}
			contains(t, out, tt.want)
			lacks(t, out, inKey(), strings.Split(other, "\n")[5])
			r.nothingPublished()
		})
	}
}

func TestSessionSignsInOnlyWithTheClaudeToken(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.env = append(r.env, "ANTHROPIC_API_KEY=sk-ant-api03-stray", "ANTHROPIC_AUTH_TOKEN=stray")
	r.mustRun("builds", "12")
	env := r.left("claude.env")
	contains(t, env, "CLAUDE_CODE_OAUTH_TOKEN="+madeUpToken)
	lacks(t, env, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ghs_", inKey())
	// A repo's own settings can hold a key as well, and only these outrank them.
	contains(t, r.left("claude.json"), `"--settings"`, `\"ANTHROPIC_API_KEY\":\"\"`, `\"ANTHROPIC_AUTH_TOKEN\":\"\"`, `\"apiKeyHelper\":\"\"`)
	lacks(t, r.left("claude.json"), madeUpToken)
}

func TestStandInSessionSignsInOnlyWithItsMadeUpToken(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.env = append(r.env, "ANTHROPIC_API_KEY=sk-ant-api03-stray", "ANTHROPIC_AUTH_TOKEN=stray")
	r.mustRun("builds", "12")
	env := r.left("stand-in.env")
	contains(t, env, "CLAUDE_CODE_OAUTH_TOKEN=made-up")
	lacks(t, env, madeUpToken, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ghs_", inKey())
	// The settings are those of a real session, so that they are tried too.
	contains(t, r.left("stand-in.json"), `"--settings"`)
	lacks(t, r.left("stand-in.json"), madeUpToken)
	// The session after it has the real one.
	contains(t, r.left("claude.env"), "CLAUDE_CODE_OAUTH_TOKEN="+madeUpToken)
}

func TestCheckDoesNotGetTheClaudeToken(t *testing.T) {
	t.Parallel()
	r := newStandInRun(t)
	r.call("make")
	const look = `env; [ -z "$CREDENTIALS_DIRECTORY" ] || cat "$CREDENTIALS_DIRECTORY"/*`
	contains(t, r.call("session", look).Out, "CLAUDE_CODE_OAUTH_TOKEN="+madeUpToken)
	lacks(t, r.call("check", look).Out, madeUpToken, "CLAUDE_CODE_OAUTH_TOKEN", "CREDENTIALS_DIRECTORY")
}
