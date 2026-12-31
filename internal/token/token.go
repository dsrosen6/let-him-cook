// Package token has a person type in how the runner signs in to GitHub and Claude, checks
// it, and keeps each in a file that only the maintainer's account can read.
package token

import (
	"context"
	"encoding/json/v2"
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

	"github.com/dsrosen6/let-him-cook/internal/github"
	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
)

// Token is one of the two secrets: the GitHub App with its private key, or the Claude
// token.
type Token struct {
	Name    string // such as "the Claude token"
	Command string // the command that replaces it

	path  string
	ready func() error // whether it can be saved
	how   string       // a person makes one
	// ask has the person type it, and returns it as it is saved. What has the wrong
	// format is an error, so that it isn't sent to the wrong company.
	ask    func(ctx context.Context, terminal *os.File, out io.Writer) (string, error)
	asking string // said while it is checked
	check  func(ctx context.Context, text string) error
	save   func(text string) error
	// about says what there is to know about the saved one, in lines of its own. It can
	// find that something is still to be done elsewhere.
	about func(ctx context.Context) (string, error)
}

// AppPath is the file with the GitHub App of this server and its private key.
func AppPath(home string) string { return filepath.Join(job.ServerFolder(home), "github-app.json") }

// GitHub is the App as which the runner reads and changes every repo on this server. Its
// place on GitHub is checked for the one repo.
func GitHub(server github.Server, home, repo string, now func() time.Time) (Token, error) {
	workflows, err := mayChangeWorkflows(home, repo)
	if err != nil {
		return Token{}, err
	}
	path := AppPath(home)
	owner, _, _ := strings.Cut(repo, "/")
	read := func(text string) (app github.App, err error) {
		if json.Unmarshal([]byte(text), &app) != nil { // whose error can quote the key
			err = fmt.Errorf("%s is damaged; enter the GitHub App again with: cook app", path)
		}
		return app, err
	}
	replaced := ""
	if _, err := os.Stat(path); err == nil {
		replaced = "\n\nThis server has an App already. Another one takes its place for every repo on this server,\n" +
			"and the runner no longer knows the pull requests that it opened as the old one."
	}
	return Token{
		Name:    "the GitHub App",
		Command: "cook app",
		path:    path,
		ready:   func() error { return nil },
		how: fmt.Sprintf(`All that the runner does on GitHub comes from the bot of this App. One App of your own does
for all your repos on this server, so skip the first step if you have one.

1. Create it with this link. Everything is filled in, and you can give it another name.

  %s

   For a repo, it gets write access to: %s
   GitHub adds read access to Metadata. It needs nothing else, and no webhook.
2. On the App's settings page, which opens then, note the Client ID. In the menu on the
   left, choose "Credentials", then "Key pairs", then "New key". A file with the private key
   downloads by itself. Delete that file once the key is saved here.
3. In the same menu, choose "Install App", and install it for
   "Only select repositories", and choose %s.
   If %s is an organization, make the App public first, under "Advanced". Then one of
   its owners or an admin of the repo has to install it. The owners can turn that off for
   admins. Whoever can't install it can ask for it there.`,
			server.NewAppLink(repo, workflows), github.Needs(workflows), repo, owner) + replaced,
		ask: func(ctx context.Context, terminal *os.File, out io.Writer) (string, error) {
			var app github.App
			var err error
			if app.ClientID, err = readLine(ctx, terminal, out, "Client ID: "); err != nil {
				return "", err
			}
			if app.Key, err = readHidden(ctx, terminal, out, "Paste all that is in the file with the private key. It isn't shown: ", wholeKey); err != nil {
				return "", err
			}
			if problem := app.Problem(); problem != "" {
				return "", errors.New(problem)
			}
			text, err := json.Marshal(app)
			return string(text), err
		},
		asking: "Asking GitHub about the App.",
		check: func(ctx context.Context, text string) error {
			app, err := read(text)
			if err != nil {
				return err
			}
			return server.CheckApp(ctx, app, now())
		},
		save: func(text string) error { return job.Keep(path, []byte(text+"\n")) },
		about: func(ctx context.Context) (string, error) {
			text, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			app, err := read(string(text))
			if err != nil {
				return "", err
			}
			name, more, err := server.CheckInstalled(ctx, app, repo, workflows, now())
			if err != nil {
				if _, ok := errors.AsType[github.NotReady](err); !ok {
					return "", err
				}
				return "", fmt.Errorf("%w\nThis server has the App and its key, so nothing has to be entered again. Once that is done, run: cook install", err)
			}
			said := fmt.Sprintf("The App %s is installed on %s, with all the permissions that the runner needs.\n", name, repo)
			if len(more) > 0 {
				said += "It has others too, which the runner never uses, so take them away in the App's settings: " + strings.Join(more, ", ") + "\n"
			}
			return said, nil
		},
	}, nil
}

// wholeKey says whether a private key was typed to its end. Anything that doesn't start
// like one is over with its first line.
func wholeKey(typed string) bool {
	return !strings.HasPrefix(strings.TrimSpace(typed), "-----BEGIN ") || strings.Contains(typed, "\n-----END ")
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

var claudeFormat = regexp.MustCompile(`^sk-ant-oat[A-Za-z0-9_-]+$`)

// Claude is the token with which every session on the server signs in.
func Claude(home string, now time.Time, check func(ctx context.Context, text string) error) Token {
	const day = time.DateOnly
	endPath := jobunit.TokenEndPath(home)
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
		ask: func(ctx context.Context, terminal *os.File, out io.Writer) (string, error) {
			text, err := readHidden(ctx, terminal, out, "Paste it here. It isn't shown: ", func(string) bool { return true })
			if err == nil && !claudeFormat.MatchString(text) {
				err = errors.New("that isn't a token from claude setup-token, which starts with sk-ant-oat")
			}
			return text, err
		},
		asking: "Asking Claude for one word with it.",
		check:  check,
		save: func(text string) error {
			if err := overwrite(jobunit.TokenPath(), text+"\n"); err != nil {
				return err
			}
			const life = 365 * 24 * time.Hour
			return job.Keep(endPath, []byte(now.Add(life).Format(day)+"\n"))
		},
		about: func(context.Context) (string, error) {
			text, err := os.ReadFile(endPath)
			if err != nil {
				return "Its end date isn't known. Entering a new one records it.\n", nil
			}
			end := strings.TrimSpace(string(text))
			if now.Format(day) >= end {
				return "It ended on " + end + ", so sessions can't sign in with it.\n", nil
			}
			return "It ends on " + end + ", or earlier if it was made before the day it was entered.\n", nil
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

// About says what there is to know about the saved one, in lines of its own, or what a
// person still has to do elsewhere.
func (t Token) About(ctx context.Context) (string, error) { return t.about(ctx) }

// Enter has the person type it, and saves it once it was checked. The secret is in
// nothing that this prints or returns.
func (t Token) Enter(ctx context.Context, in io.Reader, out io.Writer) error {
	if err := NeedTerminal(in); err != nil {
		return err
	}
	if err := t.ready(); err != nil {
		return err
	}
	fmt.Fprintf(out, "\nNow %s.\n%s\n\n", t.Name, t.how)
	text, err := t.ask(ctx, in.(*os.File), out)
	if err != nil {
		return fmt.Errorf("nothing was saved, because %w; try again with: %s", err, t.Command)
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
	fmt.Fprintln(out, "It works, and is saved.")
	about, err := t.About(ctx)
	fmt.Fprint(out, about)
	return err
}
