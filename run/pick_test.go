package run

import (
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	alice    = Account{Name: "alice", Person: true}
	stranger = Account{Name: "stranger", Person: true}
	bot      = Account{Name: "alice", Person: false} // named like somebody with write access
	markedAt = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
)

// markedIssue is one that can be picked, but for the change.
func markedIssue(number int, change func(*Marked)) Marked {
	m := Marked{Number: number, ReadyBy: alice, ReadyAt: markedAt}
	m.Open, m.Title = true, "An issue"
	if change != nil {
		change(&m)
	}
	return m
}

func editedBy(account Account, after time.Duration) func(*Marked) {
	return func(m *Marked) { m.Edits = append(m.Edits, Edit{account, markedAt.Add(after)}) }
}

func among(issues ...Marked) candidates {
	return candidates{
		issues: issues, building: map[int]bool{}, ready: "ready-for-agent",
		writers: map[string]bool{"alice": true, "stranger": false},
	}
}

func TestChooseSkips(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change func(*Marked)
		more   func(*candidates)
		want   string // or none, when it is picked
		edited bool
	}{
		"nothing wrong":                {},
		"marked by a stranger":         {change: func(m *Marked) { m.ReadyBy = stranger }, want: "last added by stranger, who has no write access, so take it off and add it again."},
		"marked by a bot":              {change: func(m *Marked) { m.ReadyBy = bot }, want: "last added by the bot alice, so"},
		"marked by a deleted account":  {change: func(m *Marked) { m.ReadyBy = Account{} }, want: "last added by an account that GitHub doesn't name, so"},
		"edited by a stranger before":  {change: editedBy(stranger, -time.Second)},
		"edited in the same second":    {change: editedBy(stranger, 0), want: "edited after it was marked ready, by stranger, who has no write access, so read it", edited: true},
		"edited by a stranger after":   {change: editedBy(stranger, time.Hour), want: "take the label ready-for-agent off and add it again.", edited: true},
		"edited by a writer after":     {change: editedBy(alice, time.Hour)},
		"edited by a bot after":        {change: editedBy(bot, time.Hour), want: "by the bot alice, so", edited: true},
		"edited by a deleted account":  {change: editedBy(Account{}, time.Hour), want: "by an account that GitHub doesn't name, so", edited: true},
		"a writer's edit on top of it": {change: func(m *Marked) { editedBy(alice, 2*time.Hour)(m); editedBy(stranger, time.Hour)(m) }, want: "by stranger", edited: true},
		"a pull request closes it": {change: func(m *Marked) { m.PullRequest = "https://example.com/pull/7" },
			want: "It already has an open pull request, so merge or close that first: https://example.com/pull/7"},
		"the runner's pull request": {more: func(c *candidates) {
			c.pulls = []OwnPull{{6, 11, "https://example.com/pull/6"}, {7, 12, "https://example.com/pull/7"}}
		},
			want: "merge or close that first: https://example.com/pull/7"},
		"a pull request for another": {more: func(c *candidates) { c.pulls = []OwnPull{{6, 11, "https://example.com/pull/6"}} }},
		"blocked":                    {change: func(m *Marked) { m.BlockedBy = []Ref{{"Owner/repo", 4}} }, want: "It is blocked by #4, which is still open, so finish and close that one first."},
		"blocked twice": {change: func(m *Marked) { m.BlockedBy = []Ref{{"owner/repo", 4}, {"owner/other", 5}} },
			want: "It is blocked by #4, owner/other#5, which are still open, so finish and close those first."},
		"split":    {change: func(m *Marked) { m.SubIssues = 3 }, want: "It is split into sub-issues (3), so mark those ready instead"},
		"assigned": {change: func(m *Marked) { m.Assignees = []string{"alice", "bob"} }, want: "It is assigned to alice, bob, so unassign it"},
		"being built, whatever else": {change: editedBy(stranger, time.Hour), more: func(c *candidates) { c.building[12] = true },
			want: "A run has it already, so follow that with: cook status 12"},
		"waiting for a person before": {change: func(m *Marked) { m.Labels = []string{"needs-maintainer"} }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := among(markedIssue(12, tt.change), markedIssue(13, nil))
			if tt.more != nil {
				tt.more(&c)
			}
			got := c.choose("owner/repo")
			// Whichever is picked, there is one reason for the other.
			if len(got.Skipped) != 1 {
				t.Fatalf("the choice is %+v", got)
			}
			skipped := got.Skipped[0]
			if tt.want == "" {
				if got.Next.Number != 12 || skipped.Number != 13 || skipped.Why != "It comes after issue 12, so wait, or start it now with: cook run 13" {
					t.Errorf("the choice is %+v", got)
				}
				return
			}
			if got.Next.Number != 13 || skipped.Number != 12 || !strings.Contains(skipped.Why, tt.want) {
				t.Errorf("the choice is %+v, want the reason %q", got, tt.want)
			}
			if (skipped.Edit != nil) != tt.edited {
				t.Errorf("the edit is %+v", skipped.Edit)
			}
		})
	}
}

func TestChooseNamesTheNewestEditThatDoesNotCount(t *testing.T) {
	t.Parallel()
	got := among(markedIssue(12, func(m *Marked) {
		editedBy(stranger, time.Hour)(m)
		editedBy(bot, 3*time.Hour)(m)
		editedBy(stranger, 2*time.Hour)(m)
		editedBy(alice, 4*time.Hour)(m)
	})).choose("owner/repo")
	if want := (Edit{bot, markedAt.Add(3 * time.Hour)}); got.Next.Number != 0 || *got.Skipped[0].Edit != want {
		t.Errorf("the choice is %+v", got)
	}
}

func TestChooseOrder(t *testing.T) {
	t.Parallel()
	issues := []Marked{markedIssue(30, nil), markedIssue(4, func(m *Marked) { m.SubIssues = 1 }), markedIssue(12, nil)}
	followUps := []Work{{Kind: FollowUp, Number: 105, Title: "Later"}, {Kind: FollowUp, Number: 101, Title: "Earlier"}}
	pulls := []OwnPull{{1, 1, "a"}, {2, 2, "b"}}
	for name, tt := range map[string]struct {
		followUps []Work
		issues    []Marked
		most      int
		next      string // or "issue 0" for nothing
		skipped   []int
		limited   []int // the issues that the limit holds back
	}{
		"nothing is ready":                   {next: "issue 0"},
		"the lowest number":                  {issues: issues, next: "issue 12", skipped: []int{4, 30}},
		"below the limit":                    {issues: issues, most: 3, next: "issue 12", skipped: []int{4, 30}},
		"at the limit":                       {issues: issues, most: 2, next: "issue 0", skipped: []int{4, 12, 30}, limited: []int{12, 30}},
		"above the limit":                    {issues: issues, most: 1, next: "issue 0", skipped: []int{4, 12, 30}, limited: []int{12, 30}},
		"follow-ups first":                   {followUps: followUps, issues: issues, next: "pull request 101", skipped: []int{4, 12, 30, 105}},
		"follow-ups also at the limit":       {followUps: followUps, issues: issues, most: 2, next: "pull request 101", skipped: []int{4, 12, 30, 105}, limited: []int{12, 30}},
		"a follow-up when nothing is ready ": {followUps: followUps[:1], next: "pull request 105"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := among(tt.issues...)
			c.followUps, c.pulls, c.mostPulls = tt.followUps, pulls, tt.most
			got := c.choose("owner/repo")
			next := got.Next
			if next == (Work{}) {
				next.Kind = Build
			}
			if next.String() != tt.next {
				t.Errorf("%s is picked, want %s", next, tt.next)
			}
			var skipped, limited []int
			for _, s := range got.Skipped {
				skipped = append(skipped, s.Number)
				if strings.Contains(s.Why, "max_open_pull_requests") {
					limited = append(limited, s.Number)
				}
			}
			if !slices.Equal(skipped, tt.skipped) || !slices.Equal(limited, tt.limited) {
				t.Errorf("%v are skipped, and %v for the limit: %+v", skipped, limited, got.Skipped)
			}
		})
	}
}
