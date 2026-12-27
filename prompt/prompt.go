// Package prompt holds what sessions are told and the forms that they answer
// with. The texts are files of their own, so that a change to one can be read as
// such.
package prompt

import (
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/dsrosen6/let-him-cook/job"
)

var (
	//go:embed builder.md
	builder string
	//go:embed must-fix.md
	mustFix string
	//go:embed build.md
	build string
	//go:embed builder.schema.json
	builderForm string
)

// Builder returns the fixed text for the builder's sessions, which is added to
// Claude Code's own system prompt. It ends with the job's instructions.
func Builder(repo job.Repo, j job.Job) string {
	checks := "this repo has none for you to run."
	if len(repo.Checks) > 0 {
		checks = "these have to pass on your commits, so run them before you finish: " + code(repo.Checks) + "."
	}
	if len(repo.FullChecks) > 0 {
		checks += " Once at the end, the runner also runs " + code(repo.FullChecks) + "."
	}
	locked := []string{job.Folder}
	if !slices.Contains(j.Lift, job.CIWorkflows) {
		locked = append(locked, ".github/workflows")
	}
	instructions := strings.TrimSpace(j.Instructions)
	if instructions == "" {
		instructions = "There are none."
	}
	return fill(builder,
		"MUST_FIX", strings.TrimSpace(mustFix),
		"CHECKS", checks,
		"LOCKED", "anything in "+code(locked),
		"INSTRUCTIONS", instructions)
}

// Build returns the start of the message for the first build of an issue. The
// issue follows, between tags whose names end in the mark.
func Build(number int, base, mark string) string {
	return fill(build, "N", strconv.Itoa(number), "BASE", base, "MARK", mark)
}

// fill puts values in the places of their names. What is in a value stays as it
// is, also when it looks like a place.
func fill(text string, namesAndValues ...string) string {
	for i := 0; i < len(namesAndValues); i += 2 {
		namesAndValues[i] = "{{" + namesAndValues[i] + "}}"
	}
	return strings.NewReplacer(namesAndValues...).Replace(text)
}

// code writes commands or paths as a list in Markdown.
func code(items []string) string {
	quoted := make([]string, len(items))
	for i, item := range items {
		// A command can hold backticks itself.
		fence := "`"
		for strings.Contains(item, fence) {
			fence += "`"
		}
		if len(fence) > 1 {
			item = " " + item + " "
		}
		quoted[i] = fence + item + fence
	}
	return strings.Join(quoted, ", ")
}

// Form is a JSON schema that an answer has to fit. It uses only the few keywords
// that Check knows.
type Form struct {
	text string
	root schema
}

type schema struct {
	Type       string            `json:"type"`
	Enum       []string          `json:"enum"`
	Properties map[string]schema `json:"properties"`
	Required   []string          `json:"required"`
	Items      *schema           `json:"items"`
	// Closed is false in every object, so a field that isn't in Properties is
	// always refused.
	Closed *bool `json:"additionalProperties"`
}

// BuilderForm is what the builder answers with.
var BuilderForm = newForm(builderForm)

func newForm(text string) Form {
	form := Form{}
	compact := jsontext.Value(text)
	if err := compact.Compact(); err != nil {
		panic(err) // the text is part of the program
	}
	if err := json.Unmarshal(compact, &form.root, json.RejectUnknownMembers(true)); err != nil {
		panic(err)
	}
	form.text = string(compact)
	return form
}

// String returns the schema as JSON, on one line.
func (f Form) String() string { return f.text }

// Check returns an error that names the first thing in the answer that doesn't
// fit. Claude Code checks the same, but the runner doesn't rely on it.
func (f Form) Check(answer jsontext.Value) error {
	var value any
	if err := json.Unmarshal(answer, &value); err != nil {
		return err
	}
	return f.root.check("the answer", value)
}

func (s schema) check(name string, value any) error {
	fits := true
	switch v := value.(type) {
	case map[string]any:
		if s.Type != "object" {
			fits = false
			break
		}
		for _, field := range s.Required {
			if _, found := v[field]; !found {
				return fmt.Errorf("%s has no %s", name, field)
			}
		}
		for field, inner := range v {
			property, known := s.Properties[field]
			if !known {
				return fmt.Errorf("%s has the unknown field %q", name, field)
			}
			if err := property.check(field, inner); err != nil {
				return err
			}
		}
	case []any:
		if s.Type != "array" {
			fits = false
			break
		}
		for _, item := range v {
			if err := s.Items.check("an item of "+name, item); err != nil {
				return err
			}
		}
	case string:
		if s.Enum != nil {
			if !slices.Contains(s.Enum, v) {
				return fmt.Errorf("%s is %q", name, v)
			}
			break
		}
		fits = s.Type == "string"
	case float64:
		fits = s.Type == "integer" && v == float64(int64(v))
	default:
		fits = false
	}
	if !fits {
		return errors.New(name + " is of the wrong kind")
	}
	return nil
}
