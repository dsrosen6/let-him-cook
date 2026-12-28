package schedule

import (
	"testing"

	"github.com/dsrosen6/let-him-cook/job"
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
		if len(files) != 14 {
			t.Errorf("%s has %d units, want 11 timers and 3 more", j, len(files))
		}
		for name := range files {
			if other, taken := owners[name]; taken {
				t.Errorf("%s and %s both have the unit %s", j, other, name)
			}
			owners[name] = j[0] + " " + j[1]
		}
	}
}

func TestExecPathIsReadAsWritten(t *testing.T) {
	t.Parallel()
	if got, want := execPath(`/home/me/100% "mine"\cook`), `"@/home/me/100%% \"mine\"\\cook" cook`; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
