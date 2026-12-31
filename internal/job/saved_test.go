package job

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// saved are job files that each release keeps under its tag.
const saved = "testdata/saved"

// A setting that isn't in the saved job files would never be tested in a later release.
func TestSavedJobFilesUseEverySetting(t *testing.T) {
	files := Files{}
	err := filepath.WalkDir(saved, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		text, err := os.ReadFile(path)
		files[strings.TrimPrefix(path, saved+"/")] = string(text)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	repo, err := Read(files)
	if err != nil {
		t.Fatal(err)
	}
	var check func(name string, v reflect.Value)
	check = func(name string, v reflect.Value) {
		if v.IsZero() {
			t.Errorf("%s isn't set in %s", name, saved)
		}
		switch v.Kind() {
		case reflect.Struct:
			for field, value := range v.Fields() {
				check(name+"."+field.Name, value)
			}
		case reflect.Slice:
			for i := range v.Len() {
				check(name, v.Index(i))
			}
		}
	}
	check("Repo", reflect.ValueOf(repo))
}

// The release workflow names the releases before this one, see scripts/earlier-releases.sh.
func TestReadJobFilesOfEarlierReleases(t *testing.T) {
	releases := strings.Fields(os.Getenv("COOK_EARLIER_RELEASES"))
	if len(releases) == 0 {
		t.Skip("there is no release to compare with")
	}
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", "../.."}, args...)...).Output()
		if err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
		return string(out)
	}
	for _, release := range releases {
		here := "internal/job/" + saved
		if git("ls-tree", release, here) == "" {
			here = "job/" + saved // where v0.1.0 has them
		}
		// The second are those with which cook builds issues of its own repo.
		for _, folder := range []string{here, Folder} {
			files := Files{}
			for path := range strings.Lines(git("ls-tree", "-r", "--name-only", release, folder+"/")) {
				path = strings.TrimSpace(path)
				files[strings.TrimPrefix(path, folder+"/")] = git("show", release+":"+path)
			}
			if _, err := Read(files); err != nil {
				t.Errorf("this version can't read %s of %s:\n%v", folder, release, err)
			}
		}
	}
}
