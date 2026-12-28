// Package claude starts Claude Code sessions and reads their answers.
package claude

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/jobunit"
	"github.com/dsrosen6/let-him-cook/prompt"
	"github.com/dsrosen6/let-him-cook/run"
	"github.com/dsrosen6/let-him-cook/workspace"
)

// onlyTheToken clears what a repo's own .claude/settings.json can set, and what
// Claude Code would use in place of the Claude token. Settings on the command line
// win over those of a repo.
const onlyTheToken = `{"env":{"ANTHROPIC_API_KEY":"","ANTHROPIC_AUTH_TOKEN":""},"apiKeyHelper":""}`

const (
	// maxLine bounds what is held of a session's output. An answer is far smaller.
	maxLine = 4 << 20
	// shownEnd is how much of the output goes into an error.
	shownEnd = 1000

	// maxQuestion is how many characters of a question fit into a comment that a
	// person reads. The prompt asks for a few sentences.
	maxQuestion = 4000

	versionTime = 30 * time.Second
)

// Program returns where Claude Code is on this server. A start time has the PATH of
// systemd, which lacks the folder that Claude Code is installed in.
func Program() (string, error) {
	path, err := exec.LookPath(jobunit.Claude)
	if home, homeErr := os.UserHomeDir(); err != nil && homeErr == nil {
		if native, nativeErr := exec.LookPath(filepath.Join(home, ".local/bin", jobunit.Claude)); nativeErr == nil {
			return native, nil
		}
	}
	if err != nil {
		return "", fmt.Errorf("looking for Claude Code: %w; install it with: curl -fsSL https://claude.ai/install.sh | bash", err)
	}
	return path, nil
}

// Code is Claude Code.
type Code struct{}

// Version returns the version of the program, such as 2.1.358.
func (Code) Version(ctx context.Context, program string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, versionTime)
	defer cancel()
	said, err := exec.CommandContext(ctx, program, "--version").Output()
	version := strings.TrimSuffix(strings.TrimSpace(string(said)), " (Claude Code)")
	if err == nil && version == "" {
		err = errors.New("it printed nothing")
	}
	if err != nil {
		return "", fmt.Errorf("asking Claude Code for its version: %w", err)
	}
	return version, nil
}

// Build starts or continues a session in the workspace and waits for its answer.
func (Code) Build(ctx context.Context, s run.Session) (run.Answer, workspace.Work, error) {
	out := output{log: s.Log}
	exit, work, err := s.Workspace.Session(ctx, command(s, prompt.BuilderForm), files(s), &out)
	if err != nil {
		return run.Answer{}, work, err
	}
	answer, err := out.answer(exit)
	return answer, work, err
}

// Review starts a session in the workspace and waits for its review.
func (Code) Review(ctx context.Context, s run.Session) (run.Review, error) {
	out := output{log: s.Log}
	exit, err := s.Workspace.ThrowawaySession(ctx, command(s, prompt.ReviewerForm), files(s), &out)
	if err != nil {
		return run.Review{}, err
	}
	return out.review(exit)
}

// command returns the command line of a session that answers with the form.
func command(s run.Session, form prompt.Form) []string {
	command := []string{jobunit.Claude, "--print", "--output-format", "stream-json", "--verbose", "--settings", onlyTheToken,
		"--model", s.Model.Name, "--effort", s.Model.Effort}
	// What Claude Code keeps of a session is in its home folder, which is the
	// workspace's.
	if s.Continue {
		command = append(command, "--resume", s.ID)
	} else {
		command = append(command, "--session-id", s.ID)
	}
	command = append(command,
		"--max-budget-usd", strconv.FormatFloat(s.USD, 'f', -1, 64),
		"--append-system-prompt", s.Prompt,
		"--json-schema", form.String(),
		// Nobody can answer, and the job unit is what holds a session back.
		"--permission-mode", "bypassPermissions")
	if s.StandIn {
		command = append([]string{jobunit.Cook, "stand-in"}, command...)
	}
	return command
}

// files returns what a session finds in jobunit.Inside.
func files(s run.Session) map[string][]byte {
	// Linux allows 128 KiB for one argument, and an issue with its comments can be
	// longer. So the message is what Claude Code reads.
	files := map[string][]byte{jobunit.Input: []byte(s.Message)}
	maps.Copy(files, s.Files)
	return files
}

// result is the message that ends a session's output.
type result struct {
	Type    string         `json:"type"`
	Subtype string         `json:"subtype"`
	IsError bool           `json:"is_error"`
	Status  int            `json:"api_error_status"`
	Reason  string         `json:"terminal_reason"`
	Answer  jsontext.Value `json:"structured_output"`
}

// overBudget is the subtype of a session that reached --max-budget-usd.
const overBudget = "error_max_budget_usd"

// output reads what a session prints and holds on to only what is needed.
type output struct {
	log     io.Writer // gets all of it, if it is set
	line    []byte
	tooLong bool
	last    []byte // the last line that can be a result
	// apiError is the kind of the last error that ended a request to the Claude API.
	apiError string
	end      []byte
}

func (o *output) Write(p []byte) (int, error) {
	if o.log != nil {
		if _, err := o.log.Write(p); err != nil {
			return 0, err
		}
	}
	o.end = append(o.end, p...)
	o.end = bytes.Clone(o.end[max(0, len(o.end)-shownEnd):])
	for rest := p; len(rest) > 0; {
		part, after, ended := bytes.Cut(rest, []byte("\n"))
		rest = after
		if len(o.line)+len(part) > maxLine {
			o.line, o.tooLong = nil, true
		}
		if !o.tooLong {
			o.line = append(o.line, part...)
		}
		if ended {
			o.endLine()
		}
	}
	return len(p), nil
}

// endLine keeps a line that is a JSON object, unless it is another message than the
// result. Claude Code can print warnings around them.
func (o *output) endLine() {
	if line := bytes.TrimSpace(o.line); bytes.HasPrefix(line, []byte("{")) {
		var message struct {
			Type string `json:"type"`
			// These are there when the message takes the place of the API's answer.
			Error string `json:"error"`
			IsAPI bool   `json:"is_api_error_message"`
		}
		if json.Unmarshal(line, &message) != nil || message.Type == "result" {
			o.last = bytes.Clone(line)
		} else if message.IsAPI {
			o.apiError = message.Error
		}
	}
	o.line, o.tooLong = nil, false
}

// answer returns the builder's answer, or an error that says why there is none.
func (o *output) answer(exit int) (answer run.Answer, err error) {
	err = o.form(exit, func(form jsontext.Value) (err error) {
		answer, err = read(form)
		return err
	})
	return answer, err
}

// review returns a reviewer's answer, or an error that says why there is none.
func (o *output) review(exit int) (review run.Review, err error) {
	err = o.form(exit, func(form jsontext.Value) (err error) {
		review, err = readReview(form)
		return err
	})
	return review, err
}

// form reads the form that the session filled in, or says why there is none.
// The result message decides. The exit code only helps to explain a missing one.
func (o *output) form(exit int, read func(jsontext.Value) error) error {
	o.endLine()
	problem := func(what string) error {
		if len(bytes.TrimSpace(o.end)) == 0 {
			return fmt.Errorf("%s, and it printed nothing", what)
		}
		end := strings.ToValidUTF8(string(bytes.TrimSpace(o.end)), "?")
		return fmt.Errorf("%s; the end of what it printed:\n%s", what, job.Printable(end))
	}
	var r result
	unreadable := o.last != nil && json.Unmarshal(o.last, &r) != nil
	switch {
	case r.Subtype == overBudget:
		return run.ErrBudget
	case !unreadable && r.Type == "result" && r.IsError && r.Status == http.StatusUnauthorized:
		return run.BrokenError{Cause: run.ClaudeToken, Err: errors.New(
			"Claude doesn't accept the token, which ended or was revoked; replace it with: cook token claude")}
	case !unreadable && r.Type == "result" && r.IsError && r.Reason == "api_error" && o.apiError == "server_error":
		// As Claude Code 2.1.358 ends without a network, and when the API has a fault.
		return run.BrokenError{Cause: run.MayPass, Err: problem("Claude can't be reached")}
	case !unreadable && r.Type == "result" && r.IsError:
		return problem(fmt.Sprintf("it ended with an error (%s)", job.Printable(r.Subtype)))
	case !unreadable && r.Type == "result" && r.Answer != nil:
		if err := read(r.Answer); err != nil {
			return problem("its answer can't be used, because " + job.Printable(err.Error()))
		}
		return nil
	case exit != 0:
		return problem(fmt.Sprintf("it ended with exit code %d", exit))
	case unreadable:
		return problem("its answer can't be read")
	default:
		return problem("it gave no answer")
	}
}

// read returns an answer that fits the form and holds what its outcome needs.
func read(form jsontext.Value) (run.Answer, error) {
	if err := prompt.BuilderForm.Check(form); err != nil {
		return run.Answer{}, err
	}
	var a run.Answer
	if err := json.Unmarshal(form, &a); err != nil {
		return run.Answer{}, err
	}
	switch {
	// A session that replies to comments needs none, and the runner knows which that is.
	case a.Outcome == run.Built && (strings.TrimSpace(a.Title) == "" && a.Reply == "" || strings.ContainsAny(a.Title, "\r\n")):
		return run.Answer{}, errors.New("the title isn't one line of text")
	case a.Outcome == run.Question && strings.TrimSpace(a.Question) == "":
		return run.Answer{}, errors.New("the question is missing")
	case a.Outcome == run.Question && utf8.RuneCountInString(a.Question) > maxQuestion:
		return run.Answer{}, fmt.Errorf("the question is longer than %d characters", maxQuestion)
	case a.Outcome == run.Blocked && a.BlockedBy < 1:
		return run.Answer{}, errors.New("the issue that blocks this one is missing")
	}
	return a, nil
}

// readReview returns a review that fits the form and says something.
func readReview(form jsontext.Value) (run.Review, error) {
	if err := prompt.ReviewerForm.Check(form); err != nil {
		return run.Review{}, err
	}
	var r run.Review
	if err := json.Unmarshal(form, &r); err != nil {
		return run.Review{}, err
	}
	// Otherwise a session that read nothing could pass for one that found nothing.
	if len(r.Asked) == 0 {
		return run.Review{}, errors.New("it places no point of the request")
	}
	return r, nil
}
