package main

import (
	"cmp"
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
	i := installation{c, newGitHub(t, c.dir)}
	i.env = append(i.env, "STANDIN_GITHUB="+i.hub.url)
	return i
}

func (i installation) command(args ...string) *exec.Cmd {
	cmd := exec.CommandContext(i.t.Context(), filepath.Join(i.madeUpServer.dir, "bin", "cook"), args...)
	cmd.Dir, cmd.Env = i.dir, i.env
	return cmd
}

// answers types the answer to cook install's question, and a token where one is
// asked for.
func answers(yes, forGitHub, forClaude string) func(said string) string {
	return func(said string) string {
		switch {
		case strings.HasSuffix(said, "Run them? [y/N] "):
			return yes
		case !strings.HasSuffix(said, "Paste it here. It isn't shown: "):
			return ""
		case strings.Contains(said, "Now the GitHub token of owner/repo."):
			return forGitHub
		default:
			return forClaude
		}
	}
}

// install runs cook install in a terminal, with tokens that work.
func (i installation) install(yes string) (string, error) {
	i.t.Helper()
	return converse(i.t, i.command("install"), answers(yes, gitHubToken+"\n", madeUpToken+"\n"))
}

// enter runs cook token in a terminal.
func (i installation) enter(which, typed string) (string, error) {
	i.t.Helper()
	return converse(i.t, i.command("token", which), answers("", typed, typed))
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

// holding returns the files on the made-up server that hold a text.
func (s madeUpServer) holding(text string) []string {
	s.t.Helper()
	var found []string
	if err := filepath.WalkDir(s.dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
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

func TestInstallAsksForBothTokens(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	// What the maintainer has set up for Claude must not take the token's place.
	i.env = append(i.env, "ANTHROPIC_API_KEY=sk-ant-api03-stray", "ANTHROPIC_BASE_URL=http://example.com", "CLAUDE_CODE_USE_BEDROCK=1")
	out, err := i.install("y\n")
	if err != nil {
		t.Fatalf("cook install: %v\n%s", err, out)
	}
	lacks(t, out, gitHubToken, madeUpToken)
	// One year from the day that the clock shows.
	contains(t, out, "claude setup-token", "It ends on 2027-12-27")

	for path, want := range map[string]string{i.gitHubTokenFile(): gitHubToken, i.claudeTokenFile(): madeUpToken} {
		if got := i.saved(path); got != want+"\n" {
			t.Errorf("%s holds %q", path, got)
		}
		about, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if about.Mode().Perm() != 0o600 {
			t.Errorf("%s has the mode %s", path, about.Mode())
		}
	}
	if found := i.holding(gitHubToken); len(found) != 1 {
		t.Errorf("the GitHub token is in %q", found)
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
	contains(t, out, "has the GitHub token of owner/repo already", "cook token github",
		"has the Claude token already", "cook token claude", "It ends on 2027-12-27")
	lacks(t, out, "Paste it here", gitHubToken, madeUpToken)
	i.setClock(startOfTests.AddDate(1, 0, 1))
	if out, err = i.piped("y\n", "install"); err != nil {
		t.Fatalf("cook install a year later: %v\n%s", err, out)
	}
	contains(t, out, "It ended on 2027-12-27")
}

func TestInstallLinksToAFilledInToken(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	link := func() url.Values {
		t.Helper()
		out, _ := i.enter("github", "\n")
		for line := range strings.Lines(out) {
			if address, found := strings.CutPrefix(strings.TrimSpace(line), i.hub.url+"/settings/personal-access-tokens/new?"); found {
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
		"name": {"let-him-cook repo"}, "target_name": {"owner"}, "expires_in": {"none"},
		"description": {"Lets cook push branches, open pull requests and write on issues in owner/repo."},
		"contents":    {"write"}, "issues": {"write"}, "pull_requests": {"write"},
	}
	if got := link(); got.Encode() != want.Encode() {
		t.Errorf("the link fills in %v, want %v", got, want)
	}
	i.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
	i.commit()
	if link().Has("workflows") {
		t.Error("the link asks for Workflows, and nobody applied the lift")
	}
	contains(t, i.mustApply(), "the permission Workflows")
	if got := link().Get("workflows"); got != "write" {
		t.Errorf("with the lift, the link fills in workflows=%q", got)
	}
}

func TestTokenHasToBeTypedInATerminal(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	for typed, args := range map[string][]string{
		"y\n" + gitHubToken + "\n" + madeUpToken + "\n": {"install"},
		gitHubToken + "\n": {"token", "github"},
		madeUpToken + "\n": {"token", "claude"},
	} {
		out, err := i.piped(typed, args...)
		if err == nil {
			t.Errorf("cook %s took a token without a terminal", args)
		}
		contains(t, out, "in your own terminal")
		lacks(t, out, gitHubToken, madeUpToken)
	}
	if ran := i.asRoot(); ran != "" {
		t.Errorf("root commands ran:\n%s", ran)
	}
	if found := append(i.holding(gitHubToken), i.holding(madeUpToken)...); len(found) > 0 {
		t.Errorf("a token was saved in %q", found)
	}
	// Nor is there a place on the command line for one.
	if out, err := i.piped("", "token", "github", gitHubToken); err == nil {
		t.Errorf("cook token github took the token as an argument:\n%s", out)
	}
}

func TestGitHubTokenIsCheckedBeforeItIsSaved(t *testing.T) {
	t.Parallel()
	const needs = "\nThe runner needs write access to: Contents, Issues, Pull requests\n"
	const needsAll = "\nThe runner needs write access to: Contents, Issues, Pull requests, Workflows\n"
	for name, tt := range map[string]struct {
		typed  string
		lacks  []string
		lifted bool
		repo   string
		want   string // empty when the token is fine
	}{
		"all it needs":           {lacks: []string{"Workflows"}},
		"all with the lift":      {lifted: true},
		"without contents":       {lacks: []string{"Contents"}, want: "has no write access to: Contents" + needs},
		"without issues":         {lacks: []string{"Issues"}, want: "has no write access to: Issues" + needs},
		"without pull requests":  {lacks: []string{"Pull requests"}, want: "has no write access to: Pull requests" + needs},
		"without workflows":      {lacks: []string{"Workflows"}, lifted: true, want: "has no write access to: Workflows" + needsAll},
		"for another public one": {lacks: []string{"Contents", "Issues", "Pull requests"}, want: "and that it is for owner/repo"},
		"for another one":        {repo: "owner/other", want: "this token can't reach owner/other"},
		"revoked":                {typed: "github_pat_revoked", want: "GitHub doesn't accept this token"},
		"a classic token":        {typed: "ghp_madeup", want: "that isn't a fine-grained token"},
		"the Claude token":       {typed: madeUpToken, want: "that isn't a fine-grained token"},
		"nothing":                {typed: " ", want: "that isn't a fine-grained token"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			i := newInstall(t, "259", "holds")
			if tt.lifted {
				i.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "lift = []", `lift = ["ci-workflows"]`, 1))
				i.commit()
				i.mustApply()
			}
			i.hub.lacks = tt.lacks
			if tt.repo != "" {
				i.git("remote", "set-url", "origin", "git@github.com:"+tt.repo+".git")
			}
			typed := cmp.Or(tt.typed, gitHubToken)
			out, err := i.enter("github", "  "+typed+" \n")
			lacks(t, out, gitHubToken, madeUpToken, "github_pat_revoked", "ghp_madeup")
			if tt.want == "" {
				if err != nil || i.saved(i.gitHubTokenFile()) != gitHubToken+"\n" {
					t.Errorf("the token wasn't saved: %v\n%s", err, out)
				}
				return
			}
			if err == nil {
				t.Error("cook token github succeeded")
			}
			contains(t, out, "nothing was saved", tt.want, "cook token github")
			if found := i.holding(typed); typed != " " && len(found) > 0 {
				t.Errorf("the token was saved in %q", found)
			}
		})
	}
}

func TestClaudeTokenIsCheckedBeforeItIsSaved(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	if out, err := i.enter("claude", madeUpToken+"\n"); err == nil {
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
		gitHubToken + "\n":       "that isn't a token from claude setup-token",
		"\n":                     "that isn't a token from claude setup-token",
		"\x04":                   "that isn't a token from claude setup-token", // the end of input
		"sk-ant-oat01-ha\x03":    "it was interrupted",                         // Ctrl-C
	} {
		out, err := i.enter("claude", typed)
		if err == nil {
			t.Errorf("cook token claude accepted %q", typed)
		}
		contains(t, out, "nothing was saved", want)
		lacks(t, out, "oat01", "api03", gitHubToken)
		if got := i.saved(i.claudeTokenFile()); got != madeUpToken+"\n" {
			t.Errorf("after %q, the saved token is %q", typed, got)
		}
	}
	if out, _ := i.piped("y\n", "install"); !strings.Contains(out, "It ends on 2027-12-27") {
		t.Errorf("the end date changed, and the token didn't:\n%s", out)
	}

	// Only an accepted token can be at its limit. This one is also shorter.
	out, err := i.enter("claude", "sk-ant-oat01-used-up\n")
	if err != nil {
		t.Fatalf("cook token claude: %v\n%s", err, out)
	}
	contains(t, out, "It ends on 2027-12-29")
	if got := i.saved(i.claudeTokenFile()); got != "sk-ant-oat01-used-up\n" {
		t.Errorf("the saved token is %q", got)
	}
}

func TestTerminalShowsNoToken(t *testing.T) {
	t.Parallel()
	i := newInstall(t, "259", "holds")
	i.link("stty", "timeout", "cat")
	for name, typed := range map[string]string{
		"a token on two lines": "github_pat_first\n" + pause + "second_half\n",
		"an unfinished line":   "github_pat_first\n" + pause + "second_half",
		"Ctrl-C":               "github_pat_first\x03",
	} {
		// What comes after stands for the shell that the person goes back to.
		cmd := exec.CommandContext(t.Context(), filepath.Join(i.madeUpServer.dir, "bin", "sh"), "-c",
			"trap : INT; cook token github; stty -a; timeout --foreground 0.5 cat; exit 0")
		cmd.Dir, cmd.Env = i.dir, i.env
		out, err := converse(t, cmd, answers("", typed, ""))
		if err != nil {
			t.Fatalf("%s: %v\n%s", name, err, out)
		}
		contains(t, out, "nothing was saved", "\necho\n")
		lacks(t, out, "github_pat_first", "second_half", "\n-echo\n")
	}
}

// Whatever the maintainer uses for git, the runner signs in with its own token. The
// fake GitHub knows no other login.
func TestRunSignsInOnlyWithItsToken(t *testing.T) {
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
	lacks(t, out, gitHubToken)
	contains(t, r.left("git.log"), "fetch", "push")
	// Older versions of git ask without any login first.
	if tried := strings.Join(r.hub.refusals, ""); tried != "" {
		t.Errorf("git tried the login %q", tried)
	}
	// Neither git's log nor what the session was given, nor the runner's clone.
	if found := r.holding(gitHubToken); !slices.Equal(found, []string{r.gitHubTokenFile()}) {
		t.Errorf("the GitHub token is in %q", found)
	}
}

func TestRunNeedsAGitHubToken(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	for text, want := range map[string]string{
		"":                     "there is no GitHub token for owner/repo; enter one with: cook token github",
		"github_pat_revoked\n": "401 Unauthorized: Bad credentials; the GitHub token of owner/repo ended or was revoked",
	} {
		if err := os.Remove(r.gitHubTokenFile()); err != nil {
			t.Fatal(err)
		}
		if text != "" {
			if err := os.WriteFile(r.gitHubTokenFile(), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		out, err := r.run("builds", "12")
		if err == nil {
			t.Error("cook run succeeded")
		}
		contains(t, out, want)
		lacks(t, out, "github_pat_revoked")
		r.nothingPublished()
		if text == "" {
			r.putGitHubToken()
		}
	}
}

func TestSessionSignsInOnlyWithTheClaudeToken(t *testing.T) {
	t.Parallel()
	r := newRunnable(t)
	r.env = append(r.env, "ANTHROPIC_API_KEY=sk-ant-api03-stray", "ANTHROPIC_AUTH_TOKEN=stray")
	r.mustRun("builds", "12")
	env := r.left("claude.env")
	contains(t, env, "CLAUDE_CODE_OAUTH_TOKEN="+madeUpToken)
	lacks(t, env, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", gitHubToken)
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
	lacks(t, env, madeUpToken, "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", gitHubToken)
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
