package schedule

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// prefixes are what the names of all units start with that cook makes here.
func prefixes() []string { return []string{startPrefix, shiftPrefix, crashPrefix, targetPrefix} }

// Has says whether a repo has units of its own.
func Has(home, repo string) (bool, error) {
	have, err := installed(home, repo)
	return len(have) > 0, err
}

// Programs returns the paths of cook that the units of all repos start.
func Programs(home string) ([]string, error) {
	paths, err := ofCook(home)
	if err != nil {
		return nil, err
	}
	var programs []string
	for _, path := range paths {
		text, err := os.ReadFile(path)
		if err != nil {
			continue // it is a folder, or a link that leads nowhere
		}
		for line := range strings.Lines(string(text)) {
			if program, found := programIn(line); found && !slices.Contains(programs, program) {
				programs = append(programs, program)
			}
		}
	}
	return programs, nil
}

// programIn undoes execPath.
func programIn(line string) (program string, found bool) {
	quoted, found := strings.CutPrefix(line, `ExecStart="@`)
	if !found {
		return "", false
	}
	quoted, _, found = strings.CutLast(quoted, `" cook `)
	return strings.NewReplacer(`\\`, `\`, `\"`, `"`, "%%", "%").Replace(quoted), found
}

// Remove removes the units of a repo. Nothing may be going any more.
func Remove(ctx context.Context, home, repo string) error {
	unlock, err := lock(ctx, home, repo)
	if err != nil {
		return err
	}
	defer unlock()
	have, err := installed(home, repo)
	if err != nil || len(have) == 0 {
		return err
	}
	if err := replace(ctx, home, have, nil); err != nil {
		return err
	}
	ofRepo, err := prefixOf(repo)
	if err != nil {
		return err
	}
	forget(ctx, ofRepo)
	return nil
}

// forget has systemd drop what it still knows of units that failed. It complains about
// those that didn't.
func forget(ctx context.Context, ofRepo string) {
	for _, prefix := range prefixes() {
		_ = manage(ctx, "reset-failed", prefix+ofRepo+"*")
	}
}

// RemoveAll removes what is left of the units of any repo, such as those of a setup that
// stopped halfway, a link of systemd's or a person's own settings for one.
func RemoveAll(ctx context.Context, home string) error {
	paths, err := ofCook(home)
	if err != nil || len(paths) == 0 {
		return err
	}
	var targets []string
	for _, path := range paths {
		if name := filepath.Base(path); filepath.Ext(name) == ".target" && !slices.Contains(targets, name) {
			targets = append(targets, name)
		}
	}
	if err := systemctl(ctx, "disable", targets...); err != nil {
		return err
	}
	for _, path := range paths {
		if err := os.RemoveAll(path); err != nil {
			return err
		}
	}
	if err := manage(ctx, "daemon-reload"); err != nil {
		return err
	}
	forget(ctx, "")
	return nil
}

// ofCook returns every path in the folder of the units that is cook's by its name.
func ofCook(home string) ([]string, error) {
	folder := Folder(home)
	if target, err := filepath.EvalSymlinks(folder); err == nil {
		folder = target // WalkDir doesn't follow a link
	}
	var paths []string
	err := filepath.WalkDir(folder, func(path string, entry fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(prefixes(), func(prefix string) bool { return strings.HasPrefix(entry.Name(), prefix) }) {
			return nil
		}
		paths = append(paths, path)
		if entry.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	return paths, err
}
