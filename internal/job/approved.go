package job

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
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

// CurrentRepo returns the owner and name of the repo that the current folder is a
// clone of.
func CurrentRepo(ctx context.Context) (string, error) {
	remote, err := exec.CommandContext(ctx, "git", "remote", "get-url", "origin").Output()
	if failed, ok := errors.AsType[*exec.ExitError](err); ok {
		return "", fmt.Errorf("git remote: %s; run cook inside a clone whose remote named origin is on github.com",
			Printable(strings.TrimSpace(string(failed.Stderr))))
	}
	if err != nil {
		return "", fmt.Errorf("git remote: %w", err)
	}
	return RepoName(strings.TrimSpace(string(remote)))
}

// ServerFolder is where this server keeps what belongs to no single repo. The test
// of the job unit looks for this folder from inside.
func ServerFolder(home string) string { return filepath.Join(home, ".local/state/let-him-cook") }

// StateFolder is where this server keeps what belongs to a repo.
func StateFolder(home, repo string) string {
	// GitHub ignores case in names, so two spellings are one repo.
	return filepath.Join(ServerFolder(home), "repos", strings.ToLower(repo))
}

// approvedPath is one file, so an update replaces the whole copy or nothing.
func approvedPath(home, repo string) string {
	return filepath.Join(StateFolder(home, repo), "approved.json")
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
	return Keep(approvedPath(home, repo), content)
}

// Withdraw deletes the approved copy of a repo's job files, if there is one, so that no
// new run starts. Restore puts it back.
func Withdraw(home, repo string) (restore func() error, err error) {
	path := approvedPath(home, repo)
	content, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return func() error { return nil }, nil
	}
	if err != nil {
		return nil, err
	}
	return func() error { return Keep(path, content) }, os.Remove(path)
}

// Keep replaces a whole file, or makes it. Only this account can read it.
func Keep(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// CreateTemp makes a file that only this account can read.
	file, err := os.CreateTemp(filepath.Dir(path), ".new-")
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
