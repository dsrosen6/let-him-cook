// Package install creates the parts of let-him-cook that need root.
package install

import (
	"bufio"
	"bytes"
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
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dsrosen6/let-him-cook/jobunit"
)

// oldestSystemd is the first version with PrivatePIDs=, which hides the
// server's processes from a session.
const oldestSystemd = 257

// accountComment marks the job account as made by cook.
const accountComment = "let-him-cook job account"

// checkRun is the run that tests the units. Its name stays the same, because each
// name leaves an empty workspace behind that only root can remove.
const checkRun = "install-check"

// JobUnit is where sessions and checks run.
type JobUnit interface {
	// Run starts a command for the named run and returns its exit code.
	Run(ctx context.Context, kind jobunit.Kind, run string, command []string, out io.Writer) (int, error)
}

// rootCommand is a command that needs root, with what it reads.
type rootCommand struct {
	argv  []string
	input string
}

// Run shows the root commands, runs them after a yes, and tests the job units.
func Run(ctx context.Context, in io.Reader, out io.Writer, home string, unit JobUnit) error {
	if os.Getuid() == 0 {
		return errors.New("cook install was started as root; start it from your own account, and it calls sudo itself")
	}
	if err := checkSystemd(ctx); err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, "pkaction", "--version").Run(); err != nil {
		return fmt.Errorf("asking for the version of polkit: %w; cook needs polkit to start job units without a password; "+
			"install it, on Ubuntu and Debian with: sudo apt install polkitd", err)
	}
	commands, err := plan(ctx)
	if err != nil {
		return err
	}
	tests, err := testCommands()
	if err != nil {
		return err
	}

	fmt.Fprintln(out, "These commands need root:")
	for _, c := range commands {
		show(out, c)
	}
	fmt.Fprint(out, "\nThese test the job units, and need no root once the rule is there:\n\n")
	for _, test := range tests {
		fmt.Fprintf(out, "  %s\n", test)
	}
	fmt.Fprint(out, "\nRun them? [y/N] ")
	answer, err := bufio.NewReader(in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if !slices.Contains([]string{"y", "yes"}, strings.ToLower(strings.TrimSpace(answer))) {
		return errors.New("nothing was changed, because the answer wasn't yes")
	}

	fmt.Fprintln(out)
	for _, c := range commands {
		fmt.Fprintln(out, "$", quote(c.argv))
		cmd := exec.CommandContext(ctx, c.argv[0], c.argv[1:]...)
		cmd.Stdin = strings.NewReader(c.input)
		cmd.Stdout, cmd.Stderr = out, out
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("%s: %w; fix that and run cook install again", quote(c.argv), err)
		}
	}
	for i, kind := range jobunit.Kinds() {
		fmt.Fprintln(out, "$", tests[i])
		if err := check(ctx, out, home, kind, unit); err != nil {
			return err
		}
	}
	fmt.Fprintln(out, "\nThe job account, the job units and the root rule are ready.")
	return nil
}

// testCommands returns the command that tests each kind of job unit.
func testCommands() ([]string, error) {
	var commands []string
	for _, kind := range jobunit.Kinds() {
		unit, err := kind.Unit(checkRun)
		if err != nil {
			return nil, err
		}
		commands = append(commands, strings.Join(jobunit.StartCommand(unit), " "))
	}
	return commands, nil
}

var versionLine = regexp.MustCompile(`^systemd (\d+)`)

func checkSystemd(ctx context.Context) error {
	said, err := exec.CommandContext(ctx, "systemctl", "--version").Output()
	if err != nil {
		return fmt.Errorf("asking for the version of systemd: %w; cook needs a Linux server with systemd %d or newer",
			err, oldestSystemd)
	}
	match := versionLine.FindSubmatch(said)
	if match == nil {
		return fmt.Errorf("systemctl --version printed no version of systemd; cook needs %d or newer", oldestSystemd)
	}
	version, err := strconv.Atoi(string(match[1]))
	if err != nil {
		return err
	}
	if version < oldestSystemd {
		return fmt.Errorf("this server has systemd %d, which can't hide other processes from a session; "+
			"upgrade to a system with systemd %d or newer, such as Ubuntu 26.04", version, oldestSystemd)
	}
	return nil
}

// plan returns the root commands that this server needs. Those it always
// returns do nothing the second time.
func plan(ctx context.Context) ([]rootCommand, error) {
	var commands []rootCommand

	exists, err := accountExists(ctx)
	if err != nil {
		return nil, err
	}
	if !exists {
		commands = append(commands, rootCommand{argv: []string{
			"sudo", "useradd", "--system", "--user-group", "--no-create-home", "--home-dir", "/nonexistent",
			"--shell", "/usr/sbin/nologin", "--comment", accountComment, jobunit.Account,
		}})
	}

	commands = append(commands, rootCommand{argv: []string{
		"sudo", "install", "-d", "-m", "0755", jobunit.State, jobunit.Root(), jobunit.Handover(),
	}})

	// Empty until the token is entered.
	maintainer := os.Getuid()
	if _, err := os.Lstat(jobunit.TokenPath()); errors.Is(err, fs.ErrNotExist) {
		commands = append(commands, rootCommand{argv: []string{
			"sudo", "install", "-m", "0600", "-o", strconv.Itoa(maintainer), "/dev/null", jobunit.TokenPath(),
		}})
	} else if err != nil {
		return nil, fmt.Errorf("looking for the file of the Claude token: %w", err)
	}

	for _, unit := range jobunit.UnitFiles(maintainer) {
		path := filepath.Join(jobunit.UnitFolder, unit.Name)
		// This names the file it read and any drop-ins, so an override also makes a
		// difference. A missing unit is an error with nothing printed.
		have, _ := exec.CommandContext(ctx, "systemctl", "cat", unit.Name).Output()
		if string(have) != "# "+path+"\n"+unit.Text {
			commands = append(commands, replace(path, unit.Text)...)
		}
	}
	commands = append(commands, rootCommand{argv: []string{"sudo", "systemctl", "daemon-reload"}})

	// The rule comes after the units it names. Only root can read the folder it is
	// in, so whether it is there already can't be seen.
	account, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("looking for the name of this account: %w", err)
	}
	rule, err := jobunit.Rule(account.Username)
	if err != nil {
		return nil, err
	}
	commands = append(commands, replace(jobunit.RulePath, rule)...)
	return append(commands, rootCommand{argv: []string{"sudo", "systemctl", "reload-or-restart", "polkit.service"}}), nil
}

// replace returns the commands that put text at path. The install command of
// Ubuntu 26.04 can't write its standard input over a file that is there.
func replace(path, text string) []rootCommand {
	return []rootCommand{
		{argv: []string{"sudo", "rm", "-f", path}},
		{argv: []string{"sudo", "install", "-m", "0644", "/dev/stdin", path}, input: text},
	}
}

func accountExists(ctx context.Context) (bool, error) {
	line, err := exec.CommandContext(ctx, "getent", "passwd", jobunit.Account).Output()
	if failed, ok := errors.AsType[*exec.ExitError](err); ok && failed.ExitCode() == 2 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking for the job account: %w", err)
	}
	fields := strings.Split(strings.TrimSpace(string(line)), ":")
	if len(fields) < 7 || fields[4] != accountComment {
		return false, fmt.Errorf("this server already has an account named %s that cook didn't make; "+
			"rename or remove that account first", jobunit.Account)
	}
	return true, nil
}

func show(out io.Writer, c rootCommand) {
	fmt.Fprintf(out, "\n  %s\n", quote(c.argv))
	if c.input == "" {
		return
	}
	fmt.Fprint(out, "\n    with this text as its input:\n\n")
	for line := range strings.Lines(c.input) {
		fmt.Fprint(out, "    | ", line)
	}
}

// quote writes a command the way it would be typed.
func quote(argv []string) string {
	words := slices.Clone(argv)
	for i, word := range words {
		if strings.ContainsAny(word, " '") {
			words[i] = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
		}
	}
	return strings.Join(words, " ")
}

// check attacks a job unit from inside and fails when anything was reached.
func check(ctx context.Context, out io.Writer, home string, kind jobunit.Kind, unit JobUnit) error {
	targets, down, err := jobunit.Lure(home)
	if err != nil {
		return err
	}
	defer down()
	encoded, err := json.Marshal(targets)
	if err != nil {
		return err
	}
	var said bytes.Buffer
	exit, err := unit.Run(ctx, kind, checkRun, []string{"cook", "attack", string(encoded)}, &said)
	if err != nil {
		return fmt.Errorf("testing the job unit: %w", err)
	}
	if exit != 0 {
		return fmt.Errorf("testing the job unit: the test ended with exit code %d: %s", exit, strings.TrimSpace(said.String()))
	}
	var results []jobunit.Result
	if err := json.Unmarshal(said.Bytes(), &results); err != nil {
		return fmt.Errorf("testing the job unit: reading the results: %w", err)
	}

	fmt.Fprintf(out, "\nFrom inside the job unit for a %s:\n\n", kind)
	held := 0
	for _, name := range jobunit.AttackNames() {
		i := slices.IndexFunc(results, func(r jobunit.Result) bool { return r.Attack == name })
		switch {
		case i < 0:
			fmt.Fprintf(out, "  NOT TESTED     %s\n", name)
		case len(results[i].Reached) > 0:
			fmt.Fprintf(out, "  REACHED        %s: %s\n", name, strings.Join(results[i].Reached, ", "))
		default:
			held++
			fmt.Fprintf(out, "  out of reach   %s\n", name)
		}
	}
	if held != len(jobunit.AttackNames()) {
		return fmt.Errorf("the job unit doesn't close a %s off on this server, so no job may run here; "+
			"look for an override with: systemctl cat let-him-cook-%s@.service", kind, kind)
	}
	fmt.Fprintln(out)
	return nil
}
