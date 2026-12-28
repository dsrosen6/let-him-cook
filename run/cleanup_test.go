package run

import (
	"testing"
	"time"
)

func TestOpenPullRequestOfARun(t *testing.T) {
	t.Parallel()
	open := openPulls{{Number: 100, Head: "let-him-cook/12-20261227T120000Z", Base: "main"}, {Number: 101, Base: "main"}}
	for name, tt := range map[string]struct {
		run  Record
		want bool
	}{
		"it opened it":                      {Record{Run: "12-20261227T120000Z", Number: 12, Link: "https://github.com/owner/repo/pull/100"}, true},
		"it opened it and never knew":       {Record{Run: "12-20261227T120000Z", Number: 12}, true},
		"it opened it, with another branch": {Record{Run: "13-20261227T120000Z", Number: 13, Link: "https://github.com/owner/repo/pull/101"}, true},
		"it continued it":                   {Record{Run: "100-20261227T130000Z", Number: 100}, true},
		"another run of the issue":          {Record{Run: "12-20261227T130000Z", Number: 12}, false},
		"it opened one that is closed":      {Record{Run: "14-20261227T120000Z", Number: 14, Link: "https://github.com/owner/repo/pull/102"}, false},
		"the issue has the end of a number": {Record{Run: "1-20261227T120000Z", Number: 1}, false},
	} {
		if got := open.have(tt.run); got != tt.want {
			t.Errorf("%s: %v, want %v", name, got, tt.want)
		}
	}
}

// A killed run has no end, and a record of an earlier version may lack more.
func TestARunIsOverAtItsLastKnownTime(t *testing.T) {
	t.Parallel()
	first := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	later, last := first.Add(time.Hour), first.Add(2*time.Hour)
	for want, record := range map[time.Time]Record{
		first: {Started: first}, later: {Started: first, StepSince: later}, last: {Started: first, StepSince: later, Ended: last},
	} {
		if got := record.over(); !got.Equal(want) {
			t.Errorf("%+v is over at %s, want %s", record, got, want)
		}
	}
}
