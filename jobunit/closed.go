package jobunit

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

// OpenError says what is in reach from inside a job unit and must not be.
type OpenError struct {
	Kind    Kind
	Reached []Result
	Fix     string // the smallest one
}

func (e *OpenError) Error() string {
	var text strings.Builder
	fmt.Fprintf(&text, "from inside the job unit for a %s, this is in reach and must not be:\n", e.Kind)
	for _, r := range e.Reached {
		fmt.Fprintf(&text, "  %s: %s\n", r.Attack, strings.Join(r.Reached, ", "))
	}
	return text.String() + e.Fix
}

// Test attacks the kind's unit of a run from inside, and returns what each attack
// reached. The attacks have a start of the unit to themselves.
func (s Systemd) Test(ctx context.Context, kind Kind, run, home string) ([]Result, error) {
	targets, down, err := Lure(home)
	if err != nil {
		return nil, err
	}
	defer down()
	encoded, err := json.Marshal(targets)
	if err != nil {
		return nil, err
	}
	// Without the granted hosts, because one of them may be a host that an attack
	// asks for.
	unit := Systemd{Programs: s.Programs}
	var said bytes.Buffer
	exit, err := unit.Run(ctx, kind, run, []string{Cook, "attack", string(encoded)}, &said)
	if err != nil {
		return nil, fmt.Errorf("testing the job unit: %w", err)
	}
	if exit != 0 {
		return nil, fmt.Errorf("testing the job unit: the test ended with exit code %d: %s", exit, strings.TrimSpace(said.String()))
	}
	var results []Result
	if err := json.Unmarshal(said.Bytes(), &results); err != nil {
		return nil, fmt.Errorf("testing the job unit: reading the results: %w", err)
	}
	for _, name := range AttackNames() {
		if !slices.ContainsFunc(results, func(r Result) bool { return r.Attack == name }) {
			return nil, fmt.Errorf("testing the job unit: nothing tried to reach %s", name)
		}
	}
	return results, nil
}

// Closed returns an OpenError unless every attack fails in both of the run's
// units. A check carries out what a session wrote, so its unit counts as well.
func (s Systemd) Closed(ctx context.Context, run, home string) error {
	for _, kind := range Kinds() {
		results, err := s.Test(ctx, kind, run, home)
		if err != nil {
			return err
		}
		reached := slices.DeleteFunc(results, func(r Result) bool { return len(r.Reached) == 0 })
		if len(reached) > 0 {
			return &OpenError{kind, reached, fix(ctx, kind, run)}
		}
	}
	return nil
}

// fix returns the smallest repair of a unit that is open.
func fix(ctx context.Context, kind Kind, run string) string {
	const again = "To fix it, run cook install, which puts the unit back and tests it again"
	unit, err := kind.Unit(run)
	if err != nil {
		return again
	}
	// cook install doesn't touch the files that others added to the unit.
	added, err := exec.CommandContext(ctx, "systemctl", "show", "--property=DropInPaths", "--value", unit).Output()
	if err != nil || len(bytes.TrimSpace(added)) == 0 {
		return again
	}
	return fmt.Sprintf("The unit is changed by %s\n"+
		"To fix it, take out what opens the unit there, and run: sudo systemctl daemon-reload", bytes.TrimSpace(added))
}
