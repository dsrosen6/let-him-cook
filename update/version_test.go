package update

import "testing"

func TestCompare(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"1.2.3", "1.2.3", 0},
		{"1.10.0", "1.9.9", 1},
		{"0.9.0", "1.0.0", -1},
		{"2.0.0", "1.99.99", 1},
		{"1.0.1", "1.0.2", -1},
	} {
		if got, err := Compare(c.a, c.b); err != nil || got != c.want {
			t.Errorf("Compare(%q, %q) = %d, %v; want %d", c.a, c.b, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "1.2", "v1.2.3", "1.2.3-rc1", "1.2.3.4", "1.2.9999999999"} {
		if _, err := Compare("1.0.0", bad); err == nil {
			t.Errorf("Compare accepted %q", bad)
		}
	}
}
