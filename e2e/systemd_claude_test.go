//go:build systemd

package e2e

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/claude"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/limit"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// onlyStandIns is the real Claude Code, and none of its sessions reaches the
// real API.
type onlyStandIns struct{ claude.Code }

func (c onlyStandIns) Review(ctx context.Context, s run.Session) (run.Review, error) {
	s.StandIn = true
	return c.Code.Review(ctx, s)
}

func (c onlyStandIns) Build(ctx context.Context, s run.Session) (run.Answer, workspace.Work, error) {
	s.StandIn = true
	return c.Code.Build(ctx, s)
}

// runRealClaude does what cook run does, in the real job unit and with the real
// Claude Code of this machine, and returns what it said. The budget is the usd in
// session_limit.
func runRealClaude(t *testing.T, budget string, sessions run.Sessions) (runnable, string, error) {
	t.Helper()
	program, err := exec.LookPath("claude")
	if err != nil {
		t.Fatal(err)
	}
	r := newRealRunnable(t, "", nil)
	r.write("jobs/build-issues/job.toml", strings.Replace(jobToml, "usd = 25", "usd = "+budget, 1))
	r.commit()
	r.mustApply()
	r.hub.addIssue(12, "Export the list", "As CSV, please.")
	// This version may have passed in another test.
	if err := os.Remove(filepath.Join(home(t), ".local/state/let-him-cook/claude-version")); err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	check, err := limit.NewCheck(jobunit.TokenPath())
	if err != nil {
		t.Fatal(err)
	}
	var said strings.Builder
	err = run.Runner{
		Home:     home(t),
		Repo:     "owner/repo",
		Claude:   program,
		Tracker:  gitHubAt(r.hub.url).Repo("owner/repo", check, r.appFile(), setClock{filepath.Join(r.madeUpServer.dir, "clock")}.Now),
		Sessions: sessions,
		Clock:    run.SystemClock{},
		Out:      &said,
	}.Build(t.Context(), 12)
	t.Logf("%s\n%v", said.String(), err)
	return r, said.String(), err
}

func TestSystemdStandInSession(t *testing.T) {
	r, said, err := runRealClaude(t, "0.5", onlyStandIns{})
	if err != nil {
		t.Fatal(err)
	}
	// One session tries the version. The run's own session builds and goes on for a
	// fix round, and each version has a reviewer.
	contains(t, said, "is new here", "1 that must be fixed", "Fix round 1 of 1.", "0 that must be fixed", "Opened ")
	if strings.Contains(said, "The first try failed") || strings.Contains(said, "can't be used") {
		t.Error("a session failed")
	}
	pulls := r.hub.openPulls()
	if len(pulls) != 1 || pulls[0].Title != "Stand-in session" {
		t.Fatalf("the pull requests are %+v", pulls)
	}
	if got := r.hub.git(r.hub.repo, "log", "--format=%s", "main.."+pulls[0].Head); got != "Stand-in session\nStand-in session" {
		t.Errorf("the branch adds the commits %q", got)
	}
	// A line for each of the builder's turns, and none for a reviewer's.
	if got := strings.Count(r.hub.git(r.hub.repo, "show", pulls[0].Head+":stand-in.txt"), "A stand-in session was here."); got != 2 {
		t.Errorf("the pull request has %d lines from stand-in sessions, want 2", got)
	}
}

// The session that tries the version has a budget of its own. The run's session
// has the job's, and the made-up API reports enough use to go over this one.
func TestSystemdStandInSessionRunsOutOfBudget(t *testing.T) {
	r, said, err := runRealClaude(t, "0.0001", onlyStandIns{})
	if err == nil {
		t.Fatal("the run succeeded")
	}
	const why = "it used up its budget, the usd in session_limit"
	contains(t, said, "is new here", "The first try failed: the session failed: "+why)
	contains(t, err.Error(), "the second try failed too: the session failed: "+why)
	if pulls := r.hub.openPulls(); len(pulls) > 0 {
		t.Errorf("the pull requests are %+v", pulls)
	}
}
