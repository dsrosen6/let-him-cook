//go:build systemd

package e2e

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/standin"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

func (c onlyStandIns) Usage(ctx context.Context, s run.Session) (run.Usage, error) {
	s.StandIn = true
	return c.Code.Usage(ctx, s)
}

// limitedSessions has the imitation of the API refuse the run's own sessions.
type limitedSessions struct{ onlyStandIns }

func (c limitedSessions) Build(ctx context.Context, s run.Session) (run.Answer, workspace.Work, error) {
	if !s.StandIn {
		s.Message = standin.Refused
	}
	return c.onlyStandIns.Build(ctx, s)
}

// silentSessions end the run's own sessions without a word.
type silentSessions struct{ onlyStandIns }

func (c silentSessions) Build(ctx context.Context, s run.Session) (run.Answer, workspace.Work, error) {
	if !s.StandIn {
		return run.Answer{}, workspace.Work{}, run.ErrSilent
	}
	return c.onlyStandIns.Build(ctx, s)
}

// The figures come from the real Claude Code of this machine, which gets them in the
// headers of the imitated API. So this shows when a new version reports them in another way.
func TestSystemdUsageOfTheRealClaudeCode(t *testing.T) {
	path := filepath.Join(home(t), ".local/state/let-him-cook/usage.json")
	for name, tt := range map[string]struct {
		sessions run.Sessions
		fails    bool
		cause    run.Cause
		fiveHour float64
	}{
		"from the sessions of a run": {onlyStandIns{}, false, "", standin.FiveHours},
		"at a limit, with 429":       {limitedSessions{}, true, run.AtLimit, 1},
		"from a reading of its own":  {silentSessions{}, true, "", standin.FiveHours},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			_, said, err := runRealClaude(t, "0.5", tt.sessions)
			if (err != nil) != tt.fails {
				t.Fatalf("the run ended with %v\n%s", err, said)
			}
			if broken, _ := errors.AsType[run.BrokenError](err); broken.Cause != tt.cause {
				t.Errorf("the cause is %q, want %q: %v", broken.Cause, tt.cause, err)
			}
			text, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var got run.Usage
			if err := json.Unmarshal(text, &got); err != nil {
				t.Fatal(err)
			}
			if got.FiveHour.Used != tt.fiveHour || got.Week.Used != standin.Week || got.Models["opus"].Used != standin.OfModel {
				t.Errorf("the figures are %s", text)
			}
		})
	}
}
