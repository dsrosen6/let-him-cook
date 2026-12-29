package run

import (
	"slices"
	"testing"
)

// What the builder repeats counts as said only while its answer says so. A fix that is
// left without a review may have another answer.
func TestRepeatedAdditionComesBackWithAnotherAnswer(t *testing.T) {
	t.Parallel()
	first := Answer{Decisions: []string{"Only CSV?"}, Skipped: []string{"No staticcheck"}}
	r := reviews{added: []addition{{text: "Is CSV enough?"}, {text: "staticcheck", step: true}}}
	r.judge([]Verdict{{1, repeated}, {2, repeated}}, first)
	for _, tt := range []struct {
		name               string
		answer             Answer
		decisions, skipped []string
	}{
		{"the answer that was reviewed", first, first.Decisions, first.Skipped},
		{"one that says nothing", Answer{}, []string{"Is CSV enough?"}, []string{"staticcheck"}},
		{"one with something else", Answer{Decisions: []string{"By date?"}, Skipped: first.Skipped}, []string{"By date?", "Is CSV enough?"}, first.Skipped},
	} {
		got := r.merged(tt.answer)
		if !slices.Equal(got.Decisions, tt.decisions) || !slices.Equal(got.Skipped, tt.skipped) {
			t.Errorf("%s: got the decisions %q and the steps %q", tt.name, got.Decisions, got.Skipped)
		}
	}
}
