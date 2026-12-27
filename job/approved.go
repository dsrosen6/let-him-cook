package job

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var githubRemote = regexp.MustCompile(
	`^(?i:https://(?:[^/@]*@)?github\.com/|(?:ssh://)?git@github\.com[:/])([A-Za-z0-9_-]+)/([A-Za-z0-9._-]+?)(?:\.git)?/?$`)

// RepoName returns the owner and name of a repo, such as owner/repo, from the
// address of its remote. The address isn't in the error, because it can hold a
// password.
func RepoName(remote string) (string, error) {
	match := githubRemote.FindStringSubmatch(remote)
	if match == nil || match[2] == "." || match[2] == ".." {
		return "", errors.New("the remote named origin isn't a repo on github.com; " +
			"set it with: git remote set-url origin https://github.com/OWNER/REPO.git")
	}
	return match[1] + "/" + match[2], nil
}

// approvedPath is one file, so an update replaces the whole copy or nothing.
// It is in the folder that the test of the job unit looks for from inside.
func approvedPath(home, repo string) string {
	// GitHub ignores case in names, so two spellings are one repo.
	return filepath.Join(home, ".local/state/let-him-cook/repos", strings.ToLower(repo), "approved.json")
}

// Approved returns the approved copy of a repo's job files, as they were
// written. The error is fs.ErrNotExist when nothing was approved yet.
func Approved(home, repo string) (Files, error) {
	content, err := os.ReadFile(approvedPath(home, repo))
	if err != nil {
		return nil, err
	}
	var files Files
	if err := json.Unmarshal(content, &files); err != nil {
		return nil, fmt.Errorf("reading %s: %w", approvedPath(home, repo), err)
	}
	return files, nil
}

// Approve replaces the approved copy of a repo's job files.
func Approve(home, repo string, files Files) error {
	content, err := json.Marshal(files)
	if err != nil {
		return err
	}
	path := approvedPath(home, repo)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// CreateTemp makes a file that only this account can read.
	file, err := os.CreateTemp(filepath.Dir(path), ".approved-")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name()) // fails once the file has its real name
	defer file.Close()
	if _, err := file.Write(content); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}
