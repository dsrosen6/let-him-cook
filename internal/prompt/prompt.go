// Package prompt holds what sessions are told and the forms that they answer
// with. The texts are files of their own, so that a change to one can be read as
// such.
package prompt

import (
	"cmp"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/dsrosen6/let-him-cook/internal/job"
)

var (
	//go:embed builder.md
	builder string
	//go:embed must-fix.md
	mustFix string
	//go:embed build.md
	build string
	//go:embed follow-up.md
	followUp string
	//go:embed conflict.md
	conflict string
	//go:embed also-conflict.md
	alsoConflict string
	//go:embed merge.md
	merge string
	//go:embed failed-merge.md
	failedMerge string
	//go:embed builder.schema.json
	builderForm string
	//go:embed checks-failed.md
	checksFailed string
	//go:embed fix-round.md
	fixRound string
	//go:embed fix-dropped.md
	fixDropped string
	//go:embed reviewer.md
	reviewer string
	//go:embed review.md
	review string
	//go:embed review-again.md
	reviewAgain string
	//go:embed review-merge.md
	reviewMerge string
	//go:embed review-added.md
	reviewAdded string
	//go:embed reviewer.schema.json
	reviewerForm string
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
	unpublished := "anything in " + code(locked)
	if len(j.Locked) > 0 {
		unpublished += ", and these files and folders: " + code(j.Locked)
	}
	return fill(builder,
		"MUST_FIX", strings.TrimSpace(mustFix),
		"CHECKS", checks,
		"LOCKED", unpublished,
		"INSTRUCTIONS", instructions(j))
}

// Reviewer returns the fixed text for a reviewer's session. The commands are those
// that passed on the commit that it reviews.
func Reviewer(repo job.Repo, j job.Job, passed []string) string {
	checks := "this repo has none that ran on this commit."
	if len(passed) > 0 {
		checks = "the runner ran these on this commit, and they passed: " + code(passed) + "."
	}
	if len(repo.FullChecks) > 0 && len(passed) <= len(repo.Checks) {
		checks += " Before the pull request opens, the runner also runs " + code(repo.FullChecks) + "."
	}
	return fill(reviewer,
		"MUST_FIX", strings.TrimSpace(mustFix),
		"CHECKS_RESULT", checks,
		"INSTRUCTIONS", instructions(j))
}

func instructions(j job.Job) string {
	return cmp.Or(strings.TrimSpace(j.Instructions), "There are none.")
}

// Build returns the start of the message for the first build of an issue. The
// issue follows, between tags whose names end in the mark.
func Build(number int, base, mark string) string {
	return fill(build, "N", strconv.Itoa(number), "BASE", base, "MARK", mark)
}

// PullTask is what a run that continues a pull request is about.
type PullTask struct {
	Pull, Issue int
	Base        string   // the commit where its branch left the base branch
	Branch      string   // the base branch
	Conflicts   []string // files with a conflict in the merge that the runner started
	// Failed is there when git merges the two without a conflict and a check fails on that.
	Failed *FailedCheck
	Mark   string // the end of each tag's name
}

// FailedCheck is a check that didn't pass. How says what happened, such as "ended with
// exit code 1", and the output is the end of it.
type FailedCheck struct{ Command, How, Output string }

// FollowUp returns the start of the message for a run that answers comments on a pull
// request, which was built for the issue. The comments, the pull request and the issue
// follow, between tags whose names end in the mark.
func FollowUp(t PullTask) string {
	also := ""
	if len(t.Conflicts) > 0 || t.Failed != nil {
		also = fill(alsoConflict, "DOES", t.does(), "BASE", t.Branch, "MERGE", t.merge()) + "\n"
	}
	return fill(followUp, "PR", strconv.Itoa(t.Pull), "N", strconv.Itoa(t.Issue), "BASE", t.Base, "ALSO", also, "MARK", t.Mark)
}

// Conflict returns the start of the message for a run that only resolves a conflict of a
// pull request with the base branch, or repairs the merge of the two. The same follows as after FollowUp.
func Conflict(t PullTask) string {
	return fill(conflict, "PR", strconv.Itoa(t.Pull), "N", strconv.Itoa(t.Issue), "DOES", t.does(), "BASE", t.Branch, "MERGE", t.merge(), "MARK", t.Mark)
}

// does says how the pull request and the base branch go together.
func (t PullTask) does() string {
	if t.Failed != nil {
		return "fails a check once it is merged with"
	}
	return "conflicts with"
}

// merge says how to finish the merge that the runner started.
func (t PullTask) merge() string {
	if f := t.Failed; f != nil {
		return fill(failedMerge, "HOW", f.How, "COMMAND", strings.ReplaceAll(f.Command, "\n", "\n    "),
			"BASE", t.Branch, "OUTPUT", cmp.Or(f.Output, "It printed nothing."))
	}
	var files strings.Builder
	for _, file := range t.Conflicts {
		fmt.Fprintf(&files, "- %s\n", Code(job.Printable(file)))
	}
	return fill(merge, "FILES", strings.TrimSuffix(files.String(), "\n"), "BASE", t.Branch)
}

// ReviewTask is what a review is about.
type ReviewTask struct {
	What    string // such as "issue 12"
	Base    string // the commit that the change starts from
	Request string // copied, in tags of its own
	Answer  string // the builder's
	// Seen is the commit up to which an earlier reviewer read the change, and Earlier
	// holds the findings that are still open. Seen is empty for the first review.
	Seen, Earlier string
	// Added holds the decisions and skipped steps that earlier reviewers added, if any.
	Added string
	// Merge is the commit that merged the base branch, which is Branch, since then.
	// Clean says that git saw no conflict there, and that the checks failed on the merge.
	Merge, Branch string
	Clean         bool
	Mark          string // the end of each tag's name
}

// Review returns the message for a review.
func Review(t ReviewTask) string {
	again := ""
	if t.Seen != "" {
		text, how := reviewAgain, "with conflicts"
		if t.Merge != "" {
			text = reviewMerge
			if t.Clean {
				how = "without a conflict, but the checks failed on that"
			}
		}
		again = fill(text, "SEEN", t.Seen, "MERGE", t.Merge, "HOW", how, "BASE", t.Branch,
			"EARLIER", cmp.Or(t.Earlier, "None is open."), "MARK", t.Mark) + "\n"
	}
	if t.Added != "" {
		again += fill(reviewAdded, "ADDED", t.Added, "MARK", t.Mark) + "\n"
	}
	return fill(review, "WHAT", t.What, "BASE", t.Base, "AGAIN", again, "REQUEST", t.Request, "ANSWER", t.Answer, "MARK", t.Mark)
}

// ChecksFailed returns the message about a failed check. How says what happened,
// such as "ended with exit code 1". The log is a file with more of the output, and
// all of it if whole is set.
func ChecksFailed(command, how, output, log string, whole bool) string {
	all := "all of it is"
	if !whole {
		all = "a longer part of it is"
	}
	return fill(checksFailed, "HOW", how, "COMMAND", strings.ReplaceAll(command, "\n", "\n    "),
		"ALL", all, "LOG", log, "OUTPUT", cmp.Or(output, "It printed nothing."))
}

// FixRound returns the message that sends the work back with a reviewer's findings.
func FixRound(findings string) string { return fill(fixRound, "FINDINGS", findings) }

// FixDropped returns what the builder is told first after its fix was dropped.
func FixDropped(commit string) string { return fill(fixDropped, "COMMIT", commit) }

// fill puts values in the places of their names. What is in a value stays as it
// is, also when it looks like a place.
func fill(text string, namesAndValues ...string) string {
	for i := 0; i < len(namesAndValues); i += 2 {
		namesAndValues[i] = "{{" + namesAndValues[i] + "}}"
	}
	return strings.NewReplacer(namesAndValues...).Replace(text)
}

// Code writes a command or a name as code in Markdown.
func Code(item string) string { return code([]string{item}) }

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

var (
	// BuilderForm is what the builder answers with.
	BuilderForm = newForm(builderForm)
	// ReviewerForm is what a reviewer answers with.
	ReviewerForm = newForm(reviewerForm)
)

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
