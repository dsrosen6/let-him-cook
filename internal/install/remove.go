package install

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
)

// Commands are root commands that take something away.
type Commands []rootCommand

// Show prints them as they would be typed.
func (c Commands) Show(out io.Writer) {
	for _, command := range c {
		fmt.Fprintf(out, "  %s", quote(command.argv))
		if command.when != "" {
			fmt.Fprintf(out, "   (%s)", command.when)
		}
		fmt.Fprintln(out)
	}
}

// Run runs one after the other, up to the first that fails.
func (c Commands) Run(ctx context.Context, out io.Writer) error {
	for _, command := range c {
		if err := command.run(ctx, out); err != nil {
			return err
		}
	}
	return nil
}

// Belongs returns an error when the installation on this server is that of another
// account than the one that asks. The command is the one to run from there.
func Belongs(command string) error {
	info, err := os.Lstat(jobunit.TokenPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if owner, ok := info.Sys().(*syscall.Stat_t); ok && int(owner.Uid) != os.Getuid() {
		return fmt.Errorf("cook on this server was installed from another account, with the user number %d; run %s there", owner.Uid, command)
	}
	return nil
}

// oneOfOurs is the name of a job unit's file, or of the folder with a person's own
// settings for it or for one run of it.
var oneOfOurs = regexp.MustCompile(`^let-him-cook-(session|check|folder)@.*\.service(\.d)?$`)

// Removal returns the root commands that take away what is there of what Run makes, and
// what the job units made. Stays names what only looks like it.
func Removal(ctx context.Context) (commands Commands, stays []string, err error) {
	add := func(argv ...string) {
		commands = append(commands, rootCommand{argv: append([]string{"sudo"}, argv...)})
	}

	// The rule goes first, because it must never be there without the units that it names.
	// Only root can see whether it is.
	add("rm", "-f", jobunit.RulePath)
	if _, err := exec.LookPath("pkaction"); err == nil {
		add("systemctl", "reload-or-restart", "polkit.service")
	}

	entries, err := os.ReadDir(jobunit.UnitFolder)
	if err != nil {
		return nil, nil, fmt.Errorf("looking for the job units: %w", err)
	}
	var units []string
	for _, entry := range entries {
		if oneOfOurs.MatchString(entry.Name()) {
			units = append(units, filepath.Join(jobunit.UnitFolder, entry.Name()))
		}
	}
	if len(units) > 0 {
		add(append([]string{"rm", "-rf"}, units...)...)
		add("systemctl", "daemon-reload")
	}

	var folders []string
	for _, folder := range []string{jobunit.State, jobunit.Cache} {
		if _, err := os.Lstat(folder); err == nil {
			folders = append(folders, WithTarget(folder)...)
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, nil, err
		}
	}
	if len(folders) > 0 {
		// Whatever somebody mounted in there isn't cook's.
		add(append([]string{"rm", "-rf", "--one-file-system"}, folders...)...)
	}

	exists, err := accountExists(ctx)
	if errors.Is(err, errNotOurs) {
		return commands, append(stays, fmt.Sprintf("The account %s, because cook didn't make it.", jobunit.Account)), nil
	}
	if err != nil {
		return nil, nil, err
	}
	switch left, err := groupIsThere(ctx); {
	case err != nil:
		return nil, nil, err
	case exists:
		add("userdel", jobunit.Account)
		commands = append(commands, rootCommand{argv: []string{"sudo", "groupdel", jobunit.Account},
			needed: groupIsThere, when: "only if the group is still there by then"})
	case left:
		// Nothing marks a group as cook's, and with one that was there before, cook install
		// stops at making the account.
		stays = append(stays, fmt.Sprintf("The group %s, because without its account nothing shows who made it. If it was cook: sudo groupdel %s", jobunit.Account, jobunit.Account))
	}
	return commands, stays, nil
}

// WithTarget returns a path, and before it where it leads if it is a link.
func WithTarget(path string) []string {
	if info, err := os.Lstat(path); err == nil && info.Mode()&fs.ModeSymlink != 0 {
		if target, err := filepath.EvalSymlinks(path); err == nil {
			return []string{target, path}
		}
	}
	return []string{path}
}

// groupIsThere says whether the group of the job account exists. On most servers userdel
// deletes it as well.
func groupIsThere(ctx context.Context) (bool, error) {
	err := exec.CommandContext(ctx, "getent", "group", jobunit.Account).Run()
	if failed, ok := errors.AsType[*exec.ExitError](err); ok && failed.ExitCode() == 2 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking for the group of the job account: %w", err)
	}
	return true, nil
}

// DropPrograms returns the command that deletes files which this account can't.
func DropPrograms(paths []string) Commands {
	if len(paths) == 0 {
		return nil
	}
	return Commands{{argv: append([]string{"sudo", "rm", "-f"}, paths...)}}
}

// ActiveUnits returns the job units that go now.
func ActiveUnits(ctx context.Context) ([]string, error) {
	said, err := exec.CommandContext(ctx, "systemctl", "list-units", "--no-legend", "--plain",
		"--state=active,activating,deactivating,reloading", "let-him-cook-*").Output()
	if err != nil {
		return nil, fmt.Errorf("asking systemd for the job units that go: %w", err)
	}
	var units []string
	for line := range strings.Lines(string(said)) {
		if fields := strings.Fields(line); len(fields) > 0 {
			units = append(units, fields[0])
		}
	}
	return units, nil
}
