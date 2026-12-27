// Package token has a person type in the two tokens, checks them, and keeps each in
// a file that only the maintainer's account can read.
package token

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/github"
	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/jobunit"
)

// Token is one of the two tokens.
type Token struct {
	Name    string // such as "the Claude token"
	Command string // the command that replaces it

	path   string
	ready  func() error   // whether the token can be saved
	how    string         // a person makes one
	format *regexp.Regexp // keeps a token from being sent to the wrong company
	shape  string         // the format in words
	asking string         // said while it is checked
	check  func(ctx context.Context, text string) error
	save   func(text string) error
	about  func() string // what there is to say about the saved one, if anything
}

// GitHubPath is the file with the GitHub token of a repo.
func GitHubPath(home, repo string) string {
	return filepath.Join(job.StateFolder(home, repo), "github-token")
}

// GitHub is the token with which the runner reads and changes a repo.
func GitHub(server github.Server, home, repo string) (Token, error) {
	workflows, err := mayChangeWorkflows(home, repo)
	if err != nil {
		return Token{}, err
	}
	path := GitHubPath(home, repo)
	return Token{
		Name:    "the GitHub token of " + repo,
		Command: "cook token github",
		path:    path,
		ready:   func() error { return nil },
		how: "Make one with this link. Everything is filled in except the repo: under \"Repository access\",\n" +
			"choose \"Only select repositories\" and then " + repo + ".\n\n  " + server.TokenLink(repo, workflows),
		format: regexp.MustCompile(`^github_pat_[A-Za-z0-9_]+$`),
		shape:  "a fine-grained token of GitHub, which starts with github_pat_",
		asking: "Asking GitHub what it can do.",
		check: func(ctx context.Context, text string) error {
			return server.CheckToken(ctx, repo, text, workflows)
		},
		save:  func(text string) error { return job.Keep(path, []byte(text+"\n")) },
		about: func() string { return "" },
	}, nil
}

// mayChangeWorkflows says whether a person lifted the limit on CI workflow files for
// a job of the repo.
func mayChangeWorkflows(home, repo string) (bool, error) {
	files, err := job.Approved(home, repo)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w; replace the approved copy with: cook apply", err)
	}
	approved, err := job.Read(files)
	if err != nil {
		return false, fmt.Errorf("the approved copy of %s: %w", repo, err)
	}
	return slices.ContainsFunc(approved.Jobs, func(j job.Job) bool { return slices.Contains(j.Lift, job.CIWorkflows) }), nil
}

// Claude is the token with which every session on the server signs in.
func Claude(home string, now time.Time, check func(ctx context.Context, text string) error) Token {
	const day = time.DateOnly
	// Claude Code doesn't tell when a token ends.
	endPath := filepath.Join(job.ServerFolder(home), "claude-token-end")
	return Token{
		Name:    "the Claude token",
		Command: "cook token claude",
		path:    jobunit.TokenPath(),
		ready: func() error {
			_, err := os.Stat(jobunit.TokenPath())
			if errors.Is(err, fs.ErrNotExist) {
				return errors.New("this server has no place for the Claude token yet; run: cook install")
			}
			return err
		},
		how: "Make one with your Claude subscription, by running this in another terminal:\n\n" +
			"  claude setup-token",
		format: regexp.MustCompile(`^sk-ant-oat[A-Za-z0-9_-]+$`),
		shape:  "a token from claude setup-token, which starts with sk-ant-oat",
		asking: "Asking Claude for one word with it.",
		check:  check,
		save: func(text string) error {
			if err := overwrite(jobunit.TokenPath(), text+"\n"); err != nil {
				return err
			}
			const life = 365 * 24 * time.Hour
			return job.Keep(endPath, []byte(now.Add(life).Format(day)+"\n"))
		},
		about: func() string {
			text, err := os.ReadFile(endPath)
			if err != nil {
				return "Its end date isn't known. Entering a new one records it."
			}
			end := strings.TrimSpace(string(text))
			if now.Format(day) >= end {
				return "It ended on " + end + ", so sessions can't sign in with it."
			}
			return "It ends on " + end + ", or earlier if it was made before the day it was entered."
		},
	}
}

// overwrite changes what is in a file and keeps the file, because its folder belongs
// to root. A session may be about to read it, so it is never empty in between.
func overwrite(path, text string) (err error) {
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if err := file.Chmod(0o600); err != nil {
		return err
	}
	if _, err := file.WriteAt([]byte(text), 0); err != nil {
		return err
	}
	if err := file.Truncate(int64(len(text))); err != nil {
		return err
	}
	return file.Sync()
}

// Missing says whether the token was never entered.
func (t Token) Missing() (bool, error) {
	text, err := os.ReadFile(t.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, fmt.Errorf("looking for %s: %w", t.Name, err)
	}
	return strings.TrimSpace(string(text)) == "", nil
}

// About says what there is to know about the saved token, in a line of its own.
func (t Token) About() string {
	if about := t.about(); about != "" {
		return about + "\n"
	}
	return ""
}

// Enter has the person type the token, and saves it once it was checked. The token
// is in nothing that this prints or returns.
func (t Token) Enter(ctx context.Context, in io.Reader, out io.Writer) error {
	if err := NeedTerminal(in); err != nil {
		return err
	}
	if err := t.ready(); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nNow %s.\n%s\n\n", t.Name, t.how)
	text, err := readHidden(ctx, in.(*os.File), out, "Paste it here. It isn't shown: ")
	if err != nil {
		return fmt.Errorf("nothing was saved: %w", err)
	}
	if !t.format.MatchString(text) {
		return fmt.Errorf("nothing was saved, because that isn't %s; try again with: %s", t.shape, t.Command)
	}
	fmt.Fprintln(out, t.asking)
	if err := t.check(ctx, text); err != nil {
		if ctx.Err() != nil {
			err = errors.New("it was interrupted")
		}
		return fmt.Errorf("nothing was saved: %w\nThen try again with: %s", err, t.Command)
	}
	if err := t.save(text); err != nil {
		return fmt.Errorf("saving %s: %w", t.Name, err)
	}
	fmt.Fprint(out, "It works, and is saved. ", t.About(), "\n")
	return nil
}
