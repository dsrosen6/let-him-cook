package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// script puts a script of this repo in the made-up one.
func (r madeUpRepo) script(name string) {
	r.t.Helper()
	text, err := os.ReadFile("../scripts/" + name)
	if err != nil {
		r.t.Fatal(err)
	}
	r.write("scripts/"+name, string(text))
	if err := os.Chmod(filepath.Join(r.dir, "scripts", name), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

// program puts a shell script in place of a program or of a script of the repo.
func (r madeUpRepo) program(path, text string) {
	r.t.Helper()
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text+"\n"), 0o755); err != nil {
		r.t.Fatal(err)
	}
}

// do runs a script with an answer to its question.
func (r madeUpRepo) do(script, answer string, env ...string) (string, error) {
	r.t.Helper()
	cmd := exec.Command("bash", "scripts/"+script)
	cmd.Dir, cmd.Env, cmd.Stdin = r.dir, append(slices.Clone(r.env), env...), strings.NewReader(answer)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// bin is a program that the scripts find first.
func (r madeUpRepo) bin(name string) string {
	return filepath.Join(filepath.Dir(r.dir), "bin", name)
}

func (r madeUpRepo) tags() string {
	r.t.Helper()
	return strings.TrimSpace(r.git("ls-remote", "--tags", "origin")) + r.git("tag")
}

// newTagged is a made-up repo with a commit on main that can be released as version 1.1.0.
// Its scratch tests do what $SCRATCH says.
func newTagged(t *testing.T) madeUpRepo {
	t.Helper()
	r := newRepo(t, "1.0.0")
	r.script("tag-release.sh")
	r.write("internal/prompt/build.md", "Build it.\n")
	r.program(filepath.Join(r.dir, "scripts/scratch-tests.sh"), `touch "$HOME/tested"; eval "$SCRATCH"`)
	r.setVersion("1.0.0", "first build")
	r.git("push", "--quiet", "origin", "HEAD:refs/tags/v1.0.0")
	r.git("commit", "--quiet", "--allow-empty", "-m", "more")
	r.setVersion("1.1.0", "second build")
	r.git("push", "--quiet", "origin", "HEAD:refs/heads/main")
	return r
}

const (
	released = "STANDIN_RELEASES=v1.0.0\nv0.9.0\n"
	goOn     = "Go on? [y/N]"
	readIt   = "Did somebody read a prompt test of these prompts and find them good? [y/N]"
)

func TestTagComesAfterTheScratchTests(t *testing.T) {
	t.Parallel()
	r := newTagged(t)
	out, err := r.do("tag-release.sh", "y\n", released, `SCRATCH=git ls-remote --tags origin | grep v1.1.0 && echo "too early"`+"\ntrue")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	contains(t, out, "Release v1.1.0", "Prompts: unchanged since v1.0.0.", "Claude Code: on.", "checks of this commit: passed.",
		"NOT tested on this server:", "the real job unit with systemd", "v1.1.0 is on GitHub")
	lacks(t, out, "too early", "Did somebody")
	if want := strings.TrimSpace(r.git("rev-parse", "HEAD")) + "\trefs/tags/v1.1.0"; !strings.Contains(r.tags(), want) {
		t.Errorf("the tags are:\n%s\nwant %s", r.tags(), want)
	}
	out, err = r.do("tag-release.sh", "y\n", released)
	if err == nil {
		t.Error("it made the same tag again")
	}
	contains(t, out, "v1.1.0 is on GitHub already")
}

func TestNoTagAfterAFailure(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct {
		change       func(r madeUpRepo)
		answer, says string
		env          []string
		tested       bool
	}{
		"the scratch tests fail": {nil, "y\n", "the tests on the scratch repo didn't pass", []string{"SCRATCH=false"}, true},
		"a file changes during them": {nil, "y\n", "changed during the tests",
			[]string{"SCRATCH=echo more >>main.go"}, true},
		"a commit is made during them": {nil, "y\n", "changed during the tests",
			[]string{"SCRATCH=git commit --quiet --allow-empty -m late"}, true},
		"GitHub refuses the tag": {func(r madeUpRepo) {
			hook := filepath.Join(filepath.Dir(r.dir), "origin/hooks/pre-receive")
			if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
				r.t.Fatal(err)
			}
			r.program(hook, "exit 1")
		}, "y\n", "GitHub didn't take the tag", nil, true},
		"no":                  {nil, "n\n", "nothing was started", nil, false},
		"no answer":           {nil, "", "nothing was started", nil, false},
		"GitHub's checks":     {nil, "y\n", "ended with: failure", []string{"STANDIN_CI=failure"}, false},
		"a local change":      {func(r madeUpRepo) { r.write("main.go", "package other\n") }, "y\n", "without local changes", nil, false},
		"an unpushed commit":  {func(r madeUpRepo) { r.git("commit", "--quiet", "--allow-empty", "-m", "mine") }, "y\n", "newest commit of main", nil, false},
		"an older version":    {nil, "y\n", "v1.10.0 is released already, and is newer", []string{"STANDIN_RELEASES=v1.10.0\nv1.9.0\n"}, false},
		"GitHub out of reach": {func(r madeUpRepo) { r.git("remote", "set-url", "origin", "/nonexistent") }, "y\n", "/nonexistent", nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTagged(t)
			before := r.tags()
			if tt.change != nil {
				tt.change(r)
			}
			out, err := r.do("tag-release.sh", tt.answer, append([]string{released}, tt.env...)...)
			if err == nil {
				t.Errorf("it succeeded:\n%s", out)
			}
			contains(t, out, tt.says)
			lacks(t, out, "is on GitHub.")
			r.git("remote", "set-url", "origin", filepath.Join(filepath.Dir(r.dir), "origin"))
			if after := r.tags(); after != before {
				t.Errorf("the tags are now:\n%s\nand were:\n%s", after, before)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(r.dir), "tested")); (err == nil) != tt.tested {
				t.Errorf("the scratch tests ran: %v, want %v\n%s", err == nil, tt.tested, out)
			}
		})
	}
}

func TestReleaseSaysWhatAPersonHasToLookAt(t *testing.T) {
	t.Parallel()
	prompts := func(r madeUpRepo) {
		r.write("internal/prompt/build.md", "Build it well.\n")
		r.git("commit", "--quiet", "-am", "other words")
		r.git("push", "--quiet", "origin", "HEAD:refs/heads/main")
	}
	models := func(r madeUpRepo) {
		r.write("internal/prompttest/jot/.claude/let-him-cook/jobs/build-issues/job.toml.txt", "another model\n")
		r.git("add", ".")
		r.git("commit", "--quiet", "-m", "another model")
		r.git("push", "--quiet", "origin", "HEAD:refs/heads/main")
	}
	for name, tt := range map[string]struct {
		change func(r madeUpRepo)
		env    string
		says   []string
	}{
		"other prompts":            {prompts, "A=", []string{"Prompts: CHANGED since v1.0.0:\n  internal/prompt/build.md\n", "run make prompt-test first", readIt}},
		"other default models":     {models, "A=", []string{"Prompts: CHANGED since v1.0.0:\n  internal/prompttest/jot/", readIt}},
		"the first release":        {nil, "STANDIN_RELEASES=", []string{"there is no release to compare them with", readIt}},
		"the weekly runs are off":  {nil, "STANDIN_WEEKLY=disabled_inactivity", []string{"Claude Code: OFF (disabled_inactivity)", "gh workflow enable ci.yml", goOn}},
		"GitHub hasn't tested yet": {nil, "STANDIN_CI=in_progress", []string{"checks of this commit: NOT DONE (in_progress)", goOn}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newTagged(t)
			if tt.change != nil {
				tt.change(r)
			}
			// bash shows its question only in a terminal.
			cmd := exec.Command("bash", "scripts/tag-release.sh")
			cmd.Dir, cmd.Env = r.dir, append(slices.Clone(r.env), released, tt.env)
			out, err := converse(t, cmd, func(said string) string {
				if strings.HasSuffix(said, "[y/N] ") {
					return "n\n"
				}
				return ""
			})
			if err == nil {
				t.Errorf("it went on after a no:\n%s", out)
			}
			contains(t, strings.ReplaceAll(out, "\r\n", "\n"), tt.says...)
		})
	}
}

// madeUpGo prints what go test does: the names, and then $SAID.
const madeUpGo = `case "$*" in
*-list*) printf '%s\n' "$NAMES" "ok  	example.com/x	0.1s" ;;
*) env | grep ^COOK_ >"$HOME/given"; printf '%s\n' "$SAID"; exit "${CODE:-0}" ;;
esac`

const bothPass = "SAID=--- PASS: TestA (0.10s)\n--- PASS: TestAB (0.10s)\nPASS"

func TestOnlyTestsThatRanCount(t *testing.T) {
	t.Parallel()
	r := newRepo(t, "1.0.0")
	r.script("all-passed.sh")
	r.program(r.bin("go"), madeUpGo)
	for name, tt := range map[string]struct {
		env  []string
		says string // or it passes
	}{
		"all pass":           {[]string{"NAMES=TestA\nTestAB", bothPass}, ""},
		"there is none":      {[]string{"NAMES=", "SAID=ok"}, "no test matches"},
		"one fails":          {[]string{"NAMES=TestA\nTestAB", bothPass, "CODE=1"}, "they failed"},
		"one is skipped":     {[]string{"NAMES=TestA", "SAID=--- SKIP: TestA (0.00s)\nPASS"}, "a test was skipped"},
		"a part is skipped":  {[]string{"NAMES=TestA", "SAID=--- PASS: TestA (0.00s)\n    --- SKIP: TestA/b (0.00s)\nPASS"}, "a test was skipped"},
		"one is missing":     {[]string{"NAMES=TestA\nTestAB", "SAID=--- PASS: TestAB (0.00s)\nPASS"}, "TestA didn't run to its end"},
		"go ends in between": {[]string{"NAMES=TestA", "SAID=PASS"}, "TestA didn't run to its end"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd := exec.Command("bash", "scripts/all-passed.sh", "^TestA", ".")
			cmd.Dir, cmd.Env = r.dir, append(slices.Clone(r.env), tt.env...)
			out, err := cmd.CombinedOutput()
			if (err == nil) != (tt.says == "") {
				t.Errorf("it ended with %v:\n%s", err, out)
			}
			contains(t, string(out), tt.says)
			if (err == nil) != strings.Contains(string(out), "ran and passed.") {
				t.Errorf("it says:\n%s", out)
			}
		})
	}
}

func TestScratchTestsGetTheRepoFromTheServer(t *testing.T) {
	t.Parallel()
	const good = `{"repo": "me/scratch", "token": "github_pat_secret"}`
	for name, tt := range map[string]struct {
		config string
		mode   os.FileMode
		app    bool
		says   string // or they run
	}{
		"everything is there": {good, 0o600, true, ""},
		"nothing is there":    {"", 0, true, "README.md says how to make a scratch repo"},
		"no App":              {good, 0o600, false, "enter one with: cook app"},
		"others can read it":  {good, 0o640, true, "run: chmod 600"},
		"no token":            {`{"repo": "me/scratch"}`, 0o600, true, "has no token"},
		"no repo":             {`{"token": "github_pat_secret"}`, 0o600, true, "has no repo"},
		"not a name":          {`{"repo": "https://github.com/me/scratch", "token": "github_pat_secret"}`, 0o600, true, "isn't a name such as owner/repo"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t, "1.0.0")
			r.script("scratch-tests.sh")
			r.script("all-passed.sh")
			r.program(r.bin("go"), madeUpGo)
			home := filepath.Dir(r.dir)
			put := func(name, text string, mode os.FileMode) {
				path := filepath.Join(home, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(text), mode); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(path, mode); err != nil { // whatever the umask is
					t.Fatal(err)
				}
			}
			if tt.config != "" {
				put(".config/let-him-cook/scratch.json", tt.config, tt.mode)
			}
			if tt.app {
				put(".local/state/let-him-cook/github-app.json", "{}", 0o600)
			}
			out, err := r.do("scratch-tests.sh", "", "NAMES=TestA\nTestAB", bothPass)
			if (err == nil) != (tt.says == "") {
				t.Errorf("it ended with %v:\n%s", err, out)
			}
			contains(t, out, tt.says)
			lacks(t, out, "github_pat_secret")
			given, err := os.ReadFile(filepath.Join(home, "given"))
			if tt.says != "" {
				if err == nil {
					t.Error("the tests ran")
				}
				return
			}
			contains(t, string(given), "COOK_SCRATCH_REPO=me/scratch\n", "COOK_SCRATCH_TOKEN=github_pat_secret\n",
				"COOK_SCRATCH_APP="+home+"/.local/state/let-him-cook/github-app.json\n")
		})
	}
}

func TestEarlierReleasesAreComparedOnceThereAreSome(t *testing.T) {
	t.Parallel()
	r := newTagged(t)
	r.script("earlier-releases.sh")
	r.script("all-passed.sh")
	r.program(r.bin("go"), `case "$*" in
*TestReadJobFiles*) NAMES=$FIRST ;;
*) NAMES=$SECOND ;;
esac
SAID="--- PASS: $NAMES (0.1s)"
`+madeUpGo)
	old := r.published("1.0.0")
	if err := os.Mkdir(old, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(old, "cook-linux-amd64"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.git("push", "--quiet", "origin", "HEAD^:refs/tags/v0.9.0")
	files, update := "FIRST=TestReadJobFilesOfEarlierReleases", "SECOND=TestSystemdUpdateFromARelease"
	for name, tt := range map[string]struct {
		env  []string
		ok   bool
		says string
	}{
		"the first release":          {[]string{"STANDIN_RELEASES="}, true, "there is nothing to compare with"},
		"only this one, run again":   {[]string{"STANDIN_RELEASES=v1.1.0\n"}, true, "there is nothing to compare with"},
		"a later one":                {[]string{released, files, update}, true, "ran and passed."},
		"no test of the update":      {[]string{released, files, "SECOND="}, false, "the update from v1.0.0 and the undo weren't shown to work"},
		"no test of the job files":   {[]string{released, "FIRST=", update}, false, "no test matches"},
		"the downloads are gone":     {[]string{released, files, update, "STANDIN_GH_FAILS=download"}, false, "refuses gh release download"},
		"a tag of a release is gone": {[]string{"STANDIN_RELEASES=v0.8.0\n", files, update}, false, "v0.8.0"},
	} {
		t.Run(name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(filepath.Dir(r.dir), "given"))
			out, err := r.do("earlier-releases.sh", "", append(tt.env, "STANDIN_GITHUB="+old)...)
			if (err == nil) != tt.ok {
				t.Errorf("it ended with %v:\n%s", err, out)
			}
			contains(t, out, tt.says)
			given, _ := os.ReadFile(filepath.Join(filepath.Dir(r.dir), "given"))
			if name == "a later one" {
				contains(t, string(given), "COOK_EARLIER_RELEASES=v0.9.0 v1.0.0", "COOK_RELEASE_BEFORE=/")
			}
		})
	}
}
