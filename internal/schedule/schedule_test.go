package schedule

import (
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

// Names that are joined without care would give the same units for some of these.
func TestNoTwoJobsShareAUnit(t *testing.T) {
	t.Parallel()
	owners := map[string]string{}
	for _, j := range [][2]string{
		{"a/b", "c"}, {"a-b/c", "d"}, {"a/b-c", "d"}, {"a/b", "c-d"}, {"a/b", "c.d"}, {"a/b.c", "d"}, {"a/b_c", "d"}, {"a/b_2dc", "d"},
		{"a/b", "C"}, {"a/b", "c1"}, {"a/b", "c.timer"}, {"start/a", "b"}, {"shift/a", "b"},
	} {
		files, err := units("/opt/cook", j[0], job.Job{Name: j[1], Schedule: make([]job.Start, 11)})
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != 15 {
			t.Errorf("%s has %d units, want 11 timers and 4 more", j, len(files))
		}
		for name := range files {
			if other, taken := owners[name]; taken {
				t.Errorf("%s and %s both have the unit %s", j, other, name)
			}
			owners[name] = j[0] + " " + j[1]
		}
	}
}

func TestElapseIsReadAsSystemdPrintsIt(t *testing.T) {
	t.Parallel()
	for said, want := range map[string]string{ // by systemd 259
		"  Original form: 22:00\nNormalized form: *-*-* 22:00:00\n    Next elapse: Wed 2026-12-30 22:00:00 CST\n       (in UTC): Thu 2026-12-31 04:00:00 UTC\n       From now: 3h left\n": "2026-12-31T04:00:00Z",
		"  Original form: *:0/15\nNormalized form: *-*-* *:00/15:00\n    Next elapse: Wed 2026-12-30 10:15:00 UTC\n       From now: 14h ago\n":                                            "2026-12-30T10:15:00Z",
		"  Original form: 2020-01-01\nNormalized form: 2020-01-01 00:00:00\n    Next elapse: never\n":                                                                                     "0001-01-01T00:00:00Z",
	} {
		if at, err := elapseIn(said); err != nil || at.Format(time.RFC3339) != want {
			t.Errorf("got %v, %v, want %s from\n%s", at, err, want, said)
		}
	}
	if at, err := elapseIn("something else\n"); err == nil {
		t.Errorf("got %v from something else", at)
	}
}

func TestExecPathIsReadAsWritten(t *testing.T) {
	t.Parallel()
	if got, want := execPath(`/home/me/100% "mine"\cook`), `"@/home/me/100%% \"mine\"\\cook" cook`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
