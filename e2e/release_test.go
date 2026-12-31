package e2e

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// gh stands in for GitHub's releases. A release is the folder $STANDIN_GITHUB,
// with the file "draft" in it until it is published.
func init() {
	standIns["gh"] = func(args []string) int {
		// What scripts/tag-release.sh and scripts/earlier-releases.sh ask for, by the command
		// and as gh prints it.
		switch args[0] + " " + args[1] {
		case "release list":
			fmt.Print(os.Getenv("STANDIN_RELEASES"))
			return 0
		case "run list":
			fmt.Println(cmp.Or(os.Getenv("STANDIN_CI"), "success"))
			return 0
		case "api repos/{owner}/{repo}/actions/workflows/ci.yml":
			fmt.Println(cmp.Or(os.Getenv("STANDIN_WEEKLY"), "active"))
			return 0
		}
		release := os.Getenv("STANDIN_GITHUB")
		draft := filepath.Join(release, "draft")
		_, noDraft := os.Stat(draft)
		var err error
		switch command := args[1]; command {
		case os.Getenv("STANDIN_GH_FAILS"):
			err = fmt.Errorf("the stand-in refuses gh release %s", command)
		case "view":
			_, err = os.Stat(release)
			if err == nil {
				fmt.Println(noDraft == nil)
			}
		case "create":
			if err = os.Mkdir(release, 0o700); err == nil {
				err = os.WriteFile(draft, nil, 0o600)
			}
		case "upload":
			for _, file := range args[3:] {
				if !strings.HasPrefix(file, "-") {
					err = copyFile(file, filepath.Join(release, filepath.Base(file)))
				}
			}
		case "edit":
			err = os.Remove(draft)
		case "download":
			if noDraft == nil {
				err = fmt.Errorf("the release is still a draft")
				break
			}
			err = os.CopyFS(args[slices.Index(args, "--dir")+1], os.DirFS(release))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "gh:", err)
			return 1
		}
		return 0
	}
}

func copyFile(from, to string) error {
	text, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, text, 0o600)
}

// madeUpRepo is a clone of a local git repo, with this repo's release script and
// a plugin of its own.
type madeUpRepo struct {
	t   *testing.T
	dir string
	env []string
}

func newRepo(t *testing.T, version string) madeUpRepo {
	t.Helper()
	top := testFolder(t)
	r := madeUpRepo{t: t, dir: filepath.Join(top, "clone")}
	standIn, err := standInProgram()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(top, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(standIn, filepath.Join(bin, "gh")); err != nil {
		t.Fatal(err)
	}
	r.env = append(os.Environ(),
		"PATH="+bin+":"+os.Getenv("PATH"),
		"HOME="+top,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=A", "GIT_AUTHOR_EMAIL=a@example.com",
		"GIT_COMMITTER_NAME=A", "GIT_COMMITTER_EMAIL=a@example.com",
	)
	origin := filepath.Join(top, "origin")
	for _, args := range [][]string{
		{"init", "--quiet", "--bare", origin},
		{"clone", "--quiet", origin, r.dir},
	} {
		cmd := exec.Command("git", args...)
		cmd.Env = r.env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	script, err := os.ReadFile("../scripts/release.sh")
	if err != nil {
		t.Fatal(err)
	}
	r.write("scripts/release.sh", string(script))
	r.write("LICENSE", "a license\n")
	r.write("main.go", "package main\n")
	r.write(".gitignore", "/dist\n")
	r.write("plugin/skills/setup/SKILL.md", "a skill\n")
	r.setVersion(version, "first build")
	return r
}

func (r madeUpRepo) write(name, text string) {
	r.t.Helper()
	path := filepath.Join(r.dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

// setVersion commits a version, and puts made-up downloads for it in dist.
func (r madeUpRepo) setVersion(version, program string) {
	r.t.Helper()
	r.write("plugin/.claude-plugin/plugin.json", fmt.Sprintf(`{"name": "let-him-cook", "version": %q}`, version))
	r.git("add", ".")
	r.git("commit", "--quiet", "--allow-empty", "-m", version)
	var sums string
	for _, arch := range []string{"amd64", "arm64"} {
		text := program + " for " + arch
		r.write("dist/cook-linux-"+arch, text)
		sums += fmt.Sprintf("%x  cook-linux-%s\n", sha256.Sum256([]byte(text)), arch)
	}
	r.write("dist/checksums.txt", sums)
}

func (r madeUpRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = r.dir, r.env
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// release runs the release script. The releases on GitHub are kept by version,
// and fails names a gh release command that GitHub refuses.
func (r madeUpRepo) release(version, fails string, args ...string) (string, error) {
	cmd := exec.Command("bash", append([]string{"scripts/release.sh"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = append(slices.Clone(r.env), "STANDIN_GITHUB="+r.published(version), "STANDIN_GH_FAILS="+fails)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r madeUpRepo) published(version string) string {
	return filepath.Join(filepath.Dir(r.dir), "release-"+version)
}

// branch is the commit the release branch is at, or nothing.
func (r madeUpRepo) branch() string {
	r.t.Helper()
	commit, _, _ := strings.Cut(r.git("ls-remote", "origin", "refs/heads/release"), "\t")
	return commit
}

func TestVersionIsThePlugins(t *testing.T) {
	t.Parallel()
	said, err := exec.CommandContext(t.Context(), "go", "run", "-race=false", "..", "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("cook --version: %v\n%s", err, said)
	}
	out := string(said)
	version := strings.TrimSpace(strings.TrimPrefix(out, "cook version "))
	text, err := os.ReadFile("../plugin/.claude-plugin/plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	if version == "" || !strings.Contains(string(text), fmt.Sprintf(`"version": %q`, version)) {
		t.Errorf("cook --version said %q, and the plugin's manifest is:\n%s", out, text)
	}
}

func TestReleaseRefusesAnotherTag(t *testing.T) {
	t.Parallel()
	r := newRepo(t, "1.2.3")
	for _, command := range []string{"build", "publish"} {
		for _, tag := range []string{"v1.2.4", "1.2.3", "v1.2.3-rc.1"} {
			out, err := r.release("1.2.3", "", command, tag)
			if err == nil {
				t.Errorf("%s accepted the tag %s for version 1.2.3", command, tag)
			}
			contains(t, out, "the tag is "+tag, "version 1.2.3")
		}
	}
	if _, err := os.Stat(r.published("1.2.3")); err == nil || r.branch() != "" {
		t.Error("something was published for a wrong tag")
	}
}

func TestReleaseMovesTheBranch(t *testing.T) {
	t.Parallel()
	r := newRepo(t, "1.9.0")
	if out, err := r.release("1.9.0", "", "publish", "v1.9.0"); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}
	first := r.branch()
	r.setVersion("1.10.0", "second build")
	if out, err := r.release("1.10.0", "", "publish", "v1.10.0"); err != nil {
		t.Fatalf("publish the next version: %v\n%s", err, out)
	}
	r.git("fetch", "--quiet", "origin", "release")

	want := ".claude-plugin/plugin.json\nLICENSE\nchecksums.txt\nskills/setup/SKILL.md\n"
	if got := r.git("ls-tree", "-r", "--name-only", "FETCH_HEAD"); got != want {
		t.Errorf("the release branch has:\n%swant:\n%s", got, want)
	}
	sums, err := os.ReadFile(filepath.Join(r.dir, "dist/checksums.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got := r.git("show", "FETCH_HEAD:checksums.txt"); got != string(sums) {
		t.Errorf("the plugin has the checksums:\n%swant:\n%s", got, sums)
	}
	if got := strings.TrimSpace(r.git("rev-parse", "FETCH_HEAD^")); got != first {
		t.Errorf("the branch didn't go on from the version before: %s, want %s", got, first)
	}
}

// After any failure the branch stays, and running the same thing again finishes.
func TestReleaseBranchWaitsForTheDownloads(t *testing.T) {
	t.Parallel()
	for _, fails := range []string{"create", "upload", "edit", "download"} {
		t.Run(fails, func(t *testing.T) {
			t.Parallel()
			r := newRepo(t, "1.0.0")
			out, err := r.release("1.0.0", fails, "publish", "v1.0.0")
			if err == nil {
				t.Error("publish succeeded")
			}
			contains(t, out, "refuses gh release "+fails)
			if r.branch() != "" {
				t.Error("the release branch moved")
			}
			if out, err := r.release("1.0.0", "", "publish", "v1.0.0"); err != nil {
				t.Fatalf("publish again: %v\n%s", err, out)
			}
			done := r.branch()
			if done == "" {
				t.Error("the release branch didn't move the second time")
			}
			if out, err := r.release("1.0.0", "", "publish", "v1.0.0"); err != nil || r.branch() != done {
				t.Errorf("publish after it was done: %v, branch %s, want %s\n%s", err, r.branch(), done, out)
			}
		})
	}
}

func TestReleaseRefusesOtherDownloads(t *testing.T) {
	t.Parallel()
	r := newRepo(t, "1.0.0")
	if out, err := r.release("1.0.0", "download", "publish", "v1.0.0"); err == nil {
		t.Fatalf("publish succeeded:\n%s", out)
	}
	if err := os.WriteFile(filepath.Join(r.published("1.0.0"), "cook-linux-arm64"), []byte("replaced"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := r.release("1.0.0", "", "publish", "v1.0.0")
	if err == nil || r.branch() != "" {
		t.Errorf("a replaced download was accepted: %v", err)
	}
	contains(t, out, "the published downloads don't match")
}

func TestReleaseRefusesToGoBack(t *testing.T) {
	t.Parallel()
	r := newRepo(t, "1.10.0")
	if out, err := r.release("1.10.0", "", "publish", "v1.10.0"); err != nil {
		t.Fatalf("publish: %v\n%s", err, out)
	}
	at := r.branch()
	for version, says := range map[string]string{
		"1.9.0":  "newer than 1.9.0",
		"1.10.0": "another build of version 1.10.0",
	} {
		r.setVersion(version, "later build")
		out, err := r.release("later", "", "publish", "v"+version)
		if err == nil {
			t.Errorf("publish accepted %s after 1.10.0", version)
		}
		contains(t, out, says)
	}
	if _, err := os.Stat(r.published("later")); err == nil || r.branch() != at {
		t.Error("something was published")
	}
}

func TestReleaseDryRunChangesNothing(t *testing.T) {
	t.Parallel()
	r := newRepo(t, "1.0.0")
	out, err := r.release("1.0.0", "", "dry-run")
	if err != nil {
		t.Fatalf("dry-run: %v\n%s", err, out)
	}
	contains(t, out, "Would publish v1.0.0", "cook-linux-amd64", "cook-linux-arm64", "checksums.txt")
	if _, err := os.Stat(r.published("1.0.0")); err == nil || r.branch() != "" {
		t.Error("the dry run published something")
	}
}
