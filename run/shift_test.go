package run

import (
	"testing"
	"time"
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
