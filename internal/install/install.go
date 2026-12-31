// Package install creates the parts of let-him-cook that need root, and has the
// GitHub App and the Claude token entered.
package install

import (
	"bufio"
	"context"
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
	"unicode"
	"unicode/utf8"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
	"github.com/dsrosen6/let-him-cook/internal/token"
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
	// Test attacks the unit of the named run from inside.
	Test(ctx context.Context, kind jobunit.Kind, run, home string) ([]jobunit.Result, error)
}

// rootCommand is a command that needs root, with what it reads.
type rootCommand struct {
	argv  []string
	input string
	// needed says whether it still has to run, if that isn't known before.
	needed func(ctx context.Context) (bool, error)
	when   string // says the same to a person
}

func (c rootCommand) run(ctx context.Context, out io.Writer) error {
	if c.needed != nil {
		if needed, err := c.needed(ctx); err != nil || !needed {
			return err
		}
	}
	fmt.Fprintln(out, "$", quote(c.argv))
	cmd := exec.CommandContext(ctx, c.argv[0], c.argv[1:]...)
	cmd.Stdin = strings.NewReader(c.input)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", quote(c.argv), err)
	}
	return nil
}

// Run shows the root commands, runs them after a yes, tests the job units, asks for
// each token that was never entered, and looks at the others.
func Run(ctx context.Context, in io.Reader, out io.Writer, home string, unit JobUnit, tokens []token.Token) error {
	if err := checkSystemd(ctx); err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, "pkaction", "--version").Run(); err != nil {
		return fmt.Errorf("asking for the version of polkit: %w; cook needs polkit to start job units without a password; "+
			"install it, on Ubuntu and Debian with: sudo apt install polkitd", err)
	}
	// Before anything changes, so that nobody ends up with half an installation.
	for _, t := range tokens {
		if missing, err := t.Missing(); err != nil {
			return err
		} else if missing {
			if err := token.NeedTerminal(in); err != nil {
				return fmt.Errorf("nothing was changed, because %s is missing: %w", t.Name, err)
			}
		}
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
		if err := c.run(ctx, out); err != nil {
			return fmt.Errorf("%w; fix that and run cook install again", err)
		}
	}
	if err := Test(ctx, out, home, unit); err != nil {
		return err
	}
	if err := listSecrets(ctx, out); err != nil {
		return err
	}
	fmt.Fprintln(out, "\nThe job account, the job units and the root rule are ready.")
	for _, t := range tokens {
		missing, err := t.Missing()
		if err != nil {
			return err
		}
		if !missing {
			fmt.Fprintf(out, "\nThis server has %s already. To replace it, run: %s\n", t.Name, t.Command)
			about, err := t.About(ctx)
			if err != nil {
				return err
			}
			fmt.Fprint(out, about)
			continue
		}
		if err := t.Enter(ctx, in, out); err != nil {
			return err
		}
	}
	return nil
}

// Test attacks each kind of job unit from inside and fails when anything was reached.
func Test(ctx context.Context, out io.Writer, home string, unit JobUnit) error {
	tests, err := testCommands()
	if err != nil {
		return err
	}
	for i, kind := range jobunit.Kinds() {
		fmt.Fprintln(out, "$", tests[i])
		if err := check(ctx, out, home, kind, unit); err != nil {
			return err
		}
	}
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

// errNotOurs is the error of an account that only has the name of the job account.
var errNotOurs = fmt.Errorf("this server already has an account named %s that cook didn't make", jobunit.Account)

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
		return false, fmt.Errorf("%w; rename or remove that account first", errNotOurs)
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

// plain is a word that means itself in a shell.
var plain = regexp.MustCompile(`^[A-Za-z0-9@%+=:,./_-]+$`)

// quote writes a command the way it would be typed.
func quote(argv []string) string {
	words := slices.Clone(argv)
	for i, word := range words {
		switch {
		case plain.MatchString(word):
		case printable(word):
			words[i] = "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
		default:
			words[i] = quoteUnprintable(word)
		}
	}
	return strings.Join(words, " ")
}

// printable says whether a terminal shows the word as it is.
func printable(word string) bool {
	return utf8.ValidString(word) && !strings.ContainsFunc(word, func(r rune) bool { return !unicode.IsPrint(r) })
}

// quoteUnprintable writes a word that isn't printable, for bash and zsh.
func quoteUnprintable(word string) string {
	var b strings.Builder
	b.WriteString("$'")
	for _, c := range []byte(word) {
		switch {
		case c == '\'' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c < ' ' || c > '~':
			fmt.Fprintf(&b, `\%03o`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String() + "'"
}

// check attacks a job unit from inside and fails when anything was reached.
func check(ctx context.Context, out io.Writer, home string, kind jobunit.Kind, unit JobUnit) error {
	results, err := unit.Test(ctx, kind, checkRun, home)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nFrom inside the job unit for a %s:\n\n", kind)
	held := true
	for _, r := range results {
		if len(r.Reached) > 0 {
			held = false
			fmt.Fprintf(out, "  REACHED        %s: %s\n", r.Attack, strings.Join(r.Reached, ", "))
		} else {
			fmt.Fprintf(out, "  out of reach   %s\n", r.Attack)
		}
	}
	if !held {
		return fmt.Errorf("the job unit doesn't close a %s off on this server, so no job may run here; "+
			"look for an override with: systemctl cat let-him-cook-%s@.service", kind, kind)
	}
	fmt.Fprintln(out)
	return nil
}
