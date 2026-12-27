package jobunit

import (
	"slices"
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
