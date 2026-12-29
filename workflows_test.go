package main

import (
	"testing"
	"time"
)

// GitHub refuses a new branch from before a change of a workflow file on the base branch,
// also when the work changes none. Only the permission Workflows helps then.
func TestWorkflowChangeOnTheBaseBranchDuringARun(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ may bool }{
		"the App may":     {true},
		"the App may not": {false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRefused(t, "builds") // so that main can change before the push
			r.merged(startOfTests, map[string]string{ciFile: "new\n"})
			r.hub.allowPushes()
			if !tt.may {
				contains(t, r.at(time.Hour, "crashes"), "although the work changes no CI workflow file", "Give the GitHub App write access to Workflows",
					"so no new session starts")
				contains(t, r.report().body, "a CI workflow file changed on `main` since the work began", "write access to Workflows",
					"The work for #12 is kept", "`cook stop 12`")
				r.waiting(1)
				r.nothingPublished()
				r.wantReady()
			}
			r.hub.changeApp(workflowsToo)
			contains(t, r.mustRun("crashes", "12"), "Opened ")
			r.waiting(0)
			r.wantSessions(0, 1)
			r.wantBuilt(12)
		})
	}
}

// The same for the commits of a follow-up.
func TestFollowUpThatNeedsThePermissionWorkflows(t *testing.T) {
	t.Parallel()
	for name, may := range map[string]bool{"the App may": true, "the App may not": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRunnable(t)
			r.opened("says", nil)
			head := r.hub.pull().Head
			tip := r.hub.tip(head)
			r.hub.commentOnPull(comments("Do it.")...)
			r.hub.refuseWorkflows()
			r.answers(map[string]any{"reply": "Done."})
			if may {
				r.hub.changeApp(workflowsToo)
				r.mustRun("continues", "100")
			} else {
				contains(t, r.mustFailOn("continues", "100"), "although the work changes no CI workflow file", "Give the GitHub App write access to Workflows")
				r.waits(tip)
				r.waiting(1)
				r.hub.changeApp(workflowsToo)
				r.mustRun("crashes", "100")
			}
			r.waiting(0)
			if r.hub.tip(head) == tip {
				t.Error("the commits aren't on the pull request")
			}
			r.lastComment("replied to", "C_0")
		})
	}
}
