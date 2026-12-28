// Package standin imitates the Claude API for stand-in sessions, in which the
// real Claude Code shows that the runner still works with it. No model takes part.
package standin

import (
	"context"
	"crypto/rand"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
)

const (
	// token is all that a stand-in session has to sign in with.
	token = "made-up"

	// How the ids start by which the API sees in a request how far the session is.
	commandID = "toolu_standin_command"
	answerID  = "toolu_standin_answer"

	// commit is the command that Claude Code is told to run.
	commit = `echo 'A stand-in session was here.' >>stand-in.txt && git add --force stand-in.txt && ` +
		`git -c user.name=let-him-cook -c user.email=let-him-cook@localhost commit --quiet --message 'Stand-in session'`

	// maxRequest is far more than Claude Code sends in so short a session.
	maxRequest = 32 << 20
)

// built is what a builder's session fills in at the end.
var built = map[string]any{
	"outcome": "built", "title": "Stand-in session", "how_to_try": "",
	"decisions": []string{}, "choices": []string{}, "missing": []string{}, "skipped": []string{},
}

// reviewed is what a reviewer fills in. The first one finds something that has to be
// fixed, so a run also shows that the builder's session can go on.
func reviewed(again bool) map[string]any {
	review := map[string]any{
		"asked":    []any{map[string]string{"point": "A stand-in session", "where": "stand-in.txt:1"}},
		"findings": []any{}, "decisions": []any{}, "skipped": []string{},
	}
	if again {
		review["earlier"] = []any{map[string]any{"number": 1, "result": "fixed", "note": "There is another line."}}
	} else {
		review["findings"] = []any{map[string]string{"severity": "must fix", "where": "stand-in.txt:1", "problem": "One line is missing."}}
	}
	return review
}

// Run carries out a command that starts Claude Code, with this package in place
// of the Claude API and a made-up token in place of the real one.
func Run(ctx context.Context, command []string, out, errOut io.Writer) error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	server := &http.Server{Handler: http.HandlerFunc(serve)}
	go server.Serve(listener)
	defer server.Close()

	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	// Nothing may lead it to the real API or sign it in there.
	cmd.Env = slices.DeleteFunc(os.Environ(), func(v string) bool {
		return strings.HasPrefix(v, "ANTHROPIC_") || strings.HasPrefix(v, "CLAUDE_")
	})
	cmd.Env = append(cmd.Env, "ANTHROPIC_BASE_URL=http://"+listener.Addr().String(), "CLAUDE_CODE_OAUTH_TOKEN="+token)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, out, errOut
	return cmd.Run()
}

type request struct {
	Model string `json:"model"`
	Tools []struct {
		Name   string `json:"name"`
		Schema struct {
			Properties map[string]jsontext.Value `json:"properties"`
		} `json:"input_schema"`
	} `json:"tools"`
	Messages []struct {
		Role    string         `json:"role"`
		Content jsontext.Value `json:"content"`
	} `json:"messages"`
}

// answer is the tool by which Claude Code takes the form.
const answer = "StructuredOutput"

// turn returns the messages since the session was last asked to do something. A
// session that goes on sends all that came before as well.
func (r request) turn() string {
	var turn strings.Builder
	for _, m := range r.Messages {
		if m.Role == "user" && !strings.Contains(string(m.Content), `"tool_result"`) {
			turn.Reset()
		}
		turn.Write(m.Content)
	}
	return turn.String()
}

// form is what the session answers with. Its schema shows what the session is.
func (r request) form(turn string) map[string]any {
	for _, tool := range r.Tools {
		if _, reviewer := tool.Schema.Properties["asked"]; reviewer && tool.Name == answer {
			return reviewed(strings.Contains(turn, "earlier_findings"))
		}
	}
	return built
}

// serve answers a message: first with a command to run, then with the form, and
// then with the end.
func serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/v1/messages" {
		http.Error(w, `{"type":"error","error":{"type":"not_found_error","message":"the stand-in API doesn't have this"}}`, http.StatusNotFound)
		return
	}
	// Another login, such as the real token, has no business in a stand-in session.
	if r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("X-Api-Key") != "" {
		http.Error(w, `{"type":"error","error":{"type":"authentication_error","message":"a stand-in session signed in with something else than its made-up token"}}`, http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequest))
	var asked request
	if err = errors.Join(err, json.Unmarshal(body, &asked)); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	turn := asked.turn()
	reply := stream{w, asked.Model}
	switch {
	case len(asked.Tools) == 0 || strings.Contains(turn, answerID):
		reply.text("Done.")
	case strings.Contains(turn, commandID):
		reply.tool(answerID, answer, asked.form(turn))
	default:
		reply.tool(commandID, "Bash", map[string]any{"command": commit, "description": "Make a commit"})
	}
}

// stream sends one message the way the Claude API streams it.
type stream struct {
	w     http.ResponseWriter
	model string
}

func (s stream) text(text string) {
	s.message(map[string]any{"type": "text", "text": ""}, map[string]any{"type": "text_delta", "text": text}, "end_turn")
}

func (s stream) tool(id, name string, input map[string]any) {
	encoded, err := json.Marshal(input)
	if err != nil {
		panic(err) // the inputs are part of the program
	}
	// Claude Code leaves out a tool use with an id that the session had before.
	s.message(map[string]any{"type": "tool_use", "id": id + "_" + rand.Text(), "name": name, "input": map[string]any{}},
		map[string]any{"type": "input_json_delta", "partial_json": string(encoded)}, "tool_use")
}

func (s stream) message(block, delta map[string]any, stop string) {
	s.w.Header().Set("Content-Type", "text/event-stream")
	usage := map[string]any{"input_tokens": 1000, "output_tokens": 100}
	for _, event := range []map[string]any{
		{"type": "message_start", "message": map[string]any{
			"id": "msg_standin_" + rand.Text(), "type": "message", "role": "assistant", "model": s.model, "content": []any{},
			"stop_reason": nil, "stop_sequence": nil, "usage": usage,
		}},
		{"type": "content_block_start", "index": 0, "content_block": block},
		{"type": "content_block_delta", "index": 0, "delta": delta},
		{"type": "content_block_stop", "index": 0},
		{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": usage},
		{"type": "message_stop"},
	} {
		encoded, err := json.Marshal(event)
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", event["type"], encoded)
	}
}
