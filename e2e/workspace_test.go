package e2e

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/workspace"
)

// cook run takes only the usual way through a workspace. These tests call the
// package itself, in a process of its own, because the made-up server is in its
// settings.

// step is one call of the workspace package, and what came of it.
type step struct {
	Workspace workspace.Workspace
	Call      string
	Command   []string
	Files     map[string][]byte // for a session
	Until     string            // the runner gives up once this was printed, if it is set
	Env       []string          `json:"-"` // for the made-up server
}

type stepResult struct {
	Exit  int
	Work  workspace.Work
	Out   string
	Error string
}

func runWorkspaceStep(encoded io.Reader) int {
	var s step
	if err := json.UnmarshalRead(encoded, &s); err != nil {
		panic(err)
	}
	if err := json.MarshalWrite(os.Stdout, s.do(context.Background())); err != nil {
		panic(err)
	}
	return 0
}

func (s step) do(ctx context.Context) stepResult {
	ctx, giveUp := context.WithCancel(ctx)
	defer giveUp()
	var result stepResult
	out := printed{until: s.Until, then: giveUp}
	var err error
	switch s.Call {
	case "make":
		err = s.Workspace.Make(ctx)
	case "session":
		for i, arg := range s.Command {
			s.Command[i] = strings.ReplaceAll(arg, "{{inside}}", jobunit.Inside(s.Workspace.Run))
		}
		result.Exit, result.Work, err = s.Workspace.Session(ctx, s.Command, s.Files, &out)
	case "check":
		result.Exit, err = s.Workspace.Check(ctx, s.Command, &out)
	case "fetch":
		result.Work, err = s.Workspace.Fetch(ctx)
	case "delete":
		err = s.Workspace.Delete(ctx)
	default:
		panic(s.Call)
	}
	result.Out = out.String()
	if err != nil {
		result.Error = err.Error()
	}
	return result
}

// printed is what a step prints.
type printed struct {
	bytes.Buffer
	until string
	then  func() // called once that was printed
}

func (p *printed) Write(text []byte) (int, error) {
	n, err := p.Buffer.Write(text)
	if p.until != "" && strings.Contains(p.String(), p.until) {
		p.then()
	}
	return n, err
}

// testRun is a run with a clone, on a server that carries out its steps.
type testRun struct {
	t     *testing.T
	space workspace.Workspace
	do    func(s step) stepResult
}

const identity = "git config user.name Session; git config user.email session@example.com; "

// newRun makes a clone with one commit. Its name needs escaping, as real ones do.
func newRun(t *testing.T, dir, name string, do func(s step) stepResult) testRun {
	t.Helper()
	r := testRun{t, workspace.Workspace{
		Run: name, Clone: filepath.Join(dir, "runner-clone"), Folder: filepath.Join(dir, "kept"),
	}, do}
	if err := os.Mkdir(r.space.Clone, 0o755); err != nil {
		t.Fatal(err)
	}
	r.git("init", "-q", "-b", "main")
	for name, text := range map[string]string{"README": "first\n", ".gitignore": "ignored\n"} {
		if err := os.WriteFile(filepath.Join(r.space.Clone, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	r.git("add", "--all")
	r.git("commit", "-q", "-m", "first")
	r.space.Start = r.git("rev-parse", "HEAD")
	// The run has to start from the commit it was given, not from the newest.
	r.git("commit", "-q", "--allow-empty", "-m", "later")
	return r
}

func newStandInRun(t *testing.T) testRun {
	t.Helper()
	s := newServer(t, "259", "holds")
	program, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(s.dir, "bin")
	if err := os.Symlink(program, filepath.Join(bin, "runner")); err != nil {
		t.Fatal(err)
	}
	s.link("git", "env", "sh", "sleep", "chmod", "mkdir", "kill", "cat", "touch", "wc", "mkfifo")
	s.installUnits()
	// A colon in the name would split PATH here. The real unit has a fixed path.
	return newRun(t, s.dir, "a_2db-repo-job-12.1", func(step step) stepResult {
		t.Helper()
		encoded, err := json.Marshal(step)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), filepath.Join(bin, "runner"))
		cmd.Stdin = bytes.NewReader(encoded)
		cmd.Env = append(slices.Clone(s.env), step.Env...)
		var said bytes.Buffer
		cmd.Stderr = &said
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v\n%s%s", err, out, &said)
		}
		var result stepResult
		if err := json.Unmarshal(out, &result); err != nil {
			t.Fatal(err)
		}
		return result
	})
}

func (r testRun) git(args ...string) string {
	r.t.Helper()
	cmd := exec.CommandContext(r.t.Context(), "git",
		append([]string{"-c", "user.name=A person", "-c", "user.email=person@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = r.space.Clone
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// call makes a step that has to succeed.
func (r testRun) call(name string, script ...string) stepResult {
	r.t.Helper()
	result := r.try(name, "", script...)
	if result.Error != "" || result.Exit != 0 {
		r.t.Fatalf("%s: exit code %d, %s\n%s", name, result.Exit, result.Error, result.Out)
	}
	return result
}

// session gives a session files.
func (r testRun) session(files map[string][]byte, script string) stepResult {
	r.t.Helper()
	return r.do(step{Workspace: r.space, Call: "session", Command: []string{"sh", "-ec", script}, Files: files})
}

func (r testRun) try(name, until string, script ...string) stepResult {
	r.t.Helper()
	s := step{Workspace: r.space, Call: name, Until: until}
	if len(script) > 0 {
		s.Command = []string{"sh", "-ec", script[0]}
	}
	return r.do(s)
}

// with returns the run on a server with one more setting.
func (r testRun) with(env string) testRun {
	do := r.do
	r.do = func(s step) stepResult {
		s.Env = append(s.Env, env)
		return do(s)
	}
	return r
}

func (r testRun) want(what, got, want string) {
	r.t.Helper()
	if got != want {
		r.t.Errorf("%s: got %q, want %q", what, got, want)
	}
}

// refs returns the refs that the run has in the clone, by their last part.
func (r testRun) refs() string {
	r.t.Helper()
	return r.git("for-each-ref", "--format=%(refname:lstrip=4) %(objectname)", "refs/let-him-cook/runs")
}

func testWorkComesOut(t *testing.T, r testRun) {
	r.call("make")
	result := r.call("session", "git rev-parse HEAD; git status --porcelain; cat README; "+identity+
		"echo built > built; git add built; git commit -qm built; "+
		"echo more >> README; echo new > new; echo secret > ignored; touch ~/at-home")
	r.want("what the session saw", result.Out, r.space.Start+"\nfirst\n")

	work := result.Work
	r.want("refs", r.refs(), "start "+r.space.Start+"\nunfinished "+work.Unfinished+"\nwork "+work.Commit)
	r.want("commits", r.git("log", "--format=%s", r.space.Start+".."+work.Commit), "built")
	r.want("files", r.git("ls-tree", "--name-only", work.Commit), ".gitignore\nREADME\nbuilt")
	r.want("the unfinished commit's parent", r.git("rev-parse", work.Unfinished+"^"), work.Commit)
	r.want("unfinished files", r.git("diff", "--name-only", work.Commit, work.Unfinished), "README\nnew")
	contains(t, r.git("log", "-1", "--format=%B", work.Unfinished), "never to be published")

	// The next session of the run goes on from there. A check sees the same files.
	r.want("what a check saw", r.call("check", "cat new; git log -1 --format=%s").Out, "new\nbuilt\n")
	result = r.call("session", "git add --all; git commit -qm finished")
	r.want("unfinished work after all was committed", result.Work.Unfinished, "")
	r.want("commits", r.git("log", "--format=%s", r.space.Start+".."+result.Work.Commit), "finished\nbuilt")
	r.want("refs", r.refs(), "start "+r.space.Start+"\nwork "+result.Work.Commit)
	kept := filepath.Join(r.space.Folder, "work.bundle")
	r.git("bundle", "verify", kept)

	// A build tool can leave folders that nobody may write to.
	r.call("check", "mkdir -p ~/go/mod; touch ~/go/mod/file; chmod 0555 ~/go/mod")
	r.call("delete")
	if again := r.try("check", "", "true"); again.Exit == 0 {
		t.Error("the workspace is still there")
	}
	r.git("cat-file", "-e", result.Work.Commit)
	r.git("bundle", "verify", kept)
	// Everything is gone, so a new workspace fits in the same place.
	r.call("make")
	r.want("the new home folder", r.call("check", "echo ~/*").Out, strings.TrimSpace(r.call("check", "echo ~").Out)+"/repo\n")
	r.call("delete")
}

func testKilledSession(t *testing.T, r testRun) {
	r.call("make")
	result := r.try("session", "all is done", identity+
		"echo built > built; git add built; git commit -qm built; echo half > half; touch .git/index.lock closed; chmod 0 closed; echo all is done; sleep 600")
	contains(t, result.Error, "context canceled")
	if result.Work.Commit == "" || result.Work.Unfinished == "" {
		t.Fatalf("the work is lost: %+v", result)
	}
	r.want("commits", r.git("log", "--format=%s", r.space.Start+".."+result.Work.Commit), "built")
	r.want("the unfinished file", r.git("show", result.Work.Unfinished+":half"), "half")
	contains(t, r.git("log", "-1", "--format=%B", result.Work.Unfinished), "Some files are missing")
}

func testFilesOfASession(t *testing.T, r testRun) {
	r.call("make")
	long := strings.Repeat("0123456789abcdef", 1<<16) // no argument can be this long
	files := map[string][]byte{jobunit.Input: []byte(long), "image-1.png": []byte("a picture")}
	result := r.session(files, "wc -c; cat '{{inside}}/image-1.png'; ! echo x 2>/dev/null >'{{inside}}/image-1.png' || test -O '{{inside}}'")
	if result.Error != "" || strings.TrimSpace(result.Out) != fmt.Sprintf("%d\na picture", len(long)) {
		t.Errorf("the session got %q (%s)", result.Out, result.Error)
	}
	// A later session doesn't have them.
	if result := r.call("session", "cat; test -e '{{inside}}/cook'; test ! -e '{{inside}}/image-1.png'"); result.Out != "" {
		t.Errorf("a later session got %q", result.Out)
	}
}

// A program that waits until a process is gone would wait forever for a zombie.
func testOrphansAreCollected(t *testing.T, r testRun) {
	r.call("make")
	result := r.try("check", "", `
		sh -c 'n=0; while [ $n -lt 20 ]; do sleep 0.2 & echo $!; n=$((n+1)); done >orphans'
		for pid in $(cat orphans); do
			n=0
			while kill -0 $pid 2>/dev/null; do
				[ $n -lt 100 ] || { cat /proc/$pid/stat; exit 1; }
				sleep 0.1; n=$((n+1))
			done
		done`)
	if result.Exit != 0 || result.Error != "" {
		t.Errorf("a process that lost its parent isn't gone after it ended: exit code %d, %s\n%s", result.Exit, result.Error, result.Out)
	}
}

// Whoever collects a process gets its exit code, and nobody else does after that.
func testExitCodeAmongOrphans(t *testing.T, r testRun) {
	r.call("make")
	// Losing the exit code is a matter of timing, so one round could miss it.
	for i := range 20 {
		// All of them wait for the command to close the pipe, which it does by ending.
		result := r.try("check", "", fmt.Sprintf("gate=gate-%d", i)+`
			mkfifo $gate; exec 3<>$gate
			sh -c 'n=0; while [ $n -lt 100 ]; do cat <$0 >/dev/null 2>&1 3>&- & n=$((n+1)); done' $gate
			exit 7`)
		if result.Exit != 7 || result.Error != "" {
			t.Fatalf("exit code %d, want the command's own, 7 (%s)\n%s", result.Exit, result.Error, result.Out)
		}
	}
}

func testLeftProcessEndsWithTheUnit(t *testing.T, r testRun) {
	r.call("make")
	began := time.Now()
	result := r.try("check", "", "sh -c 'sleep 600 &'; exit 7")
	if result.Exit != 7 || result.Error != "" {
		t.Errorf("exit code %d, want the command's own, 7 (%s)\n%s", result.Exit, result.Error, result.Out)
	}
	if took := time.Since(began); took > 5*time.Minute {
		t.Errorf("the unit waited %s for a process that the command left", took)
	}
}

// plantTraps makes everything git may run leave its name in a file.
const plantTraps = identity + `
trap=~/trapped
printf '#!/bin/sh\necho "$0" >> "%s"\ncat\n' "$trap" > .git/trap
chmod +x .git/trap
mkdir -p .git/hooks
for hook in pre-commit post-commit reference-transaction post-index-change post-checkout pre-auto-gc fsmonitor-watchman; do
	printf '#!/bin/sh\necho "$0" >> "%s"\n' "$trap" > .git/hooks/$hook
	chmod +x .git/hooks/$hook
done
echo built > built; git add built; git commit -qm built
test -s "$trap" || { echo "no hook ran for the session either"; exit 1; }
: > "$trap"
git config core.fsmonitor "$PWD/.git/trap"
git config core.hooksPath "$PWD/.git/hooks"
git config filter.trap.clean "$PWD/.git/trap"
git config gpg.program "$PWD/.git/trap"
git config commit.gpgSign true
git config core.sshCommand "$PWD/.git/trap"
git config uploadpack.packObjectsHook "$PWD/.git/trap"
echo '* filter=trap' > .gitattributes
echo half > half
`

func testPlantedTraps(t *testing.T, r testRun) {
	r.call("make")
	result := r.call("session", plantTraps)
	r.want("commits", r.git("log", "--format=%s", r.space.Start+".."+result.Work.Commit), "built")
	r.want("unfinished files", r.git("diff", "--name-only", result.Work.Commit, result.Work.Unfinished), ".gitattributes\nhalf")
	r.want("what ran of the traps after the session", r.call("check", "cat ~/trapped").Out, "")
}

func TestWorkComesOutAsABundle(t *testing.T) {
	t.Parallel()
	testWorkComesOut(t, newStandInRun(t))
}

func TestKilledSessionStillDelivers(t *testing.T) {
	t.Parallel()
	testKilledSession(t, newStandInRun(t))
}

func TestOrphansAreCollected(t *testing.T) {
	t.Parallel()
	testOrphansAreCollected(t, newStandInRun(t))
}

func TestExitCodeAmongOrphans(t *testing.T) {
	t.Parallel()
	testExitCodeAmongOrphans(t, newStandInRun(t))
}

func TestLeftProcessEndsWithTheUnit(t *testing.T) {
	t.Parallel()
	testLeftProcessEndsWithTheUnit(t, newStandInRun(t))
}

func TestSessionGetsItsFiles(t *testing.T) {
	t.Parallel()
	testFilesOfASession(t, newStandInRun(t))
}

func TestSessionThatEndsTheHelperStillDelivers(t *testing.T) {
	t.Parallel()
	r := newStandInRun(t)
	r.call("make")
	result := r.try("session", "", "echo half > half; kill -9 $PPID; sleep 600")
	contains(t, result.Error, "without an exit code")
	if result.Work.Unfinished == "" {
		t.Fatalf("the work is lost: %+v", result)
	}
	r.want("the unfinished file", r.git("show", result.Work.Unfinished+":half"), "half")
}

func TestPlantedHooksAndSettingsNeverRun(t *testing.T) {
	t.Parallel()
	testPlantedTraps(t, newStandInRun(t))
}

func TestSessionWithoutChangesDeliversNothing(t *testing.T) {
	t.Parallel()
	r := newStandInRun(t)
	r.call("make")
	if r.call("session", "echo half > half").Work.Unfinished == "" {
		t.Error("the change is lost")
	}
	result := r.call("session", "git clean -fq; echo secret > ignored")
	if result.Work != (workspace.Work{}) {
		t.Errorf("got work: %+v", result.Work)
	}
	r.want("refs", r.refs(), "start "+r.space.Start)
}

func TestMakeKeepsAWorkspaceThatIsThere(t *testing.T) {
	t.Parallel()
	r := newStandInRun(t)
	r.call("make")
	r.call("session", "echo half > half")
	contains(t, r.try("make", "").Error, "file exists")
	r.want("the file from before", r.call("check", "cat half").Out, "half\n")
}

// The session shares an account with the helper, so anything can come out.
func TestHostileBundles(t *testing.T) {
	t.Parallel()
	// good makes a bundle in a repo of its own, with the refs that args name.
	good := func(r testRun, setup, args string) []byte {
		t := r.t
		t.Helper()
		dir := t.TempDir()
		cmd := exec.CommandContext(t.Context(), "sh", "-ec", fmt.Sprintf(`git clone -q %s repo; cd repo; %s
git reset -q --hard %s; echo evil > evil; git add evil; git commit -qm evil
%s
git bundle create -q %s`, r.space.Clone, identity, r.space.Start, setup, args))
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		bundle, err := os.ReadFile(filepath.Join(dir, "out"))
		if err != nil {
			t.Fatal(err)
		}
		return bundle
	}
	const toWork = "git update-ref refs/let-him-cook/work HEAD"
	const work = "--version=2 ../out refs/let-him-cook/work ^HEAD~1"
	message := func(text string) string { return `{"output":"` + text + `"}` + "\n" }

	tests := []struct {
		name, how string
		sent      func(r testRun) []byte
		want      string
	}{
		{"no bundle", "STANDIN_BUNDLE", func(testRun) []byte { return []byte("hello\n") }, "other than a git bundle"},
		{"a bundle that is cut off", "STANDIN_BUNDLE", func(r testRun) []byte {
			b := good(r, toWork, work)
			return b[:len(b)-30]
		}, "git"},
		{"a changed byte", "STANDIN_BUNDLE", func(r testRun) []byte {
			b := good(r, toWork, work)
			b[len(b)-40] ^= 0xff
			return b
		}, "git"},
		{"a commit that isn't in the pack", "STANDIN_BUNDLE", func(r testRun) []byte {
			b := good(r, toWork, work)
			i := bytes.Index(b, []byte(" refs/let-him-cook/work"))
			copy(b[i-40:i], strings.Repeat("1", 40))
			return b
		}, "git"},
		{"a missing start", "STANDIN_BUNDLE", func(r testRun) []byte {
			return good(r, "echo x > x; git add x; git commit -qm x; "+toWork, work)
		}, "git"},
		{"a file named .git", "STANDIN_BUNDLE", func(r testRun) []byte {
			return good(r, `blob=$(git hash-object -w evil)
inner=$(printf '100755 blob %s\tpost-checkout\n' $blob | git mktree)
tree=$(printf '040000 tree %s\t.git\n' $inner | git mktree)
git update-ref refs/let-him-cook/work $(git commit-tree -p HEAD~1 -m evil $tree)`, "--version=2 ../out refs/let-him-cook/work ^HEAD~1")
		}, "hasDotgit"},
		{"objects left out", "STANDIN_BUNDLE", func(r testRun) []byte {
			return good(r, toWork, "--version=3 ../out --filter=blob:none refs/let-him-cook/work ^HEAD~1")
		}, "other than a git bundle"},
		{"the base branch", "STANDIN_BUNDLE", func(r testRun) []byte {
			return good(r, toWork, work+" refs/heads/main")
		}, "refs/heads/main"},
		{"another run's ref", "STANDIN_BUNDLE", func(r testRun) []byte {
			return good(r, "git update-ref refs/let-him-cook/runs/other/work HEAD", "--version=2 ../out refs/let-him-cook/runs/other/work ^HEAD~1")
		}, "doesn't belong to the run"},
		{"a way out of the refs", "STANDIN_BUNDLE", func(r testRun) []byte {
			return bytes.Replace(good(r, toWork, work), []byte("refs/let-him-cook/work"), []byte("refs/../../../../evil"), 1)
		}, "doesn't belong to the run"},
		{"an oversized message", "STANDIN_MESSAGES", func(testRun) []byte {
			return []byte(message(strings.Repeat("A", 2<<20)))
		}, "token too long"},
		{"a message that isn't one", "STANDIN_MESSAGES", func(testRun) []byte { return []byte("\x00\xff{{{\n") }, "unreadable"},
		{"an end without an exit code", "STANDIN_MESSAGES", func(testRun) []byte { return []byte(message("aGk=")) }, "without an exit code"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			sent := filepath.Join(t.TempDir(), "sent")
			r := newStandInRun(t)
			r.call("make")
			before := r.call("session", "echo half > half").Work
			refs, kept := r.git("for-each-ref"), r.keptBundle()

			if err := os.WriteFile(sent, tt.sent(r), 0o600); err != nil {
				t.Fatal(err)
			}
			result := r.with(tt.how+"="+sent).try("fetch", "")
			contains(t, result.Error, tt.want)
			if result.Work != (workspace.Work{}) {
				t.Errorf("got work: %+v", result.Work)
			}
			r.want("the clone's refs", r.git("for-each-ref"), refs)
			r.git("fsck", "--strict")
			if !bytes.Equal(r.keptBundle(), kept) {
				t.Error("the bundle from before was replaced")
			}
			// The runner goes on as if nothing had happened.
			if again := r.call("fetch").Work; again.Unfinished == "" || before.Unfinished == "" {
				t.Errorf("no work afterwards: %+v", again)
			}
		})
	}
}

func (r testRun) keptBundle() []byte {
	r.t.Helper()
	bundle, err := os.ReadFile(filepath.Join(r.space.Folder, "work.bundle"))
	if err != nil {
		r.t.Fatal(err)
	}
	return bundle
}
