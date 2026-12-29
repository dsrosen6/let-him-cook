package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

// What AutoMerge says has to fit what git merge does in a workspace.
func TestAutoMerge(t *testing.T) {
	t.Parallel()
	const start = `git init -q -b main; seq 9 >lines; echo "lines merge=union" >.gitattributes; git add .; git commit -q -m start; git checkout -q -b work; `
	for name, tt := range map[string]struct {
		script    string // on the branch work, and then on main
		conflicts []string
	}{
		"nothing on one side": {"echo a >a; git add .; git commit -q -m x; git checkout -q main", nil},
		"other files":         {"echo a >a; git add .; git commit -q -m x; git checkout -q main; echo b >b; git add .; git commit -q -m x", nil},
		"the same new files": {"echo a >'ä b'; echo a >a; git add .; git commit -q -m x; git checkout -q main; echo b >'ä b'; echo b >a; git add .; git commit -q -m x",
			[]string{"a", "ä b"}},
		"a file that is gone":  {"git rm -q lines; git commit -q -m x; git checkout -q main; echo b >>lines; git commit -q -a -m x", []string{"lines"}},
		"lines that both keep": {"echo a >>lines; git commit -q -a -m x; git checkout -q main; echo b >>lines; git commit -q -a -m x", nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			sh := func(script string) error {
				cmd := exec.CommandContext(t.Context(), "sh", "-ec", script)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
					"GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@example.com", "GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@example.com")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Logf("%v\n%s", err, out)
				}
				return err
			}
			if err := sh(start + tt.script); err != nil {
				t.Fatal(err)
			}
			clone := filepath.Join(dir, "clone.git") // which has no files, as the runner's
			if err := sh("git clone -q --bare . clone.git"); err != nil {
				t.Fatal(err)
			}
			got, err := AutoMerge(t.Context(), clone, "refs/heads/work", "refs/heads/main")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got.Conflicts, tt.conflicts) {
				t.Errorf("the conflicts are %q, want %q", got.Conflicts, tt.conflicts)
			}
			merges := sh("git checkout -q work; git merge -q -m x main") == nil
			if merges != (len(tt.conflicts) == 0) {
				t.Errorf("git merge succeeds: %t", merges)
			}
			if tree, err := Git(t.Context(), dir, "rev-parse", "HEAD^{tree}"); merges && (err != nil || tree != got.Tree) {
				t.Errorf("git merge makes the tree %s (%v), and this %s", tree, err, got.Tree)
			}
		})
	}
	if _, err := AutoMerge(t.Context(), t.TempDir(), "a", "b"); err == nil {
		t.Error("there is no error without a repo")
	}
}
