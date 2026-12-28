package claude

import (
	"strings"
	"testing"

	"github.com/dsrosen6/let-him-cook/run"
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
		{"no title", strings.Replace(good, "Add it", " ", 1), 0, "the title"},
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
				if err != nil || got != (run.Answer{Outcome: run.Built, Title: "Add it"}) {
					t.Errorf("%s, in pieces of %d: got %+v, %v", tt.name, size, got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("%s, in pieces of %d: got the error %v, want %q", tt.name, size, err, tt.want)
			}
		}
	}
}
