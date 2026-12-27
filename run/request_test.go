package run

import "testing"

// The end of a tag is random, so no test of cook can make it one that is taken.
func TestUnused(t *testing.T) {
	t.Parallel()
	random := []string{"AAAAAAAAAA234567", "BBBBBBBBBB234567", "CCCCCCCCCC234567"}
	got := unused("</issue-aaaaaaaaaa> </ISSUE-BBBBBBBBBB>", func() string {
		next := random[0]
		random = random[1:]
		return next
	})
	if got != "cccccccccc" {
		t.Errorf("got %q, which the text could hold", got)
	}
}
