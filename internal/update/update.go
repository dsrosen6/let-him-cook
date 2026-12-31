// Package update puts another version of cook in the place of the one that is installed.
package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/dsrosen6/let-him-cook/internal/claude"
	"github.com/dsrosen6/let-him-cook/internal/github"
	"github.com/dsrosen6/let-him-cook/internal/install"
	"github.com/dsrosen6/let-him-cook/internal/job"
	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/remove"
	"github.com/dsrosen6/let-him-cook/internal/run"
	"github.com/dsrosen6/let-him-cook/internal/schedule"
	"golang.org/x/sys/unix"
)

// Server is where cook is updated.
type Server struct {
	Home    string
	Version string // of this cook
	GitHub  github.Server
	Ask     *remove.Asker
}

// change is one version of cook taking the place of another.
type change struct {
	Server
	program   string // the file that is cook
	now, next about
	candidate string // the file with the next version
	undo      bool
}

func previousPath(home string) string {
	return filepath.Join(job.ServerFolder(home), "previous", "cook")
}
func downloadPath(home string) string {
	return filepath.Join(job.ServerFolder(home), "download", "cook")
}

// Update brings the plugin up to date and then cook to the plugin's version, after it has
// shown what that means and asked.
func (s Server) Update(ctx context.Context) error {
	c, end, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	out := s.Ask.Out

	plugin, found, err := claude.FindPlugin(ctx)
	if err != nil {
		return err
	}
	if !found {
		return errors.New("the plugin let-him-cook isn't installed, and cook update takes the version and the checksum from it; install it with: " + claude.HowToGetPlugin)
	}
	had := plugin.Version
	if plugin, err = plugin.Update(ctx); err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	if plugin.Version != had {
		fmt.Fprintf(out, "The plugin was updated from version %s to %s.\n", job.Printable(had), job.Printable(plugin.Version))
	}
	order, err := Compare(plugin.Version, s.Version)
	if err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	if order < 0 {
		return fmt.Errorf("the newest plugin has version %s, and this cook is newer with %s, so nothing was changed; "+
			"to go back to the version before the last update, run: cook update --undo", plugin.Version, s.Version)
	}
	name := "cook-linux-" + runtime.GOARCH
	want, err := checksum(plugin, name)
	if err != nil {
		return err
	}
	have, err := sum(c.program)
	if err != nil {
		return err
	}
	if have == want {
		return c.onlyTheRest(ctx)
	}

	c.candidate = downloadPath(s.Home)
	fmt.Fprintf(out, "Downloading version %s of cook.\n", plugin.Version)
	if err := s.download(ctx, "v"+plugin.Version, name, want, c.candidate); err != nil {
		return fmt.Errorf("nothing was changed: %w", err)
	}
	if c.next, err = aboutProgram(ctx, c.candidate); err != nil {
		return fmt.Errorf("version %s can't work on this server, so nothing was changed: %w", plugin.Version, err)
	}
	if order == 0 {
		fmt.Fprintf(out, "\n%s isn't the program that was published as version %s. You may have built it yourself. This puts the published one in its place.\n", c.program, s.Version)
	} else {
		s.sayNew(ctx, plugin.Version)
	}
	return c.make(ctx)
}

// Undo puts the version from before the last update back.
func (s Server) Undo(ctx context.Context) error {
	c, end, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer end()
	c.undo, c.candidate = true, previousPath(s.Home)
	previous, err := sum(c.candidate)
	if err == nil {
		var have string
		if have, err = sum(c.program); have == previous { // an update stopped right before its end
			err = fs.ErrNotExist
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("this server keeps no older version of cook, so nothing was changed; cook update keeps the one that it replaces, and an undo uses that up")
	}
	if err != nil {
		return err
	}
	if c.next, err = aboutProgram(ctx, c.candidate); err != nil {
		return fmt.Errorf("the older version can't work on this server any more, so nothing was changed: %w", err)
	}
	fmt.Fprintf(s.Ask.Out, "This goes back from version %s of cook to version %s. The plugin stays as it is.\n", s.Version, c.next.Version)
	return c.make(ctx)
}

// begin looks whether cook can be replaced here, and keeps others from trying.
func (s Server) begin(ctx context.Context) (c change, end func(), err error) {
	fail := func(err error) (change, func(), error) { return change{}, nil, err }
	if err := install.Belongs("cook update"); err != nil {
		return fail(err)
	}
	if gone := install.MissingUnits(); len(gone) > 0 {
		return fail(fmt.Errorf("cook isn't installed on this server as a whole, so nothing was changed; this is missing: %s; run: cook install", strings.Join(gone, ", ")))
	}
	program, err := os.Executable()
	if err != nil {
		return fail(err)
	}
	started, err := schedule.Programs(s.Home)
	if err != nil {
		return fail(fmt.Errorf("looking which cook the timers start: %w", err))
	}
	if i := slices.IndexFunc(started, func(other string) bool { return other != program }); i >= 0 {
		return fail(fmt.Errorf("the timers start %s, and this cook is %s, so nothing was changed; "+
			"run cook update with that one, or have the timers start this one: run %s apply in a clone of each repo that has a job", started[i], program, program))
	}
	if unix.Access(filepath.Dir(program), unix.W_OK) != nil {
		return fail(fmt.Errorf("this account can't replace %s, so nothing was changed; move it to a folder of your own, such as ~/.local/bin, "+
			"then run cook apply in a clone of each repo that has a job", program))
	}
	claim, err := run.BeginUpdate(s.Home)
	if err != nil {
		return fail(err)
	}
	drop := func() { _ = os.RemoveAll(filepath.Dir(downloadPath(s.Home))) }
	drop() // what a killed update left
	now, err := aboutThis(ctx, s.Home, s.Version)
	if err != nil {
		claim.Close()
		return fail(err)
	}
	return change{Server: s, program: program, now: now}, func() { drop(); claim.Close() }, nil
}

// onlyTheRest is for a cook that is up to date. An update that was killed can have left
// the timers as they were.
func (c change) onlyTheRest(ctx context.Context) error {
	fmt.Fprintf(c.Ask.Out, "cook is up to date, with version %s.\n", c.Version)
	if err := setUpTimers(ctx, c.Ask.Out, c.Home); err != nil {
		return fmt.Errorf("setting up the timers: %w; run cook apply in a clone of that repo", err)
	}
	if c.now.Root.Missing {
		return errors.New("the parts of cook that need root aren't those of this version; put them right with: cook install")
	}
	return nil
}

// checksum returns what the plugin says that a download has to have.
func checksum(plugin claude.Plugin, name string) (string, error) {
	path := filepath.Join(plugin.Folder, "checksums.txt")
	text, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("the plugin %s has no checksums.txt, so nothing can show that a download is the right one, and nothing was changed; "+
			"only a released plugin has one. Install that with: %s", job.Printable(plugin.ID), claude.HowToGetPlugin)
	}
	if err != nil {
		return "", err
	}
	for line := range strings.Lines(string(text)) {
		if sum, file, found := strings.Cut(strings.TrimSpace(line), "  "); found && file == name {
			return sum, nil
		}
	}
	return "", fmt.Errorf("version %s has no %s, so there is none for this kind of server, and nothing was changed", job.Printable(plugin.Version), name)
}

func sum(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// download gets a published program, which can't be run unless its checksum is right.
func (s Server) download(ctx context.Context, tag, name, want, to string) (err error) {
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	file, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	err = s.GitHub.Download(ctx, tag, name, file)
	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("downloading %s of %s: %w", name, tag, err)
	}
	got, err := sum(to)
	if err != nil {
		return err
	}
	if got != want {
		return fmt.Errorf("the download %s of %s has the checksum %s, and the plugin says %s, so it isn't what was released; "+
			"try again, and if that doesn't help, report it at %s", name, tag, got, want, strings.TrimSuffix(s.GitHub.ReleasesPage(), "/releases")+"/issues")
	}
	return os.Chmod(to, 0o755) // the job account has to be able to run it
}

// sayNew prints the notes of each release after this version, up to the new one.
func (s Server) sayNew(ctx context.Context, version string) {
	out := s.Ask.Out
	fmt.Fprintf(out, "\nWhat is new from version %s to %s:\n", s.Version, version)
	releases, err := s.GitHub.Releases(ctx)
	if err != nil {
		fmt.Fprintf(out, "  The release notes can't be shown: %v\n  Read them at %s\n", err, s.GitHub.ReleasesPage())
		return
	}
	shown := false
	for _, r := range releases {
		is, found := strings.CutPrefix(r.Tag, "v")
		since, sinceErr := Compare(is, s.Version)
		until, untilErr := Compare(is, version)
		if !found || r.Draft || sinceErr != nil || untilErr != nil || since <= 0 || until > 0 {
			continue
		}
		shown = true
		fmt.Fprintf(out, "\n  Version %s\n", is)
		for line := range strings.Lines(strings.ReplaceAll(strings.TrimSpace(r.Notes), "\r\n", "\n")) {
			fmt.Fprintf(out, "    %s\n", job.Printable(strings.TrimSuffix(line, "\n")))
		}
	}
	if !shown {
		fmt.Fprintf(out, "  The release notes aren't there. Look at %s\n", s.GitHub.ReleasesPage())
	}
}

// make shows what the change means, asks, and makes it.
func (c change) make(ctx context.Context) error {
	out := c.Ask.Out
	if err := c.readable(c.next); err != nil {
		return err
	}
	added := without(c.next.Settings, c.now.Settings)
	gone := without(c.now.Settings, c.next.Settings)
	saySettings(out, "These settings are new for the job files:", added)
	saySettings(out, "These settings don't exist in that version:", gone)
	if len(added)+len(gone) == 0 {
		fmt.Fprintln(out, "\nThe settings of the job files are the same.")
	}
	root := c.next.Root.Missing || c.next.Root.Text != c.now.Root.Text
	if root {
		fmt.Fprintln(out, "\nParts that need root are different in that version. These commands put its own there:")
		c.next.Root.Show(out)
		fmt.Fprintln(out, "\nFirst this waits for the end of every run that is going, and no new one starts until the change is made. Ctrl-C calls it off while it waits.")
	} else {
		fmt.Fprintln(out, "\nNothing in it needs root. A run that is going keeps the version that it started with, and the next one has the new version.")
	}
	question := fmt.Sprintf("\nUpdate cook from version %s to %s? [y/N] ", c.Version, c.next.Version)
	if c.undo {
		question = fmt.Sprintf("\nGo back from version %s of cook to %s? [y/N] ", c.Version, c.next.Version)
	}
	answer, err := c.Ask.Ask(ctx, question)
	if err != nil {
		return fmt.Errorf("cook wasn't changed: %w", err)
	}
	if !slices.Contains([]string{"y", "yes"}, strings.ToLower(answer)) {
		return errors.New("cook wasn't changed, because the answer wasn't yes")
	}

	fmt.Fprintln(out)
	if root {
		err = c.withRoot(ctx)
	} else if err = c.test(ctx); err != nil {
		if ctx.Err() != nil {
			err = errors.New("it was interrupted, so nothing was changed")
		} else {
			err = fmt.Errorf("nothing was changed: %w", err)
		}
	} else {
		err = c.replace(ctx)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "cook is version %s now.\n", c.next.Version)
	// Whatever happens to the timers, they start the same file as before.
	if err := step(context.WithoutCancel(ctx), c.program, stepTimers, out); err != nil {
		return fmt.Errorf("the timers couldn't be set up the way version %s has them: %w; run cook apply in a clone of that repo", c.next.Version, err)
	}
	if c.undo {
		fmt.Fprintln(out, "To have the newer version again, run: cook update")
	} else {
		fmt.Fprintf(out, "To go back to version %s, run: cook update --undo\n", c.Version)
	}
	return nil
}

func without(all, others []string) []string {
	return slices.DeleteFunc(slices.Clone(all), func(s string) bool { return slices.Contains(others, s) })
}

func saySettings(out io.Writer, title string, settings []string) {
	if len(settings) == 0 {
		return
	}
	fmt.Fprintf(out, "\n%s\n", title)
	for _, s := range settings {
		fmt.Fprintf(out, "  - %s\n", s)
	}
}

// readable returns an error when a version can't read every approved copy.
func (c change) readable(next about) error {
	if len(next.Unread) == 0 {
		return nil
	}
	var text strings.Builder
	fmt.Fprintf(&text, "nothing was changed, because version %s can't read every approved copy:", next.Version)
	for _, u := range next.Unread {
		fmt.Fprintf(&text, "\nIn that of %s, %s", u.Repo, u.Why)
	}
	command := "cook update"
	if c.undo {
		command += " --undo"
	}
	fmt.Fprintf(&text, "\nCorrect that in the job files, commit it, run cook apply, and then %s again", command)
	return errors.New(text.String())
}

// test has the next version attack the job unit from inside.
func (c change) test(ctx context.Context) error {
	fmt.Fprintf(c.Ask.Out, "Version %s tests the job unit:\n", c.next.Version)
	if err := step(ctx, c.candidate, stepTest, c.Ask.Out); err != nil {
		return fmt.Errorf("version %s doesn't pass the test of the job unit: %w", c.next.Version, err)
	}
	return nil
}

// withRoot makes a change of the parts that need root, while nothing uses them. After an
// error, they are as before.
func (c change) withRoot(ctx context.Context) error {
	out := c.Ask.Out
	gate, err := run.CloseGate(c.Home)
	if err != nil {
		return err
	}
	defer gate.Open()
	err = gate.AwaitIdle(ctx, install.ActiveUnits, out)
	if ctx.Err() != nil {
		return errors.New("it was called off, so nothing was changed, and runs can start again")
	}
	if err != nil {
		return fmt.Errorf("nothing was changed: waiting for the end of all runs: %w", err)
	}
	// From here on, stopping halfway would leave the server without a job unit that works.
	ctx = context.WithoutCancel(ctx)
	signal.Ignore(syscall.SIGHUP)

	fmt.Fprintln(out, "No run is going.")
	err = c.next.Root.Run(ctx, out)
	if err == nil {
		err = c.test(ctx)
	}
	if err == nil {
		err = c.replace(ctx)
	}
	if err == nil {
		return nil
	}
	fmt.Fprintf(out, "\nThat didn't work: %v\nPutting the parts of version %s back:\n", err, c.Version)
	if backErr := c.putBack(ctx); backErr != nil {
		return fmt.Errorf("%w\ncook is still version %s, but its own parts couldn't be put back: %w; do that with: cook install", err, c.Version, backErr)
	}
	return fmt.Errorf("%w\ncook is still version %s, and its own parts are back", err, c.Version)
}

func (c change) putBack(ctx context.Context) error {
	parts, err := install.RootParts(ctx) // again, because they depend on what is there
	if err != nil {
		return err
	}
	if err := parts.Run(ctx, c.Ask.Out); err != nil {
		return err
	}
	return install.Test(ctx, c.Ask.Out, c.Home, jobunit.Systemd{})
}

// replace puts the next version in the place of this one. An update keeps this one, and
// an undo uses up the one that was kept.
func (c change) replace(ctx context.Context) error {
	// An approved copy can have changed since the question.
	next, err := aboutProgram(ctx, c.candidate)
	if err != nil {
		return err
	}
	if err := c.readable(next); err != nil {
		return err
	}
	if !c.undo {
		if err := put(c.program, previousPath(c.Home)); err != nil {
			return fmt.Errorf("keeping version %s: %w", c.Version, err)
		}
	}
	if err := put(c.candidate, c.program); err != nil {
		return fmt.Errorf("replacing %s: %w", c.program, err)
	}
	if c.undo {
		if err := os.RemoveAll(filepath.Dir(previousPath(c.Home))); err != nil {
			fmt.Fprintf(c.Ask.Out, "The version that was kept is still there: %v\n", err)
		}
	}
	return nil
}

// put copies a program to a path, where the whole new file replaces the old one at once.
// Whatever runs from the old one goes on with that.
func put(from, to string) (err error) {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	beside := filepath.Join(filepath.Dir(to), "."+filepath.Base(to)+".update")
	if err := os.Remove(beside); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	out, err := os.OpenFile(beside, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Chmod(0o755) // whatever the umask is
	}
	if err == nil {
		err = out.Sync()
	}
	if err = errors.Join(err, out.Close()); err == nil {
		err = os.Rename(beside, to)
	}
	if err != nil {
		_ = os.Remove(beside)
	}
	return err
}
