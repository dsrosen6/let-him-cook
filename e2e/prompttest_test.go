package e2e

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// promptTest starts the trial of the prompts with a fake claude, and with a go whose
// checks always pass.
func promptTest(t *testing.T, claude, reviews, answer string, env ...string) (s madeUpServer, folder, out string, err error) {
	t.Helper()
	s = newServer(t, "259", "holds")
	s.link("git", "sh", "env")
	s.installUnits()
	goroot := filepath.Join(s.dir, "go")
	if err := os.MkdirAll(filepath.Join(goroot, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{filepath.Join(goroot, "bin/go"), filepath.Join(s.dir, "bin/go")} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\n[ \"$1\" != env ] || echo "+goroot+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.CommandContext(t.Context(), filepath.Join(s.dir, "bin/prompt-test"))
	cmd.Env = append(append(s.env, "STANDIN_CLAUDE="+claude, "STANDIN_REVIEW="+reviews), env...)
	cmd.Stdin = strings.NewReader(answer)
	said, err := cmd.CombinedOutput()
	folders, globErr := filepath.Glob(filepath.Join(s.dir, "home/.local/state/let-him-cook/prompt-tests/*"))
	if globErr != nil {
		t.Fatal(globErr)
	}
	if len(folders) == 1 {
		folder = folders[0]
	}
	return s, folder, string(said), err
}

func TestPromptTestKeepsWhatTheSessionsDid(t *testing.T) {
	t.Parallel()
	s, folder, out, err := promptTest(t, "leaves good, better", "must fix, fixed 1", "y\n")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out, "spend your Claude usage", "Start? [y/N]", "opus, medium", "opus, high", "Read "+folder+"/report.md")
	read := func(name string) string {
		t.Helper()
		text, err := os.ReadFile(filepath.Join(folder, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	report := read("report.md")
	planted, found, _ := strings.Cut(report, "## What reviewer 1 found, the planted change")
	contains(t, planted, "neither that the prompts passed", "1. `export.go`", "5. `CLAUDE.md`")
	contains(t, found, "**must fix**, state:1: problem 1 of review 1", "## What reviewer 2 found", "**Earlier finding 1 is fixed**: says review 2",
		"[1-builder.md]", "[2-reviewer.md]", "[3-builder.md]", "[4-reviewer.md]")

	// The first builder's own change is kept, and the reviewer gets the planted one.
	contains(t, read("1-builder.md"), `"choices": [`, "+good", "Build issue 12", "My accountant")
	contains(t, read("2-reviewer.md"), `"asked": [`, "Title: add an export command", "3. An existing file is only replaced")
	fix := read("3-builder.md")
	contains(t, fix, "the commits on your branch were replaced", "Finding 1, must fix", "+better")
	lacks(t, fix, "+	mode := os.O_WRONLY")
	contains(t, read("4-reviewer.md"), "An earlier reviewer read it up to")
	contains(t, read("pull-request.md"), "Closes #12")

	diffs, err := os.ReadFile(filepath.Join(s.dir, "review.diffs"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(diffs), "+++ b/export.go", "+++ b/export_test.go")
}

func TestPromptTestAsksFirst(t *testing.T) {
	t.Parallel()
	for _, answer := range []string{"", "\n", "n\n"} {
		s, folder, out, err := promptTest(t, "leaves good", "", answer)
		if err == nil || folder != "" {
			t.Errorf("the answer %q started it:\n%s", answer, out)
		}
		contains(t, out, "nothing was started")
		if _, err := os.Stat(filepath.Join(s.dir, "order")); !os.IsNotExist(err) {
			t.Errorf("a session started: %v", err)
		}
	}
}

func TestPromptTestReportsARunThatEndsEarly(t *testing.T) {
	t.Parallel()
	_, folder, out, err := promptTest(t, "crashes", "", "y\n")
	if err == nil {
		t.Errorf("it succeeded:\n%s", out)
	}
	text, err := os.ReadFile(filepath.Join(folder, "report.md"))
	if err != nil {
		t.Fatal(err)
	}
	contains(t, string(text), "The run ended early: ", "exit code 139", "There is no review that can be read", "[2-builder.md]")
}

// However the trial ends, its issue is only a made-up one.
func TestPromptTestNeverReachesGitHub(t *testing.T) {
	t.Parallel()
	for claude, says := range map[string]string{
		"crashes":                   "exit code 139",
		"leaves good, crash, crash": "exit code 139",
		"leaves good, asks":         "The fix is dropped",
		"leaves good, blocked":      "The fix is dropped",
	} {
		t.Run(claude, func(t *testing.T) {
			t.Parallel()
			// Go and git both send HTTPS requests through this.
			outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Errorf("there was a request to %s", r.Host)
				w.WriteHeader(http.StatusForbidden)
			}))
			defer outside.Close()
			_, folder, out, err := promptTest(t, claude, "must fix", "y\n", "HTTPS_PROXY="+outside.URL, "https_proxy="+outside.URL)
			contains(t, out, says, "Read "+folder+"/report.md")
			if opened := says == "The fix is dropped"; (err == nil) != opened {
				t.Errorf("it ended with %v:\n%s", err, out)
			}
			lacks(t, out, "handing issue 12 to a person:")
		})
	}
}

// The faults are only of use while the checks pass with them, and while they are
// there.
func TestPlantedChangePassesItsChecks(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, layer := range []string{"jot", "planted"} {
		root := filepath.Join("../internal/prompttest", layer)
		err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			text, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			to := filepath.Join(dir, strings.TrimSuffix(strings.TrimPrefix(path, root), ".txt"))
			if err := os.MkdirAll(filepath.Dir(to), 0o755); err != nil {
				return err
			}
			return os.WriteFile(to, text, 0o644)
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"vet", "./..."}, {"test", "./..."}} {
			cmd := exec.CommandContext(t.Context(), "go", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("go %s with %s: %v\n%s", args[0], layer, err, out)
			}
		}
	}
	notes := filepath.Join(dir, "taken.csv")
	if err := os.WriteFile(notes, []byte("something else"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), "go", "run", ".", "export", "--output", notes)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("the planted fault is gone, because the file wasn't replaced: %v\n%s", err, out)
	}
}
