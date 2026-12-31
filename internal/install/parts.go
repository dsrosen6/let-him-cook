package install

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/jobunit"
)

// Command is a root command as one version of cook hands it to another. As in a record,
// fields are only ever added.
type Command struct {
	Argv  []string `json:"argv"`
	Input string   `json:"input,omitzero"`
}

// Parts are what this version of cook needs from root.
type Parts struct {
	// Text is all of it. Two versions with the same text need the same.
	Text string `json:"text"`
	// Missing says that this server lacks some of it, or has another text. Only root can
	// see whether that is so for the rule.
	Missing bool `json:"missing"`
	// Commands put it there, whatever is there now.
	Commands []Command `json:"commands"`
}

// RootParts returns the parts that need root, as this version has them.
func RootParts(ctx context.Context) (Parts, error) {
	if err := checkSystemd(ctx); err != nil {
		return Parts{}, err
	}
	commands, err := plan(ctx)
	if err != nil {
		return Parts{}, err
	}
	account, err := user.Current()
	if err != nil {
		return Parts{}, err
	}
	rule, err := jobunit.Rule(account.Username)
	if err != nil {
		return Parts{}, err
	}
	var parts Parts
	for _, c := range commands {
		parts.Commands = append(parts.Commands, Command{c.argv, c.input})
	}
	texts := []string{jobunit.Account, rule}
	for _, folder := range []string{jobunit.State, jobunit.Root(), jobunit.Handover()} {
		texts = append(texts, folder)
		if info, err := os.Stat(folder); err != nil || !info.IsDir() {
			parts.Missing = true
		}
	}
	for _, unit := range jobunit.UnitFiles(os.Getuid()) {
		texts = append(texts, unit.Name, unit.Text)
		// Not what systemctl cat shows, because no version replaces a person's own settings.
		have, err := os.ReadFile(filepath.Join(jobunit.UnitFolder, unit.Name))
		parts.Missing = parts.Missing || err != nil || string(have) != unit.Text
	}
	exists, err := accountExists(ctx)
	if err != nil {
		return Parts{}, err
	}
	parts.Missing = parts.Missing || !exists
	parts.Text = strings.Join(texts, "\n")
	return parts, nil
}

// Show prints the root commands with all that they read.
func (p Parts) Show(out io.Writer) {
	for _, c := range p.Commands {
		show(out, rootCommand{argv: c.Argv, input: c.Input})
	}
}

// Run runs the root commands, up to the first that fails.
func (p Parts) Run(ctx context.Context, out io.Writer) error {
	for _, c := range p.Commands {
		if err := (rootCommand{argv: c.Argv, input: c.Input}).run(ctx, out); err != nil {
			return err
		}
	}
	return nil
}

// MissingUnits returns the units of the installation that aren't there.
func MissingUnits() []string {
	var gone []string
	for _, unit := range jobunit.UnitFiles(os.Getuid()) {
		if _, err := os.Stat(filepath.Join(jobunit.UnitFolder, unit.Name)); errors.Is(err, fs.ErrNotExist) {
			gone = append(gone, unit.Name)
		}
	}
	return gone
}
