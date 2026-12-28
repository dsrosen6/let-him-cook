package jobunit

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestOnlySessionsReachTheClaudeAPI(t *testing.T) {
	t.Parallel()
	granted := Systemd{Hosts: []string{"proxy.golang.org"}}
	if got := granted.hosts(Session); !slices.Equal(got, []string{"api.anthropic.com", "proxy.golang.org"}) {
		t.Errorf("a session can reach %q", got)
	}
	if got := granted.hosts(Check); !slices.Equal(got, []string{"proxy.golang.org"}) {
		t.Errorf("a check can reach %q", got)
	}
	if got := (Systemd{Hosts: []string{"api.anthropic.com"}}).hosts(Check); !slices.Equal(got, []string{"api.anthropic.com"}) {
		t.Errorf("a check with the Claude API granted can reach %q", got)
	}
}

// systemctl only says that the start failed and where to look.
func TestAFailedStartNamesItsCause(t *testing.T) {
	dir := t.TempDir()
	for name, script := range map[string]string{
		"systemctl": "echo 'Job for the unit failed.' >&2; exit 1",
		"journalctl": `case "$*" in
			*--since=@*--unit=let-him-cook-check@r.service*--unit=let-him-cook-folder@r.service*) echo 'Failed to deserialize: Invalid argument' ;;
			esac`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	before := State
	State = dir
	t.Cleanup(func() { State = before })

	_, err := Systemd{}.Run(t.Context(), Check, "r", []string{"true"}, io.Discard)
	if err == nil {
		t.Fatal("a unit that didn't start looks like one that did")
	}
	for _, want := range []string{"Job for the unit failed.", "Failed to deserialize: Invalid argument"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error doesn't say %q:\n%v", want, err)
		}
	}
}
