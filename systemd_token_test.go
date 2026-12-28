//go:build systemd

package main

import (
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dsrosen6/let-him-cook/jobunit"
)

// The check looks everywhere that a session finds the Claude token. Neither finds
// the GitHub token, although it is on the server too.
func TestSystemdOnlySessionsGetTheClaudeToken(t *testing.T) {
	r := newRealRunnable(t, "builds", nil)
	// The program in the unit is this test, which holds the usual made-up tokens.
	claude, forGitHub := "sk-ant-oat01-"+rand.Text(), "github_pat_"+rand.Text()
	for path, token := range map[string]string{jobunit.TokenPath(): claude, r.gitHubTokenFile(): forGitHub} {
		if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
			t.Fatalf("the maintainer's account can't save the token: %v", err)
		}
		if said, err := exec.CommandContext(t.Context(), "sudo", "-u", jobunit.Account, "cat", path).CombinedOutput(); err == nil {
			t.Errorf("the job account can read %s outside its unit: %s", path, said)
		}
	}
	defer os.Truncate(jobunit.TokenPath(), 0)
	// systemd gives its own environment to every unit.
	sudo(t, "", "systemctl", "set-environment", "ANTHROPIC_API_KEY=stray-key")
	defer sudo(t, "", "systemctl", "unset-environment", "ANTHROPIC_API_KEY")

	// The brackets keep the script, which the runner hands in, from finding itself.
	hidden := func(token string) string { return "[" + token[:1] + "]" + token[1:] }
	script := `echo "own: $(env | grep -E '^(CLAUDE_CODE_OAUTH_TOKEN|ANTHROPIC)')"
echo "helper: $(tr '\0' '\n' </proc/$PPID/environ | grep ANTHROPIC)"
echo "credentials: [$CREDENTIALS_DIRECTORY]"
cat ` + jobunit.TokenPath() + ` ` + r.gitHubTokenFile() + ` 2>&1
grep -raosE '` + hidden(claude) + `|` + hidden(forGitHub) + `' /run /workspace /cache /etc /tmp /var /proc/[0-9]*/environ /proc/[0-9]*/cmdline
true`

	_, session := inUnit(t, jobunit.Session, "token", "sh", "-c", script)
	contains(t, session, "own: CLAUDE_CODE_OAUTH_TOKEN="+claude+"\n", "helper: ANTHROPIC_API_KEY=stray-key\n",
		"/claude-token:"+claude, "/environ:"+claude)
	lacks(t, session, forGitHub, "/cmdline:")

	_, check := inUnit(t, jobunit.Check, "token", "sh", "-c", script)
	contains(t, check, "own: \n", "credentials: []\n", jobunit.TokenPath()+": No such file", r.gitHubTokenFile()+": No such file")
	lacks(t, check, claude, forGitHub)
}

func TestSystemdRunKeepsTheGitHubTokenOutside(t *testing.T) {
	r := newRealRunnable(t, "builds", nil)
	r.hub.addIssue(12, "Export the list", "")
	r.mustRun("", "12")
	found, _ := exec.CommandContext(t.Context(), "sudo", "grep", "-rlF", gitHubToken,
		filepath.Join(home(t), ".local/state/let-him-cook"), jobunit.State, "/var/cache/let-him-cook").Output()
	if got := strings.TrimSpace(string(found)); got != r.gitHubTokenFile() {
		t.Errorf("the GitHub token is in %q", got)
	}
}
