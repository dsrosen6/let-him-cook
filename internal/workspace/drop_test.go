package workspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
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

func TestOfFindsTheWorkspacesOfOneRun(t *testing.T) {
	t.Parallel()
	clone := filepath.Join(t.TempDir(), "clone.git")
	if spaces, err := Of(t.Context(), clone, "2-20261227T120000Z"); err != nil || len(spaces) > 0 {
		t.Errorf("without a clone, got %v, %v", spaces, err)
	}
	if err := InitClone(t.Context(), clone); err != nil {
		t.Fatal(err)
	}
	tree, err := Git(t.Context(), clone, "hash-object", "-t", "tree", "-w", "/dev/null")
	if err != nil {
		t.Fatal(err)
	}
	commit, err := Git(t.Context(), clone, "-c", "user.name=x", "-c", "user.email=x@example.com", "commit-tree", "-m", "x", tree)
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, number := range []string{"2", "12"} {
		run, err := jobunit.RunName("own.er", "re-po", "job", number+"-20261227T120000Z")
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{run, run + "-review"} {
			if _, err := Git(t.Context(), clone, "update-ref", Workspace{Run: name}.ref("start"), commit); err != nil {
				t.Fatal(err)
			}
			if number == "2" {
				want = append(want, name)
			}
		}
	}
	spaces, err := Of(t.Context(), clone, "2-20261227T120000Z")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, space := range spaces {
		got = append(got, space.Run)
		if space.Start != commit || space.Clone != clone || space.IsOwn() == strings.HasSuffix(space.Run, "-review") {
			t.Errorf("a workspace is %+v, its own: %v", space, space.IsOwn())
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the run had the workspaces %q, want %q", got, want)
	}
}

func TestOnlyOldLocksAreDropped(t *testing.T) {
	t.Parallel()
	clone := t.TempDir()
	old := time.Now().Add(-2 * staleLock)
	make := func(name string, at time.Time) string {
		path := filepath.Join(clone, name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o700), os.WriteFile(path, nil, 0o600), os.Chtimes(path, at, at)); err != nil {
			t.Fatal(err)
		}
		return path
	}
	stale := make("refs/let-him-cook/runs/x/start.lock", old)
	stay := []string{make("config.lock", time.Now()), make("HEAD", old), make("objects/maintenance.lock", old)}
	if err := DropStaleLocks(clone); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the old lock is still there (%v)", err)
	}
	for _, path := range stay {
		if _, err := os.Stat(path); err != nil {
			t.Error(err)
		}
	}
}
