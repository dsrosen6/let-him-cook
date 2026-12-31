package remove

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/dsrosen6/let-him-cook/internal/github"
	"github.com/dsrosen6/let-him-cook/internal/install"
	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
	"github.com/dsrosen6/let-him-cook/internal/token"
	"golang.org/x/sys/unix"
)

// claudeTokens is the page with the tokens of a Claude subscription.
const claudeTokens = "https://claude.ai/settings/claude-code"

// Server is where cook is taken off.
type Server struct {
	Home   string
	GitHub github.Server
	Now    time.Time
	// Runner returns that of a repo. It is one that works without Claude Code.
	Runner func(repo string) (run.Runner, error)
}

// All removes cook from the server, after it has shown what that means and asked. It
// needs no part of the installation, so it also does for one that stopped halfway.
func (s Server) All(ctx context.Context, ask *Asker) error {
	out := ask.Out
	if err := install.Belongs("cook uninstall"); err != nil {
		return err
	}
	repos, err := run.Repos(s.Home)
	if err != nil {
		return err
	}
	if err := EndRuns(ctx, ask, s.Home, repos...); err != nil {
		return err
	}
	work, err := s.keepWork(ctx, ask, repos)
	if err != nil {
		return err
	}
	// Such as one of make prompt-test, or of a killed run that couldn't be ended.
	if err := noneActive(ctx); err != nil {
		return err
	}

	commands, stays, err := install.Removal(ctx)
	if err != nil {
		return err
	}
	programs, protected, err := s.programs()
	if err != nil {
		return err
	}
	last := install.DropPrograms(protected)
	pages, oldTokens := s.pages(ctx, repos)

	fmt.Fprintln(out, "\nThis removes cook from this server for good:")
	for _, repo := range repos {
		fmt.Fprintf(out, "  - The job of %s: its timers, approved copy, logs and records, and the runner's own clone\n", repo)
	}
	fmt.Fprintf(out, "  - Every other unit of cook's in %s\n", schedule.Folder(s.Home))
	folders := install.WithTarget(job.ServerFolder(s.Home))
	fmt.Fprintf(out, "  - %s, with the GitHub App's key, the choice of cook notify, the usage figures and the version of cook that an update kept\n", strings.Join(folders, " and "))
	for _, program := range programs {
		fmt.Fprintf(out, "  - The program %s\n", program)
	}
	fmt.Fprintln(out, "\nThese commands need root. They remove the rule, the job units, the Claude token, the workspaces, the cache and the job account:")
	commands.Show(out)
	last.Show(out)
	work.sayLost(out)
	fmt.Fprintln(out, "\nThese stay:")
	sayOnGitHub(out, s.Home, repos)
	fmt.Fprintf(out, "  - The job files in each repo, in %s, and the branches that were saved in clones.\n", job.Folder)
	fmt.Fprintln(out, "  - The plugin, Claude Code, and what the server's log says about cook.")
	for _, line := range stays {
		fmt.Fprintf(out, "  - %s\n", line)
	}
	fmt.Fprintln(out, "  - Lingering, if it is on for this account.")

	answer, err := ask.Ask(ctx, "\nRemove cook? [y/N] ")
	if err != nil {
		return fmt.Errorf("nothing was removed: %w", err)
	}
	if !slices.Contains([]string{"y", "yes"}, strings.ToLower(answer)) {
		return errors.New("nothing was removed, because the answer wasn't yes")
	}
	restore, err := seal(ctx, s.Home, "cook uninstall", work)
	if err != nil {
		return err
	}
	fmt.Fprintln(out)
	if err := commands.Run(ctx, out); err != nil {
		return errors.Join(again(err), errors.New("every schedule is off until cook resume"), restore())
	}
	for _, repo := range repos {
		if err := drop(ctx, s.Home, repo); err != nil {
			return again(err)
		}
	}
	if err := schedule.RemoveAll(ctx, s.Home); err != nil {
		return again(fmt.Errorf("removing the timers: %w", err))
	}
	for _, folder := range folders {
		if err := os.RemoveAll(folder); err != nil {
			return again(err)
		}
	}
	for _, folder := range []string{schedule.Folder(s.Home), filepath.Dir(job.ServerFolder(s.Home))} {
		dropEmpty(folder, s.Home)
	}
	// The last, because everything before it can be tried again only with the program.
	var left error
	for _, program := range programs {
		if slices.Contains(protected, program) {
			continue
		}
		if err := os.Remove(program); err != nil && !errors.Is(err, fs.ErrNotExist) {
			left = errors.Join(left, fmt.Errorf("%w; delete that file by hand", err))
		}
	}
	if err := last.Run(ctx, out); err != nil {
		left = errors.Join(left, fmt.Errorf("%w; run that command by hand", err))
	}
	if left != nil {
		left = fmt.Errorf("all but the program is removed: %w", left)
	} else {
		fmt.Fprintln(out, "\ncook is removed from this server.")
	}
	s.farewell(out, repos, pages, oldTokens)
	return left
}

func again(err error) error { return fmt.Errorf("%w; fix that and run cook uninstall again", err) }

// keepWork rescues and offers the work of each repo.
func (s Server) keepWork(ctx context.Context, ask *Asker, repos []string) (kept, error) {
	var all kept
	here, _ := job.CurrentRepo(ctx) // it can be run anywhere
	for _, repo := range repos {
		r, err := s.Runner(repo)
		if err != nil {
			return kept{}, err
		}
		var unsaved []string
		unfetched, err := r.Rescue(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return kept{}, errors.New("nothing was removed, because it was interrupted")
			}
			// Without the job units, nobody can.
			fmt.Fprintf(ask.Out, "What a killed run of %s left can't be kept: %v\nTo try that again, stop here and run cook install first.\n", repo, err)
			unsaved = []string{repo + ": What a killed run made after its last step that was kept"}
		}
		clone := ""
		if strings.EqualFold(here, repo) {
			if clone, err = os.Getwd(); err != nil {
				return kept{}, err
			}
		}
		k, err := saveWork(ctx, ask, s.Home, repo, clone)
		if err != nil {
			return kept{}, err
		}
		k.lost = append(k.lost, unsaved...)
		k.addUnfetched(repo, unfetched)
		all.add(k)
	}
	return all, nil
}

func noneActive(ctx context.Context) error {
	units, err := install.ActiveUnits(ctx)
	if err != nil {
		return err
	}
	if len(units) > 0 {
		return fmt.Errorf("nothing was removed, because these job units go on, and no run that cook knows has them: %s; "+
			"wait until they have ended, or end them with: systemctl stop %s", strings.Join(units, ", "), strings.Join(units, " "))
	}
	return nil
}

// programs returns the files that are cook: this one, those that timers start, and the
// link on PATH that leads to one of them. Protected are those that only root can delete.
func (s Server) programs() (all, protected []string, err error) {
	named, err := schedule.Programs(s.Home)
	if err != nil {
		return nil, nil, fmt.Errorf("looking which programs the timers start: %w", err)
	}
	if this, err := os.Executable(); err == nil {
		named = append([]string{this}, named...)
	}
	add := func(path string) {
		if _, err := os.Lstat(path); err != nil || slices.Contains(all, path) {
			return
		}
		all = append(all, path)
		if unix.Access(filepath.Dir(path), unix.W_OK) != nil {
			protected = append(protected, path)
		}
	}
	// Another program that is called cook stays.
	if typed, err := exec.LookPath("cook"); err == nil {
		// It can also be the same file, with a link further up in its path.
		info, err := os.Lstat(typed)
		if real, realErr := filepath.EvalSymlinks(typed); err == nil && realErr == nil && info.Mode()&fs.ModeSymlink != 0 && slices.Contains(named, real) {
			add(typed)
		}
	}
	for _, path := range named {
		add(path)
	}
	return all, protected, nil
}

// pages returns where a person ends what the App can do, and whether there is a token
// from before cook had an App.
func (s Server) pages(ctx context.Context, repos []string) (pages github.Pages, oldTokens bool) {
	var app github.App // which stays empty when there is none, or it is damaged
	if text, err := os.ReadFile(token.AppPath(s.Home)); err == nil {
		_ = json.Unmarshal(text, &app)
	}
	for _, repo := range repos {
		if _, err := os.Lstat(filepath.Join(job.StateFolder(s.Home, repo), "github-token")); err == nil {
			oldTokens = true
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return s.GitHub.Leave(ctx, app, s.Now), oldTokens
}

// farewell says how to revoke both tokens. Deleting them here ends neither.
func (s Server) farewell(out io.Writer, repos []string, pages github.Pages, oldTokens bool) {
	name := "The GitHub App of this server"
	if pages.App != "" {
		name = "The GitHub App " + pages.App
	}
	key := "the key that was on this server"
	if pages.Key != "" {
		key = "the key " + pages.Key
	}
	fmt.Fprintf(out, `
What was on this server still works elsewhere until it is revoked:

1. %s, on its settings page:
     %s
   If nothing else uses the App, choose "Advanced", then "Delete GitHub App". That also
   ends its keys and takes it off every repo.
   If another server uses it, choose "Credentials" and delete %s.
   GitHub keeps the last key of an App, so make a new one first if that is the only one.
   To only uninstall it from your repos:
     %s
`, name, pages.Settings, key, pages.Installs)
	var others []string
	for _, repo := range repos {
		owner, _, _ := strings.Cut(repo, "/")
		if page := s.GitHub.InstallsOf(owner); !strings.EqualFold(owner, pages.Owner) && !slices.Contains(others, page) {
			others = append(others, page)
		}
	}
	for _, page := range others {
		fmt.Fprintf(out, "     %s   (if that is an organization)\n", page)
	}
	fmt.Fprintf(out, "2. The Claude token, under \"Authorization tokens\":\n     %s\n", claudeTokens)
	if oldTokens {
		fmt.Fprintf(out, "3. The GitHub token from before cook had an App:\n     %s/settings/personal-access-tokens\n", s.GitHub.Git)
	}
	fmt.Fprintf(out, "\nLingering is left as it is for this account, because other things may rely on it. To turn it off: loginctl disable-linger %s\n", accountName())
}

func accountName() string {
	account, err := user.Current()
	if err != nil {
		return "NAME"
	}
	return account.Username
}
