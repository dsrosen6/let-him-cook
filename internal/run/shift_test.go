package run

import (
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

func TestStopAfter(t *testing.T) {
	t.Parallel()
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip("this machine has no time zones")
	}
	at := func(month time.Month, day, hour, minute int) time.Time {
		return time.Date(2026, month, day, hour, minute, 0, 0, berlin)
	}
	for _, tt := range []struct {
		name  string
		start time.Time
		stop  string
		want  time.Time // or zero, when there is none
	}{
		{"none", at(12, 27, 2, 0), "", time.Time{}},
		{"later that day", at(12, 27, 2, 0), "07:00", at(12, 27, 7, 0)},
		{"after midnight", at(12, 31, 22, 0), "07:00", time.Date(2027, 1, 1, 7, 0, 0, 0, berlin)},
		{"at the same time", at(12, 27, 7, 0), "07:00", at(12, 28, 7, 0)},
		{"after the clocks go forward", at(3, 28, 22, 0), "07:00", at(3, 29, 7, 0)},
		{"after the clocks go back", at(10, 24, 22, 0), "07:00", at(10, 25, 7, 0)},
	} {
		got, set := stopAfter(tt.start, tt.stop)
		if set == tt.want.IsZero() || !got.Equal(tt.want) {
			t.Errorf("%s: %s, want %s", tt.name, got, tt.want)
		}
	}
}

func TestWhatAShiftLeaves(t *testing.T) {
	t.Parallel()
	repo := job.Repo{Base: "main"}
	issue := func(number int) Work { return Work{Kind: Build, Number: number} }
	at := time.Date(2026, 12, 30, 8, 42, 0, 0, time.Local)
	for name, tt := range map[string]struct {
		choice Choice
		want   string
	}{
		"nothing":                {},
		"what waits on a person": {Choice{Skipped: []Skipped{{Work: Work{Number: 100}, Reason: NotHanded, persons: true}}}, ""},
		"the same reason is said once": {Choice{Next: issue(12), Skipped: []Skipped{{Work: issue(13), Reason: ComesAfter}, {Work: issue(14), Reason: Assigned}, {Work: issue(15), Reason: ComesAfter}}},
			"Issue 12, issue 13 and issue 15 were left for a later start. Issue 14 was left because of an assignee."},
		"a time on the minute": {Choice{calmAt: at, Skipped: []Skipped{{Work: Work{Kind: Conflict, Number: 117}, Reason: NotCalm}}},
			"Pull request 117 was left for a start at 2026-12-30 08:42 or later, because something had just been merged into main."},
		"a time within a minute": {Choice{calmAt: at.Add(time.Second), testLater: []untestedMerge{{number: 118}}, Skipped: []Skipped{{Work: Work{Kind: Conflict, Number: 118}, Reason: Untested}}},
			"The test of pull request 118 merged with main was left for a start at 2026-12-30 08:43 or later, because something had just been merged into main."},
	} {
		if got := tt.choice.left(repo); got != tt.want {
			t.Errorf("%s: it says\n%s\nwant\n%s", name, got, tt.want)
		}
	}
}
