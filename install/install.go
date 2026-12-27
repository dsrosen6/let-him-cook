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
	"os"
	"os/exec"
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

// checkRun is the run that tests the unit. Its name stays the same, because each
// name leaves an empty workspace behind that only root can remove.
const checkRun = "install-check"

// JobUnit is where sessions and checks run.
type JobUnit interface {
	// Unit returns the text of the systemd unit.
	Unit() (string, error)
	// Run starts a command for the named run and returns its exit code.
	Run(ctx context.Context, run string, command []string, out io.Writer) (int, error)
}

// rootCommand is a command that needs root, with what it reads.
type rootCommand struct {
	argv  []string
	input string
}

// Run shows the root commands, runs them after a yes, and tests the job unit.
func Run(ctx context.Context, in io.Reader, out io.Writer, home string, unit JobUnit) error {
	if os.Getuid() == 0 {
		return errors.New("cook install was started as root; start it from your own account, and it calls sudo itself")
	}
	if err := checkSystemd(ctx); err != nil {
		return err
	}
	commands, err := plan(ctx, unit)
	if err != nil {
		return err
	}

	fmt.Fprintln(out, "These commands need root:")
	for _, c := range commands {
		show(out, c)
	}
	fmt.Fprintf(out, "\nThe last command tests the job unit:\n\n  %s\n",
		strings.Join(jobunit.StartCommand(checkRun), " "))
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
	return check(ctx, out, home, unit)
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
func plan(ctx context.Context, unit JobUnit) ([]rootCommand, error) {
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

	commands = append(commands, rootCommand{argv: []string{"sudo", "install", "-d", "-m", "0755", jobunit.Root}})

	want, err := unit.Unit()
	if err != nil {
		return nil, err
	}
	// This names the file it read and any drop-ins, so an override also makes a
	// difference. A missing unit is an error with nothing printed.
	have, _ := exec.CommandContext(ctx, "systemctl", "cat", "let-him-cook@.service").Output()
	if string(have) != "# "+jobunit.UnitPath+"\n"+want {
		commands = append(commands, rootCommand{
			argv:  []string{"sudo", "install", "-m", "0644", "/dev/stdin", jobunit.UnitPath},
			input: want,
		})
	}
	return append(commands, rootCommand{argv: []string{"sudo", "systemctl", "daemon-reload"}}), nil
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

// check attacks the job unit from inside and fails when anything was reached.
func check(ctx context.Context, out io.Writer, home string, unit JobUnit) error {
	fmt.Fprintln(out, "$", strings.Join(jobunit.StartCommand(checkRun), " "))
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
	exit, err := unit.Run(ctx, checkRun, []string{"cook", "attack", string(encoded)}, &said)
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

	fmt.Fprint(out, "\nFrom inside the job unit:\n\n")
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
		return errors.New("the job unit doesn't close sessions off on this server, so no job may run here; " +
			"look for an override with: systemctl cat let-him-cook@.service")
	}
	fmt.Fprintln(out, "\nThe job account and the job unit are ready.")
	return nil
}
