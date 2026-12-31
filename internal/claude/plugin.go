package claude

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	// marketplace is where the plugin comes from, unless a person got it elsewhere.
	marketplace = "dsrosen6"
	pluginName  = "let-him-cook"

	listTime = 30 * time.Second
	// pluginTime bounds a plugin update, which can fetch two git repos.
	pluginTime = 5 * time.Minute
)

// HowToGetPlugin says how to install the plugin.
const HowToGetPlugin = "claude plugin marketplace add dsrosen6/skills && claude plugin install " + pluginName + "@" + marketplace

// Plugin is let-him-cook as Claude Code has it installed.
type Plugin struct {
	ID      string `json:"id"` // such as let-him-cook@dsrosen6
	Version string `json:"version"`
	Scope   string `json:"scope"` // such as user or project
	Folder  string `json:"installPath"`
	Project string `json:"projectPath"` // of an installation for one project
}

// FindPlugin looks for the plugin. One for the whole account goes before one for a
// project.
func FindPlugin(ctx context.Context) (p Plugin, found bool, err error) {
	program, err := Program()
	if err != nil {
		return Plugin{}, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, listTime)
	defer cancel()
	said, err := exec.CommandContext(ctx, program, "plugin", "list", "--json").Output()
	if err != nil {
		return Plugin{}, false, fmt.Errorf("asking Claude Code for its plugins: %w", withStderr(err))
	}
	var all []Plugin
	if err := json.Unmarshal(said, &all); err != nil {
		return Plugin{}, false, fmt.Errorf("reading Claude Code's list of plugins: %w", err)
	}
	all = slices.DeleteFunc(all, func(p Plugin) bool { return !strings.HasPrefix(p.ID, pluginName+"@") || p.Folder == "" })
	if len(all) == 0 {
		return Plugin{}, false, nil
	}
	rank := func(p Plugin) int {
		switch {
		case p.Scope != "user":
			return 2
		case p.ID != pluginName+"@"+marketplace:
			return 1
		}
		return 0
	}
	return slices.MinFunc(all, func(a, b Plugin) int { return cmp.Compare(rank(a), rank(b)) }), true, nil
}

// Update has Claude Code get the newest version of the plugin, and returns that.
func (p Plugin) Update(ctx context.Context) (Plugin, error) {
	program, err := Program()
	if err != nil {
		return Plugin{}, err
	}
	command := []string{"plugin", "update", p.ID, "--scope", p.Scope}
	fail := func(err error) (Plugin, error) {
		return Plugin{}, fmt.Errorf("updating the plugin: %w; see more with: claude %s", err, strings.Join(command, " "))
	}
	limited, cancel := context.WithTimeout(ctx, pluginTime)
	defer cancel()
	cmd := exec.CommandContext(limited, program, append(command, "--json")...)
	cmd.Dir = p.Project // or here
	said, err := cmd.Output()
	var answer struct {
		Outcome string `json:"outcome"`
		Message string `json:"message"`
	}
	// It prints one line of JSON, and with some errors another for a person.
	for line := range strings.Lines(string(said)) {
		if json.Unmarshal([]byte(line), &answer) == nil && answer.Outcome != "" {
			break
		}
	}
	switch {
	case answer.Outcome == "ok" && err == nil:
	case answer.Message != "":
		return fail(errors.New(answer.Message))
	case err != nil:
		return fail(withStderr(err))
	default:
		return fail(errors.New("Claude Code didn't say whether that worked"))
	}
	now, found, err := FindPlugin(ctx)
	if err == nil && !found {
		err = errors.New("it is no longer installed")
	}
	if err != nil {
		return fail(err)
	}
	return now, nil
}

// withStderr adds what a command said to its error.
func withStderr(err error) error {
	if failed, ok := errors.AsType[*exec.ExitError](err); ok && len(failed.Stderr) > 0 {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(failed.Stderr)))
	}
	return err
}
