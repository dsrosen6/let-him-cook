// Package claude starts Claude Code sessions and reads their answers.
package claude

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"strings"

	"github.com/dsrosen6/let-him-cook/job"
	"github.com/dsrosen6/let-him-cook/jobunit"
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
)

// Program returns where Claude Code is on this server.
func Program() (string, error) {
	path, err := exec.LookPath(jobunit.Claude)
	if err != nil {
		return "", fmt.Errorf("looking for Claude Code: %w; install it with: curl -fsSL https://claude.ai/install.sh | bash", err)
	}
	return path, nil
}

// Code is Claude Code.
type Code struct{}

// Build starts or continues a session in the workspace and waits for its answer.
func (Code) Build(ctx context.Context, s run.Session) (run.Answer, workspace.Work, error) {
	command := []string{jobunit.Claude, "--print", "--output-format", "json", "--settings", onlyTheToken,
		"--model", s.Model.Name, "--effort", s.Model.Effort}
	// What Claude Code keeps of a session is in its home folder, which is the
	// workspace's.
	if s.Continue {
		command = append(command, "--resume", s.ID)
	} else {
		command = append(command, "--session-id", s.ID)
	}
	// Linux allows 128 KiB for one argument, and an issue with its comments can be
	// longer. So the message is what Claude Code reads.
	files := map[string][]byte{jobunit.Input: []byte(s.Message)}
	maps.Copy(files, s.Files)

	var out output
	exit, work, err := s.Workspace.Session(ctx, command, files, &out)
	if err != nil {
		return run.Answer{}, work, err
	}
	answer, err := out.answer(exit)
	return answer, work, err
}

// result is the message that ends a session's output.
type result struct {
	Type    string      `json:"type"`
	IsError bool        `json:"is_error"`
	Answer  *run.Answer `json:"structured_output"`
}

// output reads what a session prints and holds on to only what is needed.
type output struct {
	line    []byte
	tooLong bool
	last    []byte // the last line that can be a result
	end     []byte
}

func (o *output) Write(p []byte) (int, error) {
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

// endLine keeps a line that is a JSON object. Claude Code can print warnings
// around it.
func (o *output) endLine() {
	if line := bytes.TrimSpace(o.line); bytes.HasPrefix(line, []byte("{")) {
		o.last = bytes.Clone(line)
	}
	o.line, o.tooLong = nil, false
}

// answer returns the session's answer, or an error that says why there is none.
func (o *output) answer(exit int) (run.Answer, error) {
	o.endLine()
	problem := func(what string) (run.Answer, error) {
		if len(bytes.TrimSpace(o.end)) == 0 {
			return run.Answer{}, fmt.Errorf("%s, and it printed nothing", what)
		}
		end := strings.ToValidUTF8(string(bytes.TrimSpace(o.end)), "?")
		return run.Answer{}, fmt.Errorf("%s; the end of what it printed:\n%s", what, job.Printable(end))
	}
	if exit != 0 {
		return problem(fmt.Sprintf("it ended with exit code %d", exit))
	}
	if o.last == nil {
		return problem("it gave no answer")
	}
	var r result
	if err := json.Unmarshal(o.last, &r); err != nil {
		return problem("its answer can't be read")
	}
	switch {
	case r.Type != "result" || r.IsError || r.Answer == nil:
		return problem("it gave no answer")
	case check(*r.Answer) != nil:
		return problem("its answer can't be used, because " + check(*r.Answer).Error())
	}
	return *r.Answer, nil
}

func check(a run.Answer) error {
	if !slices.Contains([]run.Outcome{run.Built, run.Question, run.Blocked}, a.Outcome) {
		return fmt.Errorf("the outcome is %q", a.Outcome)
	}
	if a.Outcome == run.Built && (strings.TrimSpace(a.Title) == "" || strings.ContainsAny(a.Title, "\r\n")) {
		return errors.New("the title isn't one line of text")
	}
	return nil
}
