package run

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A list notes the run of a number a moment before the claim does.
func TestAwaitEndKnowsTheClaimOfAList(t *testing.T) {
	t.Setenv("PATH", "") // no systemd is asked
	const repo = "owner/repo"
	for name, tt := range map[string]struct {
		claimed int
		says    bool
	}{
		"a number of the list": {71, false},
		"a number in no list":  {5, true},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			l := list{Name: "20261227T120000Z", Items: []listed{{Number: 71, Run: "71-20261227T120000Z"}, {Number: 62}}}
			going, err := lockFile(listProgressPath(home, repo, l.Name))
			if err != nil {
				t.Fatal(err)
			}
			defer going.Close()
			if err := l.save(home, repo); err != nil {
				t.Fatal(err)
			}
			claim, err := takeClaim(home, repo, tt.claimed)
			if err != nil {
				t.Fatal(err)
			}
			defer claim.Close()

			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			var out strings.Builder
			// This error comes only after it looked at the claims.
			if err := AwaitEnd(ctx, home, repo, false, &out); err == nil || !strings.Contains(err.Error(), "interrupted before all runs had ended") {
				t.Fatalf("AwaitEnd: %v", err)
			}
			if says := strings.Contains(out.String(), "may still wait for an answer"); says != tt.says {
				t.Errorf("it said %q", out.String())
			}
		})
	}
}
