package claude

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dsrosen6/let-him-cook/internal/run"
)

// What a session prints can be anything, so this goes past the fake claude.
func TestAnswer(t *testing.T) {
	t.Parallel()
	const good = `{"type":"result","is_error":false,"structured_output":{"outcome":"built","title":"Add it",` +
		`"decisions":[],"choices":["Named it so"],"how_to_try":"","missing":[],"skipped":[]}}`
	tests := []struct {
		name, printed string
		exit          int
		want          string // in the error, or none
	}{
		{"an answer", good + "\n", 0, ""},
		{"another message after it", good + "\n" + `{"type":"system","subtype":"hook"}` + "\n", 0, ""},
		{"no line break at the end", good, 0, ""},
		{"warnings around it", "Warning: x\n" + good + "\nbye\n", 0, ""},
		{"a line that is too long before it", strings.Repeat("{", maxLine+1) + "\n" + good + "\n", 0, ""},
		{"an answer and a bad exit code", good, 1, ""},
		{"an exit code and no answer", "Killed\n", 137, "exit code 137"},
		{"a good exit code and a failure", strings.Replace(good, "false", "true", 1), 0, "it ended with an error"},
		{"no money left", `{"type":"result","subtype":"error_max_budget_usd","is_error":true}`, 1, "its budget, the usd in session_limit"},
		{"nothing", "", 0, "printed nothing"},
		{"only text", "All done!\n", 0, "it gave no answer"},
		{"an answer that is cut off", good[:len(good)-5], 0, "can't be read"},
		{"another message", `{"type":"system"}`, 0, "it gave no answer"},
		{"no form", `{"type":"result","is_error":false,"result":"Done."}`, 0, "it gave no answer"},
		{"an unknown outcome", strings.Replace(good, `"built"`, `"perhaps"`, 1), 0, `outcome is "perhaps"`},
		{"a title of two lines", strings.Replace(good, "Add it", `Add\nit`, 1), 0, "the title"},
		{"a missing field", strings.Replace(good, `"skipped"`, `"left_out"`, 1), 0, "no skipped"},
		{"an unknown field", strings.Replace(good, `"title"`, `"more":1,"title"`, 1), 0, `unknown field "more"`},
		{"a field of the wrong kind", strings.Replace(good, `["Named it so"]`, `"Named it so"`, 1), 0, "choices is of the wrong kind"},
		{"an item of the wrong kind", strings.Replace(good, `"Named it so"`, `1`, 1), 0, "an item of choices is of the wrong kind"},
		{"a question without one", strings.Replace(good, `"built"`, `"question"`, 1), 0, "the question is missing"},
		{"blocked by nothing", strings.Replace(good, `"built"`, `"blocked"`, 1), 0, "the issue that blocks"},
		{"something that a terminal acts on", "\x1b[2J", 0, `\x1b[2J`},
	}
	for _, tt := range tests {
		for _, size := range []int{1, 4096, len(tt.printed) + 1} {
			if size == 1 && len(tt.printed) > maxLine {
				continue // slow
			}
			var o output
			for rest := tt.printed; rest != ""; {
				n := min(size, len(rest))
				if _, err := o.Write([]byte(rest[:n])); err != nil {
					t.Fatal(err)
				}
				rest = rest[n:]
			}
			got, err := o.answer(tt.exit)
			if tt.want == "" {
				if err != nil || got.Outcome != run.Built || got.Title != "Add it" || !slices.Equal(got.Choices, []string{"Named it so"}) {
					t.Errorf("%s, in pieces of %d: got %+v, %v", tt.name, size, got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%s, in pieces of %d: got the error %v, want %q", tt.name, size, err, tt.want)
			}
		}
	}
}

func TestReview(t *testing.T) {
	t.Parallel()
	const good = `{"type":"result","is_error":false,"structured_output":{"asked":[{"point":"CSV","where":"export.go:3"}],` +
		`"findings":[{"severity":"must fix","where":"export.go:9","problem":"It is empty."}],` +
		`"earlier":[{"number":1,"result":"open","note":"Still so."}],"added":[{"number":1,"result":"settled"}],"decisions":[{"text":"Keep it?","choice":2}],"skipped":[]}}`
	for _, tt := range []struct{ name, printed, want string }{
		{"a review", good, ""},
		{"nothing", "", "printed nothing"},
		{"a builder's answer", `{"type":"result","structured_output":{"outcome":"built"}}`, "the answer has no asked"},
		{"an unknown severity", strings.Replace(good, "must fix", "nit", 1), `severity is "nit"`},
		{"an unknown result", strings.Replace(good, `"open"`, `"solved"`, 1), `result is "solved"`},
		{"no point of the request", strings.Replace(good, `{"point":"CSV","where":"export.go:3"}`, "", 1), "places no point"},
	} {
		var o output
		if _, err := o.Write([]byte(tt.printed)); err != nil {
			t.Fatal(err)
		}
		got, err := o.review(0)
		if tt.want != "" {
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%s: got the error %v, want %q", tt.name, err, tt.want)
			}
			continue
		}
		want := run.Review{
			Asked:     []run.Asked{{Point: "CSV", Where: "export.go:3"}},
			Findings:  []run.Finding{{Severity: run.MustFix, Where: "export.go:9", Problem: "It is empty."}},
			Earlier:   []run.Reply{{Number: 1, Result: "open", Note: "Still so."}},
			Added:     []run.Verdict{{Number: 1, Result: "settled"}},
			Decisions: []run.Decision{{Text: "Keep it?", Choice: 2}},
			Skipped:   []string{},
		}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %+v, %v", tt.name, got, err)
		}
	}
}

// The PATH of a start time is systemd's own.
func TestProgramIsFoundWhereClaudeCodeInstallsItself(t *testing.T) {
	home := t.TempDir()
	want := filepath.Join(home, ".local/bin/claude")
	if err := os.MkdirAll(filepath.Dir(want), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	if got, err := Program(); err == nil {
		t.Errorf("without Claude Code, it is at %s", got)
	}
	if err := os.WriteFile(want, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got, err := Program(); err != nil || got != want {
		t.Errorf("Claude Code is at %q (%v), want %q", got, err, want)
	}
}

// The lines are those of Claude Code 2.1.358 with servers that refuse the connection,
// answer 529 and answer 400.
func TestAServerOutOfReachIsNotTheSessionsFault(t *testing.T) {
	t.Parallel()
	const message = `{"type":"assistant","error":"%s","is_api_error_message":true}` + "\n"
	const end = `{"type":"result","subtype":"success","is_error":true,"api_error_status":%s,"terminal_reason":"api_error"}` + "\n"
	server, other := fmt.Sprintf(message, "server_error"), fmt.Sprintf(message, "unknown")
	for name, tt := range map[string]struct {
		printed string
		broken  bool
	}{
		"no connection":                      {server + fmt.Sprintf(end, "null"), true},
		"overloaded":                         {server + fmt.Sprintf(end, "529"), true},
		"a request that the API refuses":     {other + fmt.Sprintf(end, "400"), false},
		"a fault that was over by the end":   {server + other + fmt.Sprintf(end, "400"), false},
		"an end for another reason after it": {server + `{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"other"}`, false},
	} {
		var o output
		if _, err := o.Write([]byte(tt.printed)); err != nil {
			t.Fatal(err)
		}
		_, err := o.answer(1)
		broken, ok := errors.AsType[run.BrokenError](err)
		if ok != tt.broken || ok && broken.Cause != run.MayPass {
			t.Errorf("%s: got %v (%q), want a broken job: %v", name, err, broken.Cause, tt.broken)
		}
	}
}
