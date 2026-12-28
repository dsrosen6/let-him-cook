package workspace

import (
	"path/filepath"
	"testing"

	"github.com/dsrosen6/let-him-cook/jobunit"
)

func TestDropRunLeavesOtherRuns(t *testing.T) {
	t.Parallel()
	clone := filepath.Join(t.TempDir(), "clone.git")
	if err := InitClone(t.Context(), clone); err != nil {
		t.Fatal(err)
	}
	empty, err := Git(t.Context(), clone, "hash-object", "-t", "tree", "-w", "/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	ref := func(number string) string {
		run, err := jobunit.RunName("owner", "repo", "job", number+"-20261227T120000Z")
		if err != nil {
			t.Fatal(err)
		}
		return Workspace{Run: run}.ref("work")
	}
	for _, number := range []string{"2", "12", "22"} {
		if _, err := Git(t.Context(), clone, "update-ref", ref(number), empty); err != nil {
			t.Fatal(err)
		}
	}
	if err := DropRun(t.Context(), clone, "2-20261227T120000Z"); err != nil {
		t.Fatal(err)
	}
	left, err := Git(t.Context(), clone, "for-each-ref", "--format=%(refname)")
	if err != nil {
		t.Fatal(err)
	}
	if want := ref("12") + "\n" + ref("22"); left != want {
		t.Errorf("the clone has the refs\n%s\nwant\n%s", left, want)
	}
}
